package mcptests

import (
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// scriptFor returns a test's script in language: the Starlark source as written, or its
// JavaScript translation from javaScriptTwinOf. A Starlark script with no translation fails the
// test, so a JavaScript run never runs Starlark in place of its twin.
func scriptFor(t *testing.T, language schemas.CodeModeLanguage, starlark string) string {
	t.Helper()
	if language != schemas.CodeModeLanguageJavaScript {
		return starlark
	}
	js, ok := "", false
	for source, translation := range javaScriptTwinOf {
		if normalizeScript(source) == normalizeScript(starlark) {
			js, ok = translation, true
			break
		}
	}
	if !ok {
		t.Fatalf("no JavaScript translation for this script; add one to javaScriptTwinOf:\n%s", starlark)
	}
	return js
}

// normalizeScript drops trailing spaces from each line of a script and the blank lines around
// it, so a translation is found for the script whatever whitespace its test wrote around it.
func normalizeScript(script string) string {
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// createCodeCallIn is CreateExecuteToolCodeCall with the script in language (see scriptFor).
func createCodeCallIn(t *testing.T, language schemas.CodeModeLanguage, callID, starlark string) schemas.ChatAssistantMessageToolCall {
	t.Helper()
	return CreateExecuteToolCodeCall(callID, scriptFor(t, language, starlark))
}

// javaScriptTwinOf maps each Starlark script the remote-transport tests run to the JavaScript
// script that does the same, for their JavaScript runs.
var javaScriptTwinOf = map[string]string{
	`result = {"iteration": 3}`:                          `return {iteration: 3}`,
	`result = {"iteration": 4}`:                          `return {iteration: 4}`,
	"mcpserver.echo(message='iter 3')\nresult = 'done3'": "mcpserver.echo({message: \"iter 3\"})\nreturn \"done3\"",
	"result = 'test2'":                                   `return "test2"`,
	"mcpserver.echo(message='iter 2')\nresult = 'done2'": "mcpserver.echo({message: \"iter 2\"})\nreturn \"done2\"",
	"result = 'second iteration'":                        `return "second iteration"`,
	`result = {"iteration": 2}`:                          `return {iteration: 2}`,
	`if hasattr(TemperatureMCPServer, "echo"):
    echo = TemperatureMCPServer.echo(text="test")
    result = {"success": True, "result": echo}
else:
    result = {"success": False, "error": "echo not available"}`: `if (typeof TemperatureMCPServer.echo === "function") {
  const echo = TemperatureMCPServer.echo({text: "test"})
  return {success: true, result: echo}
}
return {success: false, error: "echo not available"}`,
	`a = bifrostInternal.echo(message="one")
b = bifrostInternal.echo(message="two")
result = [a, b]`: `const a = bifrostInternal.echo({message: "one"})
const b = bifrostInternal.echo({message: "two"})
return [a, b]`,
	`result = bifrostInternal.echo(message="should fail")`: `return bifrostInternal.echo({message: "should fail"})`,
	`def main():
    if hasattr(bifrostInternal, "echo"):
        r = bifrostInternal.echo(message="blocked")
        return {"success": True, "result": r}
    else:
        return {"success": False, "error": "echo not available"}
result = main()`: `if (typeof bifrostInternal.echo === "function") {
  const r = bifrostInternal.echo({message: "blocked"})
  return {success: true, result: r}
}
return {success: false, error: "echo not available"}`,
	`if hasattr(bifrostInternal, "echo"):
    r = bifrostInternal.echo(message="test")
    result = {"success": True, "result": r}
else:
    result = {"success": False, "error": "echo not available"}`: `if (typeof bifrostInternal.echo === "function") {
  const r = bifrostInternal.echo({message: "test"})
  return {success: true, result: r}
}
return {success: false, error: "echo not available"}`,
	`# First call
echo1 = bifrostInternal.echo(message="step 1")

# Process result
processed = "Processed: " + str(echo1)

# Second call using processed result
echo2 = bifrostInternal.echo(message=processed)

# Third call
calc = bifrostInternal.calculator(operation="add", x=5, y=3)

result = {
    "step1": echo1,
    "step2": echo2,
    "step3": calc
}`: `// First call
const echo1 = bifrostInternal.echo({message: "step 1"})
// Process result
const processed = "Processed: " + JSON.stringify(echo1)
// Second call using processed result
const echo2 = bifrostInternal.echo({message: processed})
// Third call
const calc = bifrostInternal.calculator({operation: "add", x: 5, y: 3})
return {step1: echo1, step2: echo2, step3: calc}`,
	`mcpserver.add(a='five', b=2)
result = 'done'`: `mcpserver.add({a: "five", b: 2})
return "done"`,
	`# Code mode clients don't expose their tools to other clients
def main():
    if "codemode2" in dir() and hasattr(codemode2, "executeToolCode"):
        return codemode2.executeToolCode(code="result = 42")
    else:
        return {"error": "codemode2 not accessible", "expected": "Code mode tools not accessible"}
result = main()`: `// Code mode clients don't expose their tools to other clients
if (typeof codemode2 !== "undefined" && typeof codemode2.executeToolCode === "function") {
  return codemode2.executeToolCode({code: "return 42"})
}
return {error: "codemode2 not accessible", expected: "Code mode tools not accessible"}`,
	`result1 = bifrostInternal.echo(message="from HTTP")
result2 = bifrostInternal.echo(message="from SSE")
result = {
    "http": result1,
    "sse": result2
}`: `const result1 = bifrostInternal.echo({message: "from HTTP"})
const result2 = bifrostInternal.echo({message: "from SSE"})
return {http: result1, sse: result2}`,
	`
# Check what methods are available on the server object in Starlark
# Use dir() to list attributes and filter for callable methods
methods = [attr for attr in dir(TestCodeModeServer) if not attr.startswith("_")]
result = {
    "serverMethods": methods,
    "methodCount": len(methods),
    "hasTools": len(methods) > 0
}`: `// Check what methods are available on the server object
const methods = Object.keys(TestCodeModeServer).filter((attr) => !attr.startsWith("_"))
return {serverMethods: methods, methodCount: methods.length, hasTools: methods.length > 0}`,
	`
# Check if TestCodeModeServer exists and has methods
# TestCodeModeServer is the code mode client and should be bound
server_methods = dir(TestCodeModeServer)
servers = ["TestCodeModeServer"]

result = {
    "availableServers": servers,
    "serverMethodCount": len(server_methods),
    "hasTestCodeModeServer": len(server_methods) > 0
}`: `// TestCodeModeServer is the code mode client and should be bound
const serverMethods = Object.keys(TestCodeModeServer)
const servers = ["TestCodeModeServer"]
return {availableServers: servers, serverMethodCount: serverMethods.length, hasTestCodeModeServer: serverMethods.length > 0}`,
	`fail('intentional error')`: `throw new Error("intentional error")`,
	`def loop():
    while True:
        pass
    return 'timeout'
result = loop()`: `for (;;) {}`,
	`server_methods = dir(TestCodeModeServer)
result = {"completed": True, "servers": ["TestCodeModeServer"], "methodCount": len(server_methods)}`: `const serverMethods = Object.keys(TestCodeModeServer)
return {completed: true, servers: ["TestCodeModeServer"], methodCount: serverMethods.length}`,
	`result = 'test1'`: `return "test1"`,
	`mcpserver.echo(message='iter 1')
result = 'done1'`: `mcpserver.echo({message: "iter 1"})
return "done1"`,
	`echoResult = bifrostInternal.echo(message="Testing MCP call")
print("Echo result:", echoResult)
result = {
    "echo": echoResult,
    "success": True
}`: `const echoResult = bifrostInternal.echo({message: "Testing MCP call"})
console.log("Echo result:", echoResult)
return {echo: echoResult, success: true}`,
	`result = mcpserver.echo(message='test')`: `return mcpserver.echo({message: "test"})`,
	`result = mcpserver.add(a=5, b=3)`:        `return mcpserver.add({a: 5, b: 3})`,
	`r = TestCodeModeServer.echo(message="golang")
result = type(r)`: `const r = TestCodeModeServer.echo({message: "golang"})
return typeof r`,
	`result = 'final result'`: `return "final result"`,
	`def main():
    if hasattr(httpserver, "echo"):
        return httpserver.echo(message="test")
    return "Error: httpserver not defined or echo not available"
result = main()`: `if (typeof httpserver !== "undefined" && typeof httpserver.echo === "function") {
  return httpserver.echo({message: "test"})
}
return "Error: httpserver not defined or echo not available"`,
	`result = 'step 1'`: `return "step 1"`,
	`mcpserver.echo(message='test')
result = 'done'`: `mcpserver.echo({message: "test"})
return "done"`,
	`result = 'code result'`: `return "code result"`,
	`
# Call 1: Get temperature
temp = TemperatureMCPServer.get_temperature(location="London")

# Call 2: Transform the response to uppercase
transformed = GoTestServer.string_transform(input=str(temp), operation="uppercase")

# Call 3: Hash the result
hashed = GoTestServer.hash(input=str(transformed), algorithm="sha256")

result = {
    "original": temp,
    "transformed": transformed,
    "hashed": hashed,
    "chain_length": 3
}`: `// Call 1: Get temperature
const temp = TemperatureMCPServer.get_temperature({location: "London"})
// Call 2: Transform the response to uppercase
const transformed = GoTestServer.string_transform({input: JSON.stringify(temp), operation: "uppercase"})
// Call 3: Hash the result
const hashed = GoTestServer.hash({input: JSON.stringify(transformed), algorithm: "sha256"})
return {original: temp, transformed: transformed, hashed: hashed, chain_length: 3}`,
	`result = TemperatureMCPServer.get_temperature(location="Tokyo")`: `return TemperatureMCPServer.get_temperature({location: "Tokyo"})`,
	`
temp = TemperatureMCPServer.get_temperature(location="Tokyo")
uuid = GoTestServer.uuid_generate()
echo = bifrostInternal.echo(message="multi-server")

result = {
    "temperature": temp,
    "uuid": uuid,
    "echo": echo,
    "servers_used": 3
}`: `const temp = TemperatureMCPServer.get_temperature({location: "Tokyo"})
const uuid = GoTestServer.uuid_generate({})
const echo = bifrostInternal.echo({message: "multi-server"})
return {temperature: temp, uuid: uuid, echo: echo, servers_used: 3}`,
	`
def main():
    has_echo = hasattr(TemperatureMCPServer, "echo")
    if has_echo:
        r = TemperatureMCPServer.echo(text="should fail")
        return {"success": True, "unexpected": r}
    else:
        return {"success": False, "error": "echo not available", "expected": True}
result = main()`: `if (typeof TemperatureMCPServer.echo === "function") {
  const r = TemperatureMCPServer.echo({text: "should fail"})
  return {success: true, unexpected: r}
}
return {success: false, error: "echo not available", expected: true}`,
	`r = bifrostInternal.calculator(operation="divide", x=100, y=4)
result = {"result": r, "format": "chat"}`: `const r = bifrostInternal.calculator({operation: "divide", x: 100, y: 4})
return {result: r, format: "chat"}`,
	`a = bifrostInternal.slow()
b = bifrostInternal.slow()
result = [a, b]`: `const a = bifrostInternal.slow({})
const b = bifrostInternal.slow({})
return [a, b]`,
	`
def main():
    results = {}

    if hasattr(TemperatureMCPServer, "get_temperature"):
        results["temp"] = TemperatureMCPServer.get_temperature(location="Dubai")
    else:
        results["temp"] = {"error": "get_temperature not available"}

    # GoTestServer should not be available (client filtered out)
    # When filtered, the server object won't exist at all, so we report it as unavailable
    results["gotest"] = {"error": "GoTestServer not available"}

    return results

result = main()`: `const results = {}
if (typeof TemperatureMCPServer.get_temperature === "function") {
  results.temp = TemperatureMCPServer.get_temperature({location: "Dubai"})
} else {
  results.temp = {error: "get_temperature not available"}
}
// GoTestServer should not be available (client filtered out)
results.gotest = typeof GoTestServer === "undefined" ? {error: "GoTestServer not available"} : {error: "GoTestServer is bound"}
return results`,
	`result = {"value": 42}`: `return {value: 42}`,
	`
def main():
    results = {
        "allowed_temp": None,
        "blocked_echo": None,
        "allowed_uuid": None,
        "blocked_inprocess": None
    }

    # Should succeed - get_temperature is allowed
    if hasattr(TemperatureMCPServer, "get_temperature"):
        results["allowed_temp"] = TemperatureMCPServer.get_temperature(location="Tokyo")
    else:
        results["allowed_temp"] = {"error": "get_temperature not available"}

    # Should fail - echo is not in ToolsToExecute
    if hasattr(TemperatureMCPServer, "echo"):
        results["blocked_echo"] = TemperatureMCPServer.echo(text="test")
    else:
        results["blocked_echo"] = {"error": "echo not available"}

    # Should succeed - all GoTestServer tools allowed
    if hasattr(GoTestServer, "uuid_generate"):
        results["allowed_uuid"] = GoTestServer.uuid_generate()
    else:
        results["allowed_uuid"] = {"error": "uuid_generate not available"}

    # Should fail - InProcess has no tools allowed (server won't exist at all)
    # We try to access it and catch the error, or check if it has the echo method
    results["blocked_inprocess"] = {"error": "echo not available"}

    return results

result = main()`: `const results = {allowed_temp: null, blocked_echo: null, allowed_uuid: null, blocked_inprocess: null}
// Should succeed - get_temperature is allowed
results.allowed_temp = typeof TemperatureMCPServer.get_temperature === "function"
  ? TemperatureMCPServer.get_temperature({location: "Tokyo"}) : {error: "get_temperature not available"}
// Should fail - echo is not in ToolsToExecute
results.blocked_echo = typeof TemperatureMCPServer.echo === "function"
  ? TemperatureMCPServer.echo({text: "test"}) : {error: "echo not available"}
// Should succeed - all GoTestServer tools allowed
results.allowed_uuid = typeof GoTestServer.uuid_generate === "function"
  ? GoTestServer.uuid_generate({}) : {error: "uuid_generate not available"}
// Should fail - InProcess has no tools allowed (server won't exist at all)
results.blocked_inprocess = typeof bifrostInternal === "undefined" ? {error: "echo not available"} : {error: "bifrostInternal is bound"}
return results`,
	`r = TestCodeModeServer.calculator(operation="subtract", x=50, y=8)
result = {"result": r, "format": "responses"}`: `const r = TestCodeModeServer.calculator({operation: "subtract", x: 50, y: 8})
return {result: r, format: "responses"}`,
	`result = TemperatureMCPServer.echo(text="context override")`:     `return TemperatureMCPServer.echo({text: "context override"})`,
	`result = TemperatureMCPServer.get_temperature(location="Seoul")`: `return TemperatureMCPServer.get_temperature({location: "Seoul"})`,
	`r1 = bifrostInternal.echo(message="parallel1")
r2 = bifrostInternal.echo(message="parallel2")
r3 = bifrostInternal.calculator(operation="add", x=10, y=20)

result = {
    "echo1": r1,
    "echo2": r2,
    "calc": r3
}`: `const r1 = bifrostInternal.echo({message: "parallel1"})
const r2 = bifrostInternal.echo({message: "parallel2"})
const r3 = bifrostInternal.calculator({operation: "add", x: 10, y: 20})
return {echo1: r1, echo2: r2, calc: r3}`,
	`result = TemperatureMCPServer.get_temperature(location="London")`: `return TemperatureMCPServer.get_temperature({location: "London"})`,
	`result = bifrostInternal.nonexistent_tool(param="value")`:         `return bifrostInternal.nonexistent_tool({param: "value"})`,
	`r = bifrostInternal.throw_error(error_message="intentional error")
result = {"failed": hasattr(r, "error"), "message": r.error if hasattr(r, "error") else r}`: `try {
  const r = bifrostInternal.throw_error({error_message: "intentional error"})
  return {failed: false, message: r}
} catch (e) {
  return {failed: true, message: e.message}
}`,
	`r = bifrostInternal.throw_error(error_message="intentional error")
if hasattr(r, "error"):
    fail(r.error)
result = r`: `return bifrostInternal.throw_error({error_message: "intentional error"})`,
	`results = []

results.append(bifrostInternal.echo(message="first"))
results.append(bifrostInternal.echo(message="second"))
results.append(bifrostInternal.echo(message="third"))

result = results`: `const results = []
results.push(bifrostInternal.echo({message: "first"}))
results.push(bifrostInternal.echo({message: "second"}))
results.push(bifrostInternal.echo({message: "third"}))
return results`,
	`result = bifrostInternal.echo(message="promise test")`:               `return await bifrostInternal.echo({message: "promise test"})`,
	`result = bifrostInternal.calculator(operation="multiply", x=6, y=7)`: `return bifrostInternal.calculator({operation: "multiply", x: 6, y: 7})`,
	`result = TemperatureMCPServer.get_temperature(location="Dubai")`:     `return TemperatureMCPServer.get_temperature({location: "Dubai"})`,
	`
def main():
    results = []

    # Test temperature (CodeMode) - should succeed
    if hasattr(TemperatureMCPServer, "get_temperature"):
        r = TemperatureMCPServer.get_temperature(location="Paris")
        results.append({"server": "temperature", "success": True, "result": r})
    else:
        results.append({"server": "temperature", "success": False, "error": "get_temperature not available"})

    # Test edge (CodeMode) - should succeed
    if hasattr(EdgeCaseServer, "return_unicode"):
        r = EdgeCaseServer.return_unicode(type="emoji")
        results.append({"server": "edge", "success": True, "result": r})
    else:
        results.append({"server": "edge", "success": False, "error": "return_unicode not available"})

    # Test gotest (Non-CodeMode) - should fail (won't be bound)
    results.append({"server": "gotest", "success": False, "error": "GoTestServer not available"})

    # Test parallel (Non-CodeMode) - should fail (won't be bound)
    results.append({"server": "parallel", "success": False, "error": "ParallelTestServer not available"})

    return results

result = main()`: `const results = []
// Test temperature (CodeMode) - should succeed
if (typeof TemperatureMCPServer.get_temperature === "function") {
  results.push({server: "temperature", success: true, result: TemperatureMCPServer.get_temperature({location: "Paris"})})
} else {
  results.push({server: "temperature", success: false, error: "get_temperature not available"})
}
// Test edge (CodeMode) - should succeed
if (typeof EdgeCaseServer.return_unicode === "function") {
  results.push({server: "edge", success: true, result: EdgeCaseServer.return_unicode({type: "emoji"})})
} else {
  results.push({server: "edge", success: false, error: "return_unicode not available"})
}
// Test gotest (Non-CodeMode) - should fail (won't be bound)
results.push({server: "gotest", success: false, error: typeof GoTestServer === "undefined" ? "GoTestServer not available" : "GoTestServer is bound"})
// Test parallel (Non-CodeMode) - should fail (won't be bound)
results.push({server: "parallel", success: false, error: typeof ParallelTestServer === "undefined" ? "ParallelTestServer not available" : "ParallelTestServer is bound"})
return results`,
	`
def main():
    results = {
        "codemode_success": None,
        "noncodemode_fail": None
    }

    # Should succeed - temperature is CodeMode client
    if hasattr(TemperatureMCPServer, "get_temperature"):
        results["codemode_success"] = TemperatureMCPServer.get_temperature(location="Tokyo")
    else:
        results["codemode_success"] = {"error": "get_temperature not available"}

    # Should FAIL - gotest is NOT CodeMode client (won't be bound in environment)
    # We expect it to not exist at all, so we report the expected error
    results["noncodemode_fail"] = {"error": "GoTestServer not available"}

    return results

result = main()`: `const results = {codemode_success: null, noncodemode_fail: null}
// Should succeed - temperature is CodeMode client
results.codemode_success = typeof TemperatureMCPServer.get_temperature === "function"
  ? TemperatureMCPServer.get_temperature({location: "Tokyo"}) : {error: "get_temperature not available"}
// Should FAIL - gotest is NOT CodeMode client (won't be bound in environment)
results.noncodemode_fail = typeof GoTestServer === "undefined" ? {error: "GoTestServer not available"} : {error: "GoTestServer is bound"}
return results`,
	`result = {"iteration": 1}`: `return {iteration: 1}`,
	`if hasattr(TemperatureMCPServer, "echo"):
    echo = TemperatureMCPServer.echo(text="blocked")
    result = {"success": True, "result": echo}
else:
    result = {"success": False, "error": "echo not available"}`: `if (typeof TemperatureMCPServer.echo === "function") {
  const echo = TemperatureMCPServer.echo({text: "blocked"})
  return {success: true, result: echo}
}
return {success: false, error: "echo not available"}`,
	`result = ErrorTestServer.return_error(error_type="validation")`:  `return ErrorTestServer.return_error({error_type: "validation"})`,
	`result = TemperatureMCPServer.get_temperature(location="Paris")`: `return TemperatureMCPServer.get_temperature({location: "Paris"})`,
	`
r1 = TemperatureMCPServer.delay(seconds=1)
r2 = ParallelTestServer.medium_operation()
r3 = ParallelTestServer.fast_operation()
r4 = EdgeCaseServer.return_unicode(type="emoji")

result = {
    "results": [r1, r2, r3, r4],
    "count": 4
}`: `const r1 = TemperatureMCPServer.delay({seconds: 1})
const r2 = ParallelTestServer.medium_operation({})
const r3 = ParallelTestServer.fast_operation({})
const r4 = EdgeCaseServer.return_unicode({type: "emoji"})
return {results: [r1, r2, r3, r4], count: 4}`,
}

// stubFile returns text with each stub file extension in language's: ".pyi" for Starlark, and
// ".d.ts" for JavaScript.
func stubFile(language schemas.CodeModeLanguage, text string) string {
	if language == schemas.CodeModeLanguageJavaScript {
		return strings.ReplaceAll(text, ".pyi", ".d.ts")
	}
	return text
}

// declaresTools reports whether a stub file declares tools the way language's stubs do: a
// Python def for Starlark, and a method taking args for JavaScript.
func declaresTools(language schemas.CodeModeLanguage, content string) bool {
	if language == schemas.CodeModeLanguageJavaScript {
		return strings.Contains(content, "(args:")
	}
	return strings.Contains(content, "def ")
}
