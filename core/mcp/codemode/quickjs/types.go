//go:build !tinygo && !wasm

package quickjs

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// A tool's JSON Schema renders as a TypeScript type the model reads. Every name, literal and
// description is escaped, so nothing a server publishes can end a comment, a string or a type.

const (
	maxTypeDepth    = 6  // nesting rendered before a type becomes unknown
	maxUnionMembers = 16 // union members rendered before a union becomes unknown
)

// schemaNode is one JSON Schema object, whatever map type carries it.
type schemaNode struct {
	get  func(key string) (interface{}, bool)
	keys func() []string
}

// value returns the value under key, nil when there is none.
func (n schemaNode) value(key string) interface{} {
	v, _ := n.get(key)
	return v
}

// list returns the list under key, nil when there is none.
func (n schemaNode) list(key string) []interface{} {
	v, _ := n.get(key)
	l, _ := v.([]interface{})
	return l
}

// asSchema reads v as a schema object; ok is false for anything else (true and false included).
func asSchema(v interface{}) (schemaNode, bool) {
	switch m := v.(type) {
	case *schemas.OrderedMap:
		if m == nil {
			return schemaNode{}, false
		}
		return schemaNode{get: m.Get, keys: m.Keys}, true
	case schemas.OrderedMap:
		return asSchema(&m)
	case map[string]interface{}:
		return schemaNode{
			get: func(key string) (interface{}, bool) { value, ok := m[key]; return value, ok },
			keys: func() []string {
				keys := make([]string, 0, len(m))
				for key := range m {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				return keys
			},
		}, true
	}
	return schemaNode{}, false
}

// parametersSchema is a tool's parameters as one generic schema, through JSON, so a tool restored
// from storage renders exactly as one fresh from discovery.
func parametersSchema(params *schemas.ToolFunctionParameters) interface{} {
	if params == nil {
		return nil
	}
	text, err := schemas.MarshalSorted(params)
	if err != nil {
		return nil
	}
	root := schemas.NewOrderedMap()
	if err := json.Unmarshal(text, root); err != nil {
		return nil
	}
	return root
}

// tsType renders a schema as a TypeScript type: literals for const and enum, unions, arrays,
// objects with optional properties, never for a schema nothing matches, and unknown for anything
// it cannot render faithfully, a $ref among them whatever keywords sit beside it. A const or enum
// of objects or arrays renders the schema's type. A schema that composes (anyOf, oneOf, allOf)
// renders the intersection of every part: its literals or else its own type or properties, the
// union of each anyOf and oneOf, and each allOf member. An own type of object with no properties
// is kept as object when a composed member could be something else, so null or a scalar a
// member allows stays excluded.
func tsType(v interface{}, depth int) string {
	switch b := v.(type) {
	case bool:
		if b {
			return "unknown"
		}
		return "never"
	case nil:
		return "unknown"
	}
	node, ok := asSchema(v)
	if !ok || depth > maxTypeDepth {
		return "unknown"
	}
	if matchesNothing(node) {
		return "never"
	}
	if _, ok := node.get("$ref"); ok {
		return "unknown"
	}
	literal := ""
	if value, ok := node.get("const"); ok {
		if l := tsLiteral(value); l != "unknown" {
			literal = l
		}
	} else if values := node.list("enum"); len(values) > 0 {
		if l := tsLiterals(values); l != "unknown" {
			literal = l
		}
	}
	var parts []string
	objectsOnly := true // every composed member renders as an object type
	for _, key := range []string{"anyOf", "oneOf"} {
		if list := node.list(key); len(list) > maxUnionMembers {
			return "unknown" // checked before any member renders, as allOf is
		} else if len(list) > 0 {
			members := make([]string, 0, len(list))
			for _, member := range list {
				rendered := tsType(member, depth+1)
				objectsOnly = objectsOnly && strings.HasPrefix(rendered, "{")
				members = append(members, rendered)
			}
			parts = append(parts, tsUnion(members))
		}
	}
	if list := node.list("allOf"); len(list) > 0 {
		if len(list) > maxUnionMembers {
			return "unknown"
		}
		for _, member := range list {
			rendered := tsType(member, depth+1)
			objectsOnly = objectsOnly && strings.HasPrefix(rendered, "{")
			parts = append(parts, rendered)
		}
	}
	if literal != "" {
		// The literals are narrower than the schema's own type, and still meet each composed part.
		if len(parts) == 0 {
			return literal
		}
		parts = append([]string{literal}, parts...)
	} else if own, hasOwn := tsOwnType(node, depth); len(parts) == 0 {
		if hasOwn {
			return own
		}
		return "unknown"
	} else if hasOwn && own != "{}" {
		parts = append([]string{own}, parts...)
	} else if hasOwn && !objectsOnly && node.value("type") == "object" {
		parts = append([]string{"object"}, parts...)
	}
	if len(parts) == 1 {
		return parts[0]
	}
	for i, part := range parts {
		parts[i] = parenthesize(part)
	}
	return strings.Join(parts, " & ")
}

// tsOwnType renders the type a schema states itself, its composition aside: its type or type
// list, or an object when it has properties or required. ok is false when it states neither.
func tsOwnType(node schemaNode, depth int) (string, bool) {
	switch t := node.value("type").(type) {
	case string:
		return tsKind(node, t, depth), true
	case []interface{}:
		members := make([]string, 0, len(t))
		for _, kind := range t {
			if name, ok := kind.(string); ok {
				members = append(members, tsKind(node, name, depth))
			}
		}
		return tsUnion(members), true
	}
	if _, ok := node.get("properties"); ok || len(node.list("required")) > 0 {
		// properties or required with no type constrain only objects: every other value stays allowed.
		return tsUnion([]string{tsKind(node, "object", depth), "null", "boolean", "number", "string", "unknown[]"}), true
	}
	return "", false
}

// excluded reports whether a property's schema allows no value (false, or not of everything): passing it can only fail.
func excluded(prop interface{}) bool {
	if b, ok := prop.(bool); ok {
		return !b
	}
	node, ok := asSchema(prop)
	return ok && matchesNothing(node)
}

// matchesNothing reports whether a schema's not excludes everything: not true, or not of an
// empty schema, which is how discovery stores the schema false.
func matchesNothing(node schemaNode) bool {
	value, ok := node.get("not")
	if !ok {
		return false
	}
	if b, isBool := value.(bool); isBool {
		return b
	}
	inner, isSchema := asSchema(value)
	return isSchema && len(inner.keys()) == 0
}

// tsLiterals renders enum values as a union of literals; unknown when one is an object or array.
func tsLiterals(values []interface{}) string {
	members := make([]string, 0, len(values))
	for _, value := range values {
		literal := tsLiteral(value)
		if literal == "unknown" {
			return "unknown"
		}
		members = append(members, literal)
	}
	return tsUnion(members)
}

// tsKind renders one JSON Schema type of node.
func tsKind(node schemaNode, kind string, depth int) string {
	switch kind {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		items, _ := node.get("items")
		return parenthesize(tsType(items, depth+1)) + "[]"
	case "object":
		return tsObject(node, depth)
	}
	return "unknown"
}

// tsObject renders an object schema: its properties in order, optional unless required, and an index
// signature for additional properties that also admits every named property's type (see below).
func tsObject(node schemaNode, depth int) string {
	required := map[string]bool{}
	var requiredNames []string
	for _, name := range node.list("required") {
		if s, ok := name.(string); ok && !required[s] {
			required[s] = true
			requiredNames = append(requiredNames, s)
		}
	}
	var fields, named []string
	listed := map[string]bool{}
	optionalField := false
	extra, hasExtra := node.get("additionalProperties")
	_, indexed := asSchema(extra)
	_, patterned := node.get("patternProperties")
	if props, ok := node.get("properties"); ok {
		if properties, ok := asSchema(props); ok {
			for _, name := range properties.keys() {
				prop, _ := properties.get(name)
				listed[name] = true
				if excluded(prop) {
					if required[name] {
						return "never" // a property that must exist but can hold no value
					}
					if indexed { // kept out of the index signature that would admit it
						fields, optionalField = append(fields, tsKey(name)+"?: never"), true
					}
					continue
				}
				optional := "?"
				if required[name] {
					optional = ""
				} else {
					optionalField = true
				}
				propType := tsType(prop, depth+1)
				named = append(named, propType)
				fields = append(fields, tsKey(name)+optional+": "+propType)
			}
		}
	}
	// A required name properties does not list takes additionalProperties' type, rendered once:
	// unknown when that is unset or a pattern may match the name, and no value at all when it is
	// false. More than maxUnionMembers of them is unknown, never a list that leaves one out.
	extraType, unlisted := "", 0
	for _, name := range requiredNames {
		if listed[name] {
			continue
		}
		if hasExtra && excluded(extra) && !patterned {
			return "never"
		}
		if unlisted++; unlisted > maxUnionMembers {
			continue // checked for never above, rendered as unknown below
		}
		if extraType == "" {
			extraType = "unknown"
			if indexed && !patterned {
				extraType = tsType(extra, depth+1)
			}
		}
		fields = append(fields, tsKey(name)+": "+extraType)
	}
	if unlisted > maxUnionMembers {
		return "unknown"
	}
	if indexed {
		// An index signature also types the named properties, so it is the union of the additional
		// type and every named one (undefined too when one is optional); the named fields stay exact.
		// A pattern-matched value may be of another type, so with patternProperties it is unknown.
		if patterned {
			extraType = "unknown"
		} else if extraType == "" {
			extraType = tsType(extra, depth+1)
		}
		members := append([]string{extraType}, named...)
		if optionalField {
			members = append(members, "undefined")
		}
		fields = append(fields, "[key: string]: "+tsUnion(members))
	}
	if len(fields) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(fields, "; ") + " }"
}

// tsUnion joins members, dropping duplicates; too many members is unknown.
func tsUnion(members []string) string {
	if len(members) > maxUnionMembers {
		return "unknown"
	}
	seen := map[string]bool{}
	unique := members[:0:0]
	for _, member := range members {
		if member == "unknown" {
			return "unknown"
		}
		if !seen[member] {
			seen[member] = true
			unique = append(unique, member)
		}
	}
	return strings.Join(unique, " | ")
}

// parenthesize wraps a union or intersection where it is an operand.
func parenthesize(t string) string {
	if strings.Contains(t, " | ") || strings.Contains(t, " & ") {
		return "(" + t + ")"
	}
	return t
}

// tsLiteral renders a JSON value as a literal type; an object or array is unknown.
func tsLiteral(value interface{}) string {
	switch v := value.(type) {
	case string:
		return tsString(v)
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return "null"
	case float64, json.Number, int, int64:
		return fmt.Sprint(v)
	}
	return "unknown"
}

// tsString quotes s as a string literal: JSON's escaping, which also escapes U+2028 and U+2029.
func tsString(s string) string {
	quoted, _ := json.Marshal(s)
	return string(quoted)
}

// tsKey is a property name: bare when it is an identifier, quoted otherwise.
func tsKey(name string) string {
	if identifierPattern.MatchString(name) {
		return name
	}
	return tsString(name)
}

// comment makes text safe inside a // comment or a /** */ block: every ECMAScript line
// terminator becomes a space, and a comment close is broken.
func comment(text string) string {
	return strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\u2028", " ", "\u2029", " ", "*/", "*\\/").Replace(text)
}
