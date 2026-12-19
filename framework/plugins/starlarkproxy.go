package plugins

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/canonical/starlark/starlark"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/starlarkrt"
	"github.com/tidwall/gjson"
)

// The proxies in this file give a hook script a view of the live Go value a hook receives,
// instead of a converted copy. Nothing is converted until the script reads it, so a hook that
// reads req.model costs the same whatever the size of the message history.
//
// Writes are copy-on-write. The first write below a pointer, slice or map clones that one
// container, from the root down, and the write goes to the clone. The value the hook received
// is never modified while the script runs: commit copies the cloned root back into it once the
// hook has returned without error, and a failed hook simply drops the clones. A shared value,
// such as a header map an MCP client's configuration also holds, is therefore never written.
//
// A struct with its own MarshalJSON (chat messages, content unions) is exposed in its JSON form,
// as a frozen dict: its Go fields do not match the wire shape a script author knows. Changing
// one means assigning a new value, e.g. req.input[0] = {"role": "user", "content": "hi"}.

type valueKind uint8

const (
	kindDenied valueKind = iota
	kindString
	kindBool
	kindInt
	kindUint
	kindFloat
	kindBytes
	kindJSON
	kindStruct
	kindSlice
	kindMap
)

// valueType is how a Go type is exposed to a script.
type valueType struct {
	kind   valueKind
	ptr    bool         // the Go value is a pointer to base
	base   reflect.Type // the type after dereferencing ptr
	elem   *valueType   // slice element or map value
	strukt *structType  // kindStruct
}

type structField struct {
	name  string
	index []int // path through embedded structs, as reflect.Value.FieldByIndex takes it
	vt    *valueType
}

// structType lists what a script sees of a struct. A union (BifrostRequest, BifrostResponse)
// exposes its scalar fields plus the fields of whichever member pointer is set.
type structType struct {
	name        string // the type name scripts see, e.g. "bifrost.chat_request"
	fields      []structField
	byName      map[string]int
	names       []string // sorted, for dir()
	union       bool
	members     []int        // union member field indexes
	memberTypes []*valueType // the member at the same position, as a pointer-to-struct type
}

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	bytesGoType       = reflect.TypeOf([]byte(nil))
)

// deniedProxyTypes never reach a script: they carry credentials or process configuration.
var deniedProxyTypes = map[reflect.Type]bool{
	reflect.TypeOf(schemas.Key{}):             true,
	reflect.TypeOf(schemas.SecretVar{}):       true,
	reflect.TypeOf(schemas.NetworkConfig{}):   true,
	reflect.TypeOf(schemas.MCPClientConfig{}): true,
	reflect.TypeOf(schemas.BifrostContext{}):  true,
}

// unionProxyTypes are the hook arguments that hold one member of many: a script sees the
// active member's fields directly (req.model, not req.chat_request.model).
var unionProxyTypes = map[reflect.Type]bool{
	reflect.TypeOf(schemas.BifrostRequest{}):     true,
	reflect.TypeOf(schemas.BifrostResponse{}):    true,
	reflect.TypeOf(schemas.BifrostStreamChunk{}): true,
	reflect.TypeOf(schemas.BifrostMCPRequest{}):  true,
	reflect.TypeOf(schemas.BifrostMCPResponse{}): true,
	reflect.TypeOf(schemas.BifrostA2ARequest{}):  true,
	reflect.TypeOf(schemas.BifrostA2AResponse{}): true,
}

// proxyRootTypes are every type a hook hands a script. Their reachable types are classified
// once, here, so the request path only reads the table.
var proxyRootTypes = []reflect.Type{
	reflect.TypeOf(schemas.BifrostRequest{}),
	reflect.TypeOf(schemas.BifrostResponse{}),
	reflect.TypeOf(schemas.BifrostError{}),
	reflect.TypeOf(schemas.BifrostStreamChunk{}),
	reflect.TypeOf(schemas.HTTPRequest{}),
	reflect.TypeOf(schemas.HTTPResponse{}),
	reflect.TypeOf(schemas.HTTPResponseMetadata{}),
	reflect.TypeOf(schemas.BifrostMCPRequest{}),
	reflect.TypeOf(schemas.BifrostMCPResponse{}),
	reflect.TypeOf(schemas.BifrostMCPConnectRequest{}),
	reflect.TypeOf(schemas.BifrostMCPConnectResponse{}),
	reflect.TypeOf(schemas.BifrostA2ARequest{}),
	reflect.TypeOf(schemas.BifrostA2AResponse{}),
}

// proxyTypes maps every struct type reachable from proxyRootTypes to its structType. It is
// built once by its initializer and only read afterwards.
var proxyTypes = buildProxyTypes(proxyRootTypes)

type proxyTypeBuilder struct {
	structs map[reflect.Type]*structType
}

func buildProxyTypes(roots []reflect.Type) map[reflect.Type]*structType {
	b := &proxyTypeBuilder{structs: make(map[reflect.Type]*structType)}
	for _, root := range roots {
		// A hook argument is always viewed field by field, even when it has its own MarshalJSON.
		b.structOf(root)
	}
	return b.structs
}

func (b *proxyTypeBuilder) classify(t reflect.Type) *valueType {
	vt := &valueType{base: t}
	if t.Kind() == reflect.Pointer {
		vt.ptr = true
		vt.base = t.Elem()
	}
	base := vt.base
	switch {
	case base.Kind() == reflect.Pointer, deniedProxyTypes[base]:
		vt.kind = kindDenied
		return vt
	case base.Implements(jsonMarshalerType) || reflect.PointerTo(base).Implements(jsonMarshalerType):
		vt.kind = kindJSON
		return vt
	}
	switch base.Kind() {
	case reflect.String:
		vt.kind = kindString
	case reflect.Bool:
		vt.kind = kindBool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		vt.kind = kindInt
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		vt.kind = kindUint
	case reflect.Float32, reflect.Float64:
		vt.kind = kindFloat
	case reflect.Interface:
		// Only an empty interface carries data; any other (error, context, a body reader)
		// is a handle.
		if base.NumMethod() == 0 {
			vt.kind = kindJSON
		}
	case reflect.Slice:
		switch {
		case base == bytesGoType || base.Elem().Kind() == reflect.Uint8:
			vt.kind = kindBytes
		case vt.ptr:
			vt.kind = kindJSON
		default:
			vt.kind = kindSlice
			vt.elem = b.classify(base.Elem())
			if vt.elem.kind == kindDenied {
				vt.kind = kindDenied
			}
		}
	case reflect.Map:
		if base.Key().Kind() != reflect.String || vt.ptr {
			vt.kind = kindJSON
			break
		}
		vt.kind = kindMap
		vt.elem = b.classify(base.Elem())
		switch vt.elem.kind {
		case kindDenied:
			vt.kind = kindDenied
		case kindStruct, kindSlice, kindMap:
			// Map values are not addressable, so a nested container is exposed as JSON.
			vt.elem = &valueType{kind: kindJSON, ptr: vt.elem.ptr, base: vt.elem.base}
		}
	case reflect.Struct:
		vt.kind = kindStruct
		vt.strukt = b.structOf(base)
	case reflect.Array:
		vt.kind = kindJSON
	}
	return vt
}

type fieldCandidate struct {
	field structField
	depth int
}

func (b *proxyTypeBuilder) structOf(t reflect.Type) *structType {
	if st, ok := b.structs[t]; ok {
		return st
	}
	st := &structType{name: "bifrost." + snakeCase(t.Name()), byName: map[string]int{}}
	b.structs[t] = st // before the fields, so a type that reaches itself terminates
	st.union = unionProxyTypes[t]
	var candidates []fieldCandidate
	b.collectFields(t, nil, 0, st, &candidates)
	chosen := map[string]int{} // name -> candidate index, shallowest first
	for i, c := range candidates {
		if j, ok := chosen[c.field.name]; ok && candidates[j].depth <= c.depth {
			continue
		}
		chosen[c.field.name] = i
	}
	for i, c := range candidates {
		if chosen[c.field.name] != i {
			continue
		}
		st.byName[c.field.name] = len(st.fields)
		st.fields = append(st.fields, c.field)
		st.names = append(st.names, c.field.name)
	}
	sort.Strings(st.names)
	return st
}

func (b *proxyTypeBuilder) collectFields(t reflect.Type, prefix []int, depth int, st *structType, out *[]fieldCandidate) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		index := append(append([]int(nil), prefix...), i)
		if st.union && depth == 0 && isUnionMember(f.Type) {
			st.members = append(st.members, i)
			st.memberTypes = append(st.memberTypes, &valueType{kind: kindStruct, ptr: true, base: f.Type.Elem(), strukt: b.structOf(f.Type.Elem())})
			continue
		}
		if f.Anonymous && name == "" {
			embedded := f.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct && !deniedProxyTypes[embedded] &&
				!embedded.Implements(jsonMarshalerType) && !reflect.PointerTo(embedded).Implements(jsonMarshalerType) {
				b.collectFields(embedded, index, depth+1, st, out)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = snakeCase(f.Name)
		}
		vt := b.classify(f.Type)
		if vt.kind == kindDenied {
			continue
		}
		*out = append(*out, fieldCandidate{field: structField{name: name, index: index, vt: vt}, depth: depth})
	}
}

// isUnionMember reports whether a union's field of type t is one of its members: a pointer to a
// struct viewed field by field. A member is viewed by its fields even when its type has its own
// MarshalJSON, as the Responses API types do: the script edits those fields, and the type's
// MarshalJSON still shapes what goes on the wire.
func isUnionMember(t reflect.Type) bool {
	return t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct && !deniedProxyTypes[t.Elem()]
}

// snakeCase turns a Go identifier into the snake_case name an untagged field is exposed as:
// RequestType -> request_type, URLPath -> url_path.
func snakeCase(name string) string {
	runes := []rune(name)
	var sb strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(runes[i-1]))) {
				sb.WriteByte('_')
			}
			sb.WriteRune(unicode.ToLower(r))
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// proxyCall is the state of one hook call: the roots handed to the script and the containers
// cloned for writes during the call.
type proxyCall struct {
	thread    *starlark.Thread
	limits    schemas.StarlarkPluginLimits
	owned     map[unsafe.Pointer]struct{} // containers cloned in this call; nil until the first write
	roots     []*proxyRoot
	slots     [3]rootSlot // the first hook arguments' proxies
	used      int         // slots in use
	ctx       ctxProxy    // the hook's ctx argument
	args      [3]starlark.Value
	err       error                  // a failure from a path with no error return, which fails the hook
	accepted  bool                   // the hook returned a result the plugin accepted (see accept)
	epoch     int                    // count of list pops and clears so far in this call
	shifts    map[string][]listShift // pops and clears by list path; nil until the first one
	iterating map[string]int         // loops running over each list path; nil until the first loop
	replaced  map[string]int         // epoch of the last assignment to each list element path; nil until the first one
}

// listShift records a pop or clear that moved or removed every element of a list from index
// from on, as the call's epoch-th such change.
type listShift struct {
	from  int
	epoch int
}

// errStaleListView is the failure of an element view read before a pop, a clear or an assignment
// that replaced its list moved its element, or before an assignment to its index replaced it.
var errStaleListView = fmt.Errorf("a list element read before a pop, clear or replacement of its list moved it can no longer be used; read it from the list again")

// accept marks the hook's returned result as accepted, which publishes its ctx.set writes.
func (c *proxyCall) accept() { c.accepted = true }

// fail records the first failure of a path that cannot return an error itself, such as slicing
// or iterating a proxy. The hook fails with it once the script returns.
func (c *proxyCall) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

type proxyRoot struct {
	orig  reflect.Value // pointer to the value the hook received
	clone reflect.Value // pointer to its copy, once the script wrote below it
}

func (c *proxyCall) reset() {
	c.thread = nil
	c.limits = schemas.StarlarkPluginLimits{}
	clear(c.owned)
	for i := range c.roots {
		c.roots[i] = nil
	}
	c.roots = c.roots[:0]
	c.slots = [3]rootSlot{}
	c.used = 0
	c.ctx = ctxProxy{}
	c.args = [3]starlark.Value{}
	c.err = nil
	c.accepted = false
	c.epoch = 0
	c.shifts = nil
	c.iterating = nil
	c.replaced = nil
}

// tuple returns the hook arguments as a tuple backed by the call's own array.
func (c *proxyCall) tuple(values ...starlark.Value) starlark.Tuple {
	n := copy(c.args[:], values)
	return starlark.Tuple(c.args[:n])
}

// commit copies every written root back into the value the hook received.
func (c *proxyCall) commit() {
	for _, r := range c.roots {
		if r.clone.IsValid() {
			r.orig.Elem().Set(r.clone.Elem())
		}
	}
}

func (c *proxyCall) conversion() starlarkrt.Conversion {
	return starlarkrt.NewConversion(c.thread, c.limits.MaxValueBytes, c.limits.MaxNestingDepth, pluginConversion)
}

func (c *proxyCall) markOwned(p unsafe.Pointer) {
	if c.owned == nil {
		c.owned = make(map[unsafe.Pointer]struct{}, 4)
	}
	c.owned[p] = struct{}{}
}

func (c *proxyCall) isOwned(p unsafe.Pointer) bool {
	_, ok := c.owned[p]
	return ok
}

// charge bills a clone of n elements of size bytes each to the script.
func (c *proxyCall) charge(n int, size uintptr) error {
	if err := c.thread.AddSteps(starlark.SafeInt(n + 1)); err != nil {
		return err
	}
	return c.thread.AddAllocs(starlark.SafeMul(n+1, int(size)))
}

// ownPointer makes the pointer stored in slot one this call cloned, allocating it when nil.
func (c *proxyCall) ownPointer(slot reflect.Value) error {
	if !slot.IsNil() && c.isOwned(slot.UnsafePointer()) {
		return nil
	}
	if err := c.charge(1, slot.Type().Elem().Size()); err != nil {
		return err
	}
	clone := reflect.New(slot.Type().Elem())
	if !slot.IsNil() {
		clone.Elem().Set(slot.Elem())
	}
	slot.Set(clone)
	c.markOwned(clone.UnsafePointer())
	return nil
}

// ownSlice makes the slice stored in slot one this call cloned.
func (c *proxyCall) ownSlice(slot reflect.Value) error {
	if slot.Cap() == 0 || c.isOwned(slot.UnsafePointer()) {
		return nil
	}
	if err := c.charge(slot.Len(), slot.Type().Elem().Size()); err != nil {
		return err
	}
	clone := reflect.MakeSlice(slot.Type(), slot.Len(), slot.Len())
	reflect.Copy(clone, slot)
	slot.Set(clone)
	if clone.Cap() > 0 {
		c.markOwned(clone.UnsafePointer())
	}
	return nil
}

// ownMap makes the map stored in slot one this call cloned.
func (c *proxyCall) ownMap(slot reflect.Value) error {
	if slot.IsNil() || c.isOwned(slot.UnsafePointer()) {
		return nil
	}
	if err := c.charge(slot.Len(), slot.Type().Key().Size()+slot.Type().Elem().Size()); err != nil {
		return err
	}
	clone := reflect.MakeMapWithSize(slot.Type(), slot.Len())
	iter := slot.MapRange()
	for iter.Next() {
		clone.SetMapIndex(iter.Key(), iter.Value())
	}
	slot.Set(clone)
	c.markOwned(clone.UnsafePointer())
	return nil
}

// disown takes every pointer, slice and map this call owns within v out of its owned set, so
// the next write through any path that reaches one clones it first. It descends only through
// owned containers: a container the call never cloned holds nothing the call owns.
func (c *proxyCall) disown(v reflect.Value) {
	if len(c.owned) == 0 {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || !c.isOwned(v.UnsafePointer()) {
			return
		}
		delete(c.owned, v.UnsafePointer())
		c.disown(v.Elem())
	case reflect.Slice:
		if v.Cap() == 0 || !c.isOwned(v.UnsafePointer()) {
			return
		}
		delete(c.owned, v.UnsafePointer())
		for i := 0; i < v.Len(); i++ {
			c.disown(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() || !c.isOwned(v.UnsafePointer()) {
			return
		}
		delete(c.owned, v.UnsafePointer())
		iter := v.MapRange()
		for iter.Next() {
			c.disown(iter.Value())
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if t.Field(i).IsExported() {
				c.disown(v.Field(i))
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			c.disown(v.Index(i))
		}
	case reflect.Interface:
		if !v.IsNil() {
			c.disown(v.Elem())
		}
	}
}

// copyContainer returns a copy of the map or slice src that this call owns, charged like a clone.
func (c *proxyCall) copyContainer(src reflect.Value) (reflect.Value, error) {
	if src.IsNil() {
		return src, nil
	}
	var clone reflect.Value
	if src.Kind() == reflect.Map {
		if err := c.charge(src.Len(), src.Type().Key().Size()+src.Type().Elem().Size()); err != nil {
			return reflect.Value{}, err
		}
		clone = reflect.MakeMapWithSize(src.Type(), src.Len())
		iter := src.MapRange()
		for iter.Next() {
			clone.SetMapIndex(iter.Key(), iter.Value())
		}
	} else {
		if err := c.charge(src.Len(), src.Type().Elem().Size()); err != nil {
			return reflect.Value{}, err
		}
		clone = reflect.MakeSlice(src.Type(), src.Len(), src.Len())
		reflect.Copy(clone, src)
		if clone.Cap() == 0 {
			return clone, nil
		}
	}
	c.markOwned(clone.UnsafePointer())
	return clone, nil
}

// node is one container reachable from a root. It holds the way it is reached, not the
// reflect.Value, so it always reads the current (possibly cloned) storage.
type node struct {
	call   *proxyCall
	root   *proxyRoot // set on the root node only
	parent *node
	field  *structField // reached through this field of a struct parent
	index  int          // reached through this element of a slice parent
	member int          // reached through this member of a union parent, when field is nil
	vt     *valueType
	epoch  int // the call's epoch when this node was created
}

func (n *node) child(field *structField, index int, vt *valueType) *node {
	return &node{call: n.call, parent: n, field: field, index: index, member: -1, vt: vt, epoch: n.call.epoch}
}

// pathKey appends to buf a key naming the path from the root to n, the same for every node
// reached the same way.
func (n *node) pathKey(buf []byte) []byte {
	for x := n; x != nil; x = x.parent {
		switch {
		case x.parent == nil:
			buf = append(buf, 'r')
			buf = strconv.AppendUint(buf, uint64(uintptr(unsafe.Pointer(x.root))), 16)
		case x.field != nil:
			// Not a hex digit, so a key that ends with a field's key names a path below it.
			buf = append(buf, '.')
			buf = strconv.AppendUint(buf, uint64(uintptr(unsafe.Pointer(x.field))), 16)
		case x.member >= 0:
			buf = append(buf, 'm')
			buf = strconv.AppendInt(buf, int64(x.member), 10)
		default:
			buf = append(buf, 'i')
			buf = strconv.AppendInt(buf, int64(x.index), 10)
		}
	}
	return buf
}

// recordShift notes that a pop or clear moved or removed the elements of the list at n from
// index from on, so views of them read before now fail instead of reading another element.
func (n *node) recordShift(from int) {
	c := n.call
	c.epoch++
	if c.shifts == nil {
		c.shifts = make(map[string][]listShift, 1)
	}
	var buf [64]byte
	key := string(n.pathKey(buf[:0]))
	// An earlier shift from an index at or after from adds nothing: every view it makes stale is
	// older than this one and at or after from. What is kept has rising epochs and rising indexes.
	shifts := c.shifts[key]
	for len(shifts) > 0 && shifts[len(shifts)-1].from >= from {
		shifts = shifts[:len(shifts)-1]
	}
	c.shifts[key] = append(shifts, listShift{from: from, epoch: c.epoch})
}

// recordReplaced notes that an assignment put a new value at index of the list at n, so views of
// the element that was there fail instead of reading or writing the new one. Views of the list's
// other elements stay usable.
func (n *node) recordReplaced(index int) {
	c := n.call
	c.epoch++
	if c.replaced == nil {
		c.replaced = make(map[string]int, 1)
	}
	var buf [64]byte
	c.replaced[string(n.child(nil, index, n.vt.elem).pathKey(buf[:0]))] = c.epoch
}

// recordFieldReplaced notes that an assignment put a new value in the field n is reached through,
// so views of list elements read below it before now fail instead of reading or writing the new
// value's elements. Views of the field itself, and of fields below it, stay usable.
func (n *node) recordFieldReplaced() {
	c := n.call
	c.epoch++
	if c.replaced == nil {
		c.replaced = make(map[string]int, 1)
	}
	var buf [64]byte
	c.replaced[string(n.pathKey(buf[:0]))] = c.epoch
}

// iteratedBelow reports whether a loop is running over a list at or below n.
func (n *node) iteratedBelow() bool {
	if len(n.call.iterating) == 0 {
		return false
	}
	var buf [64]byte
	key := string(n.pathKey(buf[:0]))
	for path, loops := range n.call.iterating {
		if loops > 0 && strings.HasSuffix(path, key) {
			return true
		}
	}
	return false
}

// stale reports whether n, or an element on its way from the root, was read before a pop or
// clear of its list moved that element, an assignment to its index replaced it, or an assignment
// to a field above it replaced its list. A call with none of those answers without work.
func (n *node) stale() bool {
	if n.call.shifts == nil && n.call.replaced == nil {
		return false
	}
	var buf [64]byte
	// The element nearest the root seen so far: the oldest view of a list on the way down to n.
	var element *node
	for x := n; x.parent != nil; x = x.parent {
		if x.field != nil || x.member >= 0 {
			if element != nil && x.field != nil && n.call.replaced != nil && n.call.replaced[string(x.pathKey(buf[:0]))] > element.epoch {
				return true
			}
			continue
		}
		element = x
		if n.call.replaced != nil && n.call.replaced[string(x.pathKey(buf[:0]))] > x.epoch {
			return true
		}
		// The first shift made after x was read has the lowest index of all shifts made since.
		shifts := n.call.shifts[string(x.parent.pathKey(buf[:0]))]
		if i := sort.Search(len(shifts), func(i int) bool { return shifts[i].epoch > x.epoch }); i < len(shifts) && x.index >= shifts[i].from {
			return true
		}
	}
	return false
}

// read returns the node's value, dereferenced, or an invalid Value when a pointer on the way
// is nil or an index is out of range.
func (n *node) read() reflect.Value {
	var v reflect.Value
	switch {
	case n.parent == nil:
		v = n.root.orig
		if n.root.clone.IsValid() {
			v = n.root.clone
		}
	case n.field != nil:
		v = fieldForRead(n.parent.read(), n.field.index)
	case n.member >= 0:
		pv := n.parent.read()
		if !pv.IsValid() {
			return reflect.Value{}
		}
		v = pv.Field(n.member)
	default:
		if n.stale() {
			n.call.fail(errStaleListView)
			return reflect.Value{}
		}
		pv := n.parent.read()
		if !pv.IsValid() || n.index >= pv.Len() {
			return reflect.Value{}
		}
		v = pv.Index(n.index)
	}
	return deref(v)
}

func deref(v reflect.Value) reflect.Value {
	if v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}
		}
		return v.Elem()
	}
	return v
}

func fieldForRead(v reflect.Value, index []int) reflect.Value {
	if !v.IsValid() {
		return v
	}
	for i, x := range index {
		if i > 0 {
			v = deref(v)
			if !v.IsValid() {
				return v
			}
		}
		v = v.Field(x)
	}
	return v
}

// own returns the node's storage, dereferenced and addressable, after cloning every container
// on the way so the write lands in this call's copy.
func (n *node) own() (reflect.Value, error) {
	var slot reflect.Value
	switch {
	case n.parent == nil:
		r := n.root
		if !r.clone.IsValid() {
			if err := n.call.charge(1, r.orig.Type().Elem().Size()); err != nil {
				return reflect.Value{}, err
			}
			r.clone = reflect.New(r.orig.Type().Elem())
			r.clone.Elem().Set(r.orig.Elem())
			n.call.markOwned(r.clone.UnsafePointer())
		}
		return r.clone.Elem(), nil
	case n.field != nil:
		pv, err := n.parent.own()
		if err != nil {
			return reflect.Value{}, err
		}
		if slot, err = n.call.fieldForWrite(pv, n.field.index); err != nil {
			return reflect.Value{}, err
		}
	case n.member >= 0:
		pv, err := n.parent.own()
		if err != nil {
			return reflect.Value{}, err
		}
		slot = pv.Field(n.member)
	default:
		if n.stale() {
			return reflect.Value{}, errStaleListView
		}
		pv, err := n.parent.own()
		if err != nil {
			return reflect.Value{}, err
		}
		if n.index >= pv.Len() {
			return reflect.Value{}, fmt.Errorf("index %d out of range", n.index)
		}
		slot = pv.Index(n.index)
	}
	switch {
	case slot.Kind() == reflect.Pointer:
		if err := n.call.ownPointer(slot); err != nil {
			return reflect.Value{}, err
		}
		slot = slot.Elem()
	}
	switch slot.Kind() {
	case reflect.Slice:
		if err := n.call.ownSlice(slot); err != nil {
			return reflect.Value{}, err
		}
	case reflect.Map:
		if err := n.call.ownMap(slot); err != nil {
			return reflect.Value{}, err
		}
	}
	return slot, nil
}

// fieldForWrite walks index from an owned struct, owning each embedded pointer it passes.
func (c *proxyCall) fieldForWrite(v reflect.Value, index []int) (reflect.Value, error) {
	for i, x := range index {
		if i > 0 && v.Kind() == reflect.Pointer {
			if err := c.ownPointer(v); err != nil {
				return reflect.Value{}, err
			}
			v = v.Elem()
		}
		v = v.Field(x)
	}
	return v, nil
}

// valueOf exposes the Go value v of type vt, reached through n, to the script.
func (n *node) valueOf(v reflect.Value, vt *valueType, via func() *node) (starlark.Value, error) {
	if vt.kind == kindStruct || vt.kind == kindSlice || vt.kind == kindMap {
		if !deref(v).IsValid() {
			return starlark.None, nil
		}
		return wrapNode(via()), nil
	}
	return n.call.leaf(v, vt)
}

func wrapNode(n *node) starlark.Value {
	switch n.vt.kind {
	case kindSlice:
		return &listProxy{n: n}
	case kindMap:
		return &mapProxy{n: n}
	default:
		return &structProxy{n: n}
	}
}

// leaf converts a scalar, bytes or JSON-exposed Go value.
func (c *proxyCall) leaf(v reflect.Value, vt *valueType) (starlark.Value, error) {
	v = deref(v)
	if !v.IsValid() {
		return starlark.None, nil
	}
	if err := c.thread.AddAllocs(starlark.SafeInt(32)); err != nil {
		return nil, err
	}
	switch vt.kind {
	case kindString:
		return starlark.String(v.String()), nil
	case kindBool:
		return starlark.Bool(v.Bool()), nil
	case kindInt:
		return starlark.MakeInt64(v.Int()), nil
	case kindUint:
		return starlark.MakeUint64(v.Uint()), nil
	case kindFloat:
		return starlark.Float(v.Float()), nil
	case kindBytes:
		b := v.Bytes()
		if err := c.thread.AddAllocs(starlark.SafeInt(len(b))); err != nil {
			return nil, err
		}
		return starlark.Bytes(b), nil
	case kindJSON:
		return c.jsonLeaf(v)
	}
	return starlark.None, nil
}

// jsonLeaf exposes v in its JSON form, frozen: changing it means assigning a new value.
func (c *proxyCall) jsonLeaf(v reflect.Value) (starlark.Value, error) {
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return starlark.None, nil
		}
		v = v.Elem()
	}
	var goValue interface{}
	switch x := v.Interface().(type) {
	case nil, bool, string, float64, int, int64, uint64, []interface{}, map[string]interface{}:
		goValue = x
	default:
		data, err := encodeBounded(c.thread, v, c.limits.MaxValueBytes, 0)
		if err != nil {
			return nil, fmt.Errorf("cannot expose %s to the script: %w", v.Type(), err)
		}
		if len(data) > c.limits.MaxValueBytes {
			return nil, fmt.Errorf("plugin value exceeds size limit")
		}
		if goValue, err = jsonResultValue(gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data))), c.limits.MaxNestingDepth); err != nil {
			return nil, fmt.Errorf("cannot expose %s to the script: %w", v.Type(), err)
		}
	}
	conv := c.conversion()
	value, err := conv.FromGo(goValue, 0)
	if err != nil {
		return nil, err
	}
	value.Freeze()
	return value, nil
}

// assign stores the script value v into slot, which has type vt and is addressable and owned.
func (c *proxyCall) assign(slot reflect.Value, vt *valueType, v starlark.Value) error {
	if v == starlark.None {
		switch {
		case vt.ptr, vt.kind == kindSlice, vt.kind == kindMap, vt.kind == kindJSON, vt.kind == kindBytes:
			slot.Set(reflect.Zero(slot.Type()))
			return nil
		}
		return fmt.Errorf("cannot set %s to None", vt.base)
	}
	if p, ok := v.(proxyValue); ok {
		if p.node().stale() {
			return errStaleListView
		}
		if src := p.node().read(); src.IsValid() && src.Type() == vt.base {
			// The copy and its source now reach the same nested containers, so whatever this
			// call owns below the source goes back to copy-on-write for both of them.
			c.disown(src)
			// An assigned map or slice is copied, so a later write through either name never
			// reaches the other, whatever was written to them before.
			if vt.kind == kindMap || vt.kind == kindSlice {
				copied, err := c.copyContainer(src)
				if err != nil {
					return err
				}
				src = copied
			}
			return c.store(slot, vt, src)
		}
	}
	target := reflect.New(vt.base).Elem()
	switch vt.kind {
	case kindString:
		s, ok := starlark.AsString(v)
		if !ok {
			return fmt.Errorf("want a string for %s, got %s", vt.base, v.Type())
		}
		target.SetString(s)
	case kindBool:
		b, ok := v.(starlark.Bool)
		if !ok {
			return fmt.Errorf("want a bool, got %s", v.Type())
		}
		target.SetBool(bool(b))
	case kindInt, kindUint:
		i, ok := v.(starlark.Int)
		if !ok {
			return fmt.Errorf("want an int, got %s", v.Type())
		}
		if vt.kind == kindInt {
			x, ok := i.Int64()
			if !ok || target.OverflowInt(x) {
				return fmt.Errorf("int %s out of range for %s", i, vt.base)
			}
			target.SetInt(x)
		} else {
			x, ok := i.Uint64()
			if !ok || target.OverflowUint(x) {
				return fmt.Errorf("int %s out of range for %s", i, vt.base)
			}
			target.SetUint(x)
		}
	case kindFloat:
		f, ok := starlark.AsFloat(v)
		if !ok {
			return fmt.Errorf("want a number, got %s", v.Type())
		}
		target.SetFloat(f)
	case kindBytes:
		var raw string
		switch b := v.(type) {
		case starlark.Bytes:
			raw = string(b)
		case starlark.String:
			raw = string(b)
		default:
			return fmt.Errorf("want bytes or a string, got %s", v.Type())
		}
		// The []byte below is a copy the script's own budget did not pay for.
		if len(raw) > c.limits.MaxValueBytes {
			return fmt.Errorf("value of %d bytes exceeds max_value_bytes", len(raw))
		}
		if err := c.thread.AddAllocs(starlark.SafeInt(len(raw))); err != nil {
			return err
		}
		target.SetBytes([]byte(raw))
	case kindSlice:
		seq, ok := v.(starlark.Sequence)
		if !ok {
			return fmt.Errorf("want a list, got %s", v.Type())
		}
		if err := c.charge(seq.Len(), vt.base.Elem().Size()); err != nil {
			return err
		}
		out := reflect.MakeSlice(vt.base, 0, seq.Len())
		iter := seq.Iterate()
		defer iter.Done()
		var item starlark.Value
		for iter.Next(&item) {
			elem := reflect.New(vt.base.Elem()).Elem()
			if err := c.assign(elem, vt.elem, item); err != nil {
				return err
			}
			out = reflect.Append(out, elem)
		}
		if err := iterError(iter); err != nil {
			return err
		}
		target.Set(out)
	case kindMap:
		mapping, ok := v.(starlark.IterableMapping)
		if !ok {
			return fmt.Errorf("want a dict, got %s", v.Type())
		}
		items := mapping.Items()
		if err := c.charge(len(items), vt.base.Elem().Size()); err != nil {
			return err
		}
		out := reflect.MakeMapWithSize(vt.base, len(items))
		for _, kv := range items {
			key, ok := starlark.AsString(kv[0])
			if !ok {
				return fmt.Errorf("dict keys must be strings, got %s", kv[0].Type())
			}
			elem := reflect.New(vt.base.Elem()).Elem()
			if err := c.assign(elem, vt.elem, kv[1]); err != nil {
				return err
			}
			out.SetMapIndex(reflect.ValueOf(key).Convert(vt.base.Key()), elem)
		}
		target.Set(out)
	case kindJSON, kindStruct:
		conv := c.conversion()
		goValue, err := conv.ToGo(v, 0)
		if err != nil {
			return err
		}
		if vt.base.Kind() == reflect.Interface {
			if goValue != nil {
				target.Set(reflect.ValueOf(goValue))
			}
			break
		}
		data, err := sonic.Marshal(goValue)
		if err != nil {
			return err
		}
		if err := sonic.Unmarshal(data, target.Addr().Interface()); err != nil {
			return fmt.Errorf("value does not fit %s: %w", vt.base, err)
		}
	default:
		return fmt.Errorf("%s cannot be set from a script", vt.base)
	}
	return c.store(slot, vt, target)
}

// store puts the dereferenced value src into slot, allocating the pointer when vt is one.
func (c *proxyCall) store(slot reflect.Value, vt *valueType, src reflect.Value) error {
	if !vt.ptr {
		slot.Set(src)
		return nil
	}
	p := reflect.New(vt.base)
	p.Elem().Set(src)
	slot.Set(p)
	c.markOwned(p.UnsafePointer())
	return nil
}

// proxyValue is implemented by every proxy, so a proxy assigned back is stored directly.
type proxyValue interface {
	starlark.Value
	node() *node
}

var proxySafety = starlarkrt.Safety | starlark.IOSafe

// proxySize is what a proxy declares as its size: a view holds no data of its own, and the
// values it hands out are charged when they are made.
var proxySize = starlark.SafeInt(64)

// structProxy is a struct (or a union's active member) seen through attribute access.
type structProxy struct {
	n          *node
	frozen     bool
	member     *node // the union member last found set; points at memberNode
	memberNode node
}

var (
	_ starlark.HasSafeAttrs    = (*structProxy)(nil)
	_ starlark.HasSafeSetField = (*structProxy)(nil)
)

func (p *structProxy) node() *node                        { return p.n }
func (p *structProxy) EstimateSize() starlark.SafeInteger { return proxySize }
func (p *structProxy) String() string                     { return "<" + p.n.vt.strukt.name + ">" }
func (p *structProxy) Type() string                       { return p.n.vt.strukt.name }
func (p *structProxy) Freeze()                            { p.frozen = true }
func (p *structProxy) Truth() starlark.Bool               { return starlark.True }
func (p *structProxy) Hash() (uint32, error)              { return 0, fmt.Errorf("unhashable type: %s", p.Type()) }
func (p *structProxy) Safety() starlark.SafetyFlags       { return proxySafety }

// active returns the union member that is set, as a node, or nil. The node is kept for the next
// access while the same member stays set.
func (p *structProxy) active() *node {
	st := p.n.vt.strukt
	v := p.n.read()
	if !v.IsValid() {
		return nil
	}
	for j, i := range st.members {
		if f := v.Field(i); !f.IsNil() {
			if p.member == nil || p.member.member != i {
				p.memberNode = node{call: p.n.call, parent: p.n, member: i, vt: st.memberTypes[j]}
				p.member = &p.memberNode
			}
			return p.member
		}
	}
	return nil
}

func (p *structProxy) lookup(name string) (*node, *structField) {
	st := p.n.vt.strukt
	if i, ok := st.byName[name]; ok {
		return p.n, &st.fields[i]
	}
	if st.union {
		if m := p.active(); m != nil {
			if i, ok := m.vt.strukt.byName[name]; ok {
				return m, &m.vt.strukt.fields[i]
			}
		}
	}
	return nil, nil
}

func (p *structProxy) AttrNames() []string {
	st := p.n.vt.strukt
	if !st.union {
		return st.names
	}
	names := append([]string(nil), st.names...)
	if m := p.active(); m != nil {
		names = append(names, m.vt.strukt.names...)
		sort.Strings(names)
	}
	return names
}

func (p *structProxy) Attr(name string) (starlark.Value, error) {
	return p.SafeAttr(p.n.call.thread, name)
}

func (p *structProxy) SafeAttr(thread *starlark.Thread, name string) (starlark.Value, error) {
	if method := proxyMethod(p, name); method != nil {
		return method, nil
	}
	owner, f := p.lookup(name)
	if f == nil {
		return nil, starlark.NoSuchAttrError(fmt.Sprintf("%s has no .%s field", p.Type(), name))
	}
	if owner.stale() {
		return nil, errStaleListView
	}
	return owner.valueOf(fieldForRead(owner.read(), f.index), f.vt, func() *node { return owner.child(f, 0, f.vt) })
}

func (p *structProxy) SetField(name string, v starlark.Value) error {
	return p.SafeSetField(p.n.call.thread, name, v)
}

func (p *structProxy) SafeSetField(thread *starlark.Thread, name string, v starlark.Value) error {
	if p.frozen {
		return fmt.Errorf("cannot set .%s of a frozen %s", name, p.Type())
	}
	owner, f := p.lookup(name)
	if f == nil {
		return starlark.NoSuchAttrError(fmt.Sprintf("%s has no .%s field", p.Type(), name))
	}
	if readOnlyFields[owner.vt.base][name] {
		return fmt.Errorf("cannot set .%s of %s: it is read-only", name, p.Type())
	}
	sv, err := owner.own()
	if err != nil {
		return err
	}
	slot, err := p.n.call.fieldForWrite(sv, f.index)
	if err != nil {
		return err
	}
	// Replacing a list moves every element a view read before now points at, as a clear does.
	// Replacing a struct does the same to every list below it.
	var list, container *node
	switch f.vt.kind {
	case kindSlice:
		list = owner.child(f, 0, f.vt)
		if list.iterated() {
			return errListIterated("." + name)
		}
	case kindStruct:
		container = owner.child(f, 0, f.vt)
		if container.iteratedBelow() {
			return errListIterated("." + name)
		}
	}
	if err := p.n.call.assign(slot, f.vt, v); err != nil {
		return fmt.Errorf(".%s: %w", name, err)
	}
	if list != nil {
		list.recordShift(0)
	}
	if container != nil {
		container.recordFieldReplaced()
	}
	return nil
}

// readOnlyFields are struct fields a script can read but not assign. The status of a response
// already being written is fixed by the time a hook sees its headers.
var readOnlyFields = map[reflect.Type]map[string]bool{
	reflect.TypeOf(schemas.HTTPResponseMetadata{}): {"status_code": true},
}

// listProxy is a Go slice seen as a list.
type listProxy struct {
	n      *node
	frozen bool
}

var (
	_ starlark.HasSafeSetIndex = (*listProxy)(nil)
	_ starlark.Sliceable       = (*listProxy)(nil)
	_ starlark.HasSafeAttrs    = (*listProxy)(nil)
	_ starlark.Sequence        = (*listProxy)(nil)
)

func (p *listProxy) node() *node                        { return p.n }
func (p *listProxy) EstimateSize() starlark.SafeInteger { return proxySize }
func (p *listProxy) String() string                     { return "<bifrost.list>" }
func (p *listProxy) Type() string                       { return "bifrost.list" }
func (p *listProxy) Freeze()                            { p.frozen = true }
func (p *listProxy) Truth() starlark.Bool               { return p.Len() > 0 }
func (p *listProxy) Hash() (uint32, error)              { return 0, fmt.Errorf("unhashable type: bifrost.list") }
func (p *listProxy) Safety() starlark.SafetyFlags       { return proxySafety }

func (p *listProxy) Len() int {
	v := p.n.read()
	if !v.IsValid() {
		return 0
	}
	return v.Len()
}

// Index serves paths with no error return, such as slicing: a failed read fails the hook.
func (p *listProxy) Index(i int) starlark.Value {
	v, err := p.SafeIndex(p.n.call.thread, i)
	if err != nil {
		p.n.call.fail(err)
		return starlark.None
	}
	return v
}

func (p *listProxy) SafeIndex(thread *starlark.Thread, i int) (starlark.Value, error) {
	if p.n.stale() {
		return nil, errStaleListView
	}
	v := p.n.read()
	if !v.IsValid() || i < 0 || i >= v.Len() {
		return nil, fmt.Errorf("index %d out of range", i)
	}
	elem := p.n.vt.elem
	return p.n.valueOf(v.Index(i), elem, func() *node { return p.n.child(nil, i, elem) })
}

func (p *listProxy) Slice(start, end, step int) starlark.Value {
	// The interpreter charges one step for the slice; each element costs a proxy or a leaf, so
	// charge them all before building any.
	n := 0
	if step > 0 && end > start {
		n = (end - start + step - 1) / step
	} else if step < 0 && start > end {
		n = (start - end - step - 1) / -step
	}
	if err := p.n.call.charge(n, unsafe.Sizeof(structProxy{})); err != nil {
		p.n.call.fail(err)
		return starlark.NewList(nil)
	}
	items := make([]starlark.Value, 0, n)
	for i := start; (step > 0 && i < end) || (step < 0 && i > end); i += step {
		items = append(items, p.Index(i))
	}
	return starlark.NewList(items)
}

func (p *listProxy) SetIndex(i int, v starlark.Value) error {
	return p.SafeSetIndex(p.n.call.thread, i, v)
}

func (p *listProxy) SafeSetIndex(thread *starlark.Thread, i int, v starlark.Value) error {
	if p.frozen {
		return fmt.Errorf("cannot assign to an element of a frozen list")
	}
	sv, err := p.n.own()
	if err != nil {
		return err
	}
	if i < 0 || i >= sv.Len() {
		return fmt.Errorf("index %d out of range", i)
	}
	if p.n.iterated() {
		return errListIterated("assignment to an element")
	}
	if err := p.n.call.assign(sv.Index(i), p.n.vt.elem, v); err != nil {
		return err
	}
	p.n.recordReplaced(i)
	return nil
}

// Iterate visits the elements present when iteration starts, as a native list does, so a loop
// or an extend that appends to the same list ends. Until the loop ends, a pop, a clear, an
// assignment to an element or an assignment that replaces the list is refused, since it would
// make the loop skip or repeat an element, or visit one the list did not start with.
func (p *listProxy) Iterate() starlark.Iterator {
	c := p.n.call
	if c.iterating == nil {
		c.iterating = make(map[string]int, 1)
	}
	var buf [64]byte
	key := string(p.n.pathKey(buf[:0]))
	c.iterating[key]++
	return &listProxyIterator{p: p, n: p.Len(), key: key}
}

// iterated reports whether a loop is running over the list at n.
func (n *node) iterated() bool {
	if len(n.call.iterating) == 0 {
		return false
	}
	var buf [64]byte
	return n.call.iterating[string(n.pathKey(buf[:0]))] > 0
}

// errListIterated is returned by a change that would move the elements a running loop visits.
func errListIterated(op string) error {
	return fmt.Errorf("%s: cannot change a list while a loop iterates over it", op)
}

func (p *listProxy) AttrNames() []string { return []string{"append", "clear", "extend", "pop"} }

func (p *listProxy) Attr(name string) (starlark.Value, error) {
	return p.SafeAttr(p.n.call.thread, name)
}

func (p *listProxy) SafeAttr(thread *starlark.Thread, name string) (starlark.Value, error) {
	switch name {
	case "append":
		return listMethod(name, p, func(sv reflect.Value, args starlark.Tuple) (starlark.Value, error) {
			if len(args) != 1 {
				return nil, fmt.Errorf("append: want 1 argument")
			}
			return starlark.None, p.push(sv, args[0])
		}), nil
	case "extend":
		return listMethod(name, p, func(sv reflect.Value, args starlark.Tuple) (starlark.Value, error) {
			if len(args) != 1 {
				return nil, fmt.Errorf("extend: want 1 argument")
			}
			iterable, ok := args[0].(starlark.Iterable)
			if !ok {
				return nil, fmt.Errorf("extend: want an iterable, got %s", args[0].Type())
			}
			iter := iterable.Iterate()
			defer iter.Done()
			var item starlark.Value
			for iter.Next(&item) {
				if err := p.push(sv, item); err != nil {
					return nil, err
				}
			}
			if err := iterError(iter); err != nil {
				return nil, err
			}
			return starlark.None, nil
		}), nil
	case "clear":
		return listMethod(name, p, func(sv reflect.Value, args starlark.Tuple) (starlark.Value, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("clear: want no arguments")
			}
			if p.n.iterated() {
				return nil, errListIterated(name)
			}
			sv.Set(reflect.Zero(sv.Type()))
			p.n.recordShift(0)
			return starlark.None, nil
		}), nil
	case "pop":
		return listMethod(name, p, func(sv reflect.Value, args starlark.Tuple) (starlark.Value, error) {
			if len(args) > 1 {
				return nil, fmt.Errorf("pop: want at most 1 argument")
			}
			i := sv.Len() - 1
			if len(args) == 1 {
				x, err := starlark.AsInt32(args[0])
				if err != nil {
					return nil, err
				}
				i = x
				if i < 0 {
					i += sv.Len()
				}
			}
			if i < 0 || i >= sv.Len() {
				return nil, fmt.Errorf("pop: index out of range")
			}
			if p.n.iterated() {
				return nil, errListIterated(name)
			}
			popped, err := p.n.call.leafOrCopy(sv.Index(i), p.n.vt.elem)
			if err != nil {
				return nil, err
			}
			// Removing from anywhere but the end shifts every later element down one.
			if moved := sv.Len() - i - 1; moved > 0 {
				if err := p.n.call.thread.AddSteps(starlark.SafeInt(moved)); err != nil {
					return nil, err
				}
			}
			rest := reflect.AppendSlice(sv.Slice(0, i), sv.Slice(i+1, sv.Len()))
			sv.Set(rest)
			p.n.recordShift(i)
			return popped, nil
		}), nil
	}
	return nil, starlark.NoSuchAttrError(fmt.Sprintf("bifrost.list has no .%s field or method", name))
}

func (p *listProxy) push(sv reflect.Value, v starlark.Value) error {
	elem := reflect.New(sv.Type().Elem()).Elem()
	if err := p.n.call.assign(elem, p.n.vt.elem, v); err != nil {
		return err
	}
	// An append to a full slice allocates a larger one and copies every element into it.
	grown := 1
	if sv.Len() == sv.Cap() {
		grown += sv.Len()
	}
	if err := p.n.call.charge(grown, sv.Type().Elem().Size()); err != nil {
		return err
	}
	sv.Set(reflect.Append(sv, elem))
	p.n.call.markOwned(sv.UnsafePointer())
	return nil
}

// leafOrCopy returns the script value for a Go value about to leave its container: containers
// are converted through JSON, since the node that would view them is about to disappear.
func (c *proxyCall) leafOrCopy(v reflect.Value, vt *valueType) (starlark.Value, error) {
	switch vt.kind {
	case kindStruct, kindSlice, kindMap:
		return c.jsonLeaf(v)
	}
	return c.leaf(v, vt)
}

func listMethod(name string, p *listProxy, fn func(sv reflect.Value, args starlark.Tuple) (starlark.Value, error)) starlark.Value {
	return starlark.NewBuiltinWithSafety(name, starlarkrt.Safety, func(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(kwargs) > 0 {
			return nil, fmt.Errorf("%s: unexpected keyword arguments", name)
		}
		if p.frozen {
			return nil, fmt.Errorf("%s: cannot modify a frozen list", name)
		}
		sv, err := p.n.own()
		if err != nil {
			return nil, err
		}
		return fn(sv, args)
	})
}

// iterError returns the error an iterator stopped on, for iterators that record one.
func iterError(iter starlark.Iterator) error {
	if e, ok := iter.(interface{ Err() error }); ok {
		return e.Err()
	}
	return nil
}

type listProxyIterator struct {
	p    *listProxy
	i    int
	n    int    // the list's length when iteration started
	key  string // the list's path, counted in the call's iterating while the loop runs
	done bool
	err  error
}

func (it *listProxyIterator) Next(out *starlark.Value) bool {
	if it.err != nil || it.i >= it.n || it.i >= it.p.Len() {
		return false
	}
	v, err := it.p.SafeIndex(it.p.n.call.thread, it.i)
	if err != nil {
		it.err = err
		return false
	}
	*out = v
	it.i++
	return true
}

func (it *listProxyIterator) Done() {
	if !it.done {
		it.done = true
		it.p.n.call.iterating[it.key]--
	}
}
func (it *listProxyIterator) Err() error                   { return it.err }
func (it *listProxyIterator) Safety() starlark.SafetyFlags { return proxySafety }
func (it *listProxyIterator) BindThread(*starlark.Thread)  {}

// mapProxy is a Go map with string keys seen as a dict. Iteration is in key order.
type mapProxy struct {
	n      *node
	frozen bool
}

var (
	_ starlark.SafeMapping     = (*mapProxy)(nil)
	_ starlark.HasSafeSetKey   = (*mapProxy)(nil)
	_ starlark.IterableMapping = (*mapProxy)(nil)
	_ starlark.HasSafeAttrs    = (*mapProxy)(nil)
)

func (p *mapProxy) node() *node                        { return p.n }
func (p *mapProxy) EstimateSize() starlark.SafeInteger { return proxySize }
func (p *mapProxy) String() string                     { return "<bifrost.dict>" }
func (p *mapProxy) Type() string                       { return "bifrost.dict" }
func (p *mapProxy) Freeze()                            { p.frozen = true }
func (p *mapProxy) Truth() starlark.Bool               { return p.Len() > 0 }
func (p *mapProxy) Hash() (uint32, error)              { return 0, fmt.Errorf("unhashable type: bifrost.dict") }
func (p *mapProxy) Safety() starlark.SafetyFlags       { return proxySafety }

func (p *mapProxy) Len() int {
	v := p.n.read()
	if !v.IsValid() {
		return 0
	}
	return v.Len()
}

// keys returns the map's keys in order, charging the snapshot and its sort first. A failed charge
// fails the hook, since iteration and items() have no error return.
func (p *mapProxy) keys() []string {
	v := p.n.read()
	if !v.IsValid() {
		return nil
	}
	if err := p.n.call.charge(v.Len(), unsafe.Sizeof("")); err != nil {
		p.n.call.fail(err)
		return nil
	}
	keys := make([]string, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		keys = append(keys, iter.Key().String())
	}
	sort.Strings(keys)
	return keys
}

func (p *mapProxy) Get(k starlark.Value) (starlark.Value, bool, error) {
	return p.SafeGet(p.n.call.thread, k)
}

func (p *mapProxy) SafeGet(thread *starlark.Thread, k starlark.Value) (starlark.Value, bool, error) {
	key, ok := starlark.AsString(k)
	if !ok {
		return nil, false, nil
	}
	if p.n.stale() {
		// A membership test drops the error it is handed, so the failure is also kept on the call.
		p.n.call.fail(errStaleListView)
		return nil, false, errStaleListView
	}
	v := p.n.read()
	if !v.IsValid() {
		return nil, false, nil
	}
	item := v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key()))
	if !item.IsValid() {
		return nil, false, nil
	}
	// The key is present whatever converting its value does: a membership test reads only found,
	// while an index, get or pop reads the error first.
	value, err := p.n.call.leaf(item, p.n.vt.elem)
	return value, true, err
}

func (p *mapProxy) SetKey(k, v starlark.Value) error {
	return p.SafeSetKey(p.n.call.thread, k, v)
}

func (p *mapProxy) SafeSetKey(thread *starlark.Thread, k, v starlark.Value) error {
	if p.frozen {
		return fmt.Errorf("cannot insert into a frozen dict")
	}
	key, ok := starlark.AsString(k)
	if !ok {
		return fmt.Errorf("dict keys must be strings, got %s", k.Type())
	}
	mv, err := p.n.own()
	if err != nil {
		return err
	}
	if mv.IsNil() {
		mv.Set(reflect.MakeMap(mv.Type()))
		p.n.call.markOwned(mv.UnsafePointer())
	}
	mapKey := reflect.ValueOf(key).Convert(mv.Type().Key())
	if !mv.MapIndex(mapKey).IsValid() {
		if err := chargeMapEntry(thread, mv.Type()); err != nil {
			return err
		}
	}
	elem := reflect.New(mv.Type().Elem()).Elem()
	if err := p.n.call.assign(elem, p.n.vt.elem, v); err != nil {
		return err
	}
	mv.SetMapIndex(mapKey, elem)
	return nil
}

// chargeMapEntry charges thread for one new entry of a Go map of type mt: its key and value.
func chargeMapEntry(thread *starlark.Thread, mt reflect.Type) error {
	return thread.AddAllocs(starlark.SafeInt(int(mt.Key().Size() + mt.Elem().Size())))
}

func (p *mapProxy) Iterate() starlark.Iterator {
	keys := p.keys()
	items := make([]starlark.Value, len(keys))
	for i, k := range keys {
		items[i] = starlark.String(k)
	}
	return starlark.NewList(items).Iterate()
}

func (p *mapProxy) Items() []starlark.Tuple {
	keys := p.keys()
	items := make([]starlark.Tuple, 0, len(keys))
	for _, k := range keys {
		v, _, err := p.SafeGet(p.n.call.thread, starlark.String(k))
		if err != nil {
			// Items has no error return: record the failure so the hook fails rather than
			// seeing a map with an entry missing.
			p.n.call.fail(err)
			return nil
		}
		items = append(items, starlark.Tuple{starlark.String(k), v})
	}
	return items
}

func (p *mapProxy) AttrNames() []string {
	return []string{"get", "items", "keys", "pop", "values"}
}

func (p *mapProxy) Attr(name string) (starlark.Value, error) {
	return p.SafeAttr(p.n.call.thread, name)
}

func (p *mapProxy) SafeAttr(thread *starlark.Thread, name string) (starlark.Value, error) {
	builtin := func(fn func(args starlark.Tuple) (starlark.Value, error)) starlark.Value {
		return starlark.NewBuiltinWithSafety(name, starlarkrt.Safety, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(kwargs) > 0 {
				return nil, fmt.Errorf("%s: unexpected keyword arguments", name)
			}
			return fn(args)
		})
	}
	switch name {
	case "get":
		return builtin(func(args starlark.Tuple) (starlark.Value, error) {
			if len(args) < 1 || len(args) > 2 {
				return nil, fmt.Errorf("get: want 1 or 2 arguments")
			}
			v, found, err := p.SafeGet(thread, args[0])
			if err != nil {
				return nil, err
			}
			if !found {
				if len(args) == 2 {
					return args[1], nil
				}
				return starlark.None, nil
			}
			return v, nil
		}), nil
	case "keys":
		return builtin(func(args starlark.Tuple) (starlark.Value, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("%s: want no arguments", name)
			}
			keys := p.keys()
			items := make([]starlark.Value, len(keys))
			for i, k := range keys {
				items[i] = starlark.String(k)
			}
			return starlark.NewList(items), nil
		}), nil
	case "values", "items":
		return builtin(func(args starlark.Tuple) (starlark.Value, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("%s: want no arguments", name)
			}
			pairs := p.Items()
			if err := p.n.call.err; err != nil {
				return nil, err
			}
			items := make([]starlark.Value, len(pairs))
			for i, kv := range pairs {
				if name == "values" {
					items[i] = kv[1]
				} else {
					items[i] = kv
				}
			}
			return starlark.NewList(items), nil
		}), nil
	case "pop":
		return builtin(func(args starlark.Tuple) (starlark.Value, error) {
			if len(args) < 1 || len(args) > 2 {
				return nil, fmt.Errorf("pop: want 1 or 2 arguments")
			}
			if p.frozen {
				return nil, fmt.Errorf("pop: cannot modify a frozen dict")
			}
			v, found, err := p.SafeGet(thread, args[0])
			if err != nil {
				return nil, err
			}
			if !found {
				if len(args) == 2 {
					return args[1], nil
				}
				return nil, fmt.Errorf("pop: missing key %s", args[0])
			}
			mv, err := p.n.own()
			if err != nil {
				return nil, err
			}
			key, _ := starlark.AsString(args[0])
			mv.SetMapIndex(reflect.ValueOf(key).Convert(mv.Type().Key()), reflect.Value{})
			return v, nil
		}), nil
	}
	return nil, starlark.NoSuchAttrError(fmt.Sprintf("bifrost.dict has no .%s field or method", name))
}

// rootSlot holds everything a hook argument's proxy needs, so the common hook call, with at
// most len(proxyCall.slots) arguments, allocates none of it.
type rootSlot struct {
	root  proxyRoot
	n     node
	proxy structProxy
}

// rootValueTypes is the value type of a pointer to each root type, built once.
var rootValueTypes = buildRootValueTypes()

func buildRootValueTypes() map[reflect.Type]*valueType {
	out := make(map[reflect.Type]*valueType, len(proxyRootTypes))
	for _, t := range proxyRootTypes {
		out[t] = &valueType{kind: kindStruct, ptr: true, base: t, strukt: proxyTypes[t]}
	}
	return out
}

// newRoot exposes ptr, a non-nil pointer to one of proxyRootTypes, to the script of call.
func (c *proxyCall) newRoot(ptr reflect.Value) starlark.Value {
	var slot *rootSlot
	if c.used < len(c.slots) {
		slot = &c.slots[c.used]
		c.used++
	} else {
		slot = &rootSlot{}
	}
	slot.root = proxyRoot{orig: ptr}
	c.roots = append(c.roots, &slot.root)
	slot.n = node{call: c, root: &slot.root, member: -1, vt: rootValueTypes[ptr.Type().Elem()]}
	slot.proxy = structProxy{n: &slot.n}
	return &slot.proxy
}

// proxyToGo converts a proxy to its JSON form for a conversion leaving the script, as when a
// proxy is placed inside a dict that is assigned or returned. The encoding is charged to thread
// and a value over maxBytes is refused before it is decoded.
func proxyToGo(thread *starlark.Thread, v starlark.Value, maxBytes int) (interface{}, int, bool, error) {
	p, ok := v.(proxyValue)
	if !ok {
		return nil, 0, false, nil
	}
	if p.node().stale() {
		return nil, 0, true, errStaleListView
	}
	rv := p.node().read()
	if !rv.IsValid() {
		return nil, 0, true, nil
	}
	data, err := encodeBounded(thread, rv, maxBytes, 2)
	if err != nil {
		return nil, 0, true, err
	}
	if len(data)+2 > maxBytes {
		return nil, 0, true, fmt.Errorf("plugin value exceeds size limit")
	}
	// Decoded like json_get, so an integer keeps every digit. The encoding bounded the depth.
	out, err := jsonResultValue(gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data))), math.MaxInt)
	if err != nil {
		return nil, 0, true, err
	}
	if err := chargeDecoded(thread, out); err != nil {
		return nil, 0, true, err
	}
	return out, len(data), true, nil
}

// encodeBounded encodes v to JSON for a script, refusing it before the encoding when v needs
// more than maxBytes-overhead bytes, and charging thread for the smallest encoding v can have
// before encoding it and for the rest afterwards. An addressable v is encoded through its
// address, so a MarshalJSON with a pointer receiver runs, as it does for the value in place.
func encodeBounded(thread *starlark.Thread, v reflect.Value, maxBytes, overhead int) ([]byte, error) {
	least := minJSONSize(v, maxBytes)
	if least+overhead > maxBytes {
		return nil, fmt.Errorf("plugin value exceeds size limit")
	}
	if err := thread.AddAllocs(starlark.SafeInt(least)); err != nil {
		return nil, err
	}
	target := v.Interface()
	if v.CanAddr() {
		target = v.Addr().Interface()
	}
	data, err := sonic.Marshal(target)
	if err != nil {
		return nil, err
	}
	if err := thread.AddAllocs(starlark.SafeInt(max(len(data)-least, 0))); err != nil {
		return nil, err
	}
	return data, nil
}

// decodedEntrySize is what one map entry or list element of a decoded JSON value costs beyond
// its encoded bytes: a string header and an interface value.
const decodedEntrySize = int(unsafe.Sizeof("") + unsafe.Sizeof(interface{}(nil)))

// chargeDecoded charges the maps and lists a JSON decode built, which hold more than the
// encoded length paid for when the value has many small members.
func chargeDecoded(thread *starlark.Thread, v interface{}) error {
	switch x := v.(type) {
	case map[string]interface{}:
		if err := thread.AddAllocs(starlark.SafeMul(len(x)+1, decodedEntrySize)); err != nil {
			return err
		}
		for _, item := range x {
			if err := chargeDecoded(thread, item); err != nil {
				return err
			}
		}
	case []interface{}:
		if err := thread.AddAllocs(starlark.SafeMul(len(x)+1, decodedEntrySize)); err != nil {
			return err
		}
		for _, item := range x {
			if err := chargeDecoded(thread, item); err != nil {
				return err
			}
		}
	}
	return nil
}

var rawMessageType = reflect.TypeOf(json.RawMessage(nil))

// maxMinJSONDepth bounds how deep minJSONSize descends; deeper values count nothing.
const maxMinJSONDepth = 64

// minJSONSize returns how many bytes v's JSON encoding needs at least, and stops counting once
// that passes limit, so a value too large to expose is refused without encoding it and without
// allocating. It counts every element of an array and every entry of an object with its
// separators, string contents, the base64 of byte slices, map keys, and numbers; it skips the
// fields the encoder leaves out (unexported, tagged "-", or omitempty and zero). Outside types
// with their own marshaler it also counts struct field names and every digit of a number. Inside
// such a type (Bifrost's union types emit the member they hold) it counts one byte per number and
// no field names, since the marshaler chooses both. A marshaler that leaves data out, such as a
// redacted secret, is counted at the size the value holds.
func minJSONSize(v reflect.Value, limit int) int {
	n := 0
	addMinJSONSize(v, limit, &n, 0, true)
	return n
}

func addMinJSONSize(v reflect.Value, limit int, n *int, depth int, exact bool) {
	if *n > limit || depth > maxMinJSONDepth || !v.IsValid() {
		return
	}
	t := v.Type()
	if t == rawMessageType {
		*n += v.Len()
		return
	}
	if exact && (t.Implements(jsonMarshalerType) || reflect.PointerTo(t).Implements(jsonMarshalerType)) {
		exact = false
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			addMinJSONSize(v.Elem(), limit, n, depth+1, exact)
		}
	case reflect.String:
		*n += v.Len() + 2
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if !exact {
			*n++
			return
		}
		var buf [24]byte
		*n += len(strconv.AppendInt(buf[:0], v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if !exact {
			*n++
			return
		}
		var buf [24]byte
		*n += len(strconv.AppendUint(buf[:0], v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		if !exact {
			*n++
			return
		}
		*n += floatDigits(v.Float(), t.Bits())
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			*n += base64.StdEncoding.EncodedLen(v.Len())
			return
		}
		*n += v.Len() + 1 // the brackets and the commas between elements
		for i := 0; i < v.Len() && *n <= limit; i++ {
			addMinJSONSize(v.Index(i), limit, n, depth+1, exact)
		}
	case reflect.Array:
		*n += v.Len() + 1
		for i := 0; i < v.Len() && *n <= limit; i++ {
			addMinJSONSize(v.Index(i), limit, n, depth+1, exact)
		}
	case reflect.Map:
		*n += v.Len() + 1 // the braces and the commas between entries
		iter := v.MapRange()
		for iter.Next() && *n <= limit {
			if k := iter.Key(); k.Kind() == reflect.String {
				*n += k.Len() + 3
			}
			addMinJSONSize(iter.Value(), limit, n, depth+1, exact)
		}
	case reflect.Struct:
		for i := 0; i < t.NumField() && *n <= limit; i++ {
			f := t.Field(i)
			tag := f.Tag.Get("json")
			if (!f.IsExported() && !f.Anonymous) || tag == "-" {
				continue
			}
			fv := v.Field(i)
			name, opts, _ := strings.Cut(tag, ",")
			if exact {
				if strings.Contains(","+opts+",", ",omitempty,") && fv.IsZero() {
					continue
				}
				if !f.Anonymous || name != "" {
					if name == "" {
						name = f.Name
					}
					*n += len(name) + 3 // the quotes and the colon
				}
			}
			addMinJSONSize(fv, limit, n, depth+1, exact)
		}
	}
}

// floatDigits returns the number of significant digits, and the sign, in the shortest decimal
// form of f: every JSON encoding of f writes at least these.
func floatDigits(f float64, bits int) int {
	if f == 0 {
		return 1
	}
	var buf [32]byte
	out := strconv.AppendFloat(buf[:0], f, 'e', -1, bits)
	digits := 0
	for _, c := range out {
		if c == 'e' {
			break
		}
		if c != '.' {
			digits++ // a leading '-' counts as the sign
		}
	}
	return digits
}

var pluginConversion = &starlarkrt.ConversionOptions{Subject: "plugin", ToGo: proxyToGo}
