//go:build !tinygo && !wasm

package starlark

import (
	"fmt"
	"slices"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// profile is how Starlark presents itself to the model: Python stubs, Python examples and
// the texts of the four code mode tools.
var profile = &codemode.Profile{
	StubExtension:   ".pyi",
	SourceExtension: ".py",
	FenceLanguage:   "python",
	CommentPrefix:   "#",
	ShadowedGlobals: []string{"json"},
	Texts:           toolTexts,
	Signatures: func(stub codemode.Stub) string {
		return generateCompactSignatures(stub.Server, stub.Tools, stub.Names, stub.ToolLevel, stub.Instructions, jsonModuleAvailable(stub))
	},
	Docs: func(stub codemode.Stub) string {
		return generateTypeDefinitions(stub.Server, stub.Tools, stub.Names, stub.ToolLevel, stub.Instructions, jsonModuleAvailable(stub))
	},
	CallExample: func(server, tool string) string {
		return fmt.Sprintf("result = %s.%s(...)", server, tool)
	},
	NoDataDetail: "no print output and no result variable",
	NoDataHints: []string{
		"Add print() statements throughout your code to debug and see what's happening at each step",
		"Assign the final value to 'result' variable if you want to return it: result = computed_value",
		"Check that your tool calls are actually executing and returning data",
	},
}

// Profile returns the Starlark profile.
func (engine) Profile() *codemode.Profile { return profile }

// jsonModuleAvailable reports whether the sandbox's json module is reachable for stub: a code
// mode server bound as "json" takes its name (see runStarlark).
func jsonModuleAvailable(stub codemode.Stub) bool {
	return !slices.Contains(stub.Hidden, "json")
}

// Tool descriptions: purpose and trigger first, then what comes back and the next step. The
// catalogue of the caller's code mode servers is appended per request (see codeModeCatalogue in core/mcp).
const (
	listToolFilesTrigger = "Those tools are not in your tool list, so call this first whenever a request may need an external system or service you have no direct tool for, " +
		"and before telling the user something is unavailable. "
	readToolFileUsage = "The def names are the exact names to call in executeToolCode as <server>.<tool>(param=value). " +
		"Omit startLine and endLine to get the whole file, and once you have it do not read it again. " +
		"If a signature is not enough to call a tool, use getToolDocs; otherwise go to executeToolCode."
	executeToolCodeDescription = "Code mode, step 4 of 4. Runs Starlark, a subset of Python, in a sandbox where each code mode server is a global object: " +
		"r = github.create_issue(title=\"Bug\"). Use only the tool and parameter names you read with readToolFile. " +
		"Every call starts in a fresh scope; nothing carries over between calls. " +
		"Return a value by assigning it to result; print() output is returned too. " +
		"DIFFERENCES FROM PYTHON: " +
		"1. No try/except/raise. A failed tool call returns an error value: check hasattr(r, \"error\"), read r.error, and call fail(r.error) to stop the run. A timeout or a lost connection still ends the run. " +
		"2. No classes, imports, async/await, f-strings or the is operator. Use dicts and functions, \"%s\" % value formatting, and ==. " +
		"3. No direct network or file access; use MCP tools. " +
		"4. Call tools with keyword arguments, and read results with r[\"key\"], not r.key. Strings work as in Python, including \"\\n\" and triple quotes. " +
		"5. Tool calls are time-limited; avoid long loops. " +
		"AVAILABLE BUILTINS: print, len, range, enumerate, zip, sorted, reversed, min, max, " +
		"int, float, str, bool, list, dict, tuple, set, hasattr, getattr, type, chr, ord, any, all, hash, repr, fail. " +
		"MODULES: json (json.decode(s), json.encode(v)), math (math.floor, math.sqrt and the like); a server named json or math takes that name. " +
		"If the code fails, fix it and run again. Before rerunning code that already called tools, check what those calls changed so you do not repeat a write."
	executeToolCodeCode = "Starlark code to run. Example:\nissues = github.list_issues(state=\"open\")\nresult = [i[\"title\"] for i in issues]"
)

// toolTexts returns the Starlark tool descriptions at level.
func toolTexts(level schemas.CodeModeBindingLevel) codemode.ToolTexts {
	if level == schemas.CodeModeBindingLevelServer {
		return codemode.ToolTexts{
			ListToolFiles: "Code mode, step 1 of 4. Lists the connected MCP servers whose tools are reachable only through code mode. " + listToolFilesTrigger +
				"Returns one file per server: servers/<server>.pyi. Next: readToolFile on the server you need.",
			ReadToolFile: "Code mode, step 2 of 4. Returns the Python signatures of every tool on one server, each with a short description, " +
				"plus any usage rules the server publishes. Read a server's file before writing code for it. " + readToolFileUsage,
			ReadToolFileFileName: "Path exactly as listToolFiles lists it, e.g. servers/github.pyi.",
			ExecuteToolCode:      executeToolCodeDescription,
			ExecuteToolCodeCode:  executeToolCodeCode,
		}
	}
	return codemode.ToolTexts{
		ListToolFiles: "Code mode, step 1 of 4. Lists the tools of the connected MCP servers that are reachable only through code mode. " + listToolFilesTrigger +
			"Returns one file per tool: servers/<server>/<tool>.pyi, where <tool> is the exact name to call. Next: readToolFile on the tool you need.",
		ReadToolFile: "Code mode, step 2 of 4. Returns the Python signature of one tool with a short description, " +
			"plus any usage rules its server publishes. Read a tool's file before writing code that calls it. " + readToolFileUsage,
		ReadToolFileFileName: "Path exactly as listToolFiles lists it, e.g. servers/github/create_issue.pyi.",
		ExecuteToolCode:      executeToolCodeDescription,
		ExecuteToolCodeCode:  executeToolCodeCode,
	}
}
