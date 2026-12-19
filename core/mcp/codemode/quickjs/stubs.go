//go:build !tinygo && !wasm

package quickjs

import (
	"fmt"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// TypeScript stubs describe a server's tools as declarations a model reads: one object argument
// typed from the tool's JSON Schema, and an unknown result. Every name, literal and description
// is escaped, so nothing a server publishes can end a comment, a string or a declaration.

// maxSummaryLength bounds a compact signature's description.
const maxSummaryLength = 80

// serverExpression is how a script reaches a server: its name, or servers["<name>"] when the
// name cannot be a global.
func serverExpression(server string) string {
	if canBeGlobal(server) {
		return server
	}
	return "servers[" + tsString(server) + "]"
}

// toolSignature is one tool as a method declaration.
func toolSignature(name string, tool schemas.ChatTool) string {
	args := tsType(parametersSchema(tool.Function.Parameters), 0)
	if args == "unknown" || args == "never" {
		args = "{ [key: string]: unknown }"
	}
	return name + "(args: " + args + "): unknown;"
}

// summary is a description cut to its first sentence or a short prefix, as a comment.
func summary(description string) string {
	if i := strings.Index(description, ". "); i > 0 && i < maxSummaryLength {
		description = description[:i+1]
	} else if len(description) > maxSummaryLength {
		cut := maxSummaryLength - 3
		for cut > 0 && (description[cut]&0xC0) == 0x80 {
			cut--
		}
		description = description[:cut] + "..."
	}
	return comment(description)
}

// declarationHead opens the declaration of stub's server.
func declarationHead(server string) string {
	if canBeGlobal(server) {
		return "declare const " + server + ": {\n"
	}
	return "// " + comment(server) + " is reached as " + serverExpression(server) + ".\ndeclare const servers: {\n" + "  " + tsString(server) + ": {\n"
}

// declarationTail closes declarationHead.
func declarationTail(server string) string {
	if canBeGlobal(server) {
		return "};\n"
	}
	return "  };\n};\n"
}

// signatures renders the compact stub readToolFile returns.
func signatures(stub codemode.Stub) string {
	server := serverExpression(stub.Server)
	var sb strings.Builder
	docsTool := "tool_name"
	if stub.ToolLevel && len(stub.Tools) == 1 && stub.Tools[0].Function != nil {
		docsTool = stub.Names[stub.Tools[0].Function.Name]
		fmt.Fprintf(&sb, "// %s.%s tool\n", comment(server), docsTool)
	} else {
		fmt.Fprintf(&sb, "// %s server tools\n", comment(server))
	}
	fmt.Fprintf(&sb, "// Usage: const r = %s.tool_name({param: value});\n", comment(server))
	sb.WriteString("// The method names below are the exact callable names to use in executeToolCode.\n")
	sb.WriteString("// Each tool takes one object argument and returns the parsed JSON the server sends (an object, array,\n")
	sb.WriteString("// number, boolean or null), otherwise a string.\n")
	sb.WriteString("// A string holding JSON, often a field, is parsed with JSON.parse(r.body); plain text throws.\n")
	sb.WriteString("// A tool that reports an error throws an Error whose message says why: use try/catch to handle it.\n")
	sb.WriteString("// A call that cannot complete (a lost connection, the tool's timeout) ends the run.\n")
	fmt.Fprintf(&sb, "// For detailed docs: getToolDocs with server %s and tool %s.\n", tsString(stub.Server), tsString(docsTool))
	sb.WriteString("// Note: descriptions may be truncated. Use getToolDocs for full details.\n")
	if stub.Instructions != "" {
		sb.WriteString("//\n")
		sb.WriteString(commentedInstructions(stub.Instructions))
	}
	sb.WriteString("\n")
	sb.WriteString(declarationHead(stub.Server))
	indent := declarationIndent(stub.Server)
	for _, tool := range stub.Tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}
		sb.WriteString(indent)
		sb.WriteString(toolSignature(stub.Names[tool.Function.Name], tool))
		if tool.Function.Description != nil && *tool.Function.Description != "" {
			sb.WriteString(" // ")
			sb.WriteString(summary(*tool.Function.Description))
		}
		sb.WriteString("\n")
	}
	sb.WriteString(declarationTail(stub.Server))
	return sb.String()
}

// declarationIndent is the indent of a member of declarationHead.
func declarationIndent(server string) string {
	if canBeGlobal(server) {
		return "  "
	}
	return "    "
}

// docs renders the full documentation getToolDocs returns: every description whole, and each
// parameter with its type, whether it is required and what it means.
func docs(stub codemode.Stub) string {
	server := serverExpression(stub.Server)
	var sb strings.Builder
	sb.WriteString("// ============================================================================\n")
	if stub.ToolLevel && len(stub.Tools) == 1 && stub.Tools[0].Function != nil {
		fmt.Fprintf(&sb, "// Documentation for %s.%s tool\n", comment(server), stub.Names[stub.Tools[0].Function.Name])
	} else {
		fmt.Fprintf(&sb, "// Documentation for %s MCP server\n", comment(server))
	}
	sb.WriteString("// ============================================================================\n")
	sb.WriteString("//\n")
	sb.WriteString("// USAGE:\n")
	fmt.Fprintf(&sb, "// const result = %s.tool_name({param: value});\n", comment(server))
	sb.WriteString("// await is optional: calls run one at a time. Each tool takes one object argument, or none.\n")
	sb.WriteString("//\n")
	sb.WriteString("// HANDLING RESULTS:\n")
	sb.WriteString("// A tool returns the parsed JSON when the server sends JSON: an object or array,\n")
	sb.WriteString("// or a number, boolean or null. Any other text arrives as a string.\n")
	sb.WriteString("// 1. Check the shape, not the whole value: typeof r, Array.isArray(r), Object.keys(r).\n")
	sb.WriteString("//    Printing a whole result puts all of it into your context.\n")
	sb.WriteString("// 2. A string holding JSON, often a field: JSON.parse(r.body); plain text throws.\n")
	sb.WriteString("//\n")
	sb.WriteString("// FAILED CALLS:\n")
	sb.WriteString("// A tool that reports an error throws an Error whose message says why. Catch it with\n")
	sb.WriteString("// try/catch to carry on, or let it end the run. A call that cannot complete (a lost\n")
	sb.WriteString("// connection, the tool's timeout) ends the run and cannot be caught.\n")
	if stub.Instructions != "" {
		sb.WriteString("//\n")
		sb.WriteString(commentedInstructions(stub.Instructions))
	}
	sb.WriteString("// ============================================================================\n\n")
	sb.WriteString(declarationHead(stub.Server))
	indent := declarationIndent(stub.Server)
	for _, tool := range stub.Tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}
		name := stub.Names[tool.Function.Name]
		sb.WriteString(indent + "/**\n")
		if tool.Function.Description != nil && *tool.Function.Description != "" {
			sb.WriteString(indent + " * " + comment(*tool.Function.Description) + "\n")
			sb.WriteString(indent + " *\n")
		}
		params := docParameters(tool.Function.Parameters)
		writeParamDocs(&sb, indent, parametersSchema(params))
		sb.WriteString(indent + " * @returns The parsed JSON (usually an object or array; a number, boolean or null for a\n")
		sb.WriteString(indent + " *   bare value), or a string when the server's text is not JSON. Check its type before using it.\n")
		sb.WriteString(indent + " * @example\n")
		fmt.Fprintf(&sb, "%s * const result = %s.%s(%s);\n", indent, comment(server), name, exampleArgs(params))
		sb.WriteString(indent + " */\n")
		sb.WriteString(indent + toolSignature(name, tool) + "\n")
	}
	sb.WriteString(declarationTail(stub.Server))
	return sb.String()
}

// docParameters are the parameters getToolDocs lists: a root-level oneOf, anyOf or allOf is
// flattened into one list of properties, as the Starlark stubs show them, since a @param list
// cannot branch; when it is too complex to flatten, the root's own properties are listed. The
// signature keeps the composition.
func docParameters(params *schemas.ToolFunctionParameters) *schemas.ToolFunctionParameters {
	flat, err := schemas.FlattenRootComposition(params)
	if err != nil {
		return params
	}
	return flat
}

// writeParamDocs documents each top-level property of a parameters schema, leaving out a
// property no value may take.
func writeParamDocs(sb *strings.Builder, indent string, params interface{}) {
	node, ok := asSchema(params)
	if !ok {
		return
	}
	props, ok := node.get("properties")
	if !ok {
		return
	}
	properties, ok := asSchema(props)
	if !ok {
		return
	}
	required := map[string]bool{}
	for _, name := range node.list("required") {
		if s, ok := name.(string); ok {
			required[s] = true
		}
	}
	for _, name := range properties.keys() {
		prop, _ := properties.get(name)
		if excluded(prop) {
			continue
		}
		description := name + " parameter"
		if schema, ok := asSchema(prop); ok {
			if text, ok := schema.get("description"); ok {
				if s, ok := text.(string); ok && s != "" {
					description = s
				}
			}
		}
		need := "optional"
		if required[name] {
			need = "required"
		}
		fmt.Fprintf(sb, "%s * @param args.%s (%s, %s) %s\n", indent, comment(tsKey(name)), comment(tsType(prop, 1)), need, comment(description))
	}
}

// exampleArgs is an example argument: the first required parameter, else the first one, never one
// no value may take.
func exampleArgs(params *schemas.ToolFunctionParameters) string {
	if params == nil || params.Properties == nil || params.Properties.Len() == 0 {
		return "{}"
	}
	name := ""
	for _, key := range params.Properties.Keys() {
		if prop, _ := params.Properties.Get(key); excluded(prop) {
			continue
		}
		if name == "" {
			name = key
		}
		if slices.Contains(params.Required, key) {
			name = key
			break
		}
	}
	if name == "" {
		return "{}"
	}
	return "{" + comment(tsKey(name)) + ": ...}"
}

// commentedInstructions keeps a server's instructions block, already commented line by line with
// "//", inside comments when JavaScript reads it: U+2028 and U+2029 end a line there too, so each
// one starts a new commented line.
func commentedInstructions(block string) string {
	return strings.NewReplacer("\u2028", "\n// ", "\u2029", "\n// ").Replace(block)
}
