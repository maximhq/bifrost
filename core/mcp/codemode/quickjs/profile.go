//go:build !tinygo && !wasm

package quickjs

import (
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// profile is how JavaScript presents itself to the model: TypeScript declarations, JavaScript
// examples and the texts of the four code mode tools.
var profile = &codemode.Profile{
	StubExtension:   ".d.ts",
	SourceExtension: ".ts",
	FenceLanguage:   "typescript",
	CommentPrefix:   "//",
	Texts:           toolTexts,
	Signatures:      signatures,
	Docs:            docs,
	CallExample: func(server, tool string) string {
		return "const result = " + serverExpression(server) + "." + tool + "({...})"
	},
	NoDataDetail: "no console.log output and no return value",
	NoDataHints: []string{
		"Add console.log() calls throughout your code to see what happens at each step",
		"Return the final value to get it back: return computedValue",
		"Check that your tool calls are actually executing and returning data",
	},
}

// Engine returns the JavaScript code mode engine.
func Engine() codemode.Engine { return engine{} }

// Profile returns the JavaScript profile.
func (engine) Profile() *codemode.Profile { return profile }

// Tool descriptions: purpose and trigger first, then what comes back and the next step. The
// catalogue of the caller's code mode servers is appended per request (see codeModeCatalogue in core/mcp).
const (
	listToolFilesTrigger = "Those tools are not in your tool list, so call this first whenever a request may need an external system or service you have no direct tool for, " +
		"and before telling the user something is unavailable. "
	readToolFileUsage = "The method names are the exact names to call in executeToolCode as <server>.<tool>({param: value}). " +
		"Omit startLine and endLine to get the whole file, and once you have it do not read it again. " +
		"If a signature is not enough to call a tool, use getToolDocs; otherwise go to executeToolCode."
	executeToolCodeDescription = "Code mode, step 4 of 4. Runs JavaScript in a sandbox as the body of an async function, where each code mode server is a global object: " +
		"const r = github.create_issue({title: \"Bug\"}). Use only the tool and parameter names you read with readToolFile. " +
		"Every call starts in a fresh scope; nothing carries over between calls. " +
		"Return a value with return; console.log() and print() output is returned too. " +
		"RULES: " +
		"1. A tool takes one object argument, or none, and returns its parsed result. The code is an async function body: await on a call is optional, calls run one at a time (Promise.all too), and there are no timers. " +
		"2. A tool that reports an error throws an Error: catch it with try/catch, read e.message, and decide whether to carry on. A call that cannot complete (lost connection, the tool's timeout, a refusal), a limit, the deadline or a cancellation ends the run uncaught. " +
		"3. No imports, require, eval, network or file access; use MCP tools. " +
		"4. A server whose name is not a valid identifier is reached as servers[\"name\"]. " +
		"5. Values cross as JSON: functions and undefined are dropped, dates become strings and a BigInt becomes its decimal string. " +
		"6. The run is time-limited, and max_steps bounds its computation: about one second per million steps, not counting waits on tools. Avoid long loops. " +
		"AVAILABLE: the standard built-ins (Object, Array, String, Number, Math, JSON, Date, RegExp, Map, Set and the like), console.log and print. " +
		"If the code fails, fix it and run again. Before rerunning code that already called tools, check what those calls changed so you do not repeat a write."
	executeToolCodeCode = "JavaScript function body to run. Example:\nconst issues = github.list_issues({state: \"open\"});\nreturn issues.map((i) => i.title);"
)

// toolTexts returns the JavaScript tool descriptions at level.
func toolTexts(level schemas.CodeModeBindingLevel) codemode.ToolTexts {
	if level == schemas.CodeModeBindingLevelServer {
		return codemode.ToolTexts{
			ListToolFiles: "Code mode, step 1 of 4. Lists the connected MCP servers whose tools are reachable only through code mode. " + listToolFilesTrigger +
				"Returns one file per server: servers/<server>.d.ts. Next: readToolFile on the server you need.",
			ReadToolFile: "Code mode, step 2 of 4. Returns the TypeScript declarations of every tool on one server, each with a short description, " +
				"plus any usage rules the server publishes. Read a server's file before writing code for it. " + readToolFileUsage,
			ReadToolFileFileName: "Path exactly as listToolFiles lists it, e.g. servers/github.d.ts.",
			ExecuteToolCode:      executeToolCodeDescription,
			ExecuteToolCodeCode:  executeToolCodeCode,
		}
	}
	return codemode.ToolTexts{
		ListToolFiles: "Code mode, step 1 of 4. Lists the tools of the connected MCP servers that are reachable only through code mode. " + listToolFilesTrigger +
			"Returns one file per tool: servers/<server>/<tool>.d.ts, where <tool> is the exact name to call. Next: readToolFile on the tool you need.",
		ReadToolFile: "Code mode, step 2 of 4. Returns the TypeScript declaration of one tool with a short description, " +
			"plus any usage rules its server publishes. Read a tool's file before writing code that calls it. " + readToolFileUsage,
		ReadToolFileFileName: "Path exactly as listToolFiles lists it, e.g. servers/github/create_issue.d.ts.",
		ExecuteToolCode:      executeToolCodeDescription,
		ExecuteToolCodeCode:  executeToolCodeCode,
	}
}
