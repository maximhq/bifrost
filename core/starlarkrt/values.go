package starlarkrt

import (
	"fmt"
	"math/big"

	"github.com/canonical/starlark/starlark"
	"github.com/canonical/starlark/starlarkstruct"
)

// Compare before formatting or copying an integer. Int.BigInt copies its
// backing words, so even asking BigInt().BitLen() would allocate too early.
var (
	maxResultInteger = starlark.MakeBigInt(new(big.Int).Lsh(big.NewInt(1), 4096))
	minResultInteger = starlark.MakeBigInt(new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 4096)))
)

// FromGoFunc converts a Go value FromGo has no case for, returning the Starlark value and the
// number of string bytes it carries, which the conversion charges. It reports false when it does
// not handle v either. It never receives the conversion, so a conversion can stay on the stack.
type FromGoFunc func(v interface{}) (value starlark.Value, rawBytes int, ok bool)

// Conversion moves one value between Starlark and Go under a budget.
//
// It bounds the expanded value, not just its unique objects: shared subtrees could otherwise
// expand exponentially when serialized as JSON. Size charges are conservative and include JSON
// escaping and pretty-print indentation. Every node also charges the thread's steps and allocs.
// A Conversion is used for one value and then dropped.
type Conversion struct {
	thread    *starlark.Thread
	remaining int
	maxDepth  int
	options   *ConversionOptions
}

// ToGoFunc converts a Starlark value ToGo has no case for, typically a host-defined value,
// returning its JSON-shaped Go form and the number of encoded bytes it stands for, which the
// conversion charges. maxBytes is what remains of the conversion's budget: a value that would
// encode to more must be refused before it is built, and any memory spent measuring it is
// charged to thread. It reports false when it does not handle v either. The conversion checks
// the returned value against the nesting depth that remains.
type ToGoFunc func(thread *starlark.Thread, v starlark.Value, maxBytes int) (value interface{}, encodedBytes int, ok bool, err error)

// ConversionOptions describe the caller of a conversion. They are meant to be a package-level
// value shared by every conversion of that caller.
type ConversionOptions struct {
	Subject string     // names the caller in error messages, e.g. "code mode"
	FromGo  FromGoFunc // optional, for caller-specific Go types
	ToGo    ToGoFunc   // optional, for caller-specific Starlark values
}

// NewConversion returns a conversion that may produce at most maxValueBytes of encoded value,
// nested at most maxDepth deep. It is returned by value so a caller can keep it on the stack.
func NewConversion(thread *starlark.Thread, maxValueBytes, maxDepth int, options *ConversionOptions) Conversion {
	return Conversion{thread: thread, remaining: maxValueBytes, maxDepth: maxDepth, options: options}
}

// Thread returns the thread the conversion charges.
func (c *Conversion) Thread() *starlark.Thread { return c.thread }

func (c *Conversion) sizeError() error {
	return fmt.Errorf("%s value exceeds size limit", c.options.Subject)
}

func (c *Conversion) reserve(n int) error {
	if n < 0 || n > c.remaining {
		return c.sizeError()
	}
	c.remaining -= n
	if err := c.thread.AddSteps(starlark.SafeInt(1)); err != nil {
		return err
	}
	return c.thread.AddAllocs(starlark.SafeInt(n))
}

// RawStringSize charges an inbound string at its own length. The JSON-escaping factor in
// StringSize applies when a value leaves Starlark, where ToGo runs a fresh conversion that
// charges it again.
func (c *Conversion) RawStringSize(s string) error {
	return c.reserve(len(s) + 2)
}

// StringSize charges an outbound string at its worst-case JSON-escaped length.
func (c *Conversion) StringSize(s string) error {
	if len(s) > c.remaining/6 {
		return c.sizeError()
	}
	return c.reserve(6*len(s) + 2)
}

func (c *Conversion) node(depth int) error {
	if depth > c.maxDepth {
		return fmt.Errorf("%s value exceeds nesting limit or contains a cycle", c.options.Subject)
	}
	if err := c.reserve(32 + 4*depth); err != nil {
		return err
	}
	return c.thread.AddAllocs(starlark.SafeInt(128))
}

func (c *Conversion) container(n int) error {
	if n > c.remaining/2 {
		return c.sizeError()
	}
	if err := c.reserve(n * 2); err != nil {
		return err
	}
	// Container backing storage counts against memory, independently of the
	// encoded-value budget. Charge before allocating slices or hash tables.
	return c.thread.AddAllocs(starlark.SafeMul(n, 128))
}

// ToGo converts a Starlark value to its JSON-shaped Go form: nil, bool, int64, uint64, float64,
// string, []interface{} or map[string]interface{}. An integer beyond int64 and uint64 becomes its
// decimal string. depth is the nesting depth of v within the value being converted.
func (c *Conversion) ToGo(v starlark.Value, depth int) (interface{}, error) {
	if err := c.node(depth); err != nil {
		return nil, err
	}
	switch val := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(val), nil
	case starlark.Int:
		if i, ok := val.Int64(); ok {
			return i, nil
		}
		if i, ok := val.Uint64(); ok {
			return i, nil
		}
		upper, _ := val.Cmp(maxResultInteger, 1)
		lower, _ := val.Cmp(minResultInteger, 1)
		if upper >= 0 || lower <= 0 {
			return nil, fmt.Errorf("%s integer exceeds size limit", c.options.Subject)
		}
		buf := starlark.NewSafeStringBuilder(c.thread)
		if err := val.SafeString(c.thread, buf); err != nil {
			return nil, err
		}
		if err := buf.Err(); err != nil {
			return nil, err
		}
		return buf.String(), c.StringSize(buf.String())
	case starlark.Float:
		return float64(val), nil
	case starlark.String:
		return string(val), c.StringSize(string(val))
	case starlark.Bytes:
		return string(val), c.StringSize(string(val))
	case *starlark.List:
		return c.sequence(val.Len(), val.Index, depth)
	case starlark.Tuple:
		return c.sequence(len(val), val.Index, depth)
	case *starlark.Dict:
		if err := c.container(val.Len()); err != nil {
			return nil, err
		}
		result := make(map[string]interface{}, val.Len())
		iter := val.Iterate()
		defer iter.Done()
		var key starlark.Value
		for iter.Next(&key) {
			name, err := c.key(key)
			if err != nil {
				return nil, err
			}
			item, _, err := val.SafeGet(c.thread, key)
			if err != nil {
				return nil, err
			}
			converted, err := c.ToGo(item, depth+1)
			if err != nil {
				return nil, err
			}
			result[name] = converted
		}
		return result, iter.Err()
	case *starlarkstruct.Struct:
		// Only host-created structs reach a script; their fields were charged when the host
		// built them. Values still require conversion.
		names := val.AttrNames()
		if err := c.container(len(names)); err != nil {
			return nil, err
		}
		result := make(map[string]interface{}, len(names))
		for _, name := range names {
			if err := c.StringSize(name); err != nil {
				return nil, err
			}
			item, err := val.SafeAttr(c.thread, name)
			if err != nil {
				return nil, err
			}
			converted, err := c.ToGo(item, depth+1)
			if err != nil {
				return nil, err
			}
			result[name] = converted
		}
		return result, nil
	default:
		if c.options.ToGo != nil {
			value, encodedBytes, ok, err := c.options.ToGo(c.thread, v, c.remaining)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := c.reserve(encodedBytes + 2); err != nil {
					return nil, err
				}
				return value, c.checkDepth(value, depth)
			}
		}
		return nil, fmt.Errorf("unsupported %s value type %s; return JSON-compatible values", c.options.Subject, v.Type())
	}
}

// checkDepth rejects a JSON-shaped Go value whose containers nest deeper than the conversion
// allows, counting from depth, the position of v within the value being converted.
func (c *Conversion) checkDepth(v interface{}, depth int) error {
	if depth > c.maxDepth {
		return fmt.Errorf("%s value exceeds nesting limit or contains a cycle", c.options.Subject)
	}
	switch val := v.(type) {
	case []interface{}:
		for _, item := range val {
			if err := c.checkDepth(item, depth+1); err != nil {
				return err
			}
		}
	case map[string]interface{}:
		for _, item := range val {
			if err := c.checkDepth(item, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Conversion) key(v starlark.Value) (string, error) {
	if s, ok := v.(starlark.String); ok {
		return string(s), c.StringSize(string(s))
	}
	// Never call String on arbitrary object graphs or host-defined values.
	switch v.(type) {
	case starlark.Int, starlark.Float, starlark.Bool, starlark.NoneType:
		if _, err := c.ToGo(v, 0); err != nil {
			return "", err
		}
		name := v.String()
		return name, c.StringSize(name)
	default:
		return "", fmt.Errorf("%s dictionary keys must be scalars", c.options.Subject)
	}
}

func (c *Conversion) sequence(n int, index func(int) starlark.Value, depth int) (interface{}, error) {
	if err := c.container(n); err != nil {
		return nil, err
	}
	result := make([]interface{}, n)
	for i := range result {
		value, err := c.ToGo(index(i), depth+1)
		if err != nil {
			return nil, err
		}
		result[i] = value
	}
	return result, nil
}

// FromGo converts a JSON-shaped Go value (nil, bool, int, int64, uint64, float64, string,
// []interface{}, map[string]interface{}) to Starlark. Any other type goes to the conversion's
// FromGoFunc. depth is the nesting depth of v within the value being converted.
func (c *Conversion) FromGo(v interface{}, depth int) (starlark.Value, error) {
	if err := c.node(depth); err != nil {
		return nil, err
	}
	switch val := v.(type) {
	case nil:
		return starlark.None, nil
	case bool:
		return starlark.Bool(val), nil
	case int:
		return starlark.MakeInt(val), nil
	case int64:
		return starlark.MakeInt64(val), nil
	case uint64:
		return starlark.MakeUint64(val), nil
	case float64:
		return starlark.Float(val), nil
	case string:
		return starlark.String(val), c.RawStringSize(val)
	case []interface{}:
		if err := c.container(len(val)); err != nil {
			return nil, err
		}
		items := make([]starlark.Value, len(val))
		for i, item := range val {
			converted, err := c.FromGo(item, depth+1)
			if err != nil {
				return nil, err
			}
			items[i] = converted
		}
		return starlark.NewList(items), nil
	case map[string]interface{}:
		if err := c.container(len(val)); err != nil {
			return nil, err
		}
		dict, err := starlark.SafeNewDict(c.thread, len(val))
		if err != nil {
			return nil, err
		}
		for k, v := range val {
			if err := c.RawStringSize(k); err != nil {
				return nil, err
			}
			converted, err := c.FromGo(v, depth+1)
			if err != nil {
				return nil, err
			}
			if err := dict.SafeSetKey(c.thread, starlark.String(k), converted); err != nil {
				return nil, err
			}
		}
		return dict, nil
	default:
		if c.options.FromGo != nil {
			if value, rawBytes, ok := c.options.FromGo(v); ok {
				if err := c.reserve(rawBytes + 2); err != nil {
					return nil, err
				}
				return value, nil
			}
		}
		return nil, fmt.Errorf("unsupported %s Go value type %T", c.options.Subject, v)
	}
}
