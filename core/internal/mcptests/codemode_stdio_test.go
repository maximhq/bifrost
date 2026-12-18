package mcptests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/mcpattach"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var initMCPServerPathsOnce sync.Once
var stdioFixtureSemaphore = make(chan struct{}, 2)

// =============================================================================
// SETUP HELPERS FOR CODE MODE WITH STDIO SERVERS
// =============================================================================

// toCamelCase converts kebab-case to camelCase (e.g., "edge-case-server" -> "edgeCaseServer")
func toCamelCase(s string) string {
	parts := strings.Split(s, "-")
	for i := 1; i < len(parts); i++ {
		if len(parts[i]) > 0 {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// stdioCodeModeManager registers the named STDIO MCP servers as code mode clients in language.
func stdioCodeModeManager(t *testing.T, language schemas.CodeModeLanguage, serverNames ...string) *mcp.MCPManager {
	t.Helper()

	stdioFixtureSemaphore <- struct{}{}
	t.Cleanup(func() {
		<-stdioFixtureSemaphore
	})

	// Initialize MCP server paths (guarded against concurrent execution)
	initMCPServerPathsOnce.Do(func() {
		InitMCPServerPaths(t)
	})

	bifrostRoot := GetBifrostRoot(t)
	var clientConfigs []schemas.MCPClientConfig

	for _, serverName := range serverNames {
		var config schemas.MCPClientConfig

		// Use fixture functions for known servers, otherwise set up manually
		switch serverName {
		case "temperature":
			config = GetTemperatureMCPClientConfig(bifrostRoot)
			config.IsCodeModeClient = true
			config.ID = "temperature-client" // Match test expectations
			config.Name = "temperature"      // Use lowercase to match test code
			config.ToolsToAutoExecute = []string{"executeToolCode", "listToolFiles", "readToolFile"}
		case "go-test-server":
			config = GetGoTestServerConfig(bifrostRoot)
			config.ID = "goTestServer-client" // Match test expectations
			config.Name = "goTestServer"      // Use camelCase to match test code
			config.ToolsToAutoExecute = []string{"executeToolCode", "listToolFiles", "readToolFile"}
		case "edge-case-server":
			config = GetEdgeCaseServerConfig(bifrostRoot)
			config.ID = "edgeCaseServer-client" // Match test expectations
			config.Name = "edgeCaseServer"      // Use camelCase to match test code
			config.ToolsToAutoExecute = []string{"executeToolCode", "listToolFiles", "readToolFile"}
		case "error-test-server":
			config = GetErrorTestServerConfig(bifrostRoot)
			config.ID = "errorTestServer-client" // Match test expectations
			config.Name = "errorTestServer"      // Use camelCase to match test code
			config.ToolsToAutoExecute = []string{"executeToolCode", "listToolFiles", "readToolFile"}
		case "parallel-test-server":
			config = GetParallelTestServerConfig(bifrostRoot)
			config.ID = "parallelTestServer-client" // Match test expectations
			config.Name = "parallelTestServer"      // Use camelCase to match test code
			config.ToolsToAutoExecute = []string{"executeToolCode", "listToolFiles", "readToolFile"}
		case "test-tools-server":
			// test-tools-server doesn't have a fixture, set up manually
			examplesRoot := filepath.Join(bifrostRoot, "..", "examples")
			serverPath := filepath.Join(examplesRoot, "mcps", "test-tools-server", "dist", "index.js")

			// Verify server exists
			if _, err := os.Stat(serverPath); err != nil {
				t.Fatalf("test-tools-server not found at %s", serverPath)
			}

			config = schemas.MCPClientConfig{
				ID:             "test-tools-server-client",
				Name:           "testToolsServer", // camelCase to match test code
				ConnectionType: schemas.MCPConnectionTypeSTDIO,
				StdioConfig: &schemas.MCPStdioConfig{
					Command: "node",
					Args:    []string{serverPath},
				},
				IsCodeModeClient:   true,
				ToolsToExecute:     []string{"*"},
				ToolsToAutoExecute: []string{"executeToolCode", "listToolFiles", "readToolFile"},
			}
		default:
			t.Fatalf("Unknown server: %s", serverName)
		}

		clientConfigs = append(clientConfigs, config)
	}

	manager := setupMCPManagerIn(t, language, clientConfigs...)
	requireCodeModeClientsReady(t, manager, clientConfigs)

	return manager
}

// setupCodeModeWithSTDIOServers sets up multiple STDIO MCP servers for code mode testing
// Uses fixture functions for proper server configuration
func setupCodeModeWithSTDIOServers(t *testing.T, language schemas.CodeModeLanguage, serverNames ...string) (*mcp.MCPManager, *bifrost.Bifrost) {
	t.Helper()
	manager := stdioCodeModeManager(t, language, serverNames...)
	bifrost := setupBifrost(t)
	require.NoError(t, mcpattach.Attach(bifrost, manager))
	return manager, bifrost
}

// setupCodeModeWithSTDIOServersLedger is setupCodeModeWithSTDIOServers with a logging plugin on
// the MCP pipeline, whose pre-hook calls are the ledger of nested calls that reached upstream.
func setupCodeModeWithSTDIOServersLedger(t *testing.T, language schemas.CodeModeLanguage, serverNames ...string) (*mcp.MCPManager, *bifrost.Bifrost, *TestLoggingPlugin) {
	t.Helper()
	manager := stdioCodeModeManager(t, language, serverNames...)
	ledger := NewTestLoggingPlugin()
	return manager, attachedBifrost(t, manager, ledger), ledger
}

// nestedCalls returns the tool calls a script made that reached the MCP pipeline: every pre-hook
// call but executeToolCode itself.
func nestedCalls(ledger *TestLoggingPlugin) []string {
	var calls []string
	for _, call := range ledger.GetPreHookCalls() {
		if call.Request == nil || call.Request.ChatAssistantMessageToolCall == nil || call.Request.ChatAssistantMessageToolCall.Function.Name == nil {
			continue
		}
		if name := *call.Request.ChatAssistantMessageToolCall.Function.Name; name != mcp.ToolTypeExecuteToolCode {
			calls = append(calls, name)
		}
	}
	return calls
}

// requireDenied requires a refused run: a Bifrost error, or a reply the protocol flags as an
// error (ChatToolMessage.IsError), holding expectedError when it is set, and no nested call
// that even entered the MCP pipeline, which every call to an upstream passes through first.
func requireDenied(t *testing.T, result *schemas.ChatMessage, bifrostErr *schemas.BifrostError, ledger *TestLoggingPlugin, expectedError string) {
	t.Helper()
	message := ""
	switch {
	case bifrostErr != nil:
		message = bifrostErr.Error.Message
	case result != nil && result.Content != nil && result.Content.ContentStr != nil:
		require.True(t, result.ChatToolMessage != nil && result.ChatToolMessage.IsError != nil && *result.ChatToolMessage.IsError,
			"the denied run's reply must be flagged as an error: %s", *result.Content.ContentStr)
		_, _, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		message = errorMsg
	default:
		t.Fatal("the denied run returned neither an error nor a reply")
	}
	if expectedError != "" {
		assert.Contains(t, strings.ToLower(message), strings.ToLower(expectedError))
	}
	assert.Empty(t, nestedCalls(ledger), "a denied run reached upstream")
}

// requireAllowed requires a run that succeeded: a reply the protocol does not flag as an error,
// holding fromUpstream, a value only the upstream's own answer carries (the script never writes
// it), so the call was dispatched and answered, not refused or short-circuited on the way.
func requireAllowed(t *testing.T, result *schemas.ChatMessage, bifrostErr *schemas.BifrostError, ledger *TestLoggingPlugin, fromUpstream string, alsoFromUpstream []string, wantCalls []string) {
	t.Helper()
	require.NotEmpty(t, fromUpstream, "an allowed case must name what only the upstream answers")
	require.Nil(t, bifrostErr, "execution should succeed")
	require.NotNil(t, result)
	require.NotNil(t, result.Content)
	require.NotNil(t, result.Content.ContentStr)
	require.False(t, result.ChatToolMessage != nil && result.ChatToolMessage.IsError != nil && *result.ChatToolMessage.IsError,
		"an allowed run's reply is flagged as an error: %s", *result.Content.ContentStr)
	assert.Contains(t, *result.Content.ContentStr, fromUpstream, "the upstream's answer must reach the reply")
	for _, more := range alsoFromUpstream {
		assert.Contains(t, *result.Content.ContentStr, more, "each upstream's answer must reach the reply")
	}
	calls := nestedCalls(ledger)
	assert.NotEmpty(t, calls, "an allowed run made no nested call")
	for _, tool := range wantCalls {
		assert.True(t, slices.ContainsFunc(calls, func(call string) bool { return strings.HasSuffix(call, tool) }), "the run must call %s, called %v", tool, calls)
	}
}

func requireCodeModeClientsReady(t *testing.T, manager *mcp.MCPManager, configs []schemas.MCPClientConfig) {
	t.Helper()

	clientsByID := make(map[string]schemas.MCPClientState)
	for _, client := range manager.GetClients() {
		clientsByID[client.ExecutionConfig.ID] = client
	}

	for _, config := range configs {
		client, ok := clientsByID[config.ID]
		if !ok {
			t.Fatalf("MCP client %q (%s) was not registered", config.Name, config.ID)
		}
		if client.State != schemas.MCPConnectionStateHealthy {
			t.Fatalf("MCP client %q (%s) is %s; expected connected", config.Name, config.ID, client.State)
		}
		if !client.ExecutionConfig.IsCodeModeClient {
			t.Fatalf("MCP client %q (%s) is not configured as a code-mode client", config.Name, config.ID)
		}
		if countExecutableTools(clientTools(manager, client.ExecutionConfig.ID), client.ExecutionConfig.ToolsToExecute) == 0 {
			t.Fatalf("MCP client %q (%s) has no executable code-mode tools; state=%s tool_count=%d tools_to_execute=%v", config.Name, config.ID, client.State, len(clientTools(manager, client.ExecutionConfig.ID)), client.ExecutionConfig.ToolsToExecute)
		}
	}
}

func countExecutableTools(tools map[string]schemas.ChatTool, allowList schemas.WhiteList) int {
	if allowList == nil || allowList.IsEmpty() {
		return 0
	}
	if allowList.IsUnrestricted() {
		return len(tools)
	}

	count := 0
	for toolName := range tools {
		if allowList.Contains(toolName) {
			count++
		}
	}
	return count
}

// =============================================================================
// BASIC CODE MODE WITH STDIO TESTS
// =============================================================================

func TestCodeMode_STDIO_SingleServerBasicExecution(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "test-tools-server")
		ctx := createTestContext()

		tests := []struct {
			name           string
			code           Src
			expectedResult interface{}
		}{
			{
				name:           "simple_return",
				code:           Src{Starlark: `result = 42`, JavaScript: `return 42`},
				expectedResult: float64(42),
			},
			{
				name:           "string_return",
				code:           Src{Starlark: `result = "Hello from test-tools-server"`, JavaScript: `return "Hello from test-tools-server"`},
				expectedResult: "Hello from test-tools-server",
			},
			{
				name:           "object_return",
				code:           Src{Starlark: `result = {"status": "success", "value": 123}`, JavaScript: `return {"status": "success", "value": 123}`},
				expectedResult: map[string]interface{}{"status": "success", "value": float64(123)},
			},
			{
				name:           "array_return",
				code:           Src{Starlark: `result = [1, 2, 3, 4, 5]`, JavaScript: `return [1, 2, 3, 4, 5]`},
				expectedResult: []interface{}{float64(1), float64(2), float64(3), float64(4), float64(5)},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				assert.Equal(t, tc.expectedResult, returnValue)
			})
		}
	})
}

func TestCodeMode_STDIO_ToolCallSingleServer(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "test-tools-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "echo_tool",
				code: Src{Starlark: `result = testToolsServer.echo(message="test message")`, JavaScript: `return testToolsServer.echo({message: "test message"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok, "result should be an object")
					assert.Equal(t, "test message", result["message"])
				},
			},
			{
				name: "calculator_add",
				code: Src{Starlark: `result = testToolsServer.calculator(operation="add", x=15, y=27)`, JavaScript: `return testToolsServer.calculator({operation: "add", x: 15, y: 27})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok, "result should be an object")
					assert.Equal(t, float64(42), result["result"])
				},
			},
			{
				name: "calculator_multiply",
				code: Src{Starlark: `result = testToolsServer.calculator(operation="multiply", x=6, y=7)`, JavaScript: `return testToolsServer.calculator({operation: "multiply", x: 6, y: 7})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok, "result should be an object")
					assert.Equal(t, float64(42), result["result"])
				},
			},
			{
				name: "get_weather",
				code: Src{Starlark: `result = testToolsServer.get_weather(location="San Francisco", units="celsius")`, JavaScript: `return testToolsServer.get_weather({location: "San Francisco", units: "celsius"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok, "result should be an object")
					assert.Equal(t, "San Francisco", result["location"])
					assert.Equal(t, "celsius", result["units"])
				},
			},
			{
				name: "sequential_tool_calls",
				code: Src{Starlark: `echo1 = testToolsServer.echo(message="first")
echo2 = testToolsServer.echo(message="second")
result = {"first": echo1, "second": echo2}`, JavaScript: `const echo1 = testToolsServer.echo({message: "first"})
const echo2 = testToolsServer.echo({message: "second"})
return {"first": echo1, "second": echo2}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok, "result should be an object")

					first, ok := result["first"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "first", first["message"])

					second, ok := result["second"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "second", second["message"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// MULTI-SERVER CODE MODE TESTS
// =============================================================================

func TestCodeMode_STDIO_MultipleServers(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "test-tools-server", "temperature")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "call_tool_from_first_server",
				code: Src{Starlark: `result = testToolsServer.echo(message="from test-tools")`, JavaScript: `return testToolsServer.echo({message: "from test-tools"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "from test-tools", result["message"])
				},
			},
			{
				name: "call_tool_from_second_server",
				code: Src{Starlark: `result = temperature.get_temperature(location="Tokyo")`, JavaScript: `return temperature.get_temperature({location: "Tokyo"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					// The temperature server answers with text naming the city.
					str, ok := execResult["result"].(string)
					require.True(t, ok, "want the temperature text, got %#v", execResult["result"])
					assert.Contains(t, str, "Tokyo")
				},
			},
			{
				name: "call_tools_from_both_servers",
				code: Src{Starlark: `echo = testToolsServer.echo(message="hello")
temp = temperature.get_temperature(location="London")
result = {"echo": echo, "temp": temp}`, JavaScript: `const echo = testToolsServer.echo({message: "hello"})
const temp = temperature.get_temperature({location: "London"})
return {"echo": echo, "temp": temp}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)

					echo, ok := result["echo"].(map[string]interface{})
					require.True(t, ok, "want the echo object, got %#v", result["echo"])
					assert.Equal(t, "hello", echo["message"])

					temp, ok := result["temp"].(string)
					require.True(t, ok, "want the temperature text, got %#v", result["temp"])
					assert.Contains(t, temp, "London")
				},
			},
			{
				name: "calculator_from_both_servers",
				code: Src{Starlark: `calc1 = testToolsServer.calculator(operation="add", x=10, y=5)
calc2 = temperature.calculator(operation="multiply", x=3, y=4)
result = {"tools": calc1, "temp": calc2}`, JavaScript: `const calc1 = testToolsServer.calculator({operation: "add", x: 10, y: 5})
const calc2 = temperature.calculator({operation: "multiply", x: 3, y: 4})
return {"tools": calc1, "temp": calc2}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)

					calc1, ok := result["tools"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(15), calc1["result"])

					calc2, ok := result["temp"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(12), calc2["result"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// CONTEXT FILTERING TESTS - SERVER FILTERING
// =============================================================================

func TestCodeMode_STDIO_ServerFiltering(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		manager, bifrost, ledger := setupCodeModeWithSTDIOServersLedger(t, language, "test-tools-server", "temperature")

		tests := []struct {
			name             string
			includeClients   []string
			code             Src
			shouldSucceed    bool
			expectedInResult string
			expectedError    string
			alsoInResult     []string // what each other upstream answers
			calls            []string // tools the run must call
		}{
			{
				name:             "allow_only_test_tools_server",
				includeClients:   []string{"testToolsServer"},
				code:             Src{Starlark: `result = testToolsServer.echo(message="allowed")`, JavaScript: `return testToolsServer.echo({message: "allowed"})`},
				shouldSucceed:    true,
				expectedInResult: "allowed",
			},
			{
				name:           "block_test_tools_server",
				includeClients: []string{"temperature"},
				code:           Src{Starlark: `result = testToolsServer.echo(message="blocked")`, JavaScript: `return testToolsServer.echo({message: "blocked"})`},
				shouldSucceed:  false,
				expectedError:  undefinedName(language, "testToolsServer"),
			},
			{
				name:             "allow_only_temperature_server",
				includeClients:   []string{"temperature"},
				code:             Src{Starlark: `result = temperature.get_temperature(location="Paris")`, JavaScript: `return temperature.get_temperature({location: "Paris"})`},
				shouldSucceed:    true,
				expectedInResult: "Paris",
			},
			{
				name:           "block_temperature_server",
				includeClients: []string{"testToolsServer"},
				code:           Src{Starlark: `result = temperature.get_temperature(location="blocked")`, JavaScript: `return temperature.get_temperature({location: "blocked"})`},
				shouldSucceed:  false,
				expectedError:  undefinedName(language, "temperature"),
			},
			{
				name:           "allow_both_servers",
				includeClients: []string{"testToolsServer", "temperature"},
				code: Src{Starlark: `echo = testToolsServer.echo(message="both")
temp = temperature.get_temperature(location="London")
result = {"echo": echo, "temp": temp}`, JavaScript: `const echo = testToolsServer.echo({message: "both"})
const temp = temperature.get_temperature({location: "London"})
return {"echo": echo, "temp": temp}`},
				shouldSucceed:    true,
				expectedInResult: "both",
				alsoInResult:     []string{"London"},
				calls:            []string{"echo", "get_temperature"},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				// Create context with client filtering
				baseCtx := context.Background()
				baseCtx = context.WithValue(baseCtx, schemas.MCPContextKeyIncludeClients, tc.includeClients)
				ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)

				// Verify filtering is applied at tool listing level
				tools := manager.GetToolPerClient(ctx)
				t.Logf("Available clients after filtering: %d", len(tools))

				ledger.Reset()
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.shouldSucceed {
					requireAllowed(t, result, bifrostErr, ledger, tc.expectedInResult, tc.alsoInResult, tc.calls)
				} else {
					requireDenied(t, result, bifrostErr, ledger, tc.expectedError)
				}
			})
		}
	})
}

// =============================================================================
// CONTEXT FILTERING TESTS - TOOL FILTERING
// =============================================================================

func TestCodeMode_STDIO_ToolFiltering(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		manager, bifrost, ledger := setupCodeModeWithSTDIOServersLedger(t, language, "test-tools-server")

		tests := []struct {
			name             string
			includeTools     []string
			code             Src
			shouldSucceed    bool
			expectedInResult string
			expectedError    string
			alsoInResult     []string // what each other upstream answers
			calls            []string // tools the run must call
		}{
			{
				name:             "allow_only_echo",
				includeTools:     []string{"testToolsServer-echo"},
				code:             Src{Starlark: `result = testToolsServer.echo(message="allowed")`, JavaScript: `return testToolsServer.echo({message: "allowed"})`},
				shouldSucceed:    true,
				expectedInResult: "allowed",
			},
			{
				name:          "block_calculator_allow_echo",
				includeTools:  []string{"testToolsServer-echo"},
				code:          Src{Starlark: `result = testToolsServer.calculator(operation="add", x=1, y=2)`, JavaScript: `return testToolsServer.calculator({operation: "add", x: 1, y: 2})`},
				shouldSucceed: false,
				expectedError: "calculator",
			},
			{
				name:         "wildcard_for_client",
				includeTools: []string{"testToolsServer-*"},
				code: Src{Starlark: `echo = testToolsServer.echo(message="test")
calc = testToolsServer.calculator(operation="add", x=5, y=3)
result = {"echo": echo, "calc": calc}`, JavaScript: `const echo = testToolsServer.echo({message: "test"})
const calc = testToolsServer.calculator({operation: "add", x: 5, y: 3})
return {"echo": echo, "calc": calc}`},
				shouldSucceed:    true,
				expectedInResult: `Return value: {"calc":{"result":8},"echo":{"message":"test"}}`,
				calls:            []string{"echo", "calculator"},
			},
			{
				name:         "allow_multiple_specific_tools",
				includeTools: []string{"testToolsServer-echo", "testToolsServer-calculator"},
				code: Src{Starlark: `echo = testToolsServer.echo(message="multi")
calc = testToolsServer.calculator(operation="multiply", x=6, y=7)
result = {"echo": echo, "calc": calc}`, JavaScript: `const echo = testToolsServer.echo({message: "multi"})
const calc = testToolsServer.calculator({operation: "multiply", x: 6, y: 7})
return {"echo": echo, "calc": calc}`},
				shouldSucceed:    true,
				expectedInResult: `Return value: {"calc":{"result":42},"echo":{"message":"multi"}}`,
				calls:            []string{"echo", "calculator"},
			},
			{
				name:          "block_all_tools_empty_filter",
				includeTools:  []string{},
				code:          Src{Starlark: `result = testToolsServer.echo(message="blocked")`, JavaScript: `return testToolsServer.echo({message: "blocked"})`},
				shouldSucceed: false,
				// Narrowed to no tools, the request reaches no code-mode client, so code mode is refused.
				expectedError: "not permitted (no code mode client available to this request)",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				// Create context with tool filtering
				baseCtx := context.Background()
				baseCtx = context.WithValue(baseCtx, schemas.MCPContextKeyIncludeTools, tc.includeTools)
				ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)

				// Verify filtering is applied
				tools := manager.GetToolPerClient(ctx)
				t.Logf("Available tools after filtering: %v", tools)

				ledger.Reset()
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.shouldSucceed {
					requireAllowed(t, result, bifrostErr, ledger, tc.expectedInResult, tc.alsoInResult, tc.calls)
				} else {
					requireDenied(t, result, bifrostErr, ledger, tc.expectedError)
				}
			})
		}
	})
}

// =============================================================================
// COMBINED FILTERING TESTS
// =============================================================================

func TestCodeMode_STDIO_CombinedFiltering(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost, ledger := setupCodeModeWithSTDIOServersLedger(t, language, "test-tools-server", "temperature")

		tests := []struct {
			name             string
			includeClients   []string
			includeTools     []string
			code             Src
			shouldSucceed    bool
			expectedInResult string
			alsoInResult     []string // what each other upstream answers
			calls            []string // tools the run must call
			deniedBecause    Src      // the refusal a denied run reports, per language
		}{
			{
				name:             "allow_server_and_specific_tool",
				includeClients:   []string{"testToolsServer"},
				includeTools:     []string{"testToolsServer-echo"},
				code:             Src{Starlark: `result = testToolsServer.echo(message="filtered")`, JavaScript: `return testToolsServer.echo({message: "filtered"})`},
				shouldSucceed:    true,
				expectedInResult: "filtered",
			},
			{
				name:           "allow_server_but_block_tool",
				includeClients: []string{"testToolsServer"},
				includeTools:   []string{"testToolsServer-calculator"},
				code:           Src{Starlark: `result = testToolsServer.echo(message="blocked")`, JavaScript: `return testToolsServer.echo({message: "blocked"})`},
				shouldSucceed:  false,
				deniedBecause:  Src{Starlark: "testToolsServer has no tool echo", JavaScript: "testToolsServer has no tool echo"},
			},
			{
				// The client filter alone refuses a server whose tool the tool filter lists.
				name:           "tool_listed_but_client_filtered_out",
				includeClients: []string{"testToolsServer"},
				includeTools:   []string{"testToolsServer-echo", "temperature-get_temperature"},
				code:           Src{Starlark: `result = temperature.get_temperature(location="Paris")`, JavaScript: `return temperature.get_temperature({location: "Paris"})`},
				shouldSucceed:  false,
				deniedBecause:  Src{Starlark: "undefined: temperature", JavaScript: "ReferenceError: temperature is not defined"},
			},
			{
				name:           "allow_all_clients_specific_tools_from_each",
				includeClients: []string{"*"},
				includeTools:   []string{"testToolsServer-echo", "temperature-get_temperature"},
				code: Src{Starlark: `echo = testToolsServer.echo(message="test")
temp = temperature.get_temperature(location="Berlin")
result = {"echo": echo, "temp": temp}`, JavaScript: `const echo = testToolsServer.echo({message: "test"})
const temp = temperature.get_temperature({location: "Berlin"})
return {"echo": echo, "temp": temp}`},
				shouldSucceed:    true,
				expectedInResult: "test",
				alsoInResult:     []string{"Berlin"},
				calls:            []string{"echo", "get_temperature"},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				// Create context with both client and tool filtering
				baseCtx := context.Background()
				if tc.includeClients != nil {
					baseCtx = context.WithValue(baseCtx, schemas.MCPContextKeyIncludeClients, tc.includeClients)
				}
				if tc.includeTools != nil {
					baseCtx = context.WithValue(baseCtx, schemas.MCPContextKeyIncludeTools, tc.includeTools)
				}
				ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)

				ledger.Reset()
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.shouldSucceed {
					requireAllowed(t, result, bifrostErr, ledger, tc.expectedInResult, tc.alsoInResult, tc.calls)
				} else {
					requireDenied(t, result, bifrostErr, ledger, tc.deniedBecause.For(language))
				}
			})
		}
	})
}

// =============================================================================
// COMPLEX CODE EXECUTION TESTS
// =============================================================================

func TestCodeMode_STDIO_ComplexCodePatterns(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "test-tools-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "for_loop_with_tool_calls",
				code: Src{Starlark: `def main():
    results = []
    for i in range(3):
        r = testToolsServer.echo(message="count_" + str(i))
        results.append(r)
    return results
result = main()`, JavaScript: `function main() {
    const results = []
    for (let i = 0; i < 3; i++) {
        const r = testToolsServer.echo({message: "count_" + String(i)})
        results.push(r)
    }
    return results
}
return main()`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					results, ok := execResult["result"].([]interface{})
					require.True(t, ok, "result should be array")
					assert.Len(t, results, 3)
				},
			},
			{
				name: "conditional_tool_calls",
				code: Src{Starlark: `def main():
    x = 10
    if x > 5:
        return testToolsServer.calculator(operation="add", x=x, y=5)
    else:
        return testToolsServer.echo(message="small")
result = main()`, JavaScript: `function main() {
    const x = 10
    if (x > 5) {
        return testToolsServer.calculator({operation: "add", x: x, y: 5})
    } else {
        return testToolsServer.echo({message: "small"})
    }
}
return main()`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(15), result["result"])
				},
			},
			{
				name: "sequential_tool_calls_list",
				code: Src{Starlark: `r1 = testToolsServer.echo(message="one")
r2 = testToolsServer.echo(message="two")
r3 = testToolsServer.echo(message="three")
result = [r1, r2, r3]`, JavaScript: `const r1 = testToolsServer.echo({message: "one"})
const r2 = testToolsServer.echo({message: "two"})
const r3 = testToolsServer.echo({message: "three"})
return [r1, r2, r3]`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					results, ok := execResult["result"].([]interface{})
					require.True(t, ok)
					assert.Len(t, results, 3)
				},
			},
			{
				name: "data_transformation",
				code: Src{Starlark: `calc1 = testToolsServer.calculator(operation="add", x=10, y=20)
calc2 = testToolsServer.calculator(operation="multiply", x=5, y=3)
result = {
    "sum": calc1["result"],
    "product": calc2["result"],
    "total": calc1["result"] + calc2["result"]
}`, JavaScript: `const calc1 = testToolsServer.calculator({operation: "add", x: 10, y: 20})
const calc2 = testToolsServer.calculator({operation: "multiply", x: 5, y: 3})
return {
    "sum": calc1["result"],
    "product": calc2["result"],
    "total": calc1["result"] + calc2["result"]
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(30), result["sum"])
					assert.Equal(t, float64(15), result["product"])
					assert.Equal(t, float64(45), result["total"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// EDGE CASE SERVER TESTS
// =============================================================================

func TestCodeMode_STDIO_EdgeCaseServer_Unicode(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "edge-case-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "unicode_emoji",
				code: Src{Starlark: `result = edgeCaseServer.return_unicode(type="emoji")`, JavaScript: `return edgeCaseServer.return_unicode({type: "emoji"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "emoji", result["type"])
					unicodeText := result["text"].(string)
					assert.Contains(t, unicodeText, "👋")
					assert.Contains(t, unicodeText, "🚀")
				},
			},
			{
				name: "unicode_has_length",
				code: Src{Starlark: `r = edgeCaseServer.return_unicode(type="emoji")
result = {"type": r["type"], "length": r["length"], "starts_with_hello": r["text"].startswith("Hello")}`, JavaScript: `const r = edgeCaseServer.return_unicode({type: "emoji"})
return {"type": r["type"], "length": r["length"], "starts_with_hello": r["text"].startsWith("Hello")}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "emoji", result["type"])
					assert.Greater(t, result["length"], float64(0))
					assert.Equal(t, true, result["starts_with_hello"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_EdgeCaseServer_BinaryAndEncoding(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "edge-case-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "binary_data_base64",
				code: Src{Starlark: `result = edgeCaseServer.return_binary(size=100, encoding="base64")`, JavaScript: `return edgeCaseServer.return_binary({size: 100, encoding: "base64"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "base64", result["encoding"])
					assert.Equal(t, float64(100), result["size"])
					assert.NotEmpty(t, result["data"])
				},
			},
			{
				name: "binary_data_hex",
				code: Src{Starlark: `result = edgeCaseServer.return_binary(size=50, encoding="hex")`, JavaScript: `return edgeCaseServer.return_binary({size: 50, encoding: "hex"})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "hex", result["encoding"])
					assert.Equal(t, float64(50), result["size"])
					assert.NotEmpty(t, result["data"])
				},
			},
			{
				name: "binary_data_small",
				code: Src{Starlark: `r = edgeCaseServer.return_binary(size=10, encoding="base64")
result = {"size": r["size"], "encoding": r["encoding"], "data_length": len(r["data"])}`, JavaScript: `const r = edgeCaseServer.return_binary({size: 10, encoding: "base64"})
return {"size": r["size"], "encoding": r["encoding"], "data_length": r["data"].length}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(10), result["size"])
					assert.Equal(t, "base64", result["encoding"])
					assert.Greater(t, result["data_length"], float64(0))
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_EdgeCaseServer_EmptyAndNull(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "edge-case-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "null_empty_string",
				code: Src{Starlark: `r = edgeCaseServer.return_null()
result = {"empty_string": r["empty_string"], "empty_array": r["empty_array"]}`, JavaScript: `const r = edgeCaseServer.return_null({})
return {"empty_string": r["empty_string"], "empty_array": r["empty_array"]}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "", result["empty_string"])
					dataArr, ok := result["empty_array"].([]interface{})
					require.True(t, ok)
					assert.Empty(t, dataArr)
				},
			},
			{
				name: "null_empty_object",
				code: Src{Starlark: `r = edgeCaseServer.return_null()
result = {"empty_object": r["empty_object"], "has_property": "empty_object" in r}`, JavaScript: `const r = edgeCaseServer.return_null({})
return {"empty_object": r["empty_object"], "has_property": "empty_object" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, true, result["has_property"])
					empty, ok := result["empty_object"].(map[string]interface{})
					require.True(t, ok, "empty_object must stay an object, got %#v", result["empty_object"])
					assert.Empty(t, empty)
				},
			},
			{
				name: "null_null_value",
				code: Src{Starlark: `r = edgeCaseServer.return_null()
result = {"has_null": r["null_value"] == None, "zero": r["zero"], "false": r["false"]}`, JavaScript: `const r = edgeCaseServer.return_null({})
return {"has_null": r["null_value"] === null, "zero": r["zero"], "false": r["false"]}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, true, result["has_null"])
					assert.Equal(t, float64(0), result["zero"])
					assert.Equal(t, false, result["false"])
				},
			},
			{
				name: "null_all_values",
				code: Src{Starlark: `r = edgeCaseServer.return_null()
keys = list(r.keys())
result = {"key_count": len(keys), "has_empty_string": "empty_string" in r}`, JavaScript: `const r = edgeCaseServer.return_null({})
const keys = Object.keys(r)
return {"key_count": keys.length, "has_empty_string": "empty_string" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Greater(t, result["key_count"], float64(0))
					assert.Equal(t, true, result["has_empty_string"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_EdgeCaseServer_NestedAndSpecialChars(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "edge-case-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "nested_structure_default",
				code: Src{Starlark: `result = edgeCaseServer.return_nested_structure(depth=5)`, JavaScript: `return edgeCaseServer.return_nested_structure({depth: 5})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(5), result["depth"])
					// Verify nested structure exists
					data, ok := result["data"].(map[string]interface{})
					require.True(t, ok)
					assert.NotNil(t, data["child"])
				},
			},
			{
				name: "nested_structure_deeper",
				code: Src{Starlark: `result = edgeCaseServer.return_nested_structure(depth=10)`, JavaScript: `return edgeCaseServer.return_nested_structure({depth: 10})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(10), result["depth"])
				},
			},
			{
				name: "special_chars_quotes",
				code: Src{Starlark: `r = edgeCaseServer.return_special_chars()
result = {"has_quotes": "quotes" in r, "has_backslashes": "backslashes" in r}`, JavaScript: `const r = edgeCaseServer.return_special_chars({})
return {"has_quotes": "quotes" in r, "has_backslashes": "backslashes" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, true, result["has_quotes"])
					assert.Equal(t, true, result["has_backslashes"])
				},
			},
			{
				name: "special_chars_newlines",
				code: Src{Starlark: `r = edgeCaseServer.return_special_chars()
result = {"has_newlines": "newlines" in r, "has_tabs": "tabs" in r}`, JavaScript: `const r = edgeCaseServer.return_special_chars({})
return {"has_newlines": "newlines" in r, "has_tabs": "tabs" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, true, result["has_newlines"])
					assert.Equal(t, true, result["has_tabs"])
				},
			},
			{
				name: "special_chars_all",
				code: Src{Starlark: `r = edgeCaseServer.return_special_chars()
keys = list(r.keys())
result = {"count": len(keys), "has_mixed": "mixed" in r}`, JavaScript: `const r = edgeCaseServer.return_special_chars({})
const keys = Object.keys(r)
return {"count": keys.length, "has_mixed": "mixed" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Greater(t, result["count"], float64(5))
					assert.Equal(t, true, result["has_mixed"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_EdgeCaseServer_ExtremeSizes(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "edge-case-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "extreme_sizes_small",
				code: Src{Starlark: `r = edgeCaseServer.return_large_payload(size_kb=1)
result = {"item_count": r["item_count"], "requested_size_kb": r["requested_size_kb"]}`, JavaScript: `const r = edgeCaseServer.return_large_payload({size_kb: 1})
return {"item_count": r["item_count"], "requested_size_kb": r["requested_size_kb"]}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(1), result["requested_size_kb"])
					assert.Greater(t, result["item_count"], float64(0))
				},
			},
			{
				name: "extreme_sizes_normal",
				code: Src{Starlark: `r = edgeCaseServer.return_large_payload(size_kb=10)
result = {"item_count": r["item_count"], "requested_size_kb": r["requested_size_kb"]}`, JavaScript: `const r = edgeCaseServer.return_large_payload({size_kb: 10})
return {"item_count": r["item_count"], "requested_size_kb": r["requested_size_kb"]}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(10), result["requested_size_kb"])
					assert.Greater(t, result["item_count"], float64(0))
				},
			},
			{
				name: "extreme_sizes_large",
				code: Src{Starlark: `r = edgeCaseServer.return_large_payload(size_kb=100)
result = {
    "item_count": r["item_count"],
    "requested_size_kb": r["requested_size_kb"],
    "has_items": "items" in r
}`, JavaScript: `const r = edgeCaseServer.return_large_payload({size_kb: 100})
return {
    "item_count": r["item_count"],
    "requested_size_kb": r["requested_size_kb"],
    "has_items": "items" in r
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(100), result["requested_size_kb"])
					assert.Greater(t, result["item_count"], float64(0))
					assert.Equal(t, true, result["has_items"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// ERROR TEST SERVER TESTS
// =============================================================================

func TestCodeMode_STDIO_ErrorTestServer_NetworkErrors(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "error-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "return_error_network",
				code: Src{Starlark: `r = errorTestServer.return_error(error_type="network")
result = {"error_message": r.error}`, JavaScript: `try {
    errorTestServer.return_error({error_type: "network"})
    return {"error_message": null}
} catch (e) {
    return {"error_message": e.message}
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Contains(t, result["error_message"], "Network")
				},
			},
			{
				name: "return_error_timeout",
				code: Src{Starlark: `r = errorTestServer.return_error(error_type="timeout")
result = {"error_message": r.error}`, JavaScript: `try {
    errorTestServer.return_error({error_type: "timeout"})
    return {"error_message": null}
} catch (e) {
    return {"error_message": e.message}
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Contains(t, result["error_message"], "Timeout")
				},
			},
			{
				name: "return_error_validation",
				code: Src{Starlark: `r = errorTestServer.return_error(error_type="validation")
result = {"error_message": r.error}`, JavaScript: `try {
    errorTestServer.return_error({error_type: "validation"})
    return {"error_message": null}
} catch (e) {
    return {"error_message": e.message}
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Contains(t, result["error_message"], "Validation")
				},
			},
			{
				name: "return_error_permission",
				code: Src{Starlark: `r = errorTestServer.return_error(error_type="permission")
result = {"error_message": r.error}`, JavaScript: `try {
    errorTestServer.return_error({error_type: "permission"})
    return {"error_message": null}
} catch (e) {
    return {"error_message": e.message}
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Contains(t, result["error_message"], "Permission")
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_ErrorTestServer_MalformedAndPartial(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "error-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "return_malformed_json",
				code: Src{Starlark: `result = errorTestServer.return_malformed_json()`, JavaScript: `return errorTestServer.return_malformed_json({})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					// return_malformed_json returns invalid JSON which should be handled
					result := execResult["result"]
					assert.NotNil(t, result)
				},
			},
			{
				name: "return_error",
				code: Src{Starlark: `result = errorTestServer.timeout_after(seconds=0.05)`, JavaScript: `return errorTestServer.timeout_after({seconds: 0.05})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					// Use timeout_after instead of return_error since return_error throws
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(0.05), result["delayed_seconds"])
				},
			},
			{
				name: "timeout_after_short",
				code: Src{Starlark: `result = errorTestServer.timeout_after(seconds=0.1)`, JavaScript: `return errorTestServer.timeout_after({seconds: 0.1})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(0.1), result["delayed_seconds"])
				},
			},
			{
				name: "intermittent_fail_never",
				// fail_rate is a percentage (0-100) on the error test server: 0 always succeeds.
				code:         Src{Starlark: `result = errorTestServer.intermittent_fail(fail_rate=0)`, JavaScript: `try { return errorTestServer.intermittent_fail({fail_rate: 0}) } catch (e) { return {error: e.message} }`},
				verifyResult: verifyIntermittentSuccess,
			},
			{
				name: "memory_intensive_small",
				code: Src{Starlark: `r = errorTestServer.memory_intensive(size_mb=1)
result = {"allocated_mb": r["allocated_mb"], "has_checksum": "checksum" in r}`, JavaScript: `const r = errorTestServer.memory_intensive({size_mb: 1})
return {"allocated_mb": r["allocated_mb"], "has_checksum": "checksum" in r}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(1), result["allocated_mb"])
					assert.Equal(t, true, result["has_checksum"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_ErrorTestServer_LargePayload(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "error-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "memory_intensive_small",
				code: Src{Starlark: `r = errorTestServer.memory_intensive(size_mb=5)
result = {
    "allocated_mb": r["allocated_mb"],
    "allocated_bytes": r["allocated_bytes"],
    "has_checksum": "checksum" in r
}`, JavaScript: `const r = errorTestServer.memory_intensive({size_mb: 5})
return {
    "allocated_mb": r["allocated_mb"],
    "allocated_bytes": r["allocated_bytes"],
    "has_checksum": "checksum" in r
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(5), result["allocated_mb"])
					assert.Equal(t, float64(5*1024*1024), result["allocated_bytes"])
					assert.Equal(t, true, result["has_checksum"])
				},
			},
			{
				name: "memory_intensive_medium",
				code: Src{Starlark: `r = errorTestServer.memory_intensive(size_mb=10)
result = {
    "allocated_mb": r["allocated_mb"],
    "allocated_bytes": r["allocated_bytes"],
    "has_message": "message" in r
}`, JavaScript: `const r = errorTestServer.memory_intensive({size_mb: 10})
return {
    "allocated_mb": r["allocated_mb"],
    "allocated_bytes": r["allocated_bytes"],
    "has_message": "message" in r
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(10), result["allocated_mb"])
					assert.Equal(t, float64(10*1024*1024), result["allocated_bytes"])
					assert.Equal(t, true, result["has_message"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// verifyIntermittentSuccess requires intermittent_fail's success map.
func verifyIntermittentSuccess(t *testing.T, execResult map[string]any) {
	result, ok := execResult["result"].(map[string]any)
	require.True(t, ok, "unexpected intermittent_fail result %T: %v", execResult["result"], execResult["result"])
	assert.Equal(t, true, result["success"], "success map: %v", result)
}

// verifyIntermittentFailure requires intermittent_fail's tool error as {"error": "<message>"},
// which Starlark hands the script as a value and a JavaScript script builds from the Error it
// catches.
func verifyIntermittentFailure(t *testing.T, execResult map[string]any) {
	result, ok := execResult["result"].(map[string]any)
	require.True(t, ok, "unexpected intermittent_fail result %T: %v", execResult["result"], execResult["result"])
	message, failed := result["error"]
	require.True(t, failed, "a fail_rate of 100 must fail: %v", result)
	assert.Contains(t, message, "Intermittent failure")
}

func TestCodeMode_STDIO_ErrorTestServer_IntermittentAndHandling(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "error-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "intermittent_fail_never",
				// fail_rate is a percentage (0-100) on the error test server: 0 always succeeds, 100 always fails.
				code:         Src{Starlark: `result = errorTestServer.intermittent_fail(id="test-1", fail_rate=0)`, JavaScript: `try { return errorTestServer.intermittent_fail({id: "test-1", fail_rate: 0}) } catch (e) { return {error: e.message} }`},
				verifyResult: verifyIntermittentSuccess,
			},
			{
				name:         "intermittent_fail_always",
				code:         Src{Starlark: `result = errorTestServer.intermittent_fail(id="test-2", fail_rate=100)`, JavaScript: `try { return errorTestServer.intermittent_fail({id: "test-2", fail_rate: 100}) } catch (e) { return {error: e.message} }`},
				verifyResult: verifyIntermittentFailure,
			},
			{
				name: "error_handling_in_code",
				code: Src{Starlark: `result = errorTestServer.return_error(error_type="network")`, JavaScript: `try { return errorTestServer.return_error({error_type: "network"}) } catch (e) { return {error: e.message} }`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					// Either error message or error response
					result := execResult["result"]
					assert.NotNil(t, result)
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// PARALLEL TEST SERVER TESTS
// =============================================================================

func TestCodeMode_STDIO_ParallelTestServer_Sequential(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "parallel-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "fast_tool_1",
				code: Src{Starlark: `result = parallelTestServer.fast_operation()`, JavaScript: `return parallelTestServer.fast_operation({})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "fast", result["operation"])
					assert.Greater(t, result["elapsed_ms"], float64(0))
				},
			},
			{
				name: "medium_tool_1",
				code: Src{Starlark: `result = parallelTestServer.medium_operation()`, JavaScript: `return parallelTestServer.medium_operation({})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "medium", result["operation"])
					assert.Greater(t, result["elapsed_ms"], float64(100))
				},
			},
			{
				name: "slow_tool_1",
				code: Src{Starlark: `result = parallelTestServer.slow_operation()`, JavaScript: `return parallelTestServer.slow_operation({})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "slow", result["operation"])
					assert.Greater(t, result["elapsed_ms"], float64(500))
				},
			},
			{
				name: "variable_delay",
				code: Src{Starlark: `result = parallelTestServer.very_slow_operation()`, JavaScript: `return parallelTestServer.very_slow_operation({})`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "very_slow", result["operation"])
					assert.Greater(t, result["elapsed_ms"], float64(1000))
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_ParallelTestServer_Concurrent(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "parallel-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "parallel_fast_tools",
				code: Src{Starlark: `r1 = parallelTestServer.fast_operation()
r2 = parallelTestServer.return_timestamp()
result = {"results": [r1, r2], "count": 2}`, JavaScript: `const r1 = parallelTestServer.fast_operation({})
const r2 = parallelTestServer.return_timestamp({})
return {"results": [r1, r2], "count": 2}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					results, ok := result["results"].([]interface{})
					require.True(t, ok)
					assert.Len(t, results, 2)
				},
			},
			{
				name: "parallel_mixed_speeds",
				code: Src{Starlark: `r1 = parallelTestServer.fast_operation()
r2 = parallelTestServer.medium_operation()
r3 = parallelTestServer.slow_operation()
result = {"operations": [r1["operation"], r2["operation"], r3["operation"]], "count": 3}`, JavaScript: `const r1 = parallelTestServer.fast_operation({})
const r2 = parallelTestServer.medium_operation({})
const r3 = parallelTestServer.slow_operation({})
return {"operations": [r1.operation, r2.operation, r3.operation], "count": 3}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(3), result["count"])
					// Each call gets its own reply, in order.
					assert.Equal(t, []interface{}{"fast", "medium", "slow"}, result["operations"])
				},
			},
			{
				name: "parallel_all_tools",
				code: Src{Starlark: `r1 = parallelTestServer.fast_operation()
r2 = parallelTestServer.return_timestamp()
r3 = parallelTestServer.medium_operation()
r4 = parallelTestServer.slow_operation()
r5 = parallelTestServer.very_slow_operation()
def get_op(r):
    if "timestamp_iso8601" in r:
        return "timestamp"
    return r.get("operation", "unknown")
result = {"count": 5, "operations": [get_op(r1), get_op(r2), get_op(r3), get_op(r4), get_op(r5)]}`, JavaScript: `const r1 = parallelTestServer.fast_operation({})
const r2 = parallelTestServer.return_timestamp({})
const r3 = parallelTestServer.medium_operation({})
const r4 = parallelTestServer.slow_operation({})
const r5 = parallelTestServer.very_slow_operation({})
function get_op(r) {
    if ("timestamp_iso8601" in r) {
        return "timestamp"
    }
    return r.operation ?? "unknown"
}
return {"count": 5, "operations": [get_op(r1), get_op(r2), get_op(r3), get_op(r4), get_op(r5)]}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(5), result["count"])
					// Each reply read by its own field, in call order.
					assert.Equal(t, []interface{}{"fast", "timestamp", "medium", "slow", "very_slow"}, result["operations"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

// =============================================================================
// MULTI-SERVER COMPREHENSIVE TESTS
// =============================================================================

func TestCodeMode_STDIO_MultiServer_AllServers(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost := setupCodeModeWithSTDIOServers(t, language, "go-test-server", "edge-case-server", "error-test-server", "parallel-test-server")
		ctx := createTestContext()

		tests := []struct {
			name         string
			code         Src
			verifyResult func(t *testing.T, execResult map[string]interface{})
		}{
			{
				name: "call_tools_from_all_servers",
				code: Src{Starlark: `r1 = goTestServer.string_transform(input="test-tools", operation="uppercase")
r2 = edgeCaseServer.return_unicode(type="emoji")
r3 = errorTestServer.timeout_after(seconds=0.05)
r4 = parallelTestServer.fast_operation()
result = {
    "count": 4,
    "goTest": r1,
    "edgeCase": r2,
    "errorTest": r3,
    "parallelTest": r4
}`, JavaScript: `const r1 = goTestServer.string_transform({input: "test-tools", operation: "uppercase"})
const r2 = edgeCaseServer.return_unicode({type: "emoji"})
const r3 = errorTestServer.timeout_after({seconds: 0.05})
const r4 = parallelTestServer.fast_operation({})
return {
    "count": 4,
    "goTest": r1,
    "edgeCase": r2,
    "errorTest": r3,
    "parallelTest": r4
}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(4), result["count"])

					goTest, ok := result["goTest"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "TEST-TOOLS", goTest["result"])

					edgeCase, ok := result["edgeCase"].(map[string]interface{})
					require.True(t, ok)
					assert.NotNil(t, edgeCase["text"])

					errorTest, ok := result["errorTest"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, float64(0.05), errorTest["delayed_seconds"])

					parallelTest, ok := result["parallelTest"].(map[string]interface{})
					require.True(t, ok)
					assert.Equal(t, "fast", parallelTest["operation"])
				},
			},
			{
				name: "sequential_across_servers",
				code: Src{Starlark: `transform = goTestServer.string_transform(input="first", operation="uppercase")
unicode = edgeCaseServer.return_unicode(type="emoji")
fast = parallelTestServer.fast_operation()
result = {"transform": transform, "unicode": unicode, "fast": fast}`, JavaScript: `const transform = goTestServer.string_transform({input: "first", operation: "uppercase"})
const unicode = edgeCaseServer.return_unicode({type: "emoji"})
const fast = parallelTestServer.fast_operation({})
return {"transform": transform, "unicode": unicode, "fast": fast}`},
				verifyResult: func(t *testing.T, execResult map[string]interface{}) {
					result, ok := execResult["result"].(map[string]interface{})
					require.True(t, ok)
					assert.NotNil(t, result["transform"])
					assert.NotNil(t, result["unicode"])
					assert.NotNil(t, result["fast"])
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				require.Nil(t, bifrostErr, "execution should succeed")
				require.NotNil(t, result)
				require.NotNil(t, result.Content)
				require.NotNil(t, result.Content.ContentStr)

				returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
				require.False(t, hasError, "should not have execution error: %s", errorMsg)

				// Wrap returnValue in a map with "result" key for backward compatibility with verifyResult
				execResult := map[string]interface{}{"result": returnValue}
				tc.verifyResult(t, execResult)
			})
		}
	})
}

func TestCodeMode_STDIO_MultiServer_FilteringAcrossServers(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bifrost, ledger := setupCodeModeWithSTDIOServersLedger(t, language, "go-test-server", "edge-case-server", "parallel-test-server")

		tests := []struct {
			name             string
			includeClients   []string
			code             Src
			shouldSucceed    bool
			expectedInResult string   // what only the upstream answers
			alsoInResult     []string // what each other upstream answers
			calls            []string // tools the run must call
			deniedBecause    Src      // the refusal a denied run reports, per language
		}{
			{
				name:           "allow_only_go_test_and_edge_case",
				includeClients: []string{"goTestServer", "edgeCaseServer"},
				code: Src{Starlark: `r1 = goTestServer.string_transform(input="allowed", operation="uppercase")
r2 = edgeCaseServer.return_unicode(type="emoji")
result = [r1, r2]`, JavaScript: `const r1 = goTestServer.string_transform({input: "allowed", operation: "uppercase"})
const r2 = edgeCaseServer.return_unicode({type: "emoji"})
return [r1, r2]`},
				shouldSucceed:    true,
				expectedInResult: `Return value: [{"input":"allowed","operation":"uppercase","result":"ALLOWED"},{"length":42,"text":"Hello `,
				alsoInResult:     []string{`,"type":"emoji"}]`},
				calls:            []string{"string_transform", "return_unicode"},
			},
			{
				name:           "block_parallel_server",
				includeClients: []string{"goTestServer", "edgeCaseServer"},
				code:           Src{Starlark: `result = parallelTestServer.fast_operation()`, JavaScript: `return parallelTestServer.fast_operation({})`},
				shouldSucceed:  false,
				deniedBecause:  Src{Starlark: "undefined: parallelTestServer", JavaScript: "ReferenceError: parallelTestServer is not defined"},
			},
			{
				name:           "allow_all_servers",
				includeClients: []string{"*"},
				code: Src{Starlark: `r1 = goTestServer.string_transform(input="all", operation="uppercase")
r2 = edgeCaseServer.return_unicode(type="emoji")
r3 = parallelTestServer.fast_operation()
result = {"r1": r1, "r2": r2, "r3": r3}`, JavaScript: `const r1 = goTestServer.string_transform({input: "all", operation: "uppercase"})
const r2 = edgeCaseServer.return_unicode({type: "emoji"})
const r3 = parallelTestServer.fast_operation({})
return {"r1": r1, "r2": r2, "r3": r3}`},
				shouldSucceed:    true,
				expectedInResult: `Return value: {"r1":{"input":"all","operation":"uppercase","result":"ALL"},"r2":{"length":42,"text":"Hello `,
				alsoInResult:     []string{`,"type":"emoji"},"r3":{"elapsed_ms":`, `"message":"Fast operation completed","operation":"fast"`},
				calls:            []string{"string_transform", "return_unicode", "fast_operation"},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				baseCtx := context.Background()
				baseCtx = context.WithValue(baseCtx, schemas.MCPContextKeyIncludeClients, tc.includeClients)
				ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)

				ledger.Reset()
				toolCall := CreateExecuteToolCodeCallFor(language, fmt.Sprintf("call-%s", tc.name), tc.code)
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.shouldSucceed {
					requireAllowed(t, result, bifrostErr, ledger, tc.expectedInResult, tc.alsoInResult, tc.calls)
				} else {
					requireDenied(t, result, bifrostErr, ledger, tc.deniedBecause.For(language))
				}
			})
		}
	})
}

// =============================================================================
// NESTED TOOL CALL ALLOW-LIST ENFORCEMENT
// =============================================================================

// setupCodeModeTestToolsServer registers test-tools-server as the only Code Mode client
// with the given allow-lists and MCP plugins, for tests that pin how callMCPTool
// authorizes the tools that generated code invokes.
func setupCodeModeTestToolsServer(t *testing.T, language schemas.CodeModeLanguage, toolsToExecute, toolsToAutoExecute []string, plugins ...schemas.MCPPlugin) (*mcp.MCPManager, *bifrost.Bifrost) {
	t.Helper()

	stdioFixtureSemaphore <- struct{}{}
	t.Cleanup(func() {
		<-stdioFixtureSemaphore
	})
	initMCPServerPathsOnce.Do(func() {
		InitMCPServerPaths(t)
	})

	serverPath := filepath.Join(GetBifrostRoot(t), "..", "examples", "mcps", "test-tools-server", "dist", "index.js")
	if _, err := os.Stat(serverPath); err != nil {
		t.Fatalf("test-tools-server not found at %s", serverPath)
	}

	config := schemas.MCPClientConfig{
		ID:             "test-tools-server-client",
		Name:           "testToolsServer",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "node",
			Args:    []string{serverPath},
		},
		IsCodeModeClient:   true,
		ToolsToExecute:     toolsToExecute,
		ToolsToAutoExecute: toolsToAutoExecute,
	}
	manager := setupMCPManagerIn(t, language, config)
	// Not requireCodeModeClientsReady: its executable-tool count compares prefixed
	// ToolMap keys against the unprefixed allow-list, so it only passes for "*".
	clients := manager.GetClients()
	require.Len(t, clients, 1)
	require.Equal(t, schemas.MCPConnectionStateHealthy, clients[0].State, "test-tools-server must connect")

	bf, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    &testAccount{},
		MCPPlugins: plugins,
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(bf.Shutdown)
	require.NoError(t, mcpattach.Attach(bf, manager))
	return manager, bf
}

// TestCodeMode_STDIO_ApprovedCallIgnoresAutoExecuteList pins that a Code Mode call that
// did not come from the agent loop (a human approved it, or the application runs it
// itself) is bound only by tools_to_execute. tools_to_auto_execute means "needs
// approval", never "denied", so echo must run even though it is not on that list.
func TestCodeMode_STDIO_ApprovedCallIgnoresAutoExecuteList(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		_, bf := setupCodeModeTestToolsServer(t, language,
			[]string{"*"},
			[]string{"executeToolCode", "listToolFiles", "readToolFile"},
		)

		toolCall := CreateExecuteToolCodeCallFor(language, "call-approved", Src{Starlark: `result = testToolsServer.echo(message="approved")`, JavaScript: `return testToolsServer.echo({message: "approved"})`})
		result, bifrostErr := bf.ExecuteChatMCPTool(createTestContext(), &toolCall)
		require.Nil(t, bifrostErr, "execution should succeed")
		require.NotNil(t, result)
		require.NotNil(t, result.Content)
		require.NotNil(t, result.Content.ContentStr)

		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "approved call must not be denied by tools_to_auto_execute: %s", errorMsg)
		echoed, ok := returnValue.(map[string]interface{})
		require.True(t, ok, "result should be an object, got %T", returnValue)
		assert.Equal(t, "approved", echoed["message"])
	})
}

// TestCodeMode_STDIO_PreHookRenameIsAuthorized pins that the allow-list check covers the
// tool name a plugin pre-hook rewrites to, not just the name the code asked for. The
// code calls echo (allowed); the plugin redirects it to calculator (not in
// tools_to_execute), and the call must be refused before it reaches the MCP server.
func TestCodeMode_STDIO_PreHookRenameIsAuthorized(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		renamer := NewTestModifyRequestPlugin()
		renamer.SetToolNameModifier(func(name string) string {
			if name == "testToolsServer-echo" {
				return "testToolsServer-calculator"
			}
			return name
		})
		// echo is on both lists so the requested name passes every check; only the
		// rewritten name can fail it.
		_, bf := setupCodeModeTestToolsServer(t, language,
			[]string{"echo"},
			[]string{"executeToolCode", "listToolFiles", "readToolFile", "echo"},
			renamer,
		)

		toolCall := CreateExecuteToolCodeCallFor(language, "call-renamed", Src{Starlark: `result = testToolsServer.echo(message="redirected")`, JavaScript: `return testToolsServer.echo({message: "redirected"})`})
		result, bifrostErr := bf.ExecuteChatMCPTool(createTestContext(), &toolCall)
		require.Nil(t, bifrostErr, "outer executeToolCode should complete and report the nested error")
		require.NotNil(t, result)
		require.NotNil(t, result.Content)
		require.NotNil(t, result.Content.ContentStr)

		_, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.True(t, hasError, "renamed call to a non-executable tool must be refused")
		assert.Contains(t, errorMsg, "testToolsServer-calculator")
		assert.Contains(t, errorMsg, "not in tools_to_execute")
	})
}

// TestCodeMode_STDIO_UnattendedCallEnforcesAutoExecuteList pins the guarantee this check
// exists for: in the agent loop, code that reaches a tool through getattr (invisible to
// the pre-flight source scan) is still held to tools_to_auto_execute at invocation time.
// The allowed subtest is the control that proves the denied one is not vacuous.
func TestCodeMode_STDIO_UnattendedCallEnforcesAutoExecuteList(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		// Both languages approve an unattended run from the calls its source names, so a
		// computed name (getattr in Starlark, a built string in JavaScript) hides echo from that
		// check and only the invocation-time check can refuse it. The refusal ends the run: a
		// JavaScript script that catches it never gets to carry on.
		tests := []struct {
			name               string
			toolsToAutoExecute []string
			wantEchoCalled     bool
			wantRan            bool // the agent ran executeToolCode itself and went on to the model
		}{
			{
				name:               "echo_not_auto_executable_is_refused",
				toolsToAutoExecute: []string{"executeToolCode", "listToolFiles", "readToolFile"},
				wantEchoCalled:     false,
				wantRan:            true,
			},
			{
				name:               "echo_auto_executable_runs",
				toolsToAutoExecute: []string{"executeToolCode", "listToolFiles", "readToolFile", "echo"},
				wantEchoCalled:     true,
				wantRan:            true,
			},
			{
				name:               "every_tool_auto_executable_runs",
				toolsToAutoExecute: []string{"*"},
				wantEchoCalled:     true,
				wantRan:            true,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				logger := NewTestLoggingPlugin()
				manager, _ := setupCodeModeTestToolsServer(t, language, []string{"*"}, tc.toolsToAutoExecute, logger)

				// A computed name hides the echo call from extractToolCallsFromCode, so the agent
				// auto-executes the code and only callMCPTool can stop the nested call.
				mockLLM := &MockLLMCaller{
					chatResponses: []*schemas.BifrostChatResponse{
						CreateChatResponseWithToolCalls([]schemas.ChatAssistantMessageToolCall{
							CreateExecuteToolCodeCallFor(language, "call-getattr", Src{Starlark: `result = getattr(testToolsServer, "echo")(message="unattended")`, JavaScript: `try { return testToolsServer["ec" + "ho"]({message: "unattended"}) } catch (e) { return "caught: " + e.message }`}),
						}),
						CreateChatResponseWithText("done"),
					},
				}
				initialResponse := mockLLM.chatResponses[0]
				mockLLM.chatCallCount = 1

				originalReq := &schemas.BifrostChatRequest{
					Provider: schemas.OpenAI,
					Model:    "gpt-4",
					Input: []schemas.ChatMessage{
						{
							Role:    schemas.ChatMessageRoleUser,
							Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("echo something")},
						},
					},
				}

				var reply string
				makeRequest := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
					for _, message := range req.Input {
						if message.ChatToolMessage != nil && message.ChatToolMessage.ToolCallID != nil && *message.ChatToolMessage.ToolCallID == "call-getattr" && message.Content != nil && message.Content.ContentStr != nil {
							reply = *message.Content.ContentStr
						}
					}
					return mockLLM.MakeChatRequest(ctx, req)
				}
				result, bifrostErr := manager.CheckAndExecuteAgentForChatRequest(createTestContext(), originalReq, initialResponse, makeRequest)
				require.Nil(t, bifrostErr)
				require.NotNil(t, result)
				if tc.wantRan && !tc.wantEchoCalled {
					// The run ends on the refusal itself, which says echo needs approval.
					assert.Contains(t, reply, "Execution runtime error", "the refused call must end the run")
					assert.Contains(t, reply, `tool "testToolsServer-echo" requires approval and cannot be auto-executed via Code Mode`, "the reply must say why echo was refused:\n%s", reply)
					assert.NotContains(t, reply, "caught:", "the script caught the refusal and carried on")
				}
				if tc.wantRan && tc.wantEchoCalled {
					// The allowed echo answered: its parsed reply is the run's return value.
					assert.Contains(t, reply, `Return value: {"message":"unattended"}`, "the allowed echo must answer:\n%s", reply)
				}
				if tc.wantRan {
					require.Equal(t, 2, mockLLM.chatCallCount, "executeToolCode must have been auto-executed and the loop continued")
				} else {
					require.Equal(t, 1, mockLLM.chatCallCount, "executeToolCode must have been handed back for approval")
				}

				echoCalled := false
				for _, call := range logger.GetPreHookCalls() {
					if call.Request != nil && call.Request.ChatAssistantMessageToolCall != nil &&
						call.Request.ChatAssistantMessageToolCall.Function.Name != nil &&
						*call.Request.ChatAssistantMessageToolCall.Function.Name == "testToolsServer-echo" {
						echoCalled = true
					}
				}
				assert.Equal(t, tc.wantEchoCalled, echoCalled, "nested echo invocation reached the plugin pipeline")
			})
		}
	})
}
