//go:build !tinygo && !wasm

package starlark

import (
	"fmt"
	"github.com/maximhq/bifrost/core/schemas"
	"strings"
)

// commentLineBreaks turns every line break a description may hold into a space.
var commentLineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\u2028", " ", "\u2029", " ")

// oneCommentLine keeps a server's description inside the one-line # comment it is written in: a
// line break within the text becomes a space. Trailing whitespace is kept as written, so a
// description ending in a newline still leaves only a blank line after its signature.
func oneCommentLine(desc string) string {
	text := strings.TrimRight(desc, " \t\r\n")
	return commentLineBreaks.Replace(text) + desc[len(text):]
}

// docstringQuotes escapes a triple quote, so a server's text cannot close the docstring it is in.
var docstringQuotes = strings.NewReplacer(`"""`, `\"\"\"`)

// generateCompactSignatures generates compact Python function signatures for tools.
// names maps each raw tool name to its callable name (see callableChatToolNames).
// jsonModuleAvailable says whether the sandbox's json module is reachable (see generateTypeDefinitions).
func generateCompactSignatures(clientName string, tools []schemas.ChatTool, names map[string]string, isToolLevel bool, instructions string, jsonModuleAvailable bool) string {
	var sb strings.Builder

	// Minimal header
	docsToolName := "tool_name"
	if isToolLevel && len(tools) == 1 && tools[0].Function != nil {
		docsToolName = names[tools[0].Function.Name]
		sb.WriteString(fmt.Sprintf("# %s.%s tool\n", clientName, docsToolName))
	} else {
		sb.WriteString(fmt.Sprintf("# %s server tools\n", clientName))
	}
	sb.WriteString(fmt.Sprintf("# Usage: %s.tool_name(param=value)\n", clientName))
	sb.WriteString("# The def names below are the exact callable names to use in executeToolCode.\n")
	sb.WriteString("# Read this file before executeToolCode to confirm parameters and return shape.\n")
	sb.WriteString("# Results: the decoded JSON when the server sends JSON (a dict or list, or a number, bool or None), otherwise a str.\n")
	if jsonModuleAvailable {
		sb.WriteString("# json.decode(s) parses a str that holds JSON; plain text raises.\n")
	}
	sb.WriteString("# A call that fails returns an error value: check hasattr(r, \"error\"); r.error holds the message, and fail(r.error) stops the run.\n")
	sb.WriteString(fmt.Sprintf("# For detailed docs: use getToolDocs(server=\"%s\", tool=\"%s\")\n", clientName, docsToolName))
	sb.WriteString("# Note: Descriptions may be truncated. Use getToolDocs for full details.\n")
	if instructions != "" {
		sb.WriteString("#\n")
		sb.WriteString(instructions)
	}
	sb.WriteString("\n")

	for _, tool := range tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}

		toolName := names[tool.Function.Name]

		// Format inline parameters in Python style
		params := formatPythonParams(stubParameters(tool.Function.Parameters))

		// Get description (truncate if too long)
		desc := ""
		if tool.Function.Description != nil && *tool.Function.Description != "" {
			desc = *tool.Function.Description
			// Truncate long descriptions to first sentence or 80 chars
			if idx := strings.Index(desc, ". "); idx > 0 && idx < 80 {
				desc = desc[:idx+1]
			} else if len(desc) > 80 {
				desc = desc[:77] + "..."
			}
		}

		desc = oneCommentLine(desc)

		// Write Python signature: def tool_name(param: type, param: type = None) -> dict:  # description
		if desc != "" {
			sb.WriteString(fmt.Sprintf("def %s(%s) -> dict:  # %s\n", toolName, params, desc))
		} else {
			sb.WriteString(fmt.Sprintf("def %s(%s) -> dict\n", toolName, params))
		}
	}

	return sb.String()
}

// generateTypeDefinitions generates Python documentation with docstrings from ChatTool schemas.
// jsonModuleAvailable says whether the sandbox's json module is reachable, so the docs only point at
// json.decode when a script can call it.
// names maps each raw tool name to its callable name (see callableChatToolNames).
func generateTypeDefinitions(clientName string, tools []schemas.ChatTool, names map[string]string, isToolLevel bool, instructions string, jsonModuleAvailable bool) string {
	var sb strings.Builder

	// Write comprehensive header
	sb.WriteString("# ============================================================================\n")
	if isToolLevel && len(tools) == 1 && tools[0].Function != nil {
		sb.WriteString(fmt.Sprintf("# Documentation for %s.%s tool\n", clientName, names[tools[0].Function.Name]))
	} else {
		sb.WriteString(fmt.Sprintf("# Documentation for %s MCP server\n", clientName))
	}
	sb.WriteString("# ============================================================================\n")
	sb.WriteString("#\n")
	if isToolLevel && len(tools) == 1 {
		sb.WriteString("# This file contains Python documentation for a specific tool on this MCP server.\n")
	} else {
		sb.WriteString("# This file contains Python documentation for all tools available on this MCP server.\n")
	}
	sb.WriteString("#\n")
	sb.WriteString("# USAGE INSTRUCTIONS:\n")
	sb.WriteString(fmt.Sprintf("# Call tools using: result = %s.tool_name(param=value)\n", clientName))
	sb.WriteString("# No async/await needed - calls are synchronous.\n")
	sb.WriteString("#\n")
	sb.WriteString("# CRITICAL - HANDLING RESPONSES:\n")
	sb.WriteString("# A tool returns the decoded JSON when the server sends JSON: a dict or list,\n")
	sb.WriteString("# or a number, bool or None. Any other text arrives as a str.\n")
	sb.WriteString("# 1. Check the shape, not the whole value: print(type(r)), and print(sorted(r.keys())) for a dict.\n")
	sb.WriteString("#    Printing a whole response puts all of it into your context.\n")
	sb.WriteString("# 2. dict: r[\"key\"] or r.get(\"key\", default), never r.key. list: r[0].\n")
	if jsonModuleAvailable {
		sb.WriteString("# 3. str holding JSON, often a field: data = json.decode(r[\"body\"]); plain text raises.\n")
	}
	sb.WriteString("#\n")
	sb.WriteString("# FAILED CALLS:\n")
	sb.WriteString("# A call that fails returns an error value, not a result: hasattr(r, \"error\") is True and\n")
	sb.WriteString("# r.error holds the message. Call fail(r.error) to stop the run, or skip it and carry on.\n")
	sb.WriteString("#\n")
	sb.WriteString("# Common errors: key \"x\" not in dict, dict has no .x field or method, string index\n")
	sb.WriteString("# Fix: check type(r) first, then index the shape you actually got\n")
	if instructions != "" {
		sb.WriteString("#\n")
		sb.WriteString(instructions)
	}
	sb.WriteString("# ============================================================================\n\n")

	// Generate function definitions for each tool
	for _, tool := range tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}

		originalToolName := tool.Function.Name
		toolName := names[originalToolName]
		description := ""
		if tool.Function.Description != nil {
			description = *tool.Function.Description
		}

		// Generate function signature
		parameters := stubParameters(tool.Function.Parameters)
		params := formatPythonParams(parameters)
		sb.WriteString(fmt.Sprintf("def %s(%s) -> dict:\n", toolName, params))

		// Generate docstring
		sb.WriteString("    \"\"\"\n")
		if description != "" {
			sb.WriteString(fmt.Sprintf("    %s\n", docstringQuotes.Replace(description)))
			sb.WriteString("\n")
		}

		// Args section
		if parameters != nil && parameters.Properties != nil {
			props := parameters.Properties
			required := make(map[string]bool)
			if parameters.Required != nil {
				for _, req := range parameters.Required {
					required[req] = true
				}
			}

			if props.Len() > 0 {
				sb.WriteString("    Args:\n")

				// Sort properties for consistent output
				propNames := make([]string, 0, props.Len())
				props.Range(func(name string, _ interface{}) bool {
					propNames = append(propNames, name)
					return true
				})
				for i := 0; i < len(propNames)-1; i++ {
					for j := i + 1; j < len(propNames); j++ {
						if propNames[i] > propNames[j] {
							propNames[i], propNames[j] = propNames[j], propNames[i]
						}
					}
				}

				for _, propName := range propNames {
					prop, _ := props.Get(propName)
					pyType, ok := propertyType(prop)
					if !ok {
						continue
					}
					propDesc := fmt.Sprintf("%s parameter", propName)
					if propSchema, ok := asJSONSchema(prop); ok {
						descVal, _ := propSchema.Get("description")
						if desc, ok := descVal.(string); ok && desc != "" {
							propDesc = desc
						}
					}

					requiredNote := ""
					if required[propName] {
						requiredNote = " (required)"
					} else {
						requiredNote = " (optional)"
					}

					sb.WriteString(fmt.Sprintf("        %s (%s): %s%s\n", propName, pyType, docstringQuotes.Replace(propDesc), requiredNote))
				}
				sb.WriteString("\n")
			}
		}

		// Returns section
		sb.WriteString("    Returns:\n")
		sb.WriteString("        The decoded JSON (usually a dict or list; a number, bool or None for a\n")
		sb.WriteString("        bare value), or a str when the server's text is not JSON.\n")
		sb.WriteString("        Check type(result) before indexing it.\n")
		sb.WriteString("\n")

		// Example section
		sb.WriteString("    Example:\n")
		sb.WriteString(fmt.Sprintf("        result = %s.%s(%s)\n", clientName, toolName, getExampleParams(parameters)))
		sb.WriteString("        print(type(result))  # check the shape before indexing it\n")
		sb.WriteString("        value = result.get(\"key\") if type(result) == \"dict\" else result\n")
		sb.WriteString("    \"\"\"\n")
		sb.WriteString("    ...\n\n")
	}

	return sb.String()
}

// getExampleParams generates example parameter usage for a function.
func getExampleParams(params *schemas.ToolFunctionParameters) string {
	if params == nil || params.Properties == nil || params.Properties.Len() == 0 {
		return ""
	}

	required := make(map[string]bool)
	if params.Required != nil {
		for _, req := range params.Required {
			required[req] = true
		}
	}

	keys := params.Properties.Keys()

	// Get first required param as example
	for _, name := range keys {
		if required[name] {
			return fmt.Sprintf("%s=\"...\"", name)
		}
	}

	// If no required, get first param
	if len(keys) > 0 {
		return fmt.Sprintf("%s=\"...\"", keys[0])
	}

	return ""
}
