//go:build !tinygo && !wasm

package mcp

// The code mode catalogue: the names and purposes of the code mode servers a caller can reach,
// told to the model up front. Code mode keeps every upstream tool out of the tool list, so
// without it the model learns that grafana or zoom exists only by calling listToolFiles, which
// it has no reason to do until a user tells it to look there. The catalogue carries no tool
// schemas: one line per server, appended to the listToolFiles description, and a names-only
// pointer in the server instructions.
//
// Both are built from the caller's CallerDiscovery, so a server the caller cannot reach is never
// named. Output is sorted and depends only on the servers, their descriptions and (for a server
// with no description) its tool names, so it is byte-stable across requests and does not churn
// the prompt cache.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	// codeModeCatalogueMaxServers bounds the catalogue and the pointer; the rest are counted, and
	// listToolFiles still lists them all.
	codeModeCatalogueMaxServers = 30
	// codeModeCatalogueSampleTools is how many tool names stand in for a missing description.
	codeModeCatalogueSampleTools = 5
)

// codeModeServer is one catalogue entry: a code mode client the caller can reach, with the tools
// it sees on it, sorted by name. Only model-visible tools count: code mode cannot call an app-only one.
type codeModeServer struct {
	name        string
	description string
	tools       []schemas.ChatTool
}

// listsCodeModeCatalogue reports whether a listing on ctx is for one caller. The gateway's own
// install and sync listings (WithAllTools, WithGatewayTools) are shared by every caller, so a
// catalogue built there would name servers to callers that cannot reach them.
func listsCodeModeCatalogue(ctx context.Context) bool {
	listing, _ := ctx.Value(schemas.BifrostContextKeyMCPToolListing).(string)
	return listing != listAllTools && listing != listGatewayTools
}

// codeModeCatalogue renders the block appended to the listToolFiles description, "" for no servers.
// servers must be sorted by name.
func codeModeCatalogue(servers []codeModeServer) string {
	if len(servers) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(64 * len(servers))
	b.WriteString("\n\nServers available through code mode:")
	for i, server := range servers {
		if i == codeModeCatalogueMaxServers {
			fmt.Fprintf(&b, "\n- ...and %d more; listToolFiles lists every server.", len(servers)-i)
			break
		}
		b.WriteString("\n- ")
		b.WriteString(server.name)
		if description := catalogueDescription(server.description); description != "" {
			b.WriteString(": ")
			b.WriteString(description)
			continue
		}
		// No description: the tool names say what the server does. They are the callable names
		// listToolFiles shows, which also keeps an upstream's name from starting a line of its own.
		count := modelVisibleTools(server.tools)
		if count == 1 {
			b.WriteString(" (1 tool: ")
		} else {
			fmt.Fprintf(&b, " (%d tools: ", count)
		}
		written := 0
		names := callableNames(server)
		for _, tool := range server.tools {
			if !tool.MCP.ModelVisible() {
				continue
			}
			if written == codeModeCatalogueSampleTools {
				b.WriteString(", ...")
				break
			}
			if written > 0 {
				b.WriteString(", ")
			}
			b.WriteString(names[tool.Function.Name])
			written++
		}
		b.WriteString(")")
	}
	return b.String()
}

const (
	// codeModePointerPrefix opens the pointer line; the server names follow it.
	codeModePointerPrefix = "MCP servers available through code mode: "
	// codeModePointerUsage follows the names. It says what the names are and how their tools are
	// reached, because a model that reads a bare list of names may call a server as if it were a tool.
	codeModePointerUsage = " Each one is a server: find its tools with listToolFiles and readToolFile, then call them from executeToolCode as <server>.<tool>(...)."
)

// codeModePointer renders the one line the server instructions carry about code mode servers,
// "" for none. names must be sorted.
func codeModePointer(names []string) string {
	if len(names) == 0 {
		return ""
	}
	listed := names
	if len(listed) > codeModeCatalogueMaxServers {
		listed = listed[:codeModeCatalogueMaxServers]
	}
	pointer := codeModePointerPrefix + strings.Join(listed, ", ")
	if more := len(names) - len(listed); more > 0 {
		pointer += fmt.Sprintf(", and %d more", more)
	}
	return pointer + "." + codeModePointerUsage
}

// codeModeCallHint is the tool result for a call to a name the request never offered, when the
// name points at code mode: a code mode tool in the wrong case (ListToolFiles), a code mode server
// called as a tool (tavily, tavily.search, tavily-search), or one of a server's tools called
// directly (tavily_search). servers are the code mode servers the caller reaches. It returns "" for
// any other name, which the agent loop hands back to the client as before.
//
// Without it the loop has no tool to run for the call and ends the turn with the call unexecuted,
// so the user gets no answer; with it the model learns how to reach what it was looking for.
//
// example writes the call to a server's tool in the code mode language; nil writes it in
// Starlark (defaultCodeModeCallExample).
func codeModeCallHint(name string, servers []codeModeServer, example func(server, tool string) string) string {
	if len(servers) == 0 {
		return "" // not a code mode request
	}
	for _, tool := range []string{ToolTypeListToolFiles, ToolTypeReadToolFile, ToolTypeGetToolDocs, ToolTypeExecuteToolCode} {
		if name != tool && strings.EqualFold(name, tool) {
			return fmt.Sprintf("There is no tool named %s. The code mode tool with that name is %s: call %s instead.", name, tool, tool)
		}
	}
	for _, server := range servers {
		tool, ok := serverOfCall(name, server)
		if !ok {
			continue
		}
		if tool == "" {
			tool = firstModelVisibleTool(server)
		}
		if example == nil {
			example = defaultCodeModeCallExample
		}
		return fmt.Sprintf("%s is an MCP server available through code mode, so it is not called as a tool. "+
			"Find its tools with listToolFiles and readToolFile, then call one from executeToolCode, for example: %s",
			server.name, example(server.name, tool))
	}
	return ""
}

// defaultCodeModeCallExample writes a call to a server's tool in Starlark, the language of a
// CodeMode that does not implement CodeModeCallExampler.
func defaultCodeModeCallExample(server, tool string) string {
	return "result = " + server + "." + tool + "(...)"
}

// serverOfCall reports whether name points at server: the server's own name, the server name
// followed by ".", "-" or "/" and a tool, or one of the server's tools by its code mode name. It
// returns the server's tool that was named, "" when the name points at the server but at none of
// its tools. Matching ignores case, as a model's spelling of a name it read in prose often does.
func serverOfCall(name string, server codeModeServer) (string, bool) {
	if strings.EqualFold(name, server.name) {
		return "", true
	}
	if len(name) > len(server.name)+1 && strings.EqualFold(name[:len(server.name)], server.name) && strings.ContainsRune(".-/", rune(name[len(server.name)])) {
		return toolOfServer(name[len(server.name)+1:], server), true
	}
	if tool := toolOfServer(name, server); tool != "" {
		return tool, true
	}
	return "", false
}

// toolOfServer returns the callable name of server's tool called name; "" when it has none. A raw
// tool name wins, so crm-get-user names get_user_2 when crm also has get_user; then an identifier
// executeToolCode binds (a callable name, an exact raw identifier or a hyphen alias such as
// Get_User for Get-User), so the hint names the tool that spelling runs; then the name normalized,
// then either ignoring case, as a model's spelling of a name it read in prose often is.
func toolOfServer(name string, server codeModeServer) string {
	names, bindings := CodeModeToolNames(server.name, modelVisibleRawNames(server))
	for raw, callable := range names {
		if StripClientPrefix(raw, server.name) == name {
			return callable
		}
	}
	if raw, bound := bindings[name]; bound {
		return names[raw]
	}
	parsed := parseToolName(name)
	if raw, bound := bindings[parsed]; bound {
		return names[raw]
	}
	var folded string
	for _, tool := range server.tools {
		if callable, ok := names[tool.Function.Name]; ok && (strings.EqualFold(name, callable) || strings.EqualFold(parsed, callable)) {
			if folded == "" || callable < folded {
				folded = callable
			}
		}
	}
	return folded
}

// codeModeServersFor lists the code mode servers the caller on ctx reaches, sorted by name, the
// same set the catalogue names.
func codeModeServersFor(ctx context.Context, clientManager ClientManager) []codeModeServer {
	var servers []codeModeServer
	for clientName, tools := range clientManager.GetToolPerClient(ctx) {
		client := clientManager.GetClientByName(clientName)
		if client == nil {
			continue
		}
		if _, codeMode := codeModeListing(ctx, client.ExecutionConfig); codeMode && modelVisibleTools(tools) > 0 {
			servers = append(servers, codeModeServer{name: clientName, description: client.ExecutionConfig.Description, tools: tools})
		}
	}
	slices.SortFunc(servers, func(a, b codeModeServer) int { return strings.Compare(a.name, b.name) })
	return servers
}

// firstModelVisibleTool is the first tool code mode can call on server, by its callable name, or
// "tool_name" when there is none to show.
func firstModelVisibleTool(server codeModeServer) string {
	for _, tool := range server.tools {
		if tool.MCP.ModelVisible() {
			return callableNames(server)[tool.Function.Name]
		}
	}
	return "tool_name"
}

// callableNames maps the raw name of each of server's model-visible tools, the tools the sandbox
// binds, to the name code mode calls it by (see CodeModeCallableNames).
func callableNames(server codeModeServer) map[string]string {
	return CodeModeCallableNames(server.name, modelVisibleRawNames(server))
}

// modelVisibleRawNames lists the raw names of server's model-visible tools.
func modelVisibleRawNames(server codeModeServer) []string {
	rawNames := make([]string, 0, len(server.tools))
	for _, tool := range server.tools {
		if tool.MCP.ModelVisible() {
			rawNames = append(rawNames, tool.Function.Name)
		}
	}
	return rawNames
}

// aggregateWithCodeModePointer renders the instruction blocks and the code mode pointer within one
// budget, so max_instructions_total bounds the whole text the model is sent. The pointer is a
// single line that tells the model code mode servers exist: when both do not fit, the blocks give
// way and the pointer stays whole. A pointer longer than the whole budget is cut, like any text.
func aggregateWithCodeModePointer(parts []schemas.MCPServerInstructions, caps InstructionCaps, codeModeClients []string) string {
	pointer := codeModePointer(codeModeClients)
	if pointer == "" {
		return AggregateServerInstructions(parts, caps)
	}
	caps = caps.orDefaults()
	if len(pointer) >= caps.Total {
		cut, _ := truncateInstructions(pointer, caps.Total)
		return cut
	}
	if len(parts) == 0 {
		return pointer
	}
	caps.Total -= len(pointer) + len("\n\n")
	if caps.Total <= 0 {
		return pointer
	}
	blocks := AggregateServerInstructions(parts, caps)
	if blocks == "" {
		return pointer
	}
	return blocks + "\n\n" + pointer
}

// catalogueDescription flattens a description to one bounded line, so text written before the
// write-time check, or set through the Go SDK, cannot start a line of its own and pose as another
// server's entry.
func catalogueDescription(description string) string {
	flat := description
	if !isOneLine(description) {
		flat = strings.Join(strings.Fields(description), " ")
	}
	// Cut on characters, the unit the description is validated in, so a valid one is never cut.
	if utf8.RuneCountInString(flat) <= schemas.MaxMCPClientDescriptionLength {
		return flat
	}
	runes := 0
	for i := range flat {
		if runes == schemas.MaxMCPClientDescriptionLength {
			return flat[:i]
		}
		runes++
	}
	return flat
}

// modelVisibleTools counts the tools a model, and so code mode, may call.
func modelVisibleTools(tools []schemas.ChatTool) int {
	count := 0
	for _, tool := range tools {
		if tool.MCP.ModelVisible() {
			count++
		}
	}
	return count
}

// isOneLine reports whether s is already what catalogueDescription makes of it: no whitespace but
// single inner spaces. Descriptions are checked on write, so this is the common case and costs no
// allocation.
func isOneLine(s string) bool {
	for i, r := range s {
		if !unicode.IsSpace(r) {
			continue
		}
		if r != ' ' || i == 0 || i == len(s)-1 || s[i+1] == ' ' {
			return false
		}
	}
	return true
}

// withCatalogue returns tool with catalogue appended to its description. The function is copied,
// so the tool GetTools handed out is left as it was.
func withCatalogue(tool schemas.ChatTool, catalogue string) schemas.ChatTool {
	function := *tool.Function
	description := catalogue
	if function.Description != nil {
		description = *function.Description + catalogue
	}
	function.Description = &description
	tool.Function = &function
	tool.InvalidateSerialized() // a cached encoding would still carry the old description
	return tool
}
