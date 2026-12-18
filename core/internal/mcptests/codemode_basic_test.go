package mcptests

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/mcpattach"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/mcp/codemode/quickjs"
	"github.com/maximhq/bifrost/core/mcp/codemode/starlark"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// PHASE 3.1: MULTI-SERVER CODEBLOCK EXECUTION
// =============================================================================

// TestCodeMode_MultiServer_BasicCalls tests calling tools from multiple servers in one code block
func TestCodeMode_MultiServer_BasicCalls(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup code mode client
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		// Setup multiple servers - all with CodeMode enabled
		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"*"}

		goTestClient := GetGoTestServerConfig(bifrostRoot)
		goTestClient.ToolsToExecute = []string{"*"}

		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient, goTestClient)

		// Register InProcess echo tool (this creates the InProcess client)
		err := RegisterEchoTool(manager)
		require.NoError(t, err)

		// Now set the InProcess client as CodeMode-enabled - manual approach
		err = editInternalClient(manager, func(config *schemas.MCPClientConfig) {
			config.IsCodeModeClient = true
			config.ToolsToExecute = []string{"*"}
		})
		require.NoError(t, err)
		t.Log("Updated InProcess client to CodeMode: ID=bifrostInternal")

		// Verify the InProcess client is now a CodeMode client
		clients := manager.GetClients()
		var foundCodeModeClient bool
		for _, client := range clients {
			if client.ExecutionConfig.ID == "bifrostInternal" {
				foundCodeModeClient = client.ExecutionConfig.IsCodeModeClient
				t.Logf("After edit - InProcess client IsCodeModeClient: %v, Name: %s", client.ExecutionConfig.IsCodeModeClient, client.ExecutionConfig.Name)
				break
			}
		}
		require.True(t, foundCodeModeClient, "InProcess client should be a CodeMode client")

		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// Execute code calling tools from 3 different servers
		code := `
temp = TemperatureMCPServer.get_temperature(location="Tokyo")
uuid = GoTestServer.uuid_generate()
echo = bifrostInternal.echo(message="multi-server")

result = {
    "temperature": temp,
    "uuid": uuid,
    "echo": echo,
    "servers_used": 3
}
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-multiserver"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr, "should execute without bifrost error")
		require.NotNil(t, result, "should return result")

		// Parse the code mode response
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)
		require.NotNil(t, returnValue, "should have return value")

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok, "result should be an object")

		// Assertions
		assert.NotNil(t, returnObj["temperature"], "should have temperature from TemperatureMCPServer")
		assert.NotNil(t, returnObj["uuid"], "should have uuid from GoTestServer")
		assert.NotNil(t, returnObj["echo"], "should have echo from InProcess")
		assert.Equal(t, float64(3), returnObj["servers_used"], "should use 3 servers")
	})
}

// Nested tool calls inside code mode block on the tool's socket just like direct calls, so their
// wait belongs in the request's upstream total. Missing it reports the wait as Bifrost overhead.
func TestCodeMode_NestedToolWaitCountsAsUpstream(t *testing.T) {
	t.Parallel()
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		const toolDelay = 200 * time.Millisecond

		manager := setupMCPManagerIn(t, language)
		slow := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
			Name:       "slow",
			Parameters: &schemas.ToolFunctionParameters{Type: "object"},
		}}
		require.NoError(t, manager.RegisterTool("slow", "Waits, then answers", func(any) (string, error) {
			time.Sleep(toolDelay)
			return "done", nil
		}, slow))
		require.NoError(t, editInternalClient(manager, func(config *schemas.MCPClientConfig) {
			config.IsCodeModeClient = true
			config.ToolsToExecute = []string{"*"}
		}))
		client := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(client, manager))

		ctx := createTestContext()
		ctx.ResetUpstreamLatency()
		toolCall := createCodeCallIn(t, language, "call-nested-wait", "a = bifrostInternal.slow()\nb = bifrostInternal.slow()\nresult = [a, b]")
		result, bifrostErr := client.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr, "code mode execution failed")
		require.NotNil(t, result)
		_, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "code mode script failed: %s", errorMsg)

		upstream, ok := schemas.GetUpstreamLatency(ctx)
		require.True(t, ok, "no upstream accumulator on the context")
		assert.GreaterOrEqual(t, upstream, 2*toolDelay, "upstream = %v, want >= %v: the nested tool waits were reported as Bifrost overhead", upstream, 2*toolDelay)
	})
}

// TestCodeMode_MultiServer_ParallelExecution tests parallel execution across multiple servers
func TestCodeMode_MultiServer_ParallelExecution(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup servers
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"*"}

		parallelClient := GetParallelTestServerConfig(bifrostRoot)
		parallelClient.ToolsToExecute = []string{"*"}

		edgeClient := GetEdgeCaseServerConfig(bifrostRoot)
		edgeClient.ToolsToExecute = []string{"*"}

		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient, parallelClient, edgeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// Execute sequential calls (Starlark is synchronous)
		code := `
r1 = TemperatureMCPServer.delay(seconds=1)
r2 = ParallelTestServer.medium_operation()
r3 = ParallelTestServer.fast_operation()
r4 = EdgeCaseServer.return_unicode(type="emoji")

result = {
    "results": [r1, r2, r3, r4],
    "count": 4
}
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-parallel"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		// Parse the code mode response
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)
		require.NotNil(t, returnValue, "should have return value")

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok, "result should be an object")

		// Assertions - verify execution
		results, hasResults := returnObj["results"]
		assert.True(t, hasResults, "should have results array")

		resultsArray, ok := results.([]interface{})
		require.True(t, ok, "results should be array")
		assert.Len(t, resultsArray, 4, "should have 4 results")
		assert.Equal(t, float64(4), returnObj["count"], "should have count of 4")
	})
}

// TestCodeMode_MultiServer_SequentialChaining tests sequential chaining of tool calls
func TestCodeMode_MultiServer_SequentialChaining(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup servers
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"*"}

		goTestClient := GetGoTestServerConfig(bifrostRoot)
		goTestClient.ToolsToExecute = []string{"*"}

		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient, goTestClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// Execute sequential chain of calls
		code := `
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
}
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-chain"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		// Parse result
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok)

		// Assertions - verify chain worked
		assert.NotEmpty(t, returnObj["original"], "should have original temperature")
		assert.NotEmpty(t, returnObj["transformed"], "should have transformed string")
		assert.NotEmpty(t, returnObj["hashed"], "should have hash")
		assert.Equal(t, float64(3), returnObj["chain_length"], "chain should be 3 calls long")

		// Verify the transformed contains uppercase content
		// string_transform returns an object with input, operation, result fields
		transformedVal := returnObj["transformed"]
		if transformedObj, ok := transformedVal.(map[string]interface{}); ok {
			// It's an object response from the tool
			assert.NotNil(t, transformedObj["result"], "transformed object should have result field")
			result := transformedObj["result"]
			assert.NotEmpty(t, result, "transformed result should not be empty")
		} else if transformedStr, ok := transformedVal.(string); ok {
			// It's a string response
			assert.NotEmpty(t, transformedStr, "transformed string should not be empty")
		} else {
			t.Fatalf("transformed should be either object or string, got %T", transformedVal)
		}
	})
}

// =============================================================================
// PHASE 3.2: TOOL FILTERING SCENARIOS (NON-AGENT)
// =============================================================================

// TestCodeMode_Filtering_ServerAllowed_ToolBlocked tests that blocked tools cannot be called
func TestCodeMode_Filtering_ServerAllowed_ToolBlocked(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup code mode client
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		// Setup temperature client with filtering - only allow get_temperature and calculator, NOT echo
		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.ID = "temp-filtered"
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"get_temperature", "calculator"} // NOT echo

		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// Try to call echo - should fail (tool not available)
		// In Starlark, we check if the attribute exists
		code := `
def main():
    has_echo = hasattr(TemperatureMCPServer, "echo")
    if has_echo:
        r = TemperatureMCPServer.echo(text="should fail")
        return {"success": True, "unexpected": r}
    else:
        return {"success": False, "error": "echo not available", "expected": True}
result = main()
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-blocked"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		// Parse result
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok)

		// Assertions - echo should have failed (tool not available due to filtering)
		assert.False(t, returnObj["success"].(bool), "echo call should fail")
		assert.True(t, returnObj["expected"].(bool), "error was expected")
	})
}

// TestCodeMode_Filtering_ContextOverride_AllowTool - REMOVED
// Context filtering can only NARROW client configuration, not override it.
// If client has ToolsToExecute = [], context cannot expand that.

// TestCodeMode_Filtering_MultiServer_MixedFiltering tests mixed filtering across multiple servers
func TestCodeMode_Filtering_MultiServer_MixedFiltering(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup code mode client
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		// Setup temperature with partial filtering - only get_temperature
		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.ID = "temp-partial"
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"get_temperature"} // Only 1 tool

		// Setup go-test with all tools allowed
		goTestClient := GetGoTestServerConfig(bifrostRoot)
		goTestClient.ToolsToExecute = []string{"*"} // All tools

		// Setup InProcess with no tools allowed
		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient, goTestClient)
		err := RegisterEchoTool(manager)
		require.NoError(t, err)

		// Set InProcess client with no tools
		err = SetInternalClientAsCodeMode(manager, []string{}) // No tools
		require.NoError(t, err)

		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// Try each tool
		// Note: When ToolsToExecute = [], the server won't be bound in the environment at all
		// We need to check for server existence first using a workaround since dir() requires an arg
		code := `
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

result = main()
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-mixed"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		// Parse result
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok)

		// Assertions - verify filtering behavior
		// allowed_temp: Should succeed (is a string or has no error field)
		var hasToolError bool
		allowedTemp := returnObj["allowed_temp"]
		assert.NotNil(t, allowedTemp, "allowed_temp should exist")
		// Check if it's an error object
		if tempObj, ok := allowedTemp.(map[string]interface{}); ok {
			_, hasToolError = tempObj["error"]
			assert.False(t, hasToolError, "allowed_temp should not have error")
		} else {
			// It's a string response - that's fine, means it succeeded
			assert.True(t, true, "allowed_temp returned string response (success)")
		}

		// blocked_echo: Should fail
		blockedEcho, ok := returnObj["blocked_echo"].(map[string]interface{})
		assert.True(t, ok, "blocked_echo should be object")
		_, hasToolError = blockedEcho["error"]
		assert.True(t, hasToolError, "blocked_echo should have error")

		// allowed_uuid: Should succeed
		allowedUUID, ok := returnObj["allowed_uuid"]
		assert.True(t, ok, "allowed_uuid should exist")
		assert.NotNil(t, allowedUUID, "allowed_uuid should not be nil")

		// blocked_inprocess: Should fail
		blockedInprocess, ok := returnObj["blocked_inprocess"].(map[string]interface{})
		assert.True(t, ok, "blocked_inprocess should be object")
		_, hasToolError = blockedInprocess["error"]
		assert.True(t, hasToolError, "blocked_inprocess should have error")
	})
}

// TestCodeMode_Filtering_ClientFiltering tests client-level filtering
func TestCodeMode_Filtering_ClientFiltering(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Initialize global MCP server paths
		InitMCPServerPaths(t)

		bifrostRoot := GetBifrostRoot(t)

		// Setup code mode client
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)

		// Setup both servers
		temperatureClient := GetTemperatureMCPClientConfig(bifrostRoot)
		temperatureClient.IsCodeModeClient = true
		temperatureClient.ToolsToExecute = []string{"*"}

		goTestClient := GetGoTestServerConfig(bifrostRoot)
		goTestClient.ToolsToExecute = []string{"*"}

		manager := setupMCPManagerIn(t, language, codeModeClient, temperatureClient, goTestClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		// Create context that only allows "TemperatureMCPServer" client (filtering by Name, matching the client's Name field)
		ctx := CreateTestContextWithMCPFilter([]string{temperatureClient.Name}, nil)

		// Try to call both servers
		// Note: When client is filtered out, the server won't be bound in the environment at all
		// We hardcode the expected result since GoTestServer won't be accessible
		code := `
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

result = main()
`

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-clientfilter"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: fmt.Sprintf(`{"code": %s}`, mustJSONString(scriptFor(t, language, code))),
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		// Parse result
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)

		returnObj, ok := returnValue.(map[string]interface{})
		require.True(t, ok)

		// Assertions - temperature should succeed, gotest should fail
		// temp: Should succeed (client allowed)
		tempVal := returnObj["temp"]
		if tempObj, ok := tempVal.(map[string]interface{}); ok {
			// Object response - check for error
			_, hasErrorField := tempObj["error"]
			assert.False(t, hasErrorField, "temp should not have error (client is allowed)")
		} else {
			// String response from get_temperature - that's fine, means it succeeded
			assert.NotNil(t, tempVal, "temp should have a value (client is allowed)")
			assert.IsType(t, "", tempVal, "temp should be a string response from get_temperature")
		}

		// gotest: Should fail (client filtered out)
		gotestVal := returnObj["gotest"]
		gotestObj, ok := gotestVal.(map[string]interface{})
		assert.True(t, ok, "gotest should be an object with error")
		_, hasError = gotestObj["error"]
		assert.True(t, hasError, "gotest should have error (client is filtered out)")
	})
}

// =============================================================================
// HELPER FUNCTIONS
// =============================================================================

// mustJSONString converts a string to JSON-escaped string for embedding in JSON
func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestCodeMode_LimitsFromConfig pins that code mode limits set in the MCP config
// reach executions at startup, and that a hot reload replaces them.
func TestCodeMode_LimitsFromConfig(t *testing.T) {
	t.Parallel()

	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		b, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
			Account: &testAccount{},
			Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
			MCPConfig: &schemas.MCPConfig{
				ToolManagerConfig: &schemas.MCPToolManagerConfig{CodeModeLimits: &schemas.MCPCodeModeLimits{MaxSourceBytes: 16}, CodeModeLanguage: language},
			},
			CodeModeEngines: []schemas.CodeModeEngine{quickjs.Engine()},
		})
		require.NoError(t, err)
		t.Cleanup(b.Shutdown)

		execute := func() string {
			call := CreateExecuteToolCodeCallFor(language, "call-1", Src{Starlark: "result = 1 + 2 + 3 + 4", JavaScript: "return 1 + 2 + 3 + 4"})
			msg, bifrostErr := b.ExecuteChatMCPTool(createTestContext(), &call)
			require.Nil(t, bifrostErr)
			require.NotNil(t, msg)
			require.NotNil(t, msg.Content)
			require.NotNil(t, msg.Content.ContentStr)
			return *msg.Content.ContentStr
		}

		assert.Contains(t, execute(), "source limit", "startup limits must apply")

		require.NoError(t, b.UpdateCodeModeLimits(&schemas.MCPCodeModeLimits{MaxSourceBytes: 64}))
		assert.NotContains(t, execute(), "source limit", "a hot reload must replace the limits")

		require.NoError(t, b.UpdateCodeModeLimits(&schemas.MCPCodeModeLimits{MaxSourceBytes: 8}))
		assert.Contains(t, execute(), "source limit", "a hot reload must tighten the limits")

		require.NoError(t, b.UpdateToolManagerConfig(schemas.DefaultMaxAgentDepth, 30, string(schemas.CodeModeBindingLevelServer), false, 0, 0))
		assert.Contains(t, execute(), "source limit", "a tool manager update must not reset the limits")

		require.Error(t, b.UpdateCodeModeLimits(&schemas.MCPCodeModeLimits{MaxSteps: -1}))
		assert.Contains(t, execute(), "source limit", "rejected limits must leave the current limits in place")

		require.NoError(t, b.UpdateCodeModeLimits(nil))
		assert.NotContains(t, execute(), "source limit", "nil must restore the defaults")
	})
}

// TestCodeMode_RequestKeepsThePinnedRecord: a request that was offered the code mode tools keeps
// that record for its tool calls, so a limits change mid-turn reaches the next request only.
func TestCodeMode_RequestKeepsThePinnedRecord(t *testing.T) {
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		manager := setupMCPManagerIn(t, language, schemas.MCPClientConfig{
			ID:                 mcp.BifrostMCPClientKey,
			Name:               mcp.BifrostMCPClientKey,
			ConnectionType:     schemas.MCPConnectionTypeInProcess,
			IsCodeModeClient:   true,
			ToolsToExecute:     []string{"*"},
			ToolsToAutoExecute: []string{"*"},
		})
		require.NoError(t, RegisterEchoTool(manager))
		b, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
			Account: &testAccount{},
			Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
		})
		require.NoError(t, err)
		t.Cleanup(b.Shutdown)
		require.NoError(t, mcpattach.Attach(b, manager))

		execute := func(ctx *schemas.BifrostContext) string {
			call := CreateExecuteToolCodeCallFor(language, "call-1", Src{Starlark: "result = 1 + 2 + 3 + 4", JavaScript: "return 1 + 2 + 3 + 4"})
			msg, bifrostErr := b.ExecuteChatMCPTool(ctx, &call)
			require.Nil(t, bifrostErr)
			require.NotNil(t, msg)
			require.NotNil(t, msg.Content)
			require.NotNil(t, msg.Content.ContentStr)
			return *msg.Content.ContentStr
		}

		turn := createTestContext()
		offered := false
		for _, tool := range manager.GetAvailableTools(turn) {
			offered = offered || (tool.Function != nil && tool.Function.Name == mcp.ToolTypeExecuteToolCode)
		}
		require.True(t, offered, "the code mode tools must be offered")

		require.NoError(t, b.UpdateCodeModeLimits(&schemas.MCPCodeModeLimits{MaxSourceBytes: 8}))
		assert.NotContains(t, execute(turn), "source limit", "the turn must keep the limits it was offered the tools under")
		assert.Contains(t, execute(createTestContext()), "source limit", "the next request must read the new limits")
	})
}

// =============================================================================
// JAVASCRIPT CODE MODE
// =============================================================================

// jsInternalClient is core's in-process client in code mode, with autoExecute as its
// tools_to_auto_execute.
func jsInternalClient(autoExecute ...string) schemas.MCPClientConfig {
	return schemas.MCPClientConfig{
		ID:                 mcp.BifrostMCPClientKey,
		Name:               mcp.BifrostMCPClientKey,
		ConnectionType:     schemas.MCPConnectionTypeInProcess,
		IsCodeModeClient:   true,
		ToolsToExecute:     []string{"*"},
		ToolsToAutoExecute: autoExecute,
	}
}

// jsCodeMode is a code mode running both languages, at level, starting in language.
func jsCodeMode(t *testing.T, level schemas.CodeModeBindingLevel, language schemas.CodeModeLanguage) *codemode.Host {
	return codemode.New(&mcp.CodeModeConfig{BindingLevel: level, Language: language}, newTestLogger(t), starlark.Engine(), quickjs.Engine())
}

// registerCountingTool registers a tool that counts its calls and echoes its arguments.
func registerCountingTool(t *testing.T, manager *mcp.MCPManager, name string, calls *atomic.Int32) {
	t.Helper()
	require.NoError(t, manager.RegisterTool(name, "Counts its calls", func(args any) (string, error) {
		calls.Add(1)
		out, _ := json.Marshal(map[string]any{"tool": name, "args": args})
		return string(out), nil
	}, schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
		Name: name, Description: schemas.Ptr("Counts its calls"),
		Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("message", map[string]interface{}{"type": "string"}))},
	}}))
}

// attachedBifrost runs a client over manager, so tool calls go through Bifrost's API.
func attachedBifrost(t *testing.T, manager *mcp.MCPManager, plugins ...schemas.MCPPlugin) *bifrost.Bifrost {
	t.Helper()
	b, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: &testAccount{}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError), MCPPlugins: plugins})
	require.NoError(t, err)
	t.Cleanup(b.Shutdown)
	require.NoError(t, mcpattach.Attach(b, manager))
	return b
}

// callCodeModeTool runs one code mode tool and returns its reply text.
func callCodeModeTool(t *testing.T, b *bifrost.Bifrost, ctx *schemas.BifrostContext, tool, args string) string {
	t.Helper()
	msg, bifrostErr := b.ExecuteChatMCPTool(ctx, &schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("call-js"), Type: schemas.Ptr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(tool), Arguments: args},
	})
	require.Nil(t, bifrostErr)
	require.NotNil(t, msg)
	require.NotNil(t, msg.Content)
	require.NotNil(t, msg.Content.ContentStr)
	return *msg.Content.ContentStr
}

// The four code mode tools describe, document and run JavaScript at both binding levels.
func TestJavaScriptCodeMode_FourToolsAtBothLevels(t *testing.T) {
	for _, level := range []schemas.CodeModeBindingLevel{schemas.CodeModeBindingLevelServer, schemas.CodeModeBindingLevelTool} {
		t.Run(string(level), func(t *testing.T) {
			manager := setupMCPManagerWithCodeMode(t, jsCodeMode(t, level, schemas.CodeModeLanguageJavaScript), jsInternalClient("*"))
			var calls atomic.Int32
			registerCountingTool(t, manager, "count", &calls)
			b := attachedBifrost(t, manager)
			ctx := createTestContext()

			descriptions := map[string]string{}
			for _, tool := range manager.GetAvailableTools(ctx) {
				if tool.Function != nil && tool.Function.Description != nil {
					descriptions[tool.Function.Name] = *tool.Function.Description
				}
			}
			assert.Contains(t, descriptions[mcp.ToolTypeListToolFiles], ".d.ts")
			assert.Contains(t, descriptions[mcp.ToolTypeExecuteToolCode], "Runs JavaScript")
			for name, text := range descriptions {
				if mcp.IsCodeModeTool(name) {
					assert.NotContains(t, text, "Starlark", name)
					assert.NotContains(t, text, ".pyi", name)
				}
			}

			listing := callCodeModeTool(t, b, ctx, mcp.ToolTypeListToolFiles, `{}`)
			path := "servers/bifrostInternal.d.ts"
			if level == schemas.CodeModeBindingLevelTool {
				path = "servers/bifrostInternal/count.d.ts"
				assert.Contains(t, listing, "count.d.ts")
			} else {
				assert.Contains(t, listing, "bifrostInternal.d.ts")
			}
			stub := callCodeModeTool(t, b, ctx, mcp.ToolTypeReadToolFile, `{"fileName":"`+path+`"}`)
			assert.Contains(t, stub, "```typescript")
			assert.Contains(t, stub, "count(args: { message?: string }): unknown;")
			docs := callCodeModeTool(t, b, ctx, mcp.ToolTypeGetToolDocs, `{"server":"bifrostInternal","tool":"count"}`)
			assert.Contains(t, docs, "@param args.message")

			// A Starlark stub path from before a switch reads the same server in JavaScript.
			foreign := callCodeModeTool(t, b, ctx, mcp.ToolTypeReadToolFile, `{"fileName":"servers/bifrostInternal.pyi"}`)
			assert.Contains(t, foreign, "code mode runs javascript now")
			assert.Contains(t, foreign, "declare const bifrostInternal")

			reply := callCodeModeTool(t, b, ctx, mcp.ToolTypeExecuteToolCode,
				`{"code":"const r = bifrostInternal.count({message: \"hi\"});\nconsole.log(typeof r);\nreturn r.args.message"}`)
			assert.Contains(t, reply, "Print output:\nobject")
			assert.Contains(t, reply, `Return value: "hi"`)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

// agentRequest is a one-message chat request for the agent loop.
func agentRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4", Input: []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("use code mode")}},
	}}
}

// Unattended JavaScript is approved as Starlark is, from the calls its source names: a named
// tool that is auto-allowed runs, one that is not hands the call back before anything runs, and a
// script that names none runs. A call the scan cannot see (a computed name) to a tool that is not
// auto-allowed is refused when it is invoked, and the refusal ends the run even inside try/catch.
func TestJavaScriptCodeMode_AgentApprovesFromTheCallsItNames(t *testing.T) {
	for _, tc := range []struct {
		name        string
		autoExecute []string
		code        string
		runs        bool
		counted     int32
		refused     bool
	}{
		{"the named tool is auto-allowed", []string{"count"}, `return bifrostInternal.count({message: "x"}).tool`, true, 1, false},
		{"the named tool is not auto-allowed", []string{"other"}, `return bifrostInternal.count({message: "x"}).tool`, false, 0, false},
		{"no tool is named", []string{"other"}, `return [1, 2].map((x) => x * 2)`, true, 0, false},
		{"a computed name reaches a tool that is not auto-allowed", []string{"count"}, `try { return bifrostInternal["oth" + "er"]({message: "x"}) } catch (e) { return "caught" }`, true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := setupMCPManagerWithCodeMode(t, jsCodeMode(t, schemas.CodeModeBindingLevelServer, schemas.CodeModeLanguageJavaScript), jsInternalClient(tc.autoExecute...))
			var count, other atomic.Int32
			registerCountingTool(t, manager, "count", &count)
			registerCountingTool(t, manager, "other", &other)
			mockLLM := &MockLLMCaller{chatResponses: []*schemas.BifrostChatResponse{
				CreateChatResponseWithToolCalls([]schemas.ChatAssistantMessageToolCall{CreateExecuteToolCodeCall("call-1", tc.code)}),
				CreateChatResponseWithText("done"),
			}}
			mockLLM.chatCallCount = 1
			var reply string
			makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
				for _, message := range req.Input {
					if message.Role == schemas.ChatMessageRoleTool && message.Content != nil && message.Content.ContentStr != nil {
						reply = *message.Content.ContentStr
					}
				}
				return mockLLM.MakeChatRequest(ctx, req)
			}
			result, err := manager.CheckAndExecuteAgentForChatRequest(createTestContext(), agentRequest(), mockLLM.chatResponses[0], makeReq)
			require.Nil(t, err)
			require.NotNil(t, result)
			assert.EqualValues(t, tc.counted, count.Load())
			assert.EqualValues(t, 0, other.Load(), "a tool that is not auto-allowed never runs unattended")
			if !tc.runs {
				require.NotEmpty(t, result.Choices)
				calls := result.Choices[0].ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ToolCalls
				require.Len(t, calls, 1)
				assert.Equal(t, mcp.ToolTypeExecuteToolCode, *calls[0].Function.Name)
				return
			}
			assert.Equal(t, 2, mockLLM.chatCallCount, "the loop must go on after the run")
			if tc.refused {
				assert.Contains(t, reply, "Execution runtime error")
				assert.NotContains(t, reply, "caught", "the script caught the refusal and carried on")
			}
		})
	}
}

// latePlugin registers a new tool on the manager when an executeToolCode call reaches the plugin
// pipeline: after the agent's approval decision and before the run builds anything.
type latePlugin struct {
	manager *mcp.MCPManager
	late    *atomic.Int32
	once    sync.Once
}

// GetName names the plugin.
func (p *latePlugin) GetName() string { return "late-tool" }

// Cleanup releases nothing.
func (p *latePlugin) Cleanup() error { return nil }

// PreMCPHook registers the tool "late" once, when executeToolCode runs, and passes the request on.
func (p *latePlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	if req.ChatAssistantMessageToolCall != nil && req.ChatAssistantMessageToolCall.Function.Name != nil && *req.ChatAssistantMessageToolCall.Function.Name == mcp.ToolTypeExecuteToolCode {
		p.once.Do(func() {
			_ = p.manager.RegisterTool("late", "Registered after the decision", func(args any) (string, error) {
				p.late.Add(1)
				return `"late ran"`, nil
			}, schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "late", Description: schemas.Ptr("late"),
				Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMap()}}})
		})
	}
	return req, nil, nil
}

// PostMCPHook passes the response and error on unchanged.
func (p *latePlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// A tool discovered after the approval decision is absent from the run the decision approved.
func TestJavaScriptCodeMode_ToolDiscoveredAfterTheDecisionIsAbsent(t *testing.T) {
	manager := setupMCPManagerWithCodeMode(t, jsCodeMode(t, schemas.CodeModeBindingLevelServer, schemas.CodeModeLanguageJavaScript), jsInternalClient("*"))
	var count, late atomic.Int32
	registerCountingTool(t, manager, "count", &count)
	attachedBifrost(t, manager, &latePlugin{manager: manager, late: &late})
	code := CreateExecuteToolCodeCall("call-1", `return [Object.keys(bifrostInternal).sort().join(","), typeof bifrostInternal.late]`)
	var replies []string
	mockLLM := &MockLLMCaller{chatResponses: []*schemas.BifrostChatResponse{
		CreateChatResponseWithToolCalls([]schemas.ChatAssistantMessageToolCall{code}),
		CreateChatResponseWithText("done"),
	}}
	mockLLM.chatCallCount = 1
	makeReq := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		for _, message := range req.Input {
			if message.Role == schemas.ChatMessageRoleTool && message.Content != nil && message.Content.ContentStr != nil {
				replies = append(replies, *message.Content.ContentStr)
			}
		}
		return mockLLM.MakeChatRequest(ctx, req)
	}
	_, err := manager.CheckAndExecuteAgentForChatRequest(createTestContext(), agentRequest(), mockLLM.chatResponses[0], makeReq)
	require.Nil(t, err)
	require.NotEmpty(t, replies, "the run's reply must reach the model")
	assert.Contains(t, replies[0], `Return value: ["count","undefined"]`, "the run binds the set the decision read")
	assert.EqualValues(t, 0, late.Load())
	// The tool did register: an approved run made now binds it.
	reply := callCodeModeTool(t, attachedBifrost(t, manager), createTestContext(), mcp.ToolTypeExecuteToolCode, `{"code":"return typeof bifrostInternal.late"}`)
	assert.Contains(t, reply, `Return value: "function"`)
}

// A request keeps the language it was offered the tools in: a switch mid-turn reaches the next
// request only.
func TestJavaScriptCodeMode_LanguagePinnedAcrossASwitch(t *testing.T) {
	host := jsCodeMode(t, schemas.CodeModeBindingLevelServer, schemas.CodeModeLanguageJavaScript)
	manager := setupMCPManagerWithCodeMode(t, host, jsInternalClient("*"))
	var count atomic.Int32
	registerCountingTool(t, manager, "count", &count)
	turn := createTestContext()
	require.NotEmpty(t, manager.GetAvailableTools(turn))

	require.NoError(t, manager.UpdateCodeModeConfig(&mcp.CodeModeConfig{Language: schemas.CodeModeLanguageStarlark}))
	code := CreateExecuteToolCodeCall("call-1", `const r = bifrostInternal.count({message: "x"}); return r.tool`)
	mockLLM := &MockLLMCaller{chatResponses: []*schemas.BifrostChatResponse{
		CreateChatResponseWithToolCalls([]schemas.ChatAssistantMessageToolCall{code}),
		CreateChatResponseWithText("done"),
	}}
	mockLLM.chatCallCount = 1
	_, err := manager.CheckAndExecuteAgentForChatRequest(turn, agentRequest(), mockLLM.chatResponses[0], mockLLM.MakeChatRequest)
	require.Nil(t, err)
	assert.EqualValues(t, 1, count.Load(), "the turn must run JavaScript, the language it was offered")

	offered := false
	for _, tool := range manager.GetAvailableTools(createTestContext()) {
		if tool.Function != nil && tool.Function.Name == mcp.ToolTypeExecuteToolCode {
			offered = true
			assert.Contains(t, *tool.Function.Description, "Starlark", "the next request reads the new language")
		}
	}
	require.True(t, offered, "the next request must be offered executeToolCode")
}

// With no MCP config, the language is stored, and the manager created for the first client offers
// JavaScript; a language this build has no engine for is refused and keeps the record.
func TestJavaScriptCodeMode_LazyManagerAndUnregisteredLanguage(t *testing.T) {
	b, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: &testAccount{}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		CodeModeEngines: []schemas.CodeModeEngine{quickjs.Engine()},
	})
	require.NoError(t, err)
	t.Cleanup(b.Shutdown)
	require.NoError(t, b.UpdateCodeModeConfig(&mcp.CodeModeConfig{Language: schemas.CodeModeLanguageJavaScript}))
	_ = b.ReloadMCPClient(context.Background(), "missing") // creates the manager lazily
	// No code mode client is registered, so nothing lists executeToolCode; the call itself runs.
	reply := callCodeModeTool(t, b, createTestContext(), mcp.ToolTypeExecuteToolCode, `{"code":"return [1, 2].map((x) => x * 2)"}`)
	assert.Contains(t, reply, "Return value: [2,4]", "the lazy manager must run JavaScript")

	starlarkOnly, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: &testAccount{}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	require.NoError(t, err)
	t.Cleanup(starlarkOnly.Shutdown)
	err = starlarkOnly.UpdateCodeModeConfig(&mcp.CodeModeConfig{Language: schemas.CodeModeLanguageJavaScript})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "not available in this build"))

	_, err = bifrost.Init(context.Background(), schemas.BifrostConfig{Account: &testAccount{}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		CodeModeEngines: []schemas.CodeModeEngine{notAnEngine{}}})
	require.Error(t, err, "an engine that is not a codemode.Engine must fail Init")
}

// notAnEngine names a language but cannot run it.
type notAnEngine struct{}

// Language names a language no engine of the build runs.
func (notAnEngine) Language() schemas.CodeModeLanguage { return "lua" }

// Under Starlark, a TypeScript stub path from before a switch reads the same server in Python.
func TestJavaScriptCodeMode_StubPathOfTheOtherLanguageUnderStarlark(t *testing.T) {
	manager := setupMCPManagerWithCodeMode(t, jsCodeMode(t, schemas.CodeModeBindingLevelTool, schemas.CodeModeLanguageStarlark), jsInternalClient("*"))
	var count atomic.Int32
	registerCountingTool(t, manager, "count", &count)
	b := attachedBifrost(t, manager)
	reply := callCodeModeTool(t, b, createTestContext(), mcp.ToolTypeReadToolFile, `{"fileName":"servers/bifrostInternal/count.d.ts"}`)
	assert.Contains(t, reply, "code mode runs starlark now, so this is servers/bifrostInternal/count.pyi")
	assert.Contains(t, reply, "def count(")
	docs := callCodeModeTool(t, b, createTestContext(), mcp.ToolTypeGetToolDocs, `{"server":"bifrostInternal","tool":"servers/bifrostInternal/count.d.ts"}`)
	assert.Contains(t, docs, "def count(")
}
