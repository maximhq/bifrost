//go:build !tinygo && !wasm

package quickjs

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// crossLanguageHint answers a script that looks like Python or Starlark (from before a switch).
const crossLanguageHint = "This code looks like Python or Starlark, but executeToolCode runs JavaScript now: read the .d.ts files again and write the code in JavaScript."

var (
	notDefinedPattern  = regexp.MustCompile(`ReferenceError: ([A-Za-z_$][A-Za-z0-9_$]*) is not defined`)
	notFunctionPattern = regexp.MustCompile(`TypeError: ([^ ]+) is not a function`)
	// framePattern matches the first script position of an error, in a named frame or not.
	framePattern = regexp.MustCompile(`at (?:[^()\n]* \()?code\.js:(\d+):(\d+)`)
	// pythonPattern matches lines only Python or Starlark would write, in code alone (codeOnly).
	// Its import is Python's, never JavaScript's, which the engine refuses with its own hint.
	pythonPattern = regexp.MustCompile(`(?m)^\s*(def |elif |for [A-Za-z_][A-Za-z0-9_, ]* in .*:\s*$|if .*:\s*$|fail\(|import [A-Za-z_][\w.]*(\s+as\s+\w+)?(\s*,\s*[A-Za-z_][\w.]*(\s+as\s+\w+)?)*\s*$|from \S+ import )|(?:\bis(?:\s+not)?|[=!]=)\s*(?:True|False|None)\b|(?:^|[=(,\[;]|\b(?:return|and|or|not|in))\s*(?:True|False|None)(?:\s*[^\s:\w]|\s*$)|hasattr\(|json\.decode\(|\.get\("[^"]*", |\[[^\]]* for [A-Za-z_]\w* in |\.[A-Za-z_]\w*\([A-Za-z_]\w*=[^=>]`)
	// starlarkResultPattern matches Starlark's result assignment, unless result is declared.
	starlarkResultPattern = regexp.MustCompile(`(?m)^\s*result = `)
	resultDeclaredPattern = regexp.MustCompile(`\b(let|const|var)\s+result\b`)
	// jsImportSplitPattern matches a JavaScript import whose from clause starts on the next line.
	jsImportSplitPattern = regexp.MustCompile(`(?m)^(\s*import\s+[^\n;]*?)\s*\n\s*(from\s*["'])`)
	throwToken           = tokenPattern("throw")
	// regexLiteralPattern matches a regex literal where an operand starts, whose body is no code.
	regexLiteralPattern = regexp.MustCompile(`(^|[=(,:\[!&|?{};<>+\-*%~^]|\breturn|\btypeof)\s*/(?:\\.|\[(?:\\.|[^\]\\\n])*\]|[^/\\\n\[])+/[a-z]*`)
)

// hintsFor returns hints for a failed run from its message and source, or a general one.
func hintsFor(message, source string, servers []string) []string {
	hints := []string{}
	if looksLikePython(source) {
		hints = append(hints, crossLanguageHint)
	}
	// The engine's own limits and timeouts carry no script frame; a script's own error does.
	framed := framePattern.MatchString(message)
	switch {
	case strings.Contains(message, "never settles"):
		hints = append(hints, "Await only tool calls and promises the script settles itself: there are no timers, so a promise nothing resolves never settles.")
	case !framed && strings.Contains(message, "step limit"):
		hints = append(hints, "The script computed for longer than max_steps allows (about one second per million steps): look for an endless or very long loop, and do less work in one run.")
	case !framed && strings.Contains(message, "limit"):
		hints = append(hints, "The run hit a code mode limit: call fewer tools, print and return less, or work on smaller pieces.")
	case !framed && strings.Contains(message, "timed out"):
		hints = append(hints, "The run is time-limited: avoid long loops and call fewer tools in one run.")
	case strings.Contains(message, "outside the script body"):
		hints = append(hints, "Call tools from the code itself, not from a getter, toJSON method or Proxy that converting a value runs.")
	case thrownByScript(message, source):
		hints = append(hints, "The script threw this error itself; the message above is the reason it gave.")
	case strings.Contains(message, "object argument, e.g. "):
		hints = append(hints, "Pass the parameters as one object: server.tool({param: value}).")
	case notDefinedPattern.MatchString(message):
		name := notDefinedPattern.FindStringSubmatch(message)[1]
		hints = append(hints, fmt.Sprintf("%s is not defined. Each executeToolCode call runs in a fresh scope: nothing persists between calls.", name))
		// The reply lists the servers; only a name used as a server gets them here too.
		if len(servers) > 0 && !slices.Contains(servers, name) && usedAsReceiver(source, name) {
			hints = append(hints, "The servers in this run are: "+strings.Join(servers, ", ")+". Call a tool as server.tool({param: value}).")
		}
	case notFunctionPattern.MatchString(message):
		hints = append(hints, notFunctionHint(message, source, servers))
	case strings.Contains(message, "Cannot read propert") || strings.Contains(message, "of undefined") || strings.Contains(message, "of null"):
		hints = append(hints, undefinedReadHint(message, source))
	case strings.Contains(message, "has no module loader"), strings.Contains(message, `after "import"`):
		// The engine refuses import() and an import statement itself.
		hints = append(hints, "There are no modules: every tool is already bound as server.tool, and the standard built-ins are globals.")
	case strings.HasPrefix(message, "SyntaxError"):
		hints = append(hints, "The code is the body of a function: statements, then return. Check brackets, braces and quotes.")
	default:
		hints = append(hints, "Check the error message above for details.", "Use: const result = server.tool({param: \"value\"}); then read result.key.")
	}
	return hints
}

// tokenPattern matches the identifier token as a whole token, in code read through codeOnly.
func tokenPattern(token string) *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^\w$])` + regexp.QuoteMeta(token) + `(?:[^\w$]|$)`)
}

// looksLikePython reports whether source's code holds what only Python or Starlark would write.
func looksLikePython(source string) bool {
	code := regexLiteralPattern.ReplaceAllString(jsImportSplitPattern.ReplaceAllString(codeOnly(source), "$1 $2"), `$1 ""`)
	return pythonPattern.MatchString(code) || (starlarkResultPattern.MatchString(code) && !resultDeclaredPattern.MatchString(code))
}

// stringMethodHint lists the String methods a script reaches for in place of Python's.
const stringMethodHint = "JavaScript strings have no %s method: use padStart, padEnd, trim, startsWith, endsWith, toLowerCase, toUpperCase, split, indexOf, includes or replace."

// builtinMembers names what the built-ins a script most often misnames offer.
var builtinMembers = map[string]string{
	"JSON":   "JSON has no %s: read JSON text with JSON.parse(text) and write it with JSON.stringify(value).",
	"Math":   "Math has no %s: check the spelling, as in Math.floor, Math.round, Math.max, Math.min or Math.abs.",
	"Object": "Object has no %s: use Object.keys, Object.values, Object.entries or Object.assign.",
	"Array":  "Array has no %s: use Array.isArray or Array.from.",
	"Number": "Number has no %s: use Number(text), Number.parseFloat or Number.isInteger.",
	"String": "String has no %s: use String(value) to convert a value.",
}

// objectMethods are the methods a script calls on a value it took for an object or a map.
var objectMethods = []string{"get", "items", "keys", "values", "entries", "has"}

// pythonStringMethods are Python string methods JavaScript strings lack.
var pythonStringMethods = []string{"ljust", "rjust", "center", "zfill", "strip", "lstrip", "rstrip", "startswith", "endswith",
	"lower", "upper", "title", "capitalize", "find", "rfind", "isdigit", "isalpha", "isalnum", "isspace", "splitlines",
	"format", "count", "join", "encode", "decode", "partition", "removeprefix", "removesuffix"}

// notFunctionHint answers "undefined is not a function", which names nothing, from the call at
// the error's position (receiver.name(...)): a tool a server lacks, a built-in's missing function,
// a Python string method, an object method on a string result, or a name to check.
func notFunctionHint(message, source string, servers []string) string {
	receiver, name, onLiteral := calledMember(message, source)
	if name == "" {
		return "That is not a function: check the tool's exact name with readToolFile."
	}
	if server := serverOf(receiver, servers); server != "" {
		return fmt.Sprintf("%s has no tool %s. readToolFile lists the exact tool names of %s.", receiver, name, server)
	}
	if template, ok := builtinMembers[receiver]; ok {
		return fmt.Sprintf(template, name)
	}
	if onLiteral || slices.Contains(pythonStringMethods, name) {
		return fmt.Sprintf(stringMethodHint, name)
	}
	if slices.Contains(objectMethods, name) {
		return fmt.Sprintf("%s has no %s method. A tool result that is a string holding JSON is parsed first: const data = JSON.parse(%s); then read data.key.", receiver, name, receiver)
	}
	return fmt.Sprintf("%s.%s is not a function: check the name; readToolFile lists a server's exact tool names.", receiver, name)
}

// calledMember reads, at the error's first script position, receiver.name(...) or
// receiver["name"](...): onLiteral when the receiver is a string literal, no name when the
// position points at no such call or a name or receiver runs past 64 bytes.
func calledMember(message, source string) (receiver, name string, onLiteral bool) {
	position := framePattern.FindStringSubmatch(message)
	if position == nil {
		return "", "", false
	}
	lineNumber, err1 := strconv.Atoi(position[1])
	column, err2 := strconv.Atoi(position[2])
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	line := nthLine(source, lineNumber)
	at := column - 1
	if at <= 0 || at >= len(line) {
		return "", "", false
	}
	var access int // where the member access starts: its '.', or its '['
	switch {
	case line[at-1] == '.':
		end := at
		for end < len(line) && end-at < 64 && isIdentifierByte(line[end]) {
			end++
		}
		if end == at || (end < len(line) && isIdentifierByte(line[end])) {
			return "", "", false
		}
		name, access = line[at:end], at-1
		if access > 0 && line[access-1] == '?' {
			access--
		}
	case line[at] == '(' && line[at-1] == ']':
		open := openBracket(line, at-1)
		if open < 0 {
			return "", "", false
		}
		literal := line[open+1 : at-1]
		if len(literal) < 2 || (literal[0] != '"' && literal[0] != '\'') || literal[len(literal)-1] != literal[0] {
			return "", "", false
		}
		if name, access = literal[1:len(literal)-1], open; len(name) > 64 {
			return "", "", false
		}
	default:
		return "", "", false
	}
	if access > 0 && (line[access-1] == '"' || line[access-1] == '\'' || line[access-1] == '`') {
		return "the string", name, true
	}
	from := access
	for from > 0 && access-from < 64 {
		c := line[from-1]
		if c == ']' {
			open := openBracket(line, from-1)
			if open < 0 {
				break
			}
			from = open
			continue
		}
		if !isIdentifierByte(c) && c != '.' {
			break
		}
		from--
	}
	if access-from > 64 || (access-from == 64 && from > 0 && (isIdentifierByte(line[from-1]) || line[from-1] == '.' || line[from-1] == ']')) {
		return "", "", false // the receiver runs past its bound
	}
	receiver = strings.Trim(line[from:access], ".")
	if receiver == "" {
		receiver = "the value"
	}
	return receiver, name, false
}

// serverPattern matches a server read through the servers object.
var serverPattern = regexp.MustCompile(`^servers(?:\.([A-Za-z_$][A-Za-z0-9_$]*)|\[["']([^"']+)["']\])$`)

// serverOf returns the server of this run a receiver expression names, or empty.
func serverOf(receiver string, servers []string) string {
	if slices.Contains(servers, receiver) {
		return receiver
	}
	if match := serverPattern.FindStringSubmatch(receiver); match != nil {
		name := match[1] + match[2]
		if slices.Contains(servers, name) {
			return name
		}
	}
	return ""
}

// undefinedReadHint names the expression that was undefined or null (d.x in d.x.y), read at the
// error's position, and the object whose keys to list, as Starlark names the missing key.
func undefinedReadHint(message, source string) string {
	receiver, name, _ := calledMember(message, source)
	if name == "" || receiver == "the value" {
		return "A value was undefined or null: check a tool result's shape with typeof, Array.isArray or Object.keys before reading it."
	}
	parent := memberParent(receiver)
	if parent == receiver {
		return fmt.Sprintf("%s is undefined or null, so its %s cannot be read: check %s first, or read it as %s?.%s.", receiver, name, receiver, receiver, name)
	}
	return fmt.Sprintf("%s is undefined or null, so its %s cannot be read: the key may be missing. List the keys %s has with Object.keys(%s), or read it as %s?.%s.", receiver, name, parent, parent, receiver, name)
}

// memberParent returns receiver before its last member access outside quotes and brackets (r of r["a.b"] and r[k.a]).
func memberParent(receiver string) string {
	last, depth := -1, 0
	var quote byte
	for i := 0; i < len(receiver); i++ {
		switch c := receiver[i]; {
		case quote != 0 && c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '[':
			if depth == 0 && i > 0 {
				last = i
			}
			depth++
		case c == ']':
			depth--
		case c == '.' && i > 0 && depth == 0:
			last = i
		}
	}
	if last > 0 {
		return receiver[:last]
	}
	return receiver
}

// nthLine returns line n of source, counted from 1; empty when there is none.
func nthLine(source string, n int) string {
	if lines := strings.SplitN(source, "\n", n+1); n >= 1 && n <= len(lines) {
		return lines[n-1]
	}
	return ""
}

// usedAsReceiver reports whether source's code reads a member of name (name., name?. or name[, spaces allowed).
func usedAsReceiver(source, name string) bool {
	return regexp.MustCompile(`(?:^|[^\w$.])` + regexp.QuoteMeta(name) + `\s*(?:\?\.|\.|\[)`).MatchString(codeOnly(source))
}

// thrownByScript reports whether a throw statement of the script raised the error itself.
func thrownByScript(message, source string) bool {
	position := framePattern.FindStringSubmatch(message)
	if position == nil {
		return false
	}
	lineNumber, err := strconv.Atoi(position[1])
	if err != nil {
		return false
	}
	// A read past undefined inside the throw statement is the engine's error, not the throw's.
	_, member, _ := calledMember(message, source)
	return member == "" && throwToken.MatchString(codeOnly(nthLine(source, lineNumber)))
}

// openBracket returns the '[' that the ']' at close matches, skipping quoted text; -1 when none.
func openBracket(line string, close int) int {
	depth, quote := 0, byte(0)
	for i := close; i >= 0; i-- {
		switch c := line[i]; {
		case quote != 0:
			if c == quote && (i == 0 || line[i-1] != '\\') {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == ']':
			depth++
		case c == '[':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}
