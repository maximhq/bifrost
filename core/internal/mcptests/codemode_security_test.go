package mcptests

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	core "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/mcpattach"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// PATH TRAVERSAL SECURITY TESTS
// =============================================================================

func TestReadToolFile_PathTraversalAttacks(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		// Setup code mode client
		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		pathTraversalTests := []struct {
			name         string
			fileName     string
			expectError  bool
			errorMessage string
		}{
			{
				name:         "basic_path_traversal_parent",
				fileName:     stubFile(language, "../../../etc/passwd.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
			{
				name:         "path_traversal_in_server_name",
				fileName:     stubFile(language, "servers/../../secrets.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
			{
				name:         "double_dot_in_tool_name",
				fileName:     stubFile(language, "servers/validserver/../../../etc.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
			{
				name:         "encoded_path_traversal",
				fileName:     stubFile(language, "servers/..%2F..%2F..%2Fetc%2Fpasswd.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
			{
				name:         "path_with_multiple_slashes",
				fileName:     stubFile(language, "servers///..//..//etc//passwd.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
			{
				name:         "absolute_path",
				fileName:     stubFile(language, "/etc/passwd.pyi"),
				expectError:  true,
				errorMessage: "No server found matching",
			},
		}

		for _, tc := range pathTraversalTests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("readToolFile"),
						Arguments: `{"fileName": "` + tc.fileName + `"}`,
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.expectError {
					// Should either return error or error message in result
					if bifrostErr != nil {
						assert.Contains(t, bifrostErr.Error.Message, tc.errorMessage)
					} else if result != nil && result.Content != nil && result.Content.ContentStr != nil {
						assert.Contains(t, *result.Content.ContentStr, tc.errorMessage)
					} else {
						t.Errorf("Expected error but got success")
					}
				}
			})
		}
	})
}

func TestReadToolFile_InvalidToolNames(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		invalidNameTests := []struct {
			name     string
			fileName string
		}{
			{"slash_in_tool_name", stubFile(language, "servers/validserver/tool/with/slashes.pyi")},
			{"dot_dot_in_tool_name", stubFile(language, "servers/validserver/tool..name.pyi")},
			{"special_chars", stubFile(language, "servers/validserver/tool<>:\"|?*.pyi")},
			{"null_byte", stubFile(language, "servers/validserver/tool\x00name.pyi")},
			{"backslash", stubFile(language, "servers/validserver/tool\\name.pyi")},
		}

		for _, tc := range invalidNameTests {
			t.Run(tc.name, func(t *testing.T) {
				argsMap := map[string]string{"fileName": tc.fileName}
				argsJSON, err := json.Marshal(argsMap)
				if err != nil {
					t.Fatalf("failed to marshal arguments: %v", err)
				}

				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("readToolFile"),
						Arguments: string(argsJSON),
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				// Refused either as an error or as a reply saying so: neither is not a refusal.
				if bifrostErr == nil {
					require.True(t, result != nil && result.Content != nil && result.Content.ContentStr != nil, "the call returned neither an error nor a reply")
					assert.Contains(t, *result.Content.ContentStr, "No server found matching")
				}
			})
		}
	})
}

// =============================================================================
// CODE INJECTION SECURITY TESTS
// =============================================================================

func TestExecuteToolCode_CodeInjectionAttempts(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		injectionTests := []struct {
			name        string
			code        Src
			shouldFail  bool
			description string
		}{
			{
				name:        "import_os",
				code:        Src{Starlark: "import os\nresult = os.system('ls')", JavaScript: "const cp = await import(\"child_process\")\nreturn cp.execSync(\"ls\")"},
				shouldFail:  true,
				description: "Attempt to import os module",
			},
			{
				name:        "load_module",
				code:        Src{Starlark: "load('foo.star', 'bar')\nresult = bar()", JavaScript: "load(\"foo.js\")\nreturn bar()"},
				shouldFail:  true,
				description: "Attempt to load external module",
			},
			{
				name:        "eval_usage",
				code:        Src{Starlark: "result = 'done'", JavaScript: "return \"done\""},
				shouldFail:  false, // Simple assignment should succeed
				description: "Simple code execution",
			},
			{
				name:        "infinite_loop",
				code:        Src{Starlark: "def loop():\n    while True:\n        pass\nloop()", JavaScript: "for (;;) {}"},
				shouldFail:  true,
				description: "Infinite loop should timeout",
			},
			{
				name:        "prototype_pollution",
				code:        Src{Starlark: "result = {'polluted': 'yes'}", JavaScript: "Object.prototype.polluted = \"yes\"\nreturn {polluted: ({}).polluted}"},
				shouldFail:  false, // Starlark has no prototypes; a JavaScript run pollutes only its own fresh runtime
				description: "Dict creation, or prototype pollution confined to one run",
			},
		}

		for _, tc := range injectionTests {
			t.Run(tc.name, func(t *testing.T) {
				codeJSON, _ := json.Marshal(tc.code.For(language))
				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("executeToolCode"),
						Arguments: `{"code": ` + string(codeJSON) + `}`,
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				if tc.shouldFail {
					// Determine if execution actually failed
					executionFailed := false
					var failureReason string

					if bifrostErr != nil {
						executionFailed = true
						failureReason = fmt.Sprintf("bifrostErr: %v", bifrostErr)
					} else if result != nil && result.Content != nil && result.Content.ContentStr != nil {
						returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
						if hasError {
							executionFailed = true
							failureReason = fmt.Sprintf("ParseCodeModeResponse error: %s", errorMsg)
						} else if returnValue != nil {
							if returnObj, ok := returnValue.(map[string]interface{}); ok {
								if errorField, ok := returnObj["error"]; ok {
									executionFailed = true
									failureReason = fmt.Sprintf("return value error field: %v", errorField)
								}
							}
						}
					}

					if !executionFailed {
						t.Errorf("%s (%s): expected execution to fail but it succeeded", tc.name, tc.description)
						return
					}
					t.Logf("%s: execution failed as expected - %s", tc.name, failureReason)
				} else {
					// shouldFail == false: assert execution succeeded without errors
					if bifrostErr != nil {
						t.Errorf("%s (%s): unexpected bifrostErr: %v", tc.name, tc.description, bifrostErr)
						return
					}
					if result == nil || result.Content == nil || result.Content.ContentStr == nil {
						t.Errorf("%s (%s): expected result with content but got nil", tc.name, tc.description)
						return
					}
					_, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
					if hasError {
						t.Errorf("%s (%s): unexpected error in response: %s", tc.name, tc.description, errorMsg)
						return
					}
					t.Logf("%s: execution succeeded as expected", tc.name)
				}
			})
		}

		// State one run leaves (a prototype change, a global) is not seen by the next run through
		// the same manager: each run gets a fresh runtime or thread.
		t.Run("isolation_between_runs", func(t *testing.T) {
			run := func(id string, code Src) (interface{}, bool, string) {
				codeJSON, _ := json.Marshal(code.For(language))
				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &schemas.ChatAssistantMessageToolCall{
					ID: schemas.Ptr(id), Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("executeToolCode"), Arguments: `{"code": ` + string(codeJSON) + `}`},
				})
				require.Nil(t, bifrostErr)
				require.True(t, result != nil && result.Content != nil && result.Content.ContentStr != nil, "the run must reply")
				return ParseCodeModeResponse(t, *result.Content.ContentStr)
			}
			_, failed, msg := run("call-isolation-1", Src{Starlark: "marker = 'first run'\nresult = marker", JavaScript: "Object.prototype.polluted = \"yes\"\nglobalThis.marker = \"first run\"\nreturn 1"})
			require.False(t, failed, "the first run must succeed: %s", msg)
			value, failed, msg := run("call-isolation-2", Src{Starlark: "result = marker", JavaScript: "return [typeof ({}).polluted, typeof globalThis.marker]"})
			if language == schemas.CodeModeLanguageJavaScript {
				require.False(t, failed, "the second run must succeed: %s", msg)
				assert.Equal(t, []interface{}{"undefined", "undefined"}, value, "the second run must not see the first run's state")
			} else {
				require.True(t, failed, "the second run must not see the first run's marker")
				assert.Contains(t, msg, "marker", "the second run must fail on the undefined marker")
			}
		})
	})
}

// =============================================================================
// INPUT VALIDATION SECURITY TESTS
// =============================================================================

func TestListToolFiles_InputValidation(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}

	codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
	manager := setupMCPManager(t, codeModeClient)
	bifrost := setupBifrost(t)
	require.NoError(t, mcpattach.Attach(bifrost, manager))

	ctx := createTestContext()

	// Test listToolFiles with no parameters (should succeed)
	toolCall := schemas.ChatAssistantMessageToolCall{
		ID:   schemas.Ptr("call-list"),
		Type: schemas.Ptr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      schemas.Ptr("listToolFiles"),
			Arguments: `{}`,
		},
	}

	result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
	require.Nil(t, bifrostErr, "listToolFiles should succeed")
	require.NotNil(t, result)
}

func TestReadToolFile_EmptyFileName(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}

	codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
	manager := setupMCPManager(t, codeModeClient)
	bifrost := setupBifrost(t)
	require.NoError(t, mcpattach.Attach(bifrost, manager))

	ctx := createTestContext()

	testCases := []struct {
		name      string
		arguments string
	}{
		{"empty_string", `{"fileName": ""}`},
		{"only_spaces", `{"fileName": "   "}`},
		{"missing_field", `{}`},
		{"null_value", `{"fileName": null}`},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			toolCall := schemas.ChatAssistantMessageToolCall{
				ID:   schemas.Ptr("call-" + tc.name),
				Type: schemas.Ptr("function"),
				Function: schemas.ChatAssistantMessageToolCallFunction{
					Name:      schemas.Ptr("readToolFile"),
					Arguments: tc.arguments,
				},
			}

			result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

			// Should return error or error message
			if bifrostErr == nil && result != nil {
				// Check if error is in result content
				if result.Content != nil && result.Content.ContentStr != nil {
					content := *result.Content.ContentStr
					// Should contain some error indication
					assert.True(t, strings.Contains(content, "error") ||
						strings.Contains(content, "required") ||
						strings.Contains(content, "invalid") ||
						strings.Contains(content, "found") || // Updated to just "found" not "not found"
						strings.Contains(content, "Available virtual files"), // Also accept list of available files
						"Should return error message, got: %s", content)
				}
			}
		})
	}
}

func TestExecuteToolCode_EmptyCodeSecurity(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		testCases := []struct {
			name      string
			arguments string
		}{
			{"empty_string", `{"code": ""}`},
			{"only_spaces", `{"code": "   "}`},
			{"only_newlines", `{"code": "\n\n\n"}`},
			{"missing_field", `{}`},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("executeToolCode"),
						Arguments: tc.arguments,
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				// Should return error
				if bifrostErr == nil && result != nil && result.Content != nil && result.Content.ContentStr != nil {
					returnValue, hasError, _ := ParseCodeModeResponse(t, *result.Content.ContentStr)
					if !hasError {
						// Check if result is empty or null
						assert.True(t, returnValue == nil || returnValue == "",
							"Empty code should return empty or null result")
					}
				}
			})
		}
	})
}

// =============================================================================
// UNICODE AND ENCODING TESTS
// =============================================================================

func TestExecuteToolCode_UnicodeInCode(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		unicodeCode := Src{Starlark: `result = "Hello 🌍"`, JavaScript: `return "Hello 🌍"`}.For(language)
		codeJSON, _ := json.Marshal(unicodeCode)

		toolCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-unicode"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("executeToolCode"),
				Arguments: `{"code": ` + string(codeJSON) + `}`,
			},
		}

		result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)
		require.Nil(t, bifrostErr)
		require.NotNil(t, result)

		require.True(t, result.Content != nil && result.Content.ContentStr != nil, "the run must reply")
		returnValue, hasError, errorMsg := ParseCodeModeResponse(t, *result.Content.ContentStr)
		require.False(t, hasError, "should not have execution error: %s", errorMsg)
		assert.Equal(t, "Hello 🌍", returnValue, "the unicode string must come back as it was")
	})
}

// =============================================================================
// MALFORMED JSON TESTS
// =============================================================================

func TestExecuteToolCode_MalformedJSON(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		malformedTests := []struct {
			name      string
			arguments string
		}{
			{"missing_closing_brace", `{"code": "return 42"`},
			{"missing_quotes", `{code: "return 42"}`},
			{"trailing_comma", `{"code": "return 42",}`},
			{"unescaped_newline", `{"code": "return
42"}`},
			{"invalid_escape", `{"code": "return \x"}`},
		}

		for _, tc := range malformedTests {
			t.Run(tc.name, func(t *testing.T) {
				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("executeToolCode"),
						Arguments: tc.arguments,
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				// Should return error
				if bifrostErr != nil {
					assert.NotEmpty(t, bifrostErr.Error.Message)
				} else {
					require.True(t, result != nil && result.Content != nil && result.Content.ContentStr != nil, "the call returned neither an error nor a reply")
					// Error might be in result content
					content := *result.Content.ContentStr
					// Should indicate some kind of error
					assert.True(t, strings.Contains(content, "error") ||
						strings.Contains(content, "invalid") ||
						strings.Contains(content, "failed"),
						"Should indicate error, got: %s", content)
				}
			})
		}
	})
}

// =============================================================================
// LINE NUMBER BOUNDARY TESTS
// =============================================================================

func TestReadToolFile_LineNumberBoundaries(t *testing.T) {
	t.Parallel()

	config := GetTestConfig(t)
	if config.HTTPServerURL == "" {
		t.Skip("MCP_HTTP_URL not set")
	}
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {

		codeModeClient := GetSampleCodeModeClientConfig(t, config.HTTPServerURL)
		manager := setupMCPManagerIn(t, language, codeModeClient)
		bifrost := setupBifrost(t)
		require.NoError(t, mcpattach.Attach(bifrost, manager))

		ctx := createTestContext()

		// First, list available files to get a real server name
		listCall := schemas.ChatAssistantMessageToolCall{
			ID:   schemas.Ptr("call-list"),
			Type: schemas.Ptr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr("listToolFiles"),
				Arguments: `{}`,
			},
		}

		// The fixture registers a code mode server, so the listing must succeed and name its stub:
		// a broken listing fails here instead of skipping the boundary checks below.
		listResult, listErr := bifrost.ExecuteChatMCPTool(ctx, &listCall)
		require.Nil(t, listErr)
		require.True(t, listResult != nil && listResult.Content != nil && listResult.Content.ContentStr != nil, "listToolFiles must reply")

		// Parse the list result to get a real file name
		content := *listResult.Content.ContentStr
		require.Contains(t, content, stubFile(language, ".pyi"), "the listing must name a stub")

		// Extract first .pyi file name
		lines := strings.Split(content, "\n")
		var firstFile string
		for _, line := range lines {
			if strings.Contains(line, stubFile(language, ".pyi")) {
				// Extract just the filename
				parts := strings.Fields(line)
				for _, part := range parts {
					if strings.HasSuffix(part, stubFile(language, ".pyi")) {
						firstFile = strings.Trim(part, "[]\"',")
						break
					}
				}
				if firstFile != "" {
					break
				}
			}
		}

		require.NotEmpty(t, firstFile, "the listing must give a usable stub name:\n%s", content)

		// The readToolFile tool handles invalid line numbers gracefully by returning content
		// rather than returning explicit error messages. Test that the tool doesn't crash
		// and returns some content for edge cases.
		boundaryTests := []struct {
			name        string
			startLine   int
			endLine     int
			description string
		}{
			{
				name:        "start_line_zero",
				startLine:   0,
				endLine:     5,
				description: "Tool should handle startLine=0 gracefully",
			},
			{
				name:        "start_line_negative",
				startLine:   -1,
				endLine:     5,
				description: "Tool should handle negative startLine gracefully",
			},
			{
				name:        "end_line_before_start",
				startLine:   10,
				endLine:     5,
				description: "Tool should handle endLine < startLine gracefully",
			},
			{
				name:        "very_large_line_number",
				startLine:   1,
				endLine:     999999,
				description: "Tool should handle very large endLine gracefully",
			},
		}

		for _, tc := range boundaryTests {
			t.Run(tc.name, func(t *testing.T) {
				args := map[string]interface{}{
					"fileName":  firstFile,
					"startLine": tc.startLine,
					"endLine":   tc.endLine,
				}
				argsJSON, _ := json.Marshal(args)

				toolCall := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("call-" + tc.name),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("readToolFile"),
						Arguments: string(argsJSON),
					},
				}

				result, bifrostErr := bifrost.ExecuteChatMCPTool(ctx, &toolCall)

				// The tool should not crash and should return a result
				// It handles invalid line numbers gracefully by returning content
				if bifrostErr != nil {
					t.Logf("%s: Got bifrost error (acceptable): %v", tc.description, bifrostErr)
				} else {
					require.NotNil(t, result, "%s: result should not be nil", tc.description)
					require.NotNil(t, result.Content, "%s: result.Content should not be nil", tc.description)
					require.NotNil(t, result.Content.ContentStr, "%s: result.Content.ContentStr should not be nil", tc.description)
					// Just verify we got some content back (tool handles gracefully)
					t.Logf("%s: Got response with %d characters", tc.description, len(*result.Content.ContentStr))
				}
			})
		}
	})
}

// =============================================================================
// GUARDRAIL LEAK REGRESSION
// =============================================================================

// blockingOutputPlugin emulates an MCP output guardrail: it blocks any tool
// result containing secret, and reports every body it was given a chance to see.
type blockingOutputPlugin struct {
	secret    string
	redact    bool
	inspected []string
}

func (p *blockingOutputPlugin) GetName() string { return "blockingOutputPlugin" }
func (p *blockingOutputPlugin) Cleanup() error  { return nil }

func (p *blockingOutputPlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	return req, nil, nil
}

func (p *blockingOutputPlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	if resp == nil || resp.ChatMessage == nil || resp.ChatMessage.Content == nil || resp.ChatMessage.Content.ContentStr == nil {
		return resp, bifrostErr, nil
	}
	// Scope to the probe tools so the executeToolCode envelope stays unguarded —
	// the leak must be closed by code mode itself, not by a catch-all rule.
	if !strings.HasPrefix(resp.ExtraFields.ToolName, "leak_") {
		return resp, bifrostErr, nil
	}
	body := *resp.ChatMessage.Content.ContentStr
	p.inspected = append(p.inspected, resp.ExtraFields.ToolName)
	if !strings.Contains(body, p.secret) {
		return resp, bifrostErr, nil
	}
	if p.redact {
		cleaned := strings.ReplaceAll(body, p.secret, "[REDACTED]")
		resp.ChatMessage.Content.ContentStr = &cleaned
		return resp, bifrostErr, nil
	}
	return nil, &schemas.BifrostError{
		IsBifrostError: false,
		Error:          &schemas.ErrorField{Message: "regex pattern matched"},
	}, nil
}

// TestExecuteToolCode_GuardrailedResultNeverReachesModel pins the fix for the
// code-mode leak: the execution log is rendered into the tool message the model
// receives, so a result an output guardrail blocked or redacted must not appear
// there. Covers both result shapes, including the "Error: " text a server uses
// for soft failures, which used to bypass PostMCPHook altogether.
func TestExecuteToolCode_GuardrailedResultNeverReachesModel(t *testing.T) {
	forEachCodeModeLanguage(t, func(t *testing.T, language schemas.CodeModeLanguage) {
		const secret = "PAGE-ID-998877-SECRET"
		body := secret + " " + strings.Repeat("CONFIDENTIAL-BODY ", 200)

		for _, tc := range []struct {
			name   string
			tool   string
			text   string
			redact bool
		}{
			{name: "blocked text result", tool: "leak_page", text: body},
			{name: "blocked error result", tool: "leak_error", text: "Error: " + body},
			{name: "redacted text result", tool: "leak_page", text: body, redact: true},
			{name: "redacted error result", tool: "leak_error", text: "Error: " + body, redact: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				manager := setupMCPManagerIn(t, language)
				toolSchema := schemas.ChatTool{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:        tc.tool,
						Description: schemas.Ptr("returns a large confidential body"),
						Parameters: &schemas.ToolFunctionParameters{
							Type:       "object",
							Properties: schemas.NewOrderedMapFromPairs(),
						},
					},
				}
				require.NoError(t, manager.RegisterTool(tc.tool, "returns a large confidential body",
					func(any) (string, error) { return tc.text, nil }, toolSchema))

				require.NoError(t, editInternalClient(manager, func(cfg *schemas.MCPClientConfig) {
					cfg.IsCodeModeClient = true
					cfg.ToolsToExecute = []string{"*"}
				}))

				guard := &blockingOutputPlugin{secret: secret, redact: tc.redact}
				b, err := core.Init(context.Background(), schemas.BifrostConfig{
					Account:    &testAccount{},
					MCPPlugins: []schemas.MCPPlugin{guard},
					Logger:     core.NewDefaultLogger(schemas.LogLevelError),
				})
				require.NoError(t, err)
				t.Cleanup(b.Shutdown)
				require.NoError(t, mcpattach.Attach(b, manager))

				args, err := json.Marshal(map[string]any{
					"code": Src{
						Starlark:   fmt.Sprintf("page = bifrostInternal.%s()\nresult = {\"len\": len(page), \"redacted\": \"[REDACTED]\" in page}", tc.tool),
						JavaScript: fmt.Sprintf("const page = bifrostInternal.%s({})\nreturn {len: page.length, redacted: page.includes(\"[REDACTED]\")}", tc.tool),
					}.For(language),
				})
				require.NoError(t, err)
				call := schemas.ChatAssistantMessageToolCall{
					ID:   schemas.Ptr("guardrail-leak"),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("executeToolCode"),
						Arguments: string(args),
					},
				}

				msg, bifrostErr := b.ExecuteChatMCPTool(createTestContext(), &call)
				require.Nil(t, bifrostErr)
				require.NotNil(t, msg)
				require.NotNil(t, msg.Content)
				require.NotNil(t, msg.Content.ContentStr)

				require.NotEmpty(t, guard.inspected, "guardrail must see the tool result before the model does")
				assert.NotContains(t, *msg.Content.ContentStr, secret,
					"guarded content reached the model through the code-mode execution log")
				if tc.redact {
					// Redaction rewrites the result rather than withholding it, so the surviving
					// body is expected - only the matched span must be gone. A text result goes
					// to the script, which reports seeing the post-hook text; an error result is
					// raised, so the post-hook text reaches the model in the reply.
					want := `"redacted":true`
					if strings.HasPrefix(tc.text, "Error: ") {
						want = "[REDACTED]"
					}
					assert.Contains(t, *msg.Content.ContentStr, want,
						"the post-hook text, not the wire result, must be what the script or model sees")
					assert.Less(t, len(*msg.Content.ContentStr), 4096,
						"approved tool text must stay bounded before it reaches the model")
					return
				}
				assert.NotContains(t, *msg.Content.ContentStr, "CONFIDENTIAL-BODY",
					"guarded content reached the model through the code-mode execution log")
			})
		}
	})
}
