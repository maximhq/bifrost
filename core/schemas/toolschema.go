package schemas

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	"github.com/tidwall/gjson"
)

// ErrToolSchemaTooComplex reports a root composition FlattenRootComposition will not expand.
var ErrToolSchemaTooComplex = errors.New("tool input schema is too complex")

// ErrToolSchemaNeverMatches is returned for a schema no value can satisfy, such as one
// whose root allOf has a false member; no object schema can carry that meaning.
var ErrToolSchemaNeverMatches = errors.New("tool input schema never matches")

const (
	// Keep composition flattening bounded. A compact schema can otherwise
	// produce exponentially many intermediate branches through nested unions.
	maxCompositionExpansionDepth = 32
	maxCompositionBranches       = 64
	// maxCompositionSteps bounds the total work: branch and depth caps alone let repeated $refs
	// inside nested allOf members expand exponentially while each step yields one branch.
	maxCompositionSteps = 4096
)

// compositionBranch is one object-shaped alternative extracted from a
// top-level JSON Schema composition.
type compositionBranch struct {
	properties                *OrderedMap
	required                  []string
	additionalPropertiesFalse bool
}

// FlattenRootCompositionIf returns params with its root oneOf/anyOf/allOf flattened when
// flatten is set, for providers or models that reject or ignore a root composition. A
// schema too complex to flatten is returned as declared, so the provider answers for it.
func FlattenRootCompositionIf(params *ToolFunctionParameters, flatten bool) *ToolFunctionParameters {
	if !flatten {
		return params
	}
	flat, err := FlattenRootComposition(params)
	if err != nil {
		return params
	}
	return flat
}

// FlattenRootComposition merges a root-level oneOf, anyOf or allOf into one
// object schema: properties are unioned, conflicting definitions become a
// property-level anyOf, and only fields every alternative requires stay
// required. Providers that reject a root composition and code-mode stubs use
// it. It returns ErrToolSchemaTooComplex past its depth, branch and work limits,
// and an error when raw parameters do not decode.
//
// The result approximates the composition: it is what a provider or a model is shown, not a
// validator. It covers what schema generators emit (local $defs/definitions references, $ref
// siblings, boolean members); exact validation stays with whoever receives the arguments.
// Schemas without a root composition take a zero-allocation fast path; raw
// parameters are checked without decoding them and are decoded only when they
// need the rewrite. Rewrites use a new root and property map while sharing
// immutable nested definitions, so the caller-owned schema is not mutated and
// large $defs trees are not copied twice.
func FlattenRootComposition(input *ToolFunctionParameters) (*ToolFunctionParameters, error) {
	if input == nil {
		return nil, nil
	}
	if !input.HasRootComposition() {
		return input, nil
	}
	if input.HasRawJSON() {
		materialized, err := input.Materialize()
		if err != nil {
			return nil, fmt.Errorf("tool input schema is not valid: %w", err)
		}
		input = materialized
	}

	out := new(*input)

	base := compositionBranch{
		properties:                out.Properties,
		required:                  append([]string(nil), out.Required...),
		additionalPropertiesFalse: hasFalseAdditionalProperties(out.AdditionalProperties),
	}
	branches := []compositionBranch{base}
	steps := maxCompositionSteps

	// Multiple composition keywords at the root are cumulative constraints.
	// Expanding each group in turn preserves their object fields before the
	// alternatives are broadened into a single root object.
	for _, alternatives := range [][]OrderedMap{out.OneOf, out.AnyOf} {
		if len(alternatives) == 0 {
			continue
		}
		if len(alternatives) > maxCompositionBranches {
			return nil, compositionComplexityError("expanded branch count exceeds %d", maxCompositionBranches)
		}
		expanded := make([]compositionBranch, 0, len(alternatives))
		for i := range alternatives {
			if neverMatches(&alternatives[i]) {
				continue
			}
			alternativeBranches, err := expandCompositionBranch(&alternatives[i], out.Defs, out.Definitions, nil, 1, &steps)
			if err != nil {
				return nil, err
			}
			expanded, err = appendCompositionBranches(expanded, alternativeBranches)
			if err != nil {
				return nil, err
			}
		}
		var err error
		branches, err = combineCompositionBranches(branches, expanded)
		if err != nil {
			return nil, err
		}
	}

	// Every allOf member applies, so combine each member with the accumulated
	// alternatives rather than treating the members as alternatives themselves.
	// A member that never matches, such as false, makes the whole schema never match.
	for i := range out.AllOf {
		if neverMatches(&out.AllOf[i]) {
			return nil, fmt.Errorf("%w: allOf member %d is false", ErrToolSchemaNeverMatches, i)
		}
		expanded, err := expandCompositionBranch(&out.AllOf[i], out.Defs, out.Definitions, nil, 1, &steps)
		if err != nil {
			return nil, err
		}
		if len(expanded) == 0 {
			return nil, fmt.Errorf("%w: allOf member %d never matches", ErrToolSchemaNeverMatches, i)
		}
		branches, err = combineCompositionBranches(branches, expanded)
		if err != nil {
			return nil, err
		}
	}

	out.Type = "object"
	out.Properties = mergeCompositionBranchProperties(branches)
	out.Required = intersectCompositionBranchRequired(branches)
	if len(out.Required) == 0 {
		// Only an explicit required: [] survives an empty intersection; anything else stays omitted.
		if input.Required != nil && len(input.Required) == 0 {
			out.Required = []string{}
		} else {
			out.Required = nil
		}
	}
	if allCompositionBranchesDisallowAdditionalProperties(branches) {
		allow := false
		out.AdditionalProperties = &AdditionalPropertiesStruct{AdditionalPropertiesBool: &allow}
	}
	out.OneOf = nil
	out.AnyOf = nil
	out.AllOf = nil
	return out, nil
}

// expandCompositionBranch resolves local root references and recursively
// expands root-level compositions into object-shaped alternatives. It returns no
// alternatives for a schema that never matches, an allOf with a false member, so
// an enclosing oneOf or anyOf drops it like a false alternative.
func expandCompositionBranch(schema *OrderedMap, defs, definitions *OrderedMap, seen map[string]bool, depth int, steps *int) ([]compositionBranch, error) {
	if depth > maxCompositionExpansionDepth {
		return nil, compositionComplexityError("composition depth exceeds %d", maxCompositionExpansionDepth)
	}
	if *steps--; *steps < 0 {
		return nil, compositionComplexityError("expansion work exceeds %d steps", maxCompositionSteps)
	}
	if schema == nil {
		return []compositionBranch{{properties: NewOrderedMap()}}, nil
	}
	// Keywords beside a $ref apply together with its target (draft 2020-12), so expand the two as an allOf.
	if siblings := refSiblings(schema); siblings != nil {
		ref, _ := schema.Get("$ref")
		refBranches, err := expandCompositionBranch(NewOrderedMapFromPairs(KV("$ref", ref)), defs, definitions, cloneCompositionSeenRefs(seen), depth+1, steps)
		if err != nil {
			return nil, err
		}
		siblingBranches, err := expandCompositionBranch(siblings, defs, definitions, cloneCompositionSeenRefs(seen), depth+1, steps)
		if err != nil {
			return nil, err
		}
		return combineCompositionBranches(refBranches, siblingBranches)
	}
	// The resolver records each reference it follows; keep that history for a resolved target's
	// own expansion, or a self-reference beside sibling keywords recurses to the depth limit.
	if seen == nil {
		seen = make(map[string]bool)
	}
	resolved, err := resolveCompositionRootRef(schema, defs, definitions, seen, depth, steps)
	if err != nil {
		return nil, err
	}
	if resolved != schema && refSiblings(resolved) != nil {
		return expandCompositionBranch(resolved, defs, definitions, seen, depth+1, steps)
	}
	base := compositionBranch{properties: NewOrderedMap()}
	if properties, ok := resolved.Get("properties"); ok {
		if object := compositionOrderedMap(properties); object != nil {
			base.properties = object
		}
	}
	if required, ok := resolved.Get("required"); ok {
		base.required = compositionStringSlice(required)
	}
	if additional, ok := resolved.Get("additionalProperties"); ok {
		if value, ok := additional.(bool); ok && !value {
			base.additionalPropertiesFalse = true
		}
	}

	branches := []compositionBranch{base}
	for _, keyword := range []string{"oneOf", "anyOf"} {
		value, ok := resolved.Get(keyword)
		if !ok {
			continue
		}
		alternatives := compositionOrderedMapSlice(value)
		if len(alternatives) > maxCompositionBranches {
			return nil, compositionComplexityError("expanded branch count exceeds %d", maxCompositionBranches)
		}
		expanded := make([]compositionBranch, 0, len(alternatives))
		for _, alternative := range alternatives {
			if neverMatches(alternative) {
				continue
			}
			alternativeBranches, err := expandCompositionBranch(alternative, defs, definitions, cloneCompositionSeenRefs(seen), depth+1, steps)
			if err != nil {
				return nil, err
			}
			expanded, err = appendCompositionBranches(expanded, alternativeBranches)
			if err != nil {
				return nil, err
			}
		}
		branches, err = combineCompositionBranches(branches, expanded)
		if err != nil {
			return nil, err
		}
	}
	if value, ok := resolved.Get("allOf"); ok {
		for _, member := range compositionOrderedMapSlice(value) {
			if neverMatches(member) {
				return nil, nil
			}
			memberBranches, err := expandCompositionBranch(member, defs, definitions, cloneCompositionSeenRefs(seen), depth+1, steps)
			if err != nil {
				return nil, err
			}
			if len(memberBranches) == 0 {
				return nil, nil
			}
			branches, err = combineCompositionBranches(branches, memberBranches)
			if err != nil {
				return nil, err
			}
		}
	}
	return branches, nil
}

func appendCompositionBranches(destination, source []compositionBranch) ([]compositionBranch, error) {
	if len(source) > maxCompositionBranches-len(destination) {
		return nil, compositionComplexityError("expanded branch count exceeds %d", maxCompositionBranches)
	}
	return append(destination, source...), nil
}

func compositionComplexityError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrToolSchemaTooComplex}, args...)...)
}

// cloneCompositionSeenRefs isolates reference-cycle tracking between sibling
// alternatives while retaining the reference chain that led to their parent.
func cloneCompositionSeenRefs(seen map[string]bool) map[string]bool {
	if seen == nil {
		return nil
	}
	cloned := make(map[string]bool, len(seen))
	for ref, visited := range seen {
		cloned[ref] = visited
	}
	return cloned
}

// resolveCompositionRootRef follows a local $defs or definitions reference
// used as a composition branch. Cycles stop at the last resolvable schema.
func resolveCompositionRootRef(schema *OrderedMap, defs, definitions *OrderedMap, seen map[string]bool, depth int, steps *int) (*OrderedMap, error) {
	if depth > maxCompositionExpansionDepth {
		return nil, compositionComplexityError("reference depth exceeds %d", maxCompositionExpansionDepth)
	}
	if *steps--; *steps < 0 {
		return nil, compositionComplexityError("expansion work exceeds %d steps", maxCompositionSteps)
	}
	refValue, ok := schema.Get("$ref")
	if !ok {
		return schema, nil
	}
	ref, ok := refValue.(string)
	if !ok {
		return schema, nil
	}
	if seen == nil {
		seen = make(map[string]bool)
	}
	if seen[ref] {
		return schema, nil
	}
	seen[ref] = true

	// A $ref is a URI fragment: percent-decode it once, then read it as a JSON Pointer.
	pointer := ref
	if unescaped, err := url.PathUnescape(ref); err == nil {
		pointer = unescaped
	}
	resolved := resolveToolSchemaDefinitionPointer(pointer, defs, definitions)
	if resolved == nil {
		return schema, nil
	}
	// A target that is itself a $ref with constraining siblings stops here, so the caller expands
	// it through the sibling-aware path instead of skipping to the end of the chain.
	if refSiblings(resolved) != nil {
		return resolved, nil
	}
	return resolveCompositionRootRef(resolved, defs, definitions, seen, depth+1, steps)
}

func resolveToolSchemaDefinitionPointer(pointer string, defs, definitions *OrderedMap) *OrderedMap {
	var collection *OrderedMap
	var name string
	switch {
	case strings.HasPrefix(pointer, "#/$defs/"):
		collection = defs
		name = strings.TrimPrefix(pointer, "#/$defs/")
	case strings.HasPrefix(pointer, "#/definitions/"):
		collection = definitions
		name = strings.TrimPrefix(pointer, "#/definitions/")
	default:
		return nil
	}
	name, ok := refPointerToken(name)
	if !ok {
		return nil
	}
	value, ok := collection.Get(name)
	if !ok {
		return nil
	}
	return compositionOrderedMap(value)
}

// combineCompositionBranches computes the combinations imposed by two
// schema groups while retaining every property seen in either side.
func combineCompositionBranches(left, right []compositionBranch) ([]compositionBranch, error) {
	if len(right) == 0 {
		return left, nil
	}
	if len(left) > maxCompositionBranches/len(right) {
		return nil, compositionComplexityError("expanded branch count exceeds %d", maxCompositionBranches)
	}
	combined := make([]compositionBranch, 0, len(left)*len(right))
	for _, lhs := range left {
		for _, rhs := range right {
			properties := NewOrderedMapWithCapacity(lhs.properties.Len() + rhs.properties.Len())
			mergeCompositionPropertiesInto(properties, lhs.properties, "allOf")
			mergeCompositionPropertiesInto(properties, rhs.properties, "allOf")
			combined = append(combined, compositionBranch{
				properties:                properties,
				required:                  unionCompositionStrings(lhs.required, rhs.required),
				additionalPropertiesFalse: lhs.additionalPropertiesFalse || rhs.additionalPropertiesFalse,
			})
		}
	}
	return combined, nil
}

// mergeCompositionBranchProperties creates a deterministic union of all branch
// properties. Conflicting definitions become a property-level anyOf.
func mergeCompositionBranchProperties(branches []compositionBranch) *OrderedMap {
	merged := NewOrderedMap()
	for _, branch := range branches {
		mergeCompositionPropertiesInto(merged, branch.properties, "anyOf")
	}
	return merged
}

// mergeCompositionPropertiesInto appends source properties to destination and
// combines conflicting definitions under the requested composition keyword.
func mergeCompositionPropertiesInto(destination, source *OrderedMap, composition string) {
	if source == nil {
		return
	}
	source.Range(func(name string, definition interface{}) bool {
		existing, ok := destination.Get(name)
		if !ok {
			destination.Set(name, definition)
			return true
		}
		if reflect.DeepEqual(existing, definition) {
			return true
		}
		members := compositionPropertyMembers(existing, composition)
		for _, member := range members {
			if reflect.DeepEqual(member, definition) {
				return true
			}
		}
		members = append(members, definition)
		destination.Set(name, NewOrderedMapFromPairs(
			KV(composition, members),
		))
		return true
	})
}

// compositionPropertyMembers unwraps an existing property-level
// composition so repeated definitions remain flat and de-duplicated.
func compositionPropertyMembers(value interface{}, composition string) []interface{} {
	object := compositionOrderedMap(value)
	if object == nil || object.Len() != 1 {
		return []interface{}{value}
	}
	members, ok := object.Get(composition)
	if !ok {
		return []interface{}{value}
	}
	if values, ok := members.([]interface{}); ok {
		return append([]interface{}(nil), values...)
	}
	return []interface{}{value}
}

// intersectCompositionBranchRequired returns fields required by every expanded
// alternative, preserving the order of the first branch.
func intersectCompositionBranchRequired(branches []compositionBranch) []string {
	if len(branches) == 0 {
		return nil
	}
	common := append([]string(nil), branches[0].required...)
	for _, branch := range branches[1:] {
		present := make(map[string]bool, len(branch.required))
		for _, name := range branch.required {
			present[name] = true
		}
		filtered := common[:0]
		for _, name := range common {
			if present[name] {
				filtered = append(filtered, name)
			}
		}
		common = filtered
	}
	return common
}

// allCompositionBranchesDisallowAdditionalProperties reports whether every
// expanded alternative explicitly closes its object shape.
func allCompositionBranchesDisallowAdditionalProperties(branches []compositionBranch) bool {
	if len(branches) == 0 {
		return false
	}
	for _, branch := range branches {
		if !branch.additionalPropertiesFalse {
			return false
		}
	}
	return true
}

// hasFalseAdditionalProperties recognizes the typed representation of
// additionalProperties:false.
func hasFalseAdditionalProperties(value *AdditionalPropertiesStruct) bool {
	return value != nil && value.AdditionalPropertiesBool != nil && !*value.AdditionalPropertiesBool
}

// compositionOrderedMap converts schema object representations into OrderedMap.
func compositionOrderedMap(value interface{}) *OrderedMap {
	switch typed := value.(type) {
	case *OrderedMap:
		return typed
	case OrderedMap:
		return &typed
	case map[string]interface{}:
		return OrderedMapFromMap(typed)
	default:
		return nil
	}
}

// compositionOrderedMapSlice converts a decoded JSON Schema array into objects.
func compositionOrderedMapSlice(value interface{}) []*OrderedMap {
	var values []interface{}
	switch typed := value.(type) {
	case []interface{}:
		values = typed
	case []OrderedMap:
		values = make([]interface{}, len(typed))
		for i := range typed {
			values[i] = &typed[i]
		}
	case []*OrderedMap:
		return typed
	default:
		return nil
	}
	objects := make([]*OrderedMap, 0, len(values))
	for _, item := range values {
		// A boolean schema: true accepts anything (an empty object), false accepts nothing.
		if accepts, ok := item.(bool); ok {
			if accepts {
				objects = append(objects, NewOrderedMap())
			} else {
				objects = append(objects, NewOrderedMapFromPairs(KV("not", NewOrderedMap())))
			}
			continue
		}
		if object := compositionOrderedMap(item); object != nil {
			objects = append(objects, object)
		}
	}
	return objects
}

// neverMatches reports a schema no value satisfies ({"not": {}}, the object form of false), which
// an alternative can drop without changing the union.
func neverMatches(schema *OrderedMap) bool {
	if schema == nil || schema.Len() != 1 {
		return false
	}
	value, ok := schema.Get("not")
	if !ok {
		return false
	}
	object := compositionOrderedMap(value)
	return object != nil && object.Len() == 0
}

// refPointerToken decodes one JSON Pointer token, the definition name in an already percent-decoded
// $ref: ~1 is "/" and ~0 is "~". A name holding a "/" points below a definition, which is not resolved.
func refPointerToken(name string) (string, bool) {
	if strings.Contains(name, "/") {
		return "", false
	}
	return strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~"), true
}

// refAnnotations are keywords beside a $ref that describe it without constraining it.
var refAnnotations = map[string]bool{"$ref": true, "description": true, "title": true, "$comment": true, "examples": true, "default": true, "deprecated": true}

// refSiblings returns the constraining keywords beside a schema's $ref, or nil when it has no
// $ref or only annotations beside it.
func refSiblings(schema *OrderedMap) *OrderedMap {
	if _, ok := schema.Get("$ref"); !ok {
		return nil
	}
	var siblings *OrderedMap
	schema.Range(func(key string, value interface{}) bool {
		if !refAnnotations[key] {
			if siblings == nil {
				siblings = NewOrderedMap()
			}
			siblings.Set(key, value)
		}
		return true
	})
	return siblings
}

// compositionStringSlice converts decoded JSON arrays and typed string slices.
func compositionStringSlice(value interface{}) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []interface{}:
		strings := make([]string, 0, len(typed))
		for _, item := range typed {
			if value, ok := item.(string); ok {
				strings = append(strings, value)
			}
		}
		return strings
	default:
		return nil
	}
}

// unionCompositionStrings returns a stable, de-duplicated union.
func unionCompositionStrings(left, right []string) []string {
	union := append([]string(nil), left...)
	seen := make(map[string]bool, len(left)+len(right))
	for _, value := range left {
		seen[value] = true
	}
	for _, value := range right {
		if !seen[value] {
			union = append(union, value)
			seen[value] = true
		}
	}
	return union
}

const (
	maxRecursiveToolSchemaDepth = 64
	maxRecursiveToolSchemaSteps = 1024
	maxRecursiveToolSchemaBytes = 4 << 20 // definition bytes inlined across all $ref expansions
)

// BoundRecursiveToolSchemaMaps expands local references through additionalProperties
// to a finite depth when an anyOf supplies a terminating branch. It returns the
// original bytes when the schema cannot be safely rewritten.
func BoundRecursiveToolSchemaMaps(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`"$ref"`)) {
		return raw
	}
	// Numbers stay json.Number, so the rewrite writes every number back exactly as written.
	if !gjson.ValidBytes(raw) {
		return raw
	}
	root, ok := DecodeOrderedMapExact(raw)
	if !ok {
		return raw
	}
	walk := recursiveMapSchemaWalk{
		root:        root,
		path:        make(map[*OrderedMap]recursiveMapSchemaRef),
		sizes:       make(map[*OrderedMap]int),
		remaining:   maxRecursiveToolSchemaSteps,
		bytesLeft:   maxRecursiveToolSchemaBytes,
		defs:        rootOrderedMap(root, "$defs"),
		definitions: rootOrderedMap(root, "definitions"),
	}
	// If a finite rewrite would exceed the budget, lose a required branch or leave a
	// dangling $ref, let the provider validate the original.
	expanded := walk.expand(root, 0, recursiveSchemaEdges{})
	if !walk.bounded || walk.exhausted || expanded == nil || !toolSchemaRewritable(gjson.ParseBytes(raw)) {
		return raw
	}
	out, err := MarshalSorted(expanded)
	if err != nil {
		return raw
	}
	if !bytes.Contains(out, []byte(`"$ref"`)) {
		return out
	}
	if _, found := collectToolSchemaReferences(gjson.ParseBytes(out), nil); found {
		return raw
	}
	return out
}

type recursiveMapSchemaWalk struct {
	root              *OrderedMap
	defs, definitions *OrderedMap
	path              map[*OrderedMap]recursiveMapSchemaRef // references on the current path only
	sizes             map[*OrderedMap]int                   // serialized size per expanded definition
	remaining         int
	bytesLeft         int
	oneOf             int // oneOf branches enclosing the current node
	bounded           bool
	exhausted         bool // a budget ran out or pruning could broaden a oneOf
}

type recursiveMapSchemaRef struct {
	edges    recursiveSchemaEdges
	repeated bool
}

// recursiveSchemaEdges counts the additionalProperties and items edges on the current path.
type recursiveSchemaEdges struct {
	maps, arrays int
}

// expand returns nil when a recursive branch must end; an anyOf can discard such a
// branch if another alternative survives. A loop through items is bounded too, since
// definitions are dropped, but only a loop through additionalProperties makes the rewrite apply.
func (w *recursiveMapSchemaWalk) expand(value any, depth int, edges recursiveSchemaEdges) any {
	w.remaining--
	if depth > maxRecursiveToolSchemaDepth || w.remaining < 0 {
		w.exhausted = true
		return nil
	}
	node, ok := value.(*OrderedMap)
	if !ok {
		return value
	}
	if _, scoped := node.Get("$id"); scoped && node != w.root {
		return node
	}
	if value, ok := node.Get("$ref"); ok {
		ref, _ := value.(string)
		target := w.resolve(ref)
		if target == nil || refSiblings(node) != nil {
			return node
		}
		if w.bytesLeft -= w.size(target); w.bytesLeft < 0 {
			w.exhausted = true
			return nil
		}
		first, found := w.path[target]
		w.path[target] = recursiveMapSchemaRef{edges: edges}
		defer func() {
			if found {
				w.path[target] = first
			} else {
				delete(w.path, target)
			}
		}()
		if found {
			if edges.maps+edges.arrays <= first.edges.maps+first.edges.arrays {
				return node // leave recursion through other schema shapes alone
			}
			w.bounded = w.bounded || edges.maps > first.edges.maps
			if first.repeated {
				return nil // keep one nested level before choosing a terminal branch
			}
			w.path[target] = recursiveMapSchemaRef{edges: edges, repeated: true}
		}
		return withRefAnnotations(w.expand(target, depth+1, edges), node)
	}

	out := NewOrderedMapWithCapacity(node.Len())
	for _, key := range node.Keys() {
		child, _ := node.Get(key)
		switch key {
		case "$defs", "definitions":
			continue // all supported local references are inlined
		case "properties", "patternProperties", "dependentSchemas":
			group, ok := child.(*OrderedMap)
			if !ok {
				break
			}
			expanded := NewOrderedMapWithCapacity(group.Len())
			for _, name := range group.Keys() {
				property, _ := group.Get(name)
				schema := w.expand(property, depth+1, edges)
				if schema == nil {
					return nil
				}
				expanded.Set(name, schema)
			}
			child = expanded
		case "anyOf", "oneOf", "allOf", "prefixItems":
			branches, ok := child.([]interface{})
			if !ok {
				break
			}
			if key == "oneOf" {
				w.oneOf++
			}
			expanded := make([]interface{}, 0, len(branches))
			for _, branch := range branches {
				if schema := w.expand(branch, depth+1, edges); schema != nil {
					expanded = append(expanded, schema)
				} else if key != "anyOf" || w.oneOf > 0 {
					w.exhausted = w.exhausted || key == "anyOf" // narrowing a oneOf branch can broaden the oneOf
					expanded = nil
					break
				}
			}
			if key == "oneOf" {
				w.oneOf--
			}
			if expanded == nil {
				return nil
			}
			if len(expanded) == 0 && len(branches) != 0 {
				return nil
			}
			child = expanded
		case "additionalProperties", "items", "contains", "propertyNames":
			next := edges
			switch key {
			case "additionalProperties":
				next.maps++
			case "items":
				next.arrays++
			}
			if child = w.expand(child, depth+1, next); child == nil {
				return nil
			}
		}
		out.Set(key, child)
	}
	return out
}

// size returns the serialized size of a definition, computed once per definition.
func (w *recursiveMapSchemaWalk) size(target *OrderedMap) int {
	if n, ok := w.sizes[target]; ok {
		return n
	}
	data, err := Marshal(target)
	n := len(data)
	if err != nil {
		n = w.bytesLeft + 1
	}
	w.sizes[target] = n
	return n
}

// withRefAnnotations copies the annotations written beside a $ref onto its expansion.
func withRefAnnotations(expanded any, ref *OrderedMap) any {
	schema, ok := expanded.(*OrderedMap)
	if !ok || ref.Len() == 1 {
		return expanded
	}
	out := NewOrderedMapWithCapacity(schema.Len() + ref.Len() - 1)
	schema.Range(func(key string, value interface{}) bool {
		out.Set(key, value)
		return true
	})
	ref.Range(func(key string, value interface{}) bool {
		if key != "$ref" {
			out.Set(key, value)
		}
		return true
	})
	return out
}

// toolSchemaRewritable rejects documents a rewrite would alter beyond its references: a $ref that is
// not a string. Numbers need no check, since DecodeOrderedMapExact keeps them as written.
func toolSchemaRewritable(n gjson.Result) bool {
	ok := true
	n.ForEach(func(key, value gjson.Result) bool {
		switch {
		case key.Str == "$ref" && value.Type != gjson.String:
			ok = false
		case value.IsObject() || value.IsArray():
			ok = toolSchemaRewritable(value)
		}
		return ok
	})
	return ok
}

func (w *recursiveMapSchemaWalk) resolve(ref string) *OrderedMap {
	pointer, err := url.PathUnescape(ref)
	if err != nil {
		return nil
	}
	return resolveToolSchemaDefinitionPointer(pointer, w.defs, w.definitions)
}

func rootOrderedMap(root *OrderedMap, key string) *OrderedMap {
	value, _ := root.Get(key)
	m, _ := value.(*OrderedMap)
	return m
}

// ToolSchemaReferenceGraphHasCycle checks references between known definitions.
// Edges to unknown definitions are ignored; callers decide which refs are valid.
func ToolSchemaReferenceGraphHasCycle(edges map[string][]string) bool {
	const (
		visiting = 1
		done     = 2
	)
	state := make(map[string]int, len(edges))
	var cyclic func(string) bool
	cyclic = func(ref string) bool {
		switch state[ref] {
		case visiting:
			return true
		case done:
			return false
		}
		state[ref] = visiting
		for _, next := range edges[ref] {
			if _, known := edges[next]; known && cyclic(next) {
				return true
			}
		}
		state[ref] = done
		return false
	}
	for ref := range edges {
		if cyclic(ref) {
			return true
		}
	}
	return false
}

// CollectToolSchemaReferences returns string-valued $ref entries throughout the
// JSON document, including those inside definitions and annotations.
func CollectToolSchemaReferences(root gjson.Result) []string {
	refs, _ := collectToolSchemaReferences(root, nil)
	return refs
}

// collectToolSchemaReferences appends string $ref values under n to refs and reports
// whether any $ref key, string-valued or not, was found.
func collectToolSchemaReferences(n gjson.Result, refs []string) ([]string, bool) {
	found := false
	n.ForEach(func(key, value gjson.Result) bool {
		if key.Str == "$ref" {
			found = true
			if value.Type == gjson.String {
				refs = append(refs, value.Str)
				return true
			}
		}
		if value.IsObject() || value.IsArray() {
			var nested bool
			refs, nested = collectToolSchemaReferences(value, refs)
			found = found || nested
		}
		return true
	})
	return refs, found
}
