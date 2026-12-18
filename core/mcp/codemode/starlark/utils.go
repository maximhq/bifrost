//go:build !tinygo && !wasm

package starlark

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/canonical/starlark/starlarkstruct"
	"github.com/canonical/starlark/syntax"
	"github.com/maximhq/bifrost/core/schemas"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// exceptionHandlingHints explains that Starlark has no exception handling.
func exceptionHandlingHints() []string {
	return []string{
		"Starlark does NOT support try/except/finally/raise — there is no exception handling.",
		"A failed tool call returns an error value instead of raising. Check it:",
		"  r = server.tool(param=\"value\")",
		"  if hasattr(r, \"error\"):",
		"    fail(r.error)  # or handle it and carry on",
	}
}

// unsupportedStatement returns the try/except/finally/raise keyword a parse error
// stopped at. Canonical's scanner reports these keywords as "illegal token", so
// the error text alone does not name them.
func unsupportedStatement(code string, err error) string {
	var syntaxErr syntax.Error
	if !errors.As(err, &syntaxErr) || syntaxErr.Pos.Line < 1 || syntaxErr.Pos.Col < 1 {
		return ""
	}
	lines := strings.Split(code, "\n")
	if int(syntaxErr.Pos.Line) > len(lines) {
		return ""
	}
	line := []rune(lines[syntaxErr.Pos.Line-1])
	if int(syntaxErr.Pos.Col) > len(line) {
		return ""
	}
	word := string(line[syntaxErr.Pos.Col-1:])
	if end := strings.IndexFunc(word, func(r rune) bool { return !unicode.IsLetter(r) }); end >= 0 {
		word = word[:end]
	}
	switch word {
	case "try", "except", "finally", "raise":
		return word
	}
	return ""
}

// The patterns below capture at most 80 characters of a name or key, which the hints repeat. A
// script can take a name from tool data (getattr(d, name)), and the error line already carries it
// once, so a longer one is not matched and its error gets the generic hints instead.
var (
	// serverMemberPattern matches a missing tool on a server object: besides a failed call's
	// tool_error, a server is the only struct a script can hold.
	serverMemberPattern = regexp.MustCompile(`"([^"]{1,80})" struct has no \.([A-Za-z_][A-Za-z0-9_]{0,79}) attribute`)
	// missingMemberPattern matches Starlark's message for a method or field a built-in type lacks.
	missingMemberPattern = regexp.MustCompile(`\b(string|dict|module) has no \.([A-Za-z_][A-Za-z0-9_]{0,79}) field or method`)
	// missingKeyPattern matches Starlark's message for a dict lookup that misses.
	missingKeyPattern = regexp.MustCompile(`key (.{1,80}) not in dict`)
)

// dictMethods are the methods a script calls on a value it took for a dict.
var dictMethods = []string{"get", "items", "keys", "values"}

// moduleMemberHints names what each sandbox module offers, read from the modules themselves so
// the hint cannot drift from them.
var moduleMemberHints = func() map[string]string {
	hints := map[string]string{}
	for name, value := range sandboxModules {
		if module, ok := value.(*starlarkstruct.Module); ok {
			hints[name] = fmt.Sprintf("The %s module has %s.", name, strings.Join(module.Members.Keys(), ", "))
		}
	}
	return hints
}()

// generatePythonErrorHints generates helpful hints for Python/Starlark errors.
func generatePythonErrorHints(errorMessage string, serverKeys []string) []string {
	hints := []string{}
	missingMember := missingMemberPattern.FindStringSubmatch(errorMessage)
	serverMember := serverMemberPattern.FindStringSubmatch(errorMessage)

	if strings.HasPrefix(errorMessage, "fail: ") {
		// The script chose to stop; generic advice about the code would only mislead.
		hints = append(hints, "The script stopped itself with fail(); the message above is the reason it gave.")
	} else if strings.Contains(errorMessage, "unhandled index operation struct[") || strings.Contains(errorMessage, `"tool_error" struct has no`) ||
		strings.Contains(errorMessage, "value of type struct has no len") || strings.Contains(errorMessage, "struct value is not iterable") {
		hints = append(hints, "If this value came from a tool call, the call failed: its result is an error value, not a dict or list.")
		hints = append(hints, "Check it first: if hasattr(r, \"error\"): ... (r.error holds the message)")
	} else if serverMember != nil && slices.Contains(serverKeys, serverMember[1]) {
		hints = append(hints, fmt.Sprintf("%s has no tool %s. readToolFile lists the exact tool names of %s.", serverMember[1], serverMember[2], serverMember[1]))
	} else if strings.Contains(errorMessage, " not in dict") {
		key := "key"
		if match := missingKeyPattern.FindStringSubmatch(errorMessage); match != nil {
			key = match[1]
			hints = append(hints, fmt.Sprintf("The dict has no key %s.", key))
		}
		hints = append(hints, fmt.Sprintf("List its keys with sorted(r.keys()), or read it with r.get(%s, default).", key))
	} else if strings.Contains(errorMessage, "string index") ||
		(missingMember != nil && missingMember[1] == "string" && slices.Contains(dictMethods, missingMember[2])) {
		hints = append(hints, "The value is a str, not a dict: the server's text was not JSON, or was JSON wrapped in a string.")
		if !slices.Contains(serverKeys, "json") {
			hints = append(hints, "If it holds JSON, parse it first: data = json.decode(result)")
		}
		hints = append(hints, "Check the shape with type(result) before indexing a tool result.")
	} else if missingMember != nil {
		switch name := missingMember[2]; missingMember[1] {
		case "string":
			hints = append(hints, fmt.Sprintf("Starlark's str has no .%s method; it lacks some Python string methods.", name))
		case "dict":
			hints = append(hints, fmt.Sprintf("A dict is read with brackets: r[%q] or r.get(%q, default), never r.%s.", name, name, name))
		case "module":
			// The message does not name the module, so list each one a server does not shadow.
			for _, module := range sandboxModules.Keys() {
				if !slices.Contains(serverKeys, module) {
					hints = append(hints, moduleMemberHints[module])
				}
			}
		}
	} else if strings.Contains(errorMessage, "undefined") || strings.Contains(errorMessage, "not defined") {
		var undefinedVar string
		if match := regexp.MustCompile(`name ['"]([^'"]+)['"] is not defined`).FindStringSubmatch(errorMessage); len(match) > 1 {
			undefinedVar = match[1]
		} else if match := regexp.MustCompile(`undefined:\s*([A-Za-z_][A-Za-z0-9_]*)`).FindStringSubmatch(errorMessage); len(match) > 1 {
			undefinedVar = match[1]
		} else if match := regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)[^A-Za-z0-9_]+(?:undefined|not defined)`).FindStringSubmatch(errorMessage); len(match) > 1 {
			undefinedVar = match[1]
		}
		if undefinedVar != "" {
			hints = append(hints, fmt.Sprintf("Variable '%s' is not defined.", undefinedVar))
			hints = append(hints, "Note: Each executeToolCode call runs in a fresh scope — no variables persist between calls.")
			if len(serverKeys) > 0 {
				hints = append(hints, "Access tools using: server_name.tool_name(param=\"value\")")
			}
		}
	} else if strings.Contains(errorMessage, "syntax error") {
		hints = append(hints, "Python syntax error detected.")
		hints = append(hints, "Check for proper indentation (use spaces, not tabs).")
		hints = append(hints, "Ensure colons after if/for/def statements.")
		hints = append(hints, "Check for matching parentheses and brackets.")
	} else if strings.Contains(errorMessage, "not callable") {
		hints = append(hints, "You're trying to call something that is not a function.")
		hints = append(hints, "Ensure you're using the correct tool name.")
		hints = append(hints, "Use readToolFile to see available tools for a server.")
	} else {
		hints = append(hints, "Check the error message above for details.")
		hints = append(hints, "Use: result = server_name.tool_name(param=\"value\")")
		hints = append(hints, "Access dict values with brackets: result[\"key\"]")
	}

	return hints
}

// stubParameters is the parameter list a stub shows. A root-level oneOf/anyOf/allOf (a tagged
// union) is flattened into one list, since a Python signature cannot branch; when it is too
// complex to flatten, the root's own properties are shown.
//
// The stub is a hint for the model, not a validator: the MCP server checks every argument the
// script sends, so rendering stays best effort for shapes generators do not emit.
func stubParameters(params *schemas.ToolFunctionParameters) *schemas.ToolFunctionParameters {
	flat, err := schemas.FlattenRootComposition(params)
	if err != nil {
		return params
	}
	return flat
}

// formatPythonParams formats tool parameters as Python function parameters. Pass them through
// stubParameters first, so a root-level union shows its arguments.
func formatPythonParams(params *schemas.ToolFunctionParameters) string {
	if params == nil || params.Properties == nil || params.Properties.Len() == 0 {
		return ""
	}

	props := params.Properties
	required := make(map[string]bool)
	if params.Required != nil {
		for _, req := range params.Required {
			required[req] = true
		}
	}

	// Sort properties: required first, then optional, alphabetically within each group
	requiredNames := make([]string, 0)
	optionalNames := make([]string, 0)
	props.Range(func(name string, _ interface{}) bool {
		if required[name] {
			requiredNames = append(requiredNames, name)
		} else {
			optionalNames = append(optionalNames, name)
		}
		return true
	})
	// Simple alphabetical sort for each group
	for i := 0; i < len(requiredNames)-1; i++ {
		for j := i + 1; j < len(requiredNames); j++ {
			if requiredNames[i] > requiredNames[j] {
				requiredNames[i], requiredNames[j] = requiredNames[j], requiredNames[i]
			}
		}
	}
	for i := 0; i < len(optionalNames)-1; i++ {
		for j := i + 1; j < len(optionalNames); j++ {
			if optionalNames[i] > optionalNames[j] {
				optionalNames[i], optionalNames[j] = optionalNames[j], optionalNames[i]
			}
		}
	}

	parts := make([]string, 0, props.Len())

	// Add required params first
	for _, propName := range requiredNames {
		prop, _ := props.Get(propName)
		pyType, ok := propertyType(prop)
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", propName, pyType))
	}

	// Add optional params with default None
	for _, propName := range optionalNames {
		prop, _ := props.Get(propName)
		pyType, ok := propertyType(prop)
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s = None", propName, pyType))
	}

	return strings.Join(parts, ", ")
}

// jsonSchema is a read-only view of one JSON Schema object.
type jsonSchema interface {
	Get(key string) (interface{}, bool)
}

// plainSchema adapts a decoded map[string]interface{} to jsonSchema.
type plainSchema map[string]interface{}

func (s plainSchema) Get(key string) (interface{}, bool) {
	v, ok := s[key]
	return v, ok
}

// asJSONSchema returns v as a jsonSchema without copying it. Live discovery keeps property
// schemas as map[string]interface{}, but a per-call client restores its tools from the config
// store after a restart, and that decode turns every nested object into *OrderedMap. Both
// shapes have to render the same stub.
func asJSONSchema(v interface{}) (jsonSchema, bool) {
	switch node := v.(type) {
	case map[string]interface{}:
		return plainSchema(node), true
	case *schemas.OrderedMap:
		if node == nil {
			return nil, false
		}
		return node, true
	case schemas.OrderedMap:
		return &node, true
	}
	return nil, false
}

// unionToPython renders an anyOf/oneOf property: Literal[...] when every member is a const or an
// enum, otherwise the members joined with " | ". Repeated renderings are listed once.
func unionToPython(prop jsonSchema) (string, bool) {
	var members []jsonSchema
	for _, keyword := range []string{"anyOf", "oneOf"} {
		value, ok := prop.Get(keyword)
		if !ok {
			continue
		}
		var acceptsAnything bool
		members, acceptsAnything, _ = schemaList(value)
		if acceptsAnything {
			return "Any", true
		}
		break
	}
	if len(members) == 0 {
		return "", false
	}

	var literals []string
	for _, member := range members {
		values, ok := literalValues(member)
		if !ok {
			literals = nil
			break
		}
		literals = appendUnique(literals, values...)
	}
	if literals != nil {
		return "Literal[" + strings.Join(literals, ", ") + "]", true
	}

	var types []string
	for _, member := range members {
		rendered := jsonSchemaToPython(member)
		if rendered == "Any" {
			return "Any", true
		}
		types = appendUnique(types, rendered)
	}
	return strings.Join(types, " | "), true
}

// literalValues returns the Python literals an enum or const schema allows, or false when there is
// none or one cannot be a Literal member. With both, only the const is allowed, and only if the
// enum lists it.
func literalValues(prop jsonSchema) ([]string, bool) {
	var values []string
	enumVal, hasEnum := prop.Get("enum")
	if hasEnum {
		enum, _ := enumVal.([]interface{})
		if len(enum) == 0 {
			return nil, false
		}
		for _, e := range enum {
			literal, ok := pythonLiteral(e)
			if !ok {
				return nil, false
			}
			values = appendUnique(values, literal)
		}
	}
	constVal, hasConst := prop.Get("const")
	if !hasConst {
		return values, hasEnum
	}
	literal, ok := pythonLiteral(constVal)
	if !ok || hasEnum && !slices.Contains(values, literal) {
		return nil, false
	}
	return []string{literal}, true
}

// schemaList reads a composition's members in any decoded shape. Boolean members are reported
// rather than listed: acceptsAnything for a true member, matchesNothing for a false one (or
// {"not": {}}, its object form), so each operator can apply its own rule.
func schemaList(value interface{}) (members []jsonSchema, acceptsAnything, matchesNothing bool) {
	var items []interface{}
	switch typed := value.(type) {
	case []interface{}:
		items = typed
	case []schemas.OrderedMap:
		items = make([]interface{}, len(typed))
		for i := range typed {
			items[i] = &typed[i]
		}
	default:
		return nil, false, false
	}
	members = make([]jsonSchema, 0, len(items))
	for _, item := range items {
		if accepts, ok := item.(bool); ok {
			acceptsAnything = acceptsAnything || accepts
			matchesNothing = matchesNothing || !accepts
			continue
		}
		member, ok := asJSONSchema(item)
		if !ok {
			continue
		}
		if neverMatches(member) {
			matchesNothing = true
			continue
		}
		members = append(members, member)
	}
	return members, acceptsAnything, matchesNothing
}

// neverMatches reports {"not": {}}, a schema no value satisfies.
func neverMatches(schema jsonSchema) bool {
	not, ok := schema.Get("not")
	if !ok || schemaLen(schema) != 1 {
		return false
	}
	inner, ok := asJSONSchema(not)
	return ok && schemaLen(inner) == 0
}

// schemaLen is the number of keywords in a schema.
func schemaLen(schema jsonSchema) int {
	switch node := schema.(type) {
	case plainSchema:
		return len(node)
	case *schemas.OrderedMap:
		return node.Len()
	}
	return -1
}

// appendUnique appends each value not already in list, keeping first-seen order.
func appendUnique(list []string, values ...string) []string {
	for _, value := range values {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}

// jsonSchemaToPython converts a JSON Schema type definition to a Python type string.
func jsonSchemaToPython(prop jsonSchema) string {
	// Allowed values take precedence over the type, so the model sees them.
	if values, ok := literalValues(prop); ok {
		return "Literal[" + strings.Join(values, ", ") + "]"
	}

	if union, ok := unionToPython(prop); ok {
		return union
	}

	if narrowed, ok := allOfToPython(prop); ok {
		return narrowed
	}

	return typeToPython(prop)
}

// typeToPython renders a schema's own "type"; a list of types is their union, and a missing or
// unknown type is Any.
func typeToPython(prop jsonSchema) string {
	typeField, _ := prop.Get("type")
	switch typeVal := typeField.(type) {
	case string:
		if name := pythonTypeName(typeVal, prop); name != "" {
			return name
		}
	case []interface{}:
		var names []string
		for _, t := range typeVal {
			typeName, _ := t.(string)
			name := pythonTypeName(typeName, prop)
			if name == "" {
				return "Any"
			}
			names = appendUnique(names, name)
		}
		if len(names) > 0 {
			return strings.Join(names, " | ")
		}
	}

	return "Any"
}

// propertyType renders one property's schema. A true schema accepts anything (Any); a false one,
// or a value that is not a schema, is never a valid argument and is left out.
func propertyType(prop interface{}) (string, bool) {
	if accepts, ok := prop.(bool); ok {
		return "Any", accepts
	}
	propSchema, ok := asJSONSchema(prop)
	if !ok {
		return "", false
	}
	return jsonSchemaToPython(propSchema), true
}

// allOfToPython renders a property-level allOf as its narrowest member, since Python has no
// intersection type: the values every fixed-value member allows, else the one type the property
// and its typed members agree on. Members that say nothing about the type are ignored, and false
// means the allOf adds nothing, so the property's own type applies.
func allOfToPython(prop jsonSchema) (string, bool) {
	value, ok := prop.Get("allOf")
	if !ok {
		return "", false
	}
	members, _, matchesNothing := schemaList(value)
	if matchesNothing {
		return "Any", true // no value satisfies every member
	}
	if len(members) == 0 {
		return "", false
	}

	var literals, types []string
	fixed := false
	if own := typeToPython(prop); own != "Any" {
		types = append(types, own)
	}
	for _, member := range members {
		if values, ok := literalValues(member); ok {
			if !fixed {
				literals, fixed = values, true
			} else {
				literals = slices.DeleteFunc(literals, func(v string) bool { return !slices.Contains(values, v) })
			}
			continue
		}
		if rendered := jsonSchemaToPython(member); rendered != "Any" {
			types = appendUnique(types, rendered)
		}
	}

	// Every integer is a number, so number and integer together narrow to int.
	if slices.Contains(types, "int") {
		types = slices.DeleteFunc(types, func(t string) bool { return t == "float" })
	}

	switch {
	case fixed && len(literals) > 0:
		return "Literal[" + strings.Join(literals, ", ") + "]", true
	case fixed:
		return "Any", true // no value satisfies every member
	case len(types) == 1:
		return types[0], true
	case len(types) > 1:
		return "Any", true // types that cannot both hold
	}
	return "", false
}

// pythonTypeName maps one JSON Schema type name to Python, or "" for an unknown name.
func pythonTypeName(typeName string, prop jsonSchema) string {
	switch typeName {
	case "string":
		return "str"
	case "number":
		return "float"
	case "integer":
		return "int"
	case "boolean":
		return "bool"
	case "array":
		itemsType := "Any"
		itemsVal, _ := prop.Get("items")
		if items, ok := asJSONSchema(itemsVal); ok {
			itemsType = jsonSchemaToPython(items)
		}
		return fmt.Sprintf("list[%s]", itemsType)
	case "object":
		return "dict"
	case "null":
		return "None"
	}
	return ""
}

// pythonLiteral renders a JSON value as a Python literal Literal[...] can hold: a quoted string,
// a bare number, True/False or None. Objects and lists cannot be Literal members.
func pythonLiteral(value interface{}) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "None", true
	case string:
		return strconv.Quote(v), true
	case bool:
		if v {
			return "True", true
		}
		return "False", true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case json.Number:
		return v.String(), true
	case int, int64, int32, uint, uint64, uint32:
		return fmt.Sprint(v), true
	}
	return "", false
}
