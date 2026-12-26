package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIResponsesRequest_MarshalJSON_ReasoningMaxTokensAbsent(t *testing.T) {
	tests := []struct {
		name        string
		request     *OpenAIResponsesRequest
		description string
	}{
		{
			name: "reasoning with MaxTokens set should omit max_tokens from output",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("test input"),
				},
				ResponsesParameters: schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						Effort:    schemas.Ptr("high"),
						MaxTokens: schemas.Ptr(1000),
						Summary:   schemas.Ptr("detailed"),
					},
				},
			},
			description: "When Reasoning.MaxTokens is set, it should be absent from JSON output",
		},
		{
			name: "reasoning with all fields set should omit only max_tokens",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("test"),
				},
				ResponsesParameters: schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						Effort:          schemas.Ptr("medium"),
						GenerateSummary: schemas.Ptr("auto"),
						Summary:         schemas.Ptr("concise"),
						MaxTokens:       schemas.Ptr(500),
					},
				},
			},
			description: "All reasoning fields except MaxTokens should be present in output",
		},
		{
			name: "reasoning with nil MaxTokens should not include max_tokens",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("test"),
				},
				ResponsesParameters: schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						Effort:    schemas.Ptr("low"),
						MaxTokens: nil,
					},
				},
			},
			description: "When Reasoning.MaxTokens is nil, max_tokens should not appear in output",
		},
		{
			name: "nil reasoning should not include reasoning field",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("test"),
				},
				ResponsesParameters: schemas.ResponsesParameters{
					Reasoning: nil,
				},
			},
			description: "When Reasoning is nil, reasoning field should not appear in output",
		},
		{
			name: "reasoning context and mode are preserved while max_tokens is dropped",
			request: &OpenAIResponsesRequest{
				Model: "gpt-5.6",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("test"),
				},
				ResponsesParameters: schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						Effort:    schemas.Ptr("max"),
						Context:   schemas.Ptr("current_turn"),
						Mode:      schemas.Ptr("pro"),
						MaxTokens: schemas.Ptr(1000),
					},
				},
			},
			description: "reasoning.context and reasoning.mode should pass through to output",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := tt.request.MarshalJSON()
			if err != nil {
				t.Fatalf("Failed to marshal JSON: %v", err)
			}

			// Parse the JSON to check structure
			var jsonMap map[string]interface{}
			if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
				t.Fatalf("Failed to unmarshal marshaled JSON: %v", err)
			}

			// Check that reasoning.max_tokens is absent
			if reasoning, ok := jsonMap["reasoning"].(map[string]interface{}); ok {
				if maxTokens, exists := reasoning["max_tokens"]; exists {
					t.Errorf("%s: reasoning.max_tokens should be absent from JSON output, but found: %v", tt.description, maxTokens)
				}

				// Verify other reasoning fields are present when they should be
				if tt.request.Reasoning != nil {
					if tt.request.Reasoning.Effort != nil {
						if _, exists := reasoning["effort"]; !exists {
							t.Error("reasoning.effort should be present in output")
						}
					}
					if tt.request.Reasoning.Summary != nil {
						if _, exists := reasoning["summary"]; !exists {
							t.Error("reasoning.summary should be present in output")
						}
					}
					if tt.request.Reasoning.GenerateSummary != nil {
						if _, exists := reasoning["generate_summary"]; !exists {
							t.Error("reasoning.generate_summary should be present in output")
						}
					}
					if tt.request.Reasoning.Context != nil {
						if got, exists := reasoning["context"]; !exists || got != *tt.request.Reasoning.Context {
							t.Errorf("reasoning.context = %v, want %q", got, *tt.request.Reasoning.Context)
						}
					}
					if tt.request.Reasoning.Mode != nil {
						if got, exists := reasoning["mode"]; !exists || got != *tt.request.Reasoning.Mode {
							t.Errorf("reasoning.mode = %v, want %q", got, *tt.request.Reasoning.Mode)
						}
					}
				}
			} else if tt.request.Reasoning != nil {
				// If reasoning is set, it should appear in JSON (unless all fields are nil/omitted)
				if tt.request.Reasoning.Effort != nil || tt.request.Reasoning.Summary != nil || tt.request.Reasoning.GenerateSummary != nil {
					t.Error("reasoning field should be present in JSON when Reasoning is set with non-nil fields")
				}
			}
		})
	}
}

func TestNormalizeOpenAIReasoningEffort(t *testing.T) {
	tests := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		effort   string
		expected string
	}{
		{"preserves minimal for gpt-5", schemas.OpenAI, "gpt-5", "minimal", "minimal"},
		{"preserves minimal for gpt-5-mini", schemas.OpenAI, "gpt-5-mini", "minimal", "minimal"},
		{"preserves minimal for gpt-5-nano", schemas.OpenAI, "gpt-5-nano", "minimal", "minimal"},
		{"maps minimal to low for gpt-5.4", schemas.OpenAI, "gpt-5.4", "minimal", "low"},
		{"maps minimal to low for gpt-5.2", schemas.OpenAI, "gpt-5.2", "minimal", "low"},
		{"maps minimal to low for gpt-5.6", schemas.OpenAI, "gpt-5.6", "minimal", "low"},
		{"maps minimal to low for o3", schemas.OpenAI, "o3", "minimal", "low"},
		{"maps minimal to low for o1", schemas.OpenAI, "o1", "minimal", "low"},
		{"maps minimal to low for o4", schemas.OpenAI, "o4", "minimal", "low"},
		{"maps minimal to low for gpt-oss", schemas.OpenAI, "gpt-oss", "minimal", "low"},
		{"gpt-5.6 keeps max", schemas.OpenAI, "gpt-5.6", "max", "max"},
		{"gpt-6-astra keeps max", schemas.OpenAI, "gpt-6-astra", "max", "max"},
		{"gpt-5.6 variant keeps max", schemas.OpenAI, "gpt-5.6-terra", "max", "max"},
		{"gpt-5.6 keeps xhigh", schemas.OpenAI, "gpt-5.6", "xhigh", "xhigh"},
		{"grok-4.7 keeps xhigh", schemas.OpenAI, "grok-4.7", "xhigh", "xhigh"},
		{"grok-4.7 maps max to xhigh", schemas.OpenAI, "grok-4.7", "max", "xhigh"},
		{"provider-prefixed gpt-5.6 keeps max", schemas.OpenAI, "openai/gpt-5.6", "max", "max"},
		{"deepseek-v4 keeps max", schemas.OpenAI, "deepseek-v4", "max", "max"},
		{"glm-5.2 keeps max", schemas.OpenAI, "glm-5.2", "max", "max"},
		{"gpt-5.5 downgrades max to xhigh", schemas.OpenAI, "gpt-5.5", "max", "xhigh"},
		{"gpt-5.2 downgrades max to xhigh", schemas.OpenAI, "gpt-5.2", "max", "xhigh"},
		{"gpt-5.5 keeps xhigh", schemas.OpenAI, "gpt-5.5", "xhigh", "xhigh"},
		{"gpt-5.1 downgrades max to high", schemas.OpenAI, "gpt-5.1", "max", "high"},
		{"gpt-5.1 downgrades xhigh to high", schemas.OpenAI, "gpt-5.1", "xhigh", "high"},
		{"standard effort passes through", schemas.OpenAI, "gpt-5.1", "medium", "medium"},
		{"vllm preserves xhigh for qwen", schemas.VLLM, "qwen/qwen3.8-27b", "xhigh", "xhigh"},
		{"vllm preserves max without a published ladder", schemas.VLLM, "qwen/qwen3.8-27b", "max", "max"},
		{"vllm still maps minimal to low", schemas.VLLM, "qwen/qwen3.8-27b", "minimal", "low"},
		{"ollama preserves xhigh", schemas.Ollama, "qwen3.8:27b", "xhigh", "xhigh"},
		{"ollama still maps max to xhigh", schemas.Ollama, "local-checkpoint", "max", "xhigh"},
		{"sgl preserves xhigh", schemas.SGL, "qwen/qwen3.8-27b", "xhigh", "xhigh"},
		{"custom openai-compatible provider preserves xhigh", schemas.ModelProvider("gpustack-rtxpro-6000"), "qwen/qwen3.8-27b", "xhigh", "xhigh"},
		{"openai still downgrades xhigh on qwen-named models", schemas.OpenAI, "qwen/qwen3.8-27b", "xhigh", "high"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := schemas.ResolveModelCaps(tt.provider, tt.model)
			if got := caps.NormalizeReasoningEffort(tt.effort, defaultEffortControl(tt.provider, tt.model)); got != tt.expected {
				t.Errorf("provider %q model %q: NormalizeReasoningEffort(%q) = %q, want %q", tt.provider, tt.model, tt.effort, got, tt.expected)
			}
		})
	}
}

func TestVLLMMaxReasoningEffort(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Run("chat", func(t *testing.T) {
		var req OpenAIChatRequest
		require.NoError(t, sonic.UnmarshalString(`{
			"model":"vllm/mistralai/NemoChonk-Nano-95B-A7B-Preview",
			"messages":[{"role":"user","content":"Hello"}],
			"reasoning_effort":"max"
		}`, &req))
		body, err := ToOpenAIChatRequest(ctx, req.ToBifrostChatRequest(ctx)).MarshalJSON()
		require.NoError(t, err)
		require.Equal(t, "max", gjson.GetBytes(body, "reasoning_effort").String())
	})
	t.Run("responses", func(t *testing.T) {
		installCapabilityRecord(t, "local-checkpoint", &schemas.ModelCapabilities{SupportsReasoning: schemas.Ptr(true)})
		var req OpenAIResponsesRequest
		require.NoError(t, sonic.UnmarshalString(`{"model":"vllm/local-checkpoint","input":"Hello","reasoning":{"effort":"max"}}`, &req))
		body, err := ToOpenAIResponsesRequest(ctx, req.ToBifrostResponsesRequest(ctx)).MarshalJSON()
		require.NoError(t, err)
		require.Equal(t, "max", gjson.GetBytes(body, "reasoning.effort").String())
	})
	t.Run("anthropic messages", func(t *testing.T) {
		var req anthropic.AnthropicMessageRequest
		require.NoError(t, sonic.UnmarshalString(`{
			"model":"vllm/local-checkpoint","max_tokens":64,
			"messages":[{"role":"user","content":"Hello"}],
			"output_config":{"effort":"max"}
		}`, &req))
		body, err := ToOpenAIResponsesRequest(ctx, req.ToBifrostResponsesRequest(ctx)).MarshalJSON()
		require.NoError(t, err)
		require.Equal(t, "max", gjson.GetBytes(body, "reasoning.effort").String())
	})
}

func BenchmarkNormalizeReasoningEffort(b *testing.B) {
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
	}{
		{schemas.VLLM, "mistralai/NemoChonk-Nano-95B-A7B-Preview"},
		{schemas.OpenAI, "gpt-5.5"},
	} {
		b.Run(string(tc.provider), func(b *testing.B) {
			caps := schemas.ResolveModelCaps(tc.provider, tc.model)
			b.ReportAllocs()
			for b.Loop() {
				normalizeReasoningEffort(tc.provider, caps, schemas.ReasoningEffortMax)
			}
		})
	}
}

func TestNormalizeReasoningEffortPreservesXHighForOpenAICompatibleProviders(t *testing.T) {
	tests := []schemas.ModelProvider{
		schemas.VLLM,
		schemas.Ollama,
		schemas.SGL,
		schemas.ModelProvider("gpustack-rtxpro-6000"),
	}

	for _, provider := range tests {
		t.Run(string(provider), func(t *testing.T) {
			caps := schemas.ResolveModelCaps(provider, "qwen/qwen3.8-27b")
			if got := normalizeReasoningEffort(provider, caps, schemas.ReasoningEffortXHigh); got != schemas.ReasoningEffortXHigh {
				t.Fatalf("normalizeReasoningEffort(%q, xhigh) = %q, want xhigh", provider, got)
			}
		})
	}
}

// A datasheet record is per provider, so a vLLM row that omits xhigh must
// override the fallback ladder that otherwise keeps xhigh for vLLM.
func TestNormalizeReasoningEffortHonorsProviderCapabilityRecord(t *testing.T) {
	const model = "qwen/qwen3.8-27b"
	installCapabilityRecord(t, model, &schemas.ModelCapabilities{
		ReasoningEffortLevels: []string{schemas.ReasoningEffortLow, schemas.ReasoningEffortMedium, schemas.ReasoningEffortHigh},
	})
	caps := schemas.ResolveModelCaps(schemas.VLLM, model)
	if got := normalizeReasoningEffort(schemas.VLLM, caps, schemas.ReasoningEffortXHigh); got != schemas.ReasoningEffortHigh {
		t.Fatalf("normalizeReasoningEffort(vllm, xhigh) with record = %q, want high", got)
	}
}

func TestVLLMMaxReasoningEffortOverrides(t *testing.T) {
	const model = "qwen/qwen3.8-27b"
	for name, record := range map[string]*schemas.ModelCapabilities{
		"levels": {ReasoningEffortLevels: []string{"low", "medium", "xhigh"}},
		"rename": {ReasoningEffortRenames: map[string]string{"max": "xhigh"}},
	} {
		t.Run(name, func(t *testing.T) {
			installCapabilityRecord(t, model, record)
			caps := schemas.ResolveModelCaps(schemas.VLLM, model)
			require.Equal(t, "xhigh", normalizeReasoningEffort(schemas.VLLM, caps, "max"))
		})
	}
}

// TestOpenAIRequestsOmitReasoningBlockBinding: reasoning.block_binding is Anthropic's
// thinking.block_binding, so neither OpenAI wire shape may carry it.
func TestOpenAIRequestsOmitReasoningBlockBinding(t *testing.T) {
	binding := &schemas.ReasoningBlockBinding{PrefixMismatchBehavior: schemas.Ptr("drop_block")}
	responses, err := (&OpenAIResponsesRequest{
		Model: "gpt-5", Input: OpenAIResponsesRequestInput{OpenAIResponsesRequestInputStr: schemas.Ptr("hi")},
		ResponsesParameters: schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high"), BlockBinding: binding}},
	}).MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(responses, "reasoning.effort").String())
	require.False(t, gjson.GetBytes(responses, "reasoning.block_binding").Exists(), "responses body: %s", responses)

	chat, err := (&OpenAIChatRequest{
		Model: "gpt-5", Messages: []OpenAIMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		ChatParameters: schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("high"), BlockBinding: binding}},
	}).MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(chat, "reasoning_effort").String())
	require.False(t, strings.Contains(string(chat), "block_binding"), "chat body: %s", chat)
}

func TestOpenAIResponsesRequest_MarshalJSON_InputStringForm(t *testing.T) {
	tests := []struct {
		name        string
		request     *OpenAIResponsesRequest
		expected    string
		description string
	}{
		{
			name: "input as string is correctly marshaled",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr("Hello, world!"),
				},
			},
			expected:    "Hello, world!",
			description: "Input field should be marshaled as a string when OpenAIResponsesRequestInputStr is set",
		},
		{
			name: "input as empty string is correctly marshaled",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr(""),
				},
			},
			expected:    "",
			description: "Input field should be marshaled as empty string when set to empty string",
		},
		{
			name: "input as string with special characters",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputStr: schemas.Ptr(`{"key": "value"}`),
				},
			},
			expected:    `{"key": "value"}`,
			description: "Input field should correctly marshal strings with special characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := tt.request.MarshalJSON()
			if err != nil {
				t.Fatalf("Failed to marshal JSON: %v", err)
			}

			// Parse the JSON to check input field
			var jsonMap map[string]interface{}
			if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
				t.Fatalf("Failed to unmarshal marshaled JSON: %v", err)
			}

			// Check that input is a string
			inputValue, exists := jsonMap["input"]
			if !exists {
				t.Fatalf("%s: input field should be present in JSON", tt.description)
			}

			inputStr, ok := inputValue.(string)
			if !ok {
				t.Errorf("%s: input field should be a string, got type %T", tt.description, inputValue)
			}

			if inputStr != tt.expected {
				t.Errorf("%s: expected input to be %q, got %q", tt.description, tt.expected, inputStr)
			}
		})
	}
}

func TestOpenAIResponsesRequest_MarshalJSON_InputArrayForm(t *testing.T) {
	tests := []struct {
		name        string
		request     *OpenAIResponsesRequest
		validate    func(t *testing.T, inputValue interface{})
		description string
	}{
		{
			name: "input as array is correctly marshaled",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
						{
							Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
							Content: &schemas.ResponsesMessageContent{
								ContentStr: schemas.Ptr("Hello"),
							},
						},
					},
				},
			},
			validate: func(t *testing.T, inputValue interface{}) {
				inputArray, ok := inputValue.([]interface{})
				if !ok {
					t.Fatalf("Expected input to be an array, got type %T", inputValue)
				}
				if len(inputArray) != 1 {
					t.Errorf("Expected 1 message in array, got %d", len(inputArray))
				}
			},
			description: "Input field should be marshaled as an array when OpenAIResponsesRequestInputArray is set",
		},
		{
			name: "input as empty array is correctly marshaled",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{},
				},
			},
			validate: func(t *testing.T, inputValue interface{}) {
				inputArray, ok := inputValue.([]interface{})
				if !ok {
					t.Fatalf("Expected input to be an array, got type %T", inputValue)
				}
				if len(inputArray) != 0 {
					t.Errorf("Expected empty array, got %d elements", len(inputArray))
				}
			},
			description: "Input field should be marshaled as empty array when set to empty array",
		},
		{
			name: "input as array with multiple messages",
			request: &OpenAIResponsesRequest{
				Model: "gpt-4o",
				Input: OpenAIResponsesRequestInput{
					OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
						{
							Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
							Content: &schemas.ResponsesMessageContent{
								ContentStr: schemas.Ptr("You are a helpful assistant."),
							},
						},
						{
							Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
							Content: &schemas.ResponsesMessageContent{
								ContentStr: schemas.Ptr("What is 2+2?"),
							},
						},
					},
				},
			},
			validate: func(t *testing.T, inputValue interface{}) {
				inputArray, ok := inputValue.([]interface{})
				if !ok {
					t.Fatalf("Expected input to be an array, got type %T", inputValue)
				}
				if len(inputArray) != 2 {
					t.Errorf("Expected 2 messages in array, got %d", len(inputArray))
				}
			},
			description: "Input field should correctly marshal arrays with multiple messages",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := tt.request.MarshalJSON()
			if err != nil {
				t.Fatalf("Failed to marshal JSON: %v", err)
			}

			// Parse the JSON to check input field
			var jsonMap map[string]interface{}
			if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
				t.Fatalf("Failed to unmarshal marshaled JSON: %v", err)
			}

			// Check that input is present
			inputValue, exists := jsonMap["input"]
			if !exists {
				t.Fatalf("%s: input field should be present in JSON", tt.description)
			}

			// Validate using the provided function
			tt.validate(t, inputValue)
		})
	}
}

func TestToOpenAIResponsesRequest_FireworksPreservesNativeFields(t *testing.T) {
	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.Fireworks,
		Model:    "accounts/fireworks/models/deepseek-v3p2",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("hello"),
				},
			},
		},
		Params: &schemas.ResponsesParameters{
			PreviousResponseID: schemas.Ptr("resp_previous"),
			MaxToolCalls:       schemas.Ptr(2),
			Store:              schemas.Ptr(true),
		},
	}

	request := ToOpenAIResponsesRequest(nil, bifrostReq)
	if request == nil {
		t.Fatal("expected non-nil request")
	}

	jsonBytes, err := request.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to marshal responses request: %v", err)
	}

	var jsonMap map[string]interface{}
	if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
		t.Fatalf("failed to parse marshaled JSON: %v", err)
	}

	if got, ok := jsonMap["previous_response_id"].(string); !ok || got != "resp_previous" {
		t.Fatalf("expected previous_response_id to be preserved, got %#v", jsonMap["previous_response_id"])
	}
	if got, ok := jsonMap["max_tool_calls"].(float64); !ok || got != 2 {
		t.Fatalf("expected max_tool_calls to be preserved, got %#v", jsonMap["max_tool_calls"])
	}
	if got, ok := jsonMap["store"].(bool); !ok || !got {
		t.Fatalf("expected store=true to be preserved, got %#v", jsonMap["store"])
	}
}

func TestOpenAIResponsesRequest_MarshalJSON_FieldShadowingBehavior(t *testing.T) {
	// This test verifies that the field shadowing pattern works correctly
	// by ensuring that the aux struct properly shadows Input and Reasoning fields
	t.Run("field shadowing preserves other fields", func(t *testing.T) {
		request := &OpenAIResponsesRequest{
			Model: "gpt-4o",
			Input: OpenAIResponsesRequestInput{
				OpenAIResponsesRequestInputStr: schemas.Ptr("test input"),
			},
			ResponsesParameters: schemas.ResponsesParameters{
				MaxOutputTokens: schemas.Ptr(100),
				Temperature:     schemas.Ptr(0.7),
				Reasoning: &schemas.ResponsesParametersReasoning{
					Effort:    schemas.Ptr("high"),
					MaxTokens: schemas.Ptr(500), // This should be omitted
					Summary:   schemas.Ptr("detailed"),
				},
			},
			Stream:    schemas.Ptr(true),
			Fallbacks: []string{"fallback1", "fallback2"},
		}

		jsonBytes, err := request.MarshalJSON()
		if err != nil {
			t.Fatalf("Failed to marshal JSON: %v", err)
		}

		var jsonMap map[string]interface{}
		if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
			t.Fatalf("Failed to unmarshal marshaled JSON: %v", err)
		}

		// Verify base fields are present
		if jsonMap["model"] != "gpt-4o" {
			t.Errorf("Expected model to be 'gpt-4o', got %v", jsonMap["model"])
		}

		if jsonMap["stream"] != true {
			t.Errorf("Expected stream to be true, got %v", jsonMap["stream"])
		}

		fallbacks, ok := jsonMap["fallbacks"].([]interface{})
		if !ok || len(fallbacks) != 2 {
			t.Errorf("Expected fallbacks to have 2 elements, got %v", jsonMap["fallbacks"])
		}

		// Verify ResponsesParameters fields are present
		if jsonMap["max_output_tokens"] != float64(100) {
			t.Errorf("Expected max_output_tokens to be 100, got %v", jsonMap["max_output_tokens"])
		}

		if jsonMap["temperature"] != 0.7 {
			t.Errorf("Expected temperature to be 0.7, got %v", jsonMap["temperature"])
		}

		// Verify reasoning.max_tokens is absent
		if reasoning, ok := jsonMap["reasoning"].(map[string]interface{}); ok {
			if _, exists := reasoning["max_tokens"]; exists {
				t.Error("reasoning.max_tokens should be absent from JSON output")
			}
			if reasoning["effort"] != "high" {
				t.Errorf("Expected reasoning.effort to be 'high', got %v", reasoning["effort"])
			}
			if reasoning["summary"] != "detailed" {
				t.Errorf("Expected reasoning.summary to be 'detailed', got %v", reasoning["summary"])
			}
		} else {
			t.Error("reasoning field should be present in JSON")
		}

		// Verify input is correctly marshaled
		if jsonMap["input"] != "test input" {
			t.Errorf("Expected input to be 'test input', got %v", jsonMap["input"])
		}
	})
}

func TestOpenAIResponsesRequest_MarshalJSON_RoundTrip(t *testing.T) {
	// Test that marshaling and unmarshaling preserves all fields except reasoning.max_tokens
	t.Run("round trip preserves fields except reasoning.max_tokens", func(t *testing.T) {
		original := &OpenAIResponsesRequest{
			Model: "gpt-4o",
			Input: OpenAIResponsesRequestInput{
				OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Test message"),
						},
					},
				},
			},
			ResponsesParameters: schemas.ResponsesParameters{
				MaxOutputTokens: schemas.Ptr(200),
				Temperature:     schemas.Ptr(0.8),
				Reasoning: &schemas.ResponsesParametersReasoning{
					Effort:    schemas.Ptr("medium"),
					MaxTokens: schemas.Ptr(1000), // Should be omitted
					Summary:   schemas.Ptr("auto"),
				},
			},
			Stream: schemas.Ptr(false),
		}

		// Marshal
		jsonBytes, err := original.MarshalJSON()
		if err != nil {
			t.Fatalf("Failed to marshal: %v", err)
		}

		// Verify reasoning.max_tokens is absent in the JSON string
		jsonStr := string(jsonBytes)
		if strings.Contains(jsonStr, `"max_tokens"`) {
			// Check if it's inside reasoning object
			if strings.Contains(jsonStr, `"reasoning"`) {
				// Parse to verify it's not in reasoning
				var jsonMap map[string]interface{}
				if err := json.Unmarshal(jsonBytes, &jsonMap); err == nil {
					if reasoning, ok := jsonMap["reasoning"].(map[string]interface{}); ok {
						if _, exists := reasoning["max_tokens"]; exists {
							t.Error("reasoning.max_tokens should not be present in marshaled JSON")
						}
					}
				}
			}
		}

		// Unmarshal back
		var unmarshaled OpenAIResponsesRequest
		if err := sonic.Unmarshal(jsonBytes, &unmarshaled); err != nil {
			t.Fatalf("Failed to unmarshal: %v", err)
		}

		// Verify fields are preserved
		if unmarshaled.Model != original.Model {
			t.Errorf("Model not preserved: expected %q, got %q", original.Model, unmarshaled.Model)
		}

		if unmarshaled.Stream == nil || *unmarshaled.Stream != *original.Stream {
			t.Error("Stream not preserved")
		}

		if unmarshaled.MaxOutputTokens == nil || *unmarshaled.MaxOutputTokens != *original.MaxOutputTokens {
			t.Error("MaxOutputTokens not preserved")
		}

		if unmarshaled.Temperature == nil || *unmarshaled.Temperature != *original.Temperature {
			t.Error("Temperature not preserved")
		}

		// Verify reasoning fields except MaxTokens
		if unmarshaled.Reasoning == nil {
			t.Fatal("Reasoning should be present")
		}
		if unmarshaled.Reasoning.Effort == nil || *unmarshaled.Reasoning.Effort != *original.Reasoning.Effort {
			t.Error("Reasoning.Effort not preserved")
		}
		if unmarshaled.Reasoning.Summary == nil || *unmarshaled.Reasoning.Summary != *original.Reasoning.Summary {
			t.Error("Reasoning.Summary not preserved")
		}
		// MaxTokens should be nil after unmarshaling (since it wasn't in JSON)
		if unmarshaled.Reasoning.MaxTokens != nil {
			t.Error("Reasoning.MaxTokens should be nil after unmarshaling (was omitted from JSON)")
		}
	})
}

// Regression test for multi-turn Anthropic tool_result with array-form content.
// The OpenAI Responses API defines function_call_output.output as a string (see
// https://platform.openai.com/docs/api-reference/responses/create). When an
// Anthropic client sends a tool_result whose content is an array of text blocks,
// Bifrost's Anthropic→Responses translator populates
// ResponsesToolMessageOutputStruct.ResponsesFunctionToolCallOutputBlocks.
// Historically, that array was marshaled verbatim onto the wire, which some
// strict OpenAI-compat upstreams (e.g. Ollama Cloud) reject with an error like
//
//	json: cannot unmarshal array into Go struct field ResponsesFunctionCallOutput.output of type string
//
// The outgoing OpenAI Responses request must emit `output` as a string for
// text-only tool outputs.
func TestOpenAIResponsesRequestInput_MarshalJSON_FunctionCallOutputFlattensTextBlocksToString(t *testing.T) {
	outputText := "line1"
	callID := "toolu_abc123"
	functionName := "read_file"

	input := &OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Read /tmp/test.txt and tell me what it contains."),
				},
			},
			{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(callID),
					Name:      schemas.Ptr(functionName),
					Arguments: schemas.Ptr(`{"path":"/tmp/test.txt"}`),
				},
			},
			{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(callID),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeText,
								Text: schemas.Ptr(outputText),
							},
						},
					},
				},
			},
		},
	}

	jsonBytes, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("Failed to marshal OpenAIResponsesRequestInput: %v", err)
	}

	var messages []map[string]interface{}
	if err := sonic.Unmarshal(jsonBytes, &messages); err != nil {
		t.Fatalf("Failed to unmarshal marshaled input as array: %v\nraw=%s", err, string(jsonBytes))
	}

	var fcoMsg map[string]interface{}
	for _, m := range messages {
		if t, ok := m["type"].(string); ok && t == string(schemas.ResponsesMessageTypeFunctionCallOutput) {
			fcoMsg = m
			break
		}
	}
	if fcoMsg == nil {
		t.Fatalf("did not find function_call_output message in marshaled JSON: %s", string(jsonBytes))
	}

	outputVal, ok := fcoMsg["output"]
	if !ok {
		t.Fatalf("function_call_output message has no `output` field: %s", string(jsonBytes))
	}

	outputStr, isString := outputVal.(string)
	if !isString {
		t.Fatalf("function_call_output.output must be a string (OpenAI Responses API spec); got %T: %v\nraw=%s", outputVal, outputVal, string(jsonBytes))
	}
	if outputStr != outputText {
		t.Fatalf("function_call_output.output mismatch: want %q, got %q", outputText, outputStr)
	}
}

// Flattening must concatenate multiple text blocks with newline separators so
// every character from the upstream tool response reaches the model.
func TestOpenAIResponsesRequestInput_MarshalJSON_FunctionCallOutputConcatenatesMultipleTextBlocks(t *testing.T) {
	callID := "toolu_multi"
	input := &OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(callID),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("line1")},
							{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("line2")},
						},
					},
				},
			},
		},
	}

	jsonBytes, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("Failed to marshal: %v", err)
	}
	var messages []map[string]interface{}
	if err := sonic.Unmarshal(jsonBytes, &messages); err != nil {
		t.Fatalf("Failed to unmarshal: %v\nraw=%s", err, string(jsonBytes))
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(messages))
	}
	got, ok := messages[0]["output"].(string)
	if !ok {
		t.Fatalf("output must be string, got %T", messages[0]["output"])
	}
	if want := "line1\nline2"; got != want {
		t.Fatalf("flattened output mismatch: want %q, got %q", want, got)
	}
}

// When the tool result contains a non-text block (e.g. an image), flattening is
// unsafe — preserve the array form and let the upstream handle it. This keeps
// the fix scoped to the common text-only case without dropping rich content.
func TestOpenAIResponsesRequestInput_MarshalJSON_FunctionCallOutputPreservesNonTextBlocks(t *testing.T) {
	callID := "toolu_with_image"
	imageURL := "https://example.com/screenshot.png"
	input := &OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(callID),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("here is the screenshot:")},
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeImage,
								ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
									ImageURL: &imageURL,
								},
							},
						},
					},
				},
			},
		},
	}
	jsonBytes, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("Failed to marshal: %v", err)
	}
	var messages []map[string]interface{}
	if err := sonic.Unmarshal(jsonBytes, &messages); err != nil {
		t.Fatalf("Failed to unmarshal: %v\nraw=%s", err, string(jsonBytes))
	}
	if _, isString := messages[0]["output"].(string); isString {
		t.Fatalf("non-text blocks must not be flattened to string; raw=%s", string(jsonBytes))
	}
}

// tool_reference is Anthropic-only (tool search); OpenAI has no such block, so
// it is dropped before flattening and an output left empty becomes "".
func TestOpenAIResponsesRequestInput_MarshalJSON_FunctionCallOutputDropsToolReferenceBlocks(t *testing.T) {
	toolRef := schemas.ResponsesMessageContentBlock{
		Type:     schemas.ResponsesInputMessageContentBlockTypeToolReference,
		ToolName: schemas.Ptr("get_weather"),
	}
	imageURL := "https://example.com/screenshot.png"
	image := schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesInputMessageContentBlockTypeImage,
		ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
			ImageURL: &imageURL,
		},
	}
	tests := []struct {
		name       string
		blocks     []schemas.ResponsesMessageContentBlock
		wantString *string
		wantBlocks int
	}{
		{name: "only tool_reference", blocks: []schemas.ResponsesMessageContentBlock{toolRef}, wantString: schemas.Ptr("")},
		{
			name:       "text and tool_reference",
			blocks:     []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("found it")}, toolRef},
			wantString: schemas.Ptr("found it"),
		},
		{name: "image and tool_reference", blocks: []schemas.ResponsesMessageContentBlock{image, toolRef}, wantBlocks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := &OpenAIResponsesRequestInput{
				OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("toolu_search"),
							Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: tt.blocks},
						},
					},
				},
			}
			jsonBytes, err := input.MarshalJSON()
			if err != nil {
				t.Fatalf("Failed to marshal: %v", err)
			}
			var messages []map[string]interface{}
			if err := sonic.Unmarshal(jsonBytes, &messages); err != nil {
				t.Fatalf("Failed to unmarshal: %v\nraw=%s", err, string(jsonBytes))
			}
			if tt.wantString != nil {
				got, ok := messages[0]["output"].(string)
				if !ok || got != *tt.wantString {
					t.Fatalf("output: want %q, got %v; raw=%s", *tt.wantString, messages[0]["output"], string(jsonBytes))
				}
				return
			}
			blocks, ok := messages[0]["output"].([]interface{})
			if !ok || len(blocks) != tt.wantBlocks {
				t.Fatalf("output: want %d blocks, got %v; raw=%s", tt.wantBlocks, messages[0]["output"], string(jsonBytes))
			}
			if strings.Contains(string(jsonBytes), "tool_reference") {
				t.Fatalf("tool_reference must not reach OpenAI; raw=%s", string(jsonBytes))
			}
		})
	}
}

// TestOpenAIResponsesRequest_MarshalJSON_StripsAnthropicToolFlags ensures the
// Responses serializer drops the Anthropic-native tool flags (defer_loading,
// input_examples, eager_input_streaming) along with CacheControl before
// forwarding to OpenAI. allowed_callers is the exception: OpenAI accepts it on
// function, custom, shell and namespace tools, so it survives there and is
// stripped only on the types that have no such field.
func TestOpenAIResponsesRequest_MarshalJSON_StripsAnthropicToolFlags(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-4o",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
				{
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentStr: schemas.Ptr("hello"),
					},
				},
			},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type:                schemas.ResponsesToolTypeFunction,
					Name:                schemas.Ptr("lookup"),
					Description:         schemas.Ptr("lookup something"),
					CacheControl:        &schemas.CacheControl{Type: "ephemeral"},
					DeferLoading:        schemas.Ptr(true),
					AllowedCallers:      []string{"direct", "agent"},
					EagerInputStreaming: schemas.Ptr(false),
					InputExamples: []schemas.ChatToolInputExample{
						{Input: json.RawMessage(`{"q":"hi"}`)},
					},
					ResponsesToolFunction: &schemas.ResponsesToolFunction{},
				},
				{
					Type: schemas.ResponsesToolTypeCodeInterpreter,
					ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{
						Version: schemas.Ptr("code_execution_20260120"),
					},
				},
				{
					Type:                   schemas.ResponsesToolTypeWebSearch,
					AllowedCallers:         []string{"direct"},
					ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{},
				},
			},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(jsonBytes)

	// None of the Anthropic-only tool keys must survive on the wire.
	for _, key := range []string{`"cache_control"`, `"defer_loading"`, `"input_examples"`, `"eager_input_streaming"`, `"code_execution_version"`} {
		if strings.Contains(raw, key) {
			t.Errorf("OpenAI Responses serializer must strip %s; raw=%s", key, raw)
		}
	}
	// Function tool identity should be preserved.
	if !strings.Contains(raw, `"name":"lookup"`) {
		t.Errorf("tool identity lost after strip; raw=%s", raw)
	}

	// allowed_callers is OpenAI's own field on function tools, and is not one on
	// web_search: it must survive on the former and be stripped on the latter.
	var wire struct {
		Tools []struct {
			Type           string   `json:"type"`
			AllowedCallers []string `json:"allowed_callers"`
		} `json:"tools"`
	}
	if err := sonic.Unmarshal(jsonBytes, &wire); err != nil {
		t.Fatalf("failed to unmarshal wire tools: %v\nraw=%s", err, raw)
	}
	for _, tool := range wire.Tools {
		switch tool.Type {
		case "function":
			if len(tool.AllowedCallers) == 0 {
				t.Errorf("allowed_callers must survive on function tools; raw=%s", raw)
			}
		case "web_search":
			if len(tool.AllowedCallers) != 0 {
				t.Errorf("allowed_callers must be stripped on web_search tools; raw=%s", raw)
			}
		}
	}
}

// TestToOpenAIResponsesRequest_KeepsDeferLoadingForToolSearchModels pins that
// defer_loading reaches the wire for models that support tool search. OpenAI
// documents defer_loading on top-level functions and MCP tools for gpt-5.4 and
// later (https://developers.openai.com/api/docs/guides/tools-tool-search).
// Stripping it loads every tool eagerly, so the model never emits
// tool_search_call. Older models and non-OpenAI wires still get the strip.
func TestToOpenAIResponsesRequest_KeepsDeferLoadingForToolSearchModels(t *testing.T) {
	newReq := func(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("find the weather tool")},
			}},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                    schemas.ResponsesToolTypeToolSearch,
						ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: new("client")},
					},
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  new("get_weather"),
						Description:           new("Get the weather"),
						DeferLoading:          new(true),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					},
				},
			},
		}
	}

	tests := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		keep     bool
	}{
		{"openai gpt-6-sol", schemas.OpenAI, "gpt-6-sol", true},
		{"openai gpt-5.6-sol", schemas.OpenAI, "gpt-5.6-sol", true},
		{"openai gpt-5.4", schemas.OpenAI, "gpt-5.4", true},
		{"azure gpt-6-sol", schemas.Azure, "gpt-6-sol-2026-09-22", true},
		{"bedrock mantle gpt-6-sol", schemas.BedrockMantle, "openai.gpt-6-sol", true},
		{"bedrock gpt-6-sol on mantle", schemas.Bedrock, "openai.gpt-6-sol", true},
		{"openai gpt-4o predates tool search", schemas.OpenAI, "gpt-4o", false},
		{"openai gpt-5.2 predates tool search", schemas.OpenAI, "gpt-5.2", false},
		{"groq has no tool search", schemas.Groq, "openai/gpt-oss-120b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := ToOpenAIResponsesRequest(nil, newReq(tt.provider, tt.model))
			if req == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}
			jsonBytes, err := req.MarshalJSON()
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}
			raw := string(jsonBytes)
			if got := strings.Contains(raw, `"defer_loading":true`); got != tt.keep {
				t.Errorf("defer_loading on wire = %v, want %v; raw=%s", got, tt.keep, raw)
			}
		})
	}
}

// toolSearchWire marshals the OpenAI request for a tool search test and returns
// the parsed tools and input arrays.
func toolSearchWire(t *testing.T, provider schemas.ModelProvider, model string, tools []schemas.ResponsesTool, input []schemas.ResponsesMessage) (string, []gjson.Result, []gjson.Result) {
	t.Helper()
	req := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input:    input,
		Params:   &schemas.ResponsesParameters{Tools: tools},
	})
	if req == nil {
		t.Fatal("ToOpenAIResponsesRequest returned nil")
	}
	body, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	return string(body), gjson.GetBytes(body, "tools").Array(), gjson.GetBytes(body, "input").Array()
}

func toolSearchUserTurn() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("what is the weather in Tokyo")},
	}
}

func deferredWeatherTool() schemas.ResponsesTool {
	return schemas.ResponsesTool{
		Type:         schemas.ResponsesToolTypeFunction,
		Name:         schemas.Ptr("get_weather"),
		Description:  schemas.Ptr("Get the weather"),
		DeferLoading: schemas.Ptr(true),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{
			Type:       "object",
			Properties: schemas.NewOrderedMapFromPairs(schemas.KV("city", map[string]any{"type": "string"})),
		}},
	}
}

func wireItemsOfType(items []gjson.Result, itemType string) []gjson.Result {
	var out []gjson.Result
	for _, item := range items {
		if item.Get("type").String() == itemType {
			out = append(out, item)
		}
	}
	return out
}

// Issue #8361: Claude Code runs its own tool search (a ToolSearch function whose
// results carry tool_reference blocks). On gpt-5.4+ that maps onto OpenAI's
// client-executed tool_search, so the deferred tools stay deferred and the request
// carries the tool_search OpenAI requires for them.
func TestToOpenAIResponsesRequest_MapsClientToolSearchFunction(t *testing.T) {
	tools := []schemas.ResponsesTool{
		{
			Type:        schemas.ResponsesToolTypeFunction,
			Name:        schemas.Ptr("ToolSearch"),
			Description: schemas.Ptr("Load deferred tools by name."),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: schemas.NewOrderedMapFromPairs(schemas.KV("query", map[string]any{"type": "string"})),
				Required:   []string{"query"},
			}},
		},
		deferredWeatherTool(),
	}
	input := []schemas.ResponsesMessage{
		toolSearchUserTurn(),
		{
			ID:   schemas.Ptr("toolu_search_1"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("toolu_search_1"), Name: schemas.Ptr("ToolSearch"), Arguments: schemas.Ptr(`{"query":"select:get_weather"}`),
			},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("toolu_search_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Loaded 1 tool")},
					{Type: schemas.ResponsesInputMessageContentBlockTypeToolReference, ToolName: schemas.Ptr("get_weather")},
				}},
			},
		},
	}

	raw, wireTools, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", tools, input)

	if len(wireTools) != 2 {
		t.Fatalf("want 2 tools, got %d: %s", len(wireTools), raw)
	}
	search := wireTools[0]
	if search.Get("type").String() != "tool_search" || search.Get("execution").String() != "client" {
		t.Fatalf("client search function not mapped to client tool_search: %s", search.Raw)
	}
	if search.Get("name").Exists() {
		t.Errorf("tool_search must not carry a name: %s", search.Raw)
	}
	if search.Get("description").String() != "Load deferred tools by name." || search.Get("parameters.properties.query.type").String() != "string" {
		t.Errorf("tool_search lost the function's description or parameters: %s", search.Raw)
	}
	if !wireTools[1].Get("defer_loading").Bool() {
		t.Errorf("deferred tool must stay deferred: %s", wireTools[1].Raw)
	}

	if calls := wireItemsOfType(wireInput, "function_call"); len(calls) != 0 {
		t.Errorf("search call must not replay as a function_call: %s", raw)
	}
	if outs := wireItemsOfType(wireInput, "function_call_output"); len(outs) != 0 {
		t.Errorf("search result must not replay as a function_call_output: %s", raw)
	}
	calls := wireItemsOfType(wireInput, "tool_search_call")
	if len(calls) != 1 {
		t.Fatalf("want one tool_search_call, got %s", raw)
	}
	call := calls[0]
	if call.Get("call_id").String() != "toolu_search_1" || call.Get("execution").String() != "client" ||
		!call.Get("arguments").IsObject() || call.Get("arguments.query").String() != "select:get_weather" {
		t.Errorf("tool_search_call shape wrong: %s", call.Raw)
	}
	if call.Get("name").Exists() {
		t.Errorf("tool_search_call must not carry a name: %s", call.Raw)
	}
	outs := wireItemsOfType(wireInput, "tool_search_output")
	if len(outs) != 1 {
		t.Fatalf("want one tool_search_output, got %s", raw)
	}
	out := outs[0]
	if out.Get("call_id").String() != "toolu_search_1" || out.Get("execution").String() != "client" {
		t.Errorf("tool_search_output shape wrong: %s", out.Raw)
	}
	loaded := out.Get("tools").Array()
	if len(loaded) != 1 || loaded[0].Get("name").String() != "get_weather" || loaded[0].Get("type").String() != "function" ||
		loaded[0].Get("parameters.properties.city.type").String() != "string" || !loaded[0].Get("defer_loading").Bool() {
		t.Errorf("tool_search_output must carry the loaded definition: %s", out.Raw)
	}
}

// A tool_choice that pins the client's search function by name must keep naming a
// declared tool. The function then stays a function, and the deferred tools get the
// hosted tool_search instead.
func TestToOpenAIResponsesRequest_ToolChoicePinningClientSearchKeepsFunction(t *testing.T) {
	searchFn := schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("ToolSearch"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}
	for _, tt := range []struct {
		name   string
		choice *schemas.ResponsesToolChoice
	}{
		{"forced function", &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("ToolSearch"),
		}}},
		{"allowed_tools", &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeAllowedTools, Mode: schemas.Ptr("required"),
			Tools: []schemas.ResponsesToolChoiceAllowedToolDef{{Type: "function", Name: schemas.Ptr("ToolSearch")}},
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := ToOpenAIResponsesRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-6-sol",
				Input:    []schemas.ResponsesMessage{toolSearchUserTurn()},
				Params: &schemas.ResponsesParameters{
					Tools:      []schemas.ResponsesTool{searchFn, deferredWeatherTool()},
					ToolChoice: tt.choice,
				},
			})
			body, err := req.MarshalJSON()
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}
			raw := string(body)
			declared := false
			hosted := false
			for _, tool := range gjson.GetBytes(body, "tools").Array() {
				if tool.Get("type").String() == "function" && tool.Get("name").String() == "ToolSearch" {
					declared = true
				}
				if tool.Raw == `{"type":"tool_search"}` {
					hosted = true
				}
			}
			if !declared {
				t.Errorf("tool_choice names ToolSearch, so it must stay a declared function: %s", raw)
			}
			if !hosted || !strings.Contains(raw, `"defer_loading":true`) {
				t.Errorf("the deferred tool still needs the hosted tool_search: %s", raw)
			}
		})
	}
}

// Deferred tools with no search tool of any kind get OpenAI's hosted tool_search
// on models that support it; older models get the tools eagerly instead.
func TestToOpenAIResponsesRequest_AddsHostedToolSearch(t *testing.T) {
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("lookup"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		deferredWeatherTool(),
	}
	for _, tt := range []struct {
		name, model string
		provider    schemas.ModelProvider
		want        bool
	}{
		{"openai gpt-6-sol", "gpt-6-sol", schemas.OpenAI, true},
		{"azure gpt-6-sol", "gpt-6-sol-2026-09-22", schemas.Azure, true},
		{"openai gpt-4o", "gpt-4o", schemas.OpenAI, false},
		{"groq", "openai/gpt-oss-120b", schemas.Groq, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, wireTools, _ := toolSearchWire(t, tt.provider, tt.model, tools, []schemas.ResponsesMessage{toolSearchUserTurn()})
			hosted := slices.ContainsFunc(wireTools, func(tool gjson.Result) bool {
				return tool.Raw == `{"type":"tool_search"}`
			})
			if hosted != tt.want {
				t.Errorf("hosted tool_search present = %v, want %v: %s", hosted, tt.want, raw)
			}
			if got := strings.Contains(raw, `"defer_loading":true`); got != tt.want {
				t.Errorf("defer_loading on wire = %v, want %v: %s", got, tt.want, raw)
			}
		})
	}
}

// A hosted search replayed by an Anthropic client arrives as the typed
// tool_search_call Anthropic ingress builds from server_tool_use plus
// tool_search_tool_result. OpenAI needs it back as its own call/output pair.
func TestToOpenAIResponsesRequest_ReplaysHostedToolSearchHistory(t *testing.T) {
	input := []schemas.ResponsesMessage{
		toolSearchUserTurn(),
		{
			ID:   schemas.Ptr("tsc_1"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:                  schemas.Ptr("tsc_1"),
				Name:                    schemas.Ptr("tool_search_tool_bm25"),
				Arguments:               schemas.Ptr(`{"paths":["weather"]}`),
				ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{ToolReferences: []string{"get_weather"}},
			},
		},
	}
	raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, input)

	calls := wireItemsOfType(wireInput, "tool_search_call")
	if len(calls) != 1 {
		t.Fatalf("want one tool_search_call, got %s", raw)
	}
	for _, field := range []string{"name", "tool_references", "id", "call_id"} {
		if calls[0].Get(field).Exists() {
			t.Errorf("hosted tool_search_call must not carry %q: %s", field, calls[0].Raw)
		}
	}
	if calls[0].Get("execution").String() != "server" || calls[0].Get("arguments.paths.0").String() != "weather" {
		t.Errorf("hosted tool_search_call shape wrong: %s", calls[0].Raw)
	}
	outs := wireItemsOfType(wireInput, "tool_search_output")
	if len(outs) != 1 || outs[0].Get("execution").String() != "server" ||
		outs[0].Get("tools.0.name").String() != "get_weather" {
		t.Fatalf("want a hosted tool_search_output loading get_weather, got %s", raw)
	}
}

// A neutral history can carry the hosted search's output as its own typed item after
// the typed call. Replay regenerates the output from the call's references, so the
// supplied one is consumed rather than sent as a second output for the same call.
func TestToOpenAIResponsesRequest_ReplaysTypedToolSearchPairOnce(t *testing.T) {
	input := []schemas.ResponsesMessage{
		toolSearchUserTurn(),
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:                  schemas.Ptr("tsc_1"),
				Arguments:               schemas.Ptr(`{"paths":["weather"]}`),
				ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{ToolReferences: []string{"get_weather"}},
			},
		},
		{
			Type:                  schemas.Ptr(schemas.ResponsesMessageTypeToolSearchOutput),
			ToolSearchOutputTools: json.RawMessage(`[{"type":"function","name":"get_weather"}]`),
			ResponsesToolMessage:  &schemas.ResponsesToolMessage{CallID: schemas.Ptr("tsc_1")},
		},
		{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("and in Paris?")},
		},
	}
	raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, input)

	if calls := wireItemsOfType(wireInput, "tool_search_call"); len(calls) != 1 {
		t.Fatalf("want one tool_search_call, got %s", raw)
	}
	outs := wireItemsOfType(wireInput, "tool_search_output")
	if len(outs) != 1 {
		t.Fatalf("want one tool_search_output for the one search call, got %d: %s", len(outs), raw)
	}
	if outs[0].Get("tools.0.parameters.properties.city.type").String() != "string" {
		t.Errorf("the output must be the regenerated one, carrying the declared definition: %s", outs[0].Raw)
	}
	if len(wireInput) != 4 {
		t.Errorf("want user, call, output, user; got %d items: %s", len(wireInput), raw)
	}
}

// Typed tool search history means nothing to OpenAI when the request carries no
// tool_search (no tools at all, only eager tools, or a model without tool search), so it is dropped
// rather than sent in its Anthropic shape.
func TestToOpenAIResponsesRequest_DropsTypedToolSearchHistoryWithoutSearch(t *testing.T) {
	eagerWeather := deferredWeatherTool()
	eagerWeather.DeferLoading = nil
	typedCall := schemas.ResponsesMessage{
		ID:   schemas.Ptr("srvtoolu_1"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:                  schemas.Ptr("srvtoolu_1"),
			Name:                    schemas.Ptr("tool_search_tool_bm25"),
			Arguments:               schemas.Ptr(`{"query":"weather"}`),
			ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{ToolReferences: []string{"get_weather"}},
		},
	}
	for _, tt := range []struct {
		name, model string
		tools       []schemas.ResponsesTool
	}{
		{"no tools", "gpt-6-sol", nil},
		{"eager tools only", "gpt-6-sol", []schemas.ResponsesTool{eagerWeather}},
		{"model without tool search", "gpt-4o", []schemas.ResponsesTool{deferredWeatherTool()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, tt.model, tt.tools,
				[]schemas.ResponsesMessage{toolSearchUserTurn(), typedCall})
			if n := len(wireItemsOfType(wireInput, "tool_search_call")) + len(wireItemsOfType(wireInput, "tool_search_output")); n != 0 {
				t.Errorf("want typed tool search history dropped, got %d items: %s", n, raw)
			}
			if len(wireInput) != 1 {
				t.Errorf("want only the user turn, got %s", raw)
			}
		})
	}
}

// An Anthropic tool search server tool reaches OpenAI as tool_search, but its
// Anthropic variant name is not an OpenAI field.
func TestToOpenAIResponsesRequest_ClearsAnthropicToolSearchName(t *testing.T) {
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeToolSearch, Name: schemas.Ptr("tool_search_tool_regex")},
		deferredWeatherTool(),
	}
	raw, wireTools, _ := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", tools, []schemas.ResponsesMessage{toolSearchUserTurn()})
	if len(wireTools) != 2 || wireTools[0].Raw != `{"type":"tool_search"}` {
		t.Fatalf("want a bare hosted tool_search and no duplicate, got %s", raw)
	}
}

// An Anthropic tool_result carrying an image becomes a function_call_output whose
// output holds an input_image. It must leave with detail "auto" like a top-level
// image does, or vLLM-backed Responses upstreams reject the request.
func TestToOpenAIResponsesRequest_AnthropicIngressToolResultImageDetail(t *testing.T) {
	var anthropicReq anthropic.AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{
		"model": "openai/gpt-4o",
		"max_tokens": 64,
		"tools": [{"name": "read_file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}],
		"messages": [
			{"role": "user", "content": "Read /tmp/img.png and describe it."},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_1", "name": "read_file", "input": {"path": "/tmp/img.png"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": [
				{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}
			]}]}
		]
	}`), &anthropicReq); err != nil {
		t.Fatalf("decode anthropic request: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	bifrostReq.Provider, bifrostReq.Model = schemas.OpenAI, "gpt-4o"

	data, err := sonic.Marshal(ToOpenAIResponsesRequest(ctx, bifrostReq))
	if err != nil {
		t.Fatalf("marshal converted request: %v", err)
	}
	output := gjson.GetBytes(data, `input.#(type=="function_call_output").output`)
	if !output.IsArray() || len(output.Array()) != 1 {
		t.Fatalf("want a one-block function_call_output.output, got %s", data)
	}
	image := output.Array()[0]
	if image.Get("type").String() != "input_image" || image.Get("detail").String() != "auto" {
		t.Fatalf("tool_result image must leave as input_image with detail auto, got %s", image.Raw)
	}
}

// The #8849 request through Anthropic ingress to an OpenAI-shaped fallback (OpenRouter): the
// user turn stays one message, the empty text document is dropped (OpenRouter rejects the empty
// data URL with "Invalid base64 data URL: missing mime type or base64 content", and an empty
// document carries nothing to lose), and the untitled document gets a filename here, at the
// egress that needs it.
func TestToOpenAIResponsesRequest_AnthropicIngressEmptyTextDocument(t *testing.T) {
	var anthropicReq anthropic.AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{"model":"claude-haiku-4-5","max_tokens":16,"messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"text","media_type":"text/plain","data":"Some text."},"citations":{"enabled":true}},
		{"type":"document","source":{"type":"text","media_type":"text/plain","data":""},"citations":{"enabled":true}},
		{"type":"text","text":"Say ok."}]}]}`), &anthropicReq); err != nil {
		t.Fatalf("decode anthropic request: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	bifrostReq.Provider, bifrostReq.Model = schemas.OpenRouter, "anthropic/claude-haiku-4.5"

	data, err := sonic.Marshal(ToOpenAIResponsesRequest(ctx, bifrostReq))
	if err != nil {
		t.Fatalf("marshal converted request: %v", err)
	}
	input := gjson.GetBytes(data, "input").Array()
	if len(input) != 1 {
		t.Fatalf("want the user turn as one input item, got %d: %s", len(input), data)
	}
	content := input[0].Get("content").Array()
	if len(content) != 2 {
		t.Fatalf("want the document and the text, the empty document dropped; got %d: %s", len(content), input[0].Raw)
	}
	if content[0].Get("type").String() != "input_file" || content[0].Get("file_data").String() != "data:text/plain;base64,U29tZSB0ZXh0Lg==" ||
		content[0].Get("filename").String() != "document.txt" {
		t.Fatalf("want input_file named document.txt, got %s", content[0].Raw)
	}
	if content[1].Get("type").String() != "input_text" || content[1].Get("text").String() != "Say ok." {
		t.Fatalf("want the text block, got %s", content[1].Raw)
	}
}

// An untitled tool_result PDF (Claude Code's Read tool) still reaches OpenAI with a filename now
// that Anthropic ingress no longer invents one.
func TestToOpenAIResponsesRequest_AnthropicIngressUntitledDocumentGetsFilename(t *testing.T) {
	var anthropicReq anthropic.AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{"model":"gpt-4o","max_tokens":16,
		"tools":[{"name":"read","input_schema":{"type":"object"}}],
		"messages":[
		{"role":"user","content":"Read it."},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
			{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]},
		{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`), &anthropicReq); err != nil {
		t.Fatalf("decode anthropic request: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	bifrostReq.Provider, bifrostReq.Model = schemas.OpenAI, "gpt-4o"

	data, err := sonic.Marshal(ToOpenAIResponsesRequest(ctx, bifrostReq))
	if err != nil {
		t.Fatalf("marshal converted request: %v", err)
	}
	for _, path := range []string{
		`input.#(type=="function_call_output").output.0`,
		`input.#(role=="user")#.content.0|@reverse|0`,
	} {
		file := gjson.GetBytes(data, path)
		if file.Get("type").String() != "input_file" || file.Get("filename").String() != "document.pdf" ||
			file.Get("file_data").String() != "data:application/pdf;base64,JVBERi0xLjQK" {
			t.Fatalf("%s: want input_file document.pdf, got %s in %s", path, file.Raw, data)
		}
	}
}

// The #8361 request through Anthropic ingress: a client tool_search function, a
// deferred tool, and a search turn whose tool_result is a tool_reference. On
// gpt-6-sol it previously went out with defer_loading and no tool_search (a 400).
func TestToOpenAIResponsesRequest_AnthropicIngressClientToolSearch(t *testing.T) {
	var anthropicReq anthropic.AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{
		"model": "openai/gpt-6-sol",
		"max_tokens": 400,
		"tools": [
			{"name": "tool_search", "description": "Load deferred tool definitions by name.",
			 "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}},
			{"name": "fetch_weather_report", "description": "Get weather.", "defer_loading": true,
			 "input_schema": {"type": "object", "properties": {"zq_city_code_v7": {"type": "string"}}, "required": ["zq_city_code_v7"]}}
		],
		"messages": [
			{"role": "user", "content": "Use fetch_weather_report for Tokyo. Load it first via tool_search. Then call it."},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_01", "name": "tool_search", "input": {"query": "select:fetch_weather_report"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_01", "content": [{"type": "tool_reference", "tool_name": "fetch_weather_report"}]}]}
		]
	}`), &anthropicReq); err != nil {
		t.Fatalf("decode anthropic request: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	bifrostReq.Provider, bifrostReq.Model = schemas.OpenAI, "gpt-6-sol"

	req := ToOpenAIResponsesRequest(ctx, bifrostReq)
	body, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(body)
	tools := gjson.GetBytes(body, "tools").Array()
	if len(tools) != 2 || tools[0].Get("type").String() != "tool_search" || tools[0].Get("execution").String() != "client" {
		t.Fatalf("want client tool_search plus the deferred tool, got %s", raw)
	}
	if !tools[1].Get("defer_loading").Bool() {
		t.Errorf("fetch_weather_report must stay deferred: %s", raw)
	}
	input := gjson.GetBytes(body, "input").Array()
	calls, outs := wireItemsOfType(input, "tool_search_call"), wireItemsOfType(input, "tool_search_output")
	if len(calls) != 1 || calls[0].Get("call_id").String() != "toolu_01" {
		t.Fatalf("want the search turn replayed as tool_search_call, got %s", raw)
	}
	if len(outs) != 1 || outs[0].Get("call_id").String() != "toolu_01" ||
		outs[0].Get("tools.0.name").String() != "fetch_weather_report" ||
		outs[0].Get("tools.0.parameters.properties.zq_city_code_v7.type").String() != "string" {
		t.Fatalf("want the tool_reference replayed as a tool_search_output loading fetch_weather_report, got %s", raw)
	}
}

// TestOpenAIResponsesRequest_MarshalJSON_DropsAnthropicOnlyToolTypes verifies
// that Anthropic-only tool types (web_fetch, memory) are dropped entirely when
// serializing for OpenAI Responses. Per OpenAI's OpenAPI spec the Responses
// Tool discriminator union does not include web_fetch or memory, so forwarding
// them would trigger a 400 schema-validation error. Mirrors the Chat path's
// isAnthropicServerToolShape drop behavior.
func TestOpenAIResponsesRequest_MarshalJSON_DropsAnthropicOnlyToolTypes(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-4o",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
				{
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentStr: schemas.Ptr("hello"),
					},
				},
			},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				// Kept: function (OpenAI-native).
				{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("keeper_func"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{},
				},
				// Dropped: web_fetch (Anthropic-only).
				{
					Type:                  schemas.ResponsesToolTypeWebFetch,
					Name:                  schemas.Ptr("anthropic_webfetch"),
					ResponsesToolWebFetch: &schemas.ResponsesToolWebFetch{},
				},
				// Kept: web_search (both support).
				{
					Type:                   schemas.ResponsesToolTypeWebSearch,
					ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{},
				},
				// Dropped: memory (Anthropic-only).
				{
					Type: schemas.ResponsesToolTypeMemory,
					Name: schemas.Ptr("anthropic_memory"),
				},
				// Kept: tool_search (both support per OpenAI OpenAPI spec).
				{
					Type: schemas.ResponsesToolTypeToolSearch,
				},
			},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	raw := string(jsonBytes)

	// Dropped types must not appear on the wire.
	for _, dropped := range []string{`"web_fetch"`, `"memory"`, `"anthropic_webfetch"`, `"anthropic_memory"`} {
		if strings.Contains(raw, dropped) {
			t.Errorf("Anthropic-only tool must be dropped; found %s in raw=%s", dropped, raw)
		}
	}
	// Kept types must still appear.
	for _, kept := range []string{`"function"`, `"web_search"`, `"tool_search"`, `"keeper_func"`} {
		if !strings.Contains(raw, kept) {
			t.Errorf("supported tool %s should be preserved; raw=%s", kept, raw)
		}
	}

	// Confirm the tools array is present and has exactly 3 entries (2 dropped of 5).
	var decoded struct {
		Tools []map[string]interface{} `json:"tools"`
	}
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(decoded.Tools) != 3 {
		t.Errorf("expected 3 tools after drop (function, web_search, tool_search), got %d; tools=%+v", len(decoded.Tools), decoded.Tools)
	}
}

// TestOpenAIResponsesRequest_MarshalJSON_KeepsAllWhenAllSupported verifies the
// no-reshape fast path: if every tool is OpenAI-compatible with no
// Anthropic-only flags, the tools slice passes through unchanged (no copy,
// no drop).
func TestOpenAIResponsesRequest_MarshalJSON_KeepsAllWhenAllSupported(t *testing.T) {
	req := &OpenAIResponsesRequest{
		Model: "gpt-4o",
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				},
			},
		},
		ResponsesParameters: schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("f"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
				{Type: schemas.ResponsesToolTypeWebSearch, ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{}},
				{Type: schemas.ResponsesToolTypeCodeInterpreter, ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{}},
			},
		},
	}

	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var decoded struct {
		Tools []map[string]interface{} `json:"tools"`
	}
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(decoded.Tools) != 3 {
		t.Errorf("expected 3 tools preserved, got %d", len(decoded.Tools))
	}
}

// TestResponsesToolMessage_NamespaceRoundTrip verifies that the namespace field
// on function_call items (returned by OpenAI when namespace tools are used) is
// preserved through unmarshal → marshal without being dropped.
func TestResponsesToolMessage_NamespaceRoundTrip(t *testing.T) {
	raw := `{
		"type": "function_call",
		"id": "fc_abc123",
		"call_id": "call_abc123",
		"name": "get_app_state",
		"namespace": "mcp__computer_use__",
		"arguments": "{\"app\":\"Google Chrome\"}",
		"status": "completed"
	}`

	var msg schemas.ResponsesMessage
	if err := sonic.UnmarshalString(raw, &msg); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if msg.ResponsesToolMessage == nil {
		t.Fatal("ResponsesToolMessage is nil after unmarshal")
	}
	if msg.ResponsesToolMessage.Namespace == nil {
		t.Fatal("namespace field was dropped during unmarshal")
	}
	if *msg.ResponsesToolMessage.Namespace != "mcp__computer_use__" {
		t.Fatalf("namespace mismatch: want %q, got %q", "mcp__computer_use__", *msg.ResponsesToolMessage.Namespace)
	}

	out, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if !strings.Contains(string(out), `"namespace":"mcp__computer_use__"`) {
		t.Fatalf("namespace not in marshaled output: %s", string(out))
	}
}

// TestOpenAIResponsesRequest_MarshalJSON_CompactionSummaryStripped verifies that the
// "summary" field is removed from a compaction input item (OpenAI rejects it as an
// unknown parameter) while a sibling reasoning item keeps its summary array intact.
func TestOpenAIResponsesRequest_MarshalJSON_CompactionSummaryStripped(t *testing.T) {
	enc := "gAAAA-encrypted"
	compactionType := schemas.ResponsesMessageTypeCompaction
	reasoningType := schemas.ResponsesMessageTypeReasoning

	input := OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				// Compaction item: encrypted_content rides the embedded ResponsesReasoning,
				// which would otherwise re-emit summary:null. summary must be stripped.
				Type:               &compactionType,
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: nil, EncryptedContent: &enc},
			},
			{
				// Reasoning item: summary (even empty []) is required by OpenAI and must survive.
				Type:               &reasoningType,
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &enc},
			},
		},
	}

	data, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON returned error: %v", err)
	}

	var items []map[string]json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		t.Fatalf("failed to unmarshal serialized input: %v\n%s", err, string(data))
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %s", len(items), string(data))
	}

	// Compaction item (index 0) must NOT carry a summary key.
	if _, exists := items[0]["summary"]; exists {
		t.Errorf("compaction item should not contain a summary field, got: %s", string(data))
	}
	if _, exists := items[0]["encrypted_content"]; !exists {
		t.Errorf("compaction item should retain encrypted_content, got: %s", string(data))
	}

	// Reasoning item (index 1) must retain its summary array.
	rawSummary, exists := items[1]["summary"]
	if !exists {
		t.Errorf("reasoning item should retain its summary field, got: %s", string(data))
	} else if string(rawSummary) != "[]" {
		t.Errorf("reasoning item summary should be [], got: %s", string(rawSummary))
	}
}

// TestOpenAICompactionRequest_MarshalJSON_Input guards against the `input` union
// serializing as a JSON object (which /v1/responses/compact rejects with
// "Invalid type for 'input': expected a string, but got an object instead").
func TestOpenAICompactionRequest_MarshalJSON_Input(t *testing.T) {
	tests := []struct {
		name    string
		request *OpenAICompactionRequest
		assert  func(t *testing.T, m map[string]interface{})
	}{
		{
			name: "empty input is omitted (previous_response_id-only compaction)",
			request: &OpenAICompactionRequest{
				Model:              "gpt-5",
				PreviousResponseID: schemas.Ptr("resp_123"),
			},
			assert: func(t *testing.T, m map[string]interface{}) {
				if v, ok := m["input"]; ok {
					t.Errorf("input should be omitted when empty, got: %#v", v)
				}
			},
		},
		{
			name: "string input serializes as a bare string",
			request: &OpenAICompactionRequest{
				Model: "gpt-5",
				Input: OpenAIResponsesRequestInput{OpenAIResponsesRequestInputStr: schemas.Ptr("hello")},
			},
			assert: func(t *testing.T, m map[string]interface{}) {
				if s, ok := m["input"].(string); !ok || s != "hello" {
					t.Errorf("input should be the string %q, got: %#v", "hello", m["input"])
				}
			},
		},
		{
			name: "array input serializes as an array",
			request: &OpenAICompactionRequest{
				Model: "gpt-5",
				Input: OpenAIResponsesRequestInput{OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				}}},
			},
			assert: func(t *testing.T, m map[string]interface{}) {
				if _, ok := m["input"].([]interface{}); !ok {
					t.Errorf("input should be an array, got: %#v", m["input"])
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := tt.request.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON failed: %v", err)
			}
			var m map[string]interface{}
			if err := sonic.Unmarshal(jsonBytes, &m); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			// The regression: input must never be a JSON object.
			if obj, ok := m["input"].(map[string]interface{}); ok {
				t.Fatalf("input serialized as an object (the bug): %v", obj)
			}
			tt.assert(t, m)
		})
	}
}

// TestEffortPredicatesAgainstCatalogIDs pins the three effort predicates against
// model IDs as they actually appear in the datasheet. bareModelLower strips only
// one leading segment, so region and vendor namespaces survive ("azure/eu/gpt-5.2"
// → "eu/gpt-5.2"); the xhigh/max needles are matched as substrings for that
// reason, while "minimal" needs a boundary check because "gpt-5" is a literal
// prefix of every dot-revision that dropped it.
func TestEffortPredicatesAgainstCatalogIDs(t *testing.T) {
	cases := []struct {
		model               string
		minimal, xhigh, max bool
	}{
		// original trio: minimal only
		{"gpt-5", true, false, false},
		{"gpt-5-mini", true, false, false},
		{"gpt-5-nano", true, false, false},
		{"gpt-5-2025-08-07", true, false, false},
		{"gpt-5-mini-2025-08-07", true, false, false},
		{"azure/gpt-5", true, false, false},
		{"azure/eu/gpt-5-2025-08-07", true, false, false},
		{"databricks/databricks-gpt-5", true, false, false},
		// trio variants that never had minimal
		{"gpt-5-codex", false, false, false},
		{"gpt-5-pro", false, false, false},
		{"gpt-5-chat-latest", false, false, false},
		{"gpt-5-search-api", false, false, false},
		// dot-revisions: no minimal; xhigh from 5.2
		{"gpt-5.1", false, false, false},
		{"gpt-5.2", false, true, false},
		{"azure/eu/gpt-5.2", false, true, false},
		{"gmi/openai/gpt-5.2", false, true, false},
		{"gpt-5.3-codex", false, true, false},
		{"gpt-5.4", false, true, false},
		{"gpt-5.6-terra", false, true, true},
		{"openai.gpt-5.6-sol", false, true, true},
		// non-gpt families
		{"deepseek-v4-pro", false, false, true},
		{"glm-5.2", false, false, true},
		{"gpt-4o", false, false, false},
	}
	for _, c := range cases {
		if got := acceptsMinimalEffort(c.model); got != c.minimal {
			t.Errorf("minimal(%q) = %v, want %v", c.model, got, c.minimal)
		}
		if got := acceptsXHighEffort(c.model); got != c.xhigh {
			t.Errorf("xhigh(%q) = %v, want %v", c.model, got, c.xhigh)
		}
		if got := acceptsMaxEffort(c.model); got != c.max {
			t.Errorf("max(%q) = %v, want %v", c.model, got, c.max)
		}
	}
}

// TestAllTurnsContextPredicateAgainstCatalogIDs pins the name default
// for reasoning.context "all_turns" against model IDs as they appear in the
// datasheet, prefixed and dated variants included. Substring matching, for the
// same reason as the xhigh/max needles above.
func TestAllTurnsContextPredicateAgainstCatalogIDs(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		// original gpt-5 family and its variants: only auto/current_turn
		{"gpt-5", false},
		{"gpt-5-pro", false},
		{"gpt-5-pro-2025-10-06", false},
		{"gpt-5-mini-2025-08-07", false},
		{"gpt-5-codex", false},
		{"azure/gpt-5-pro", false},
		// dot-revisions before 5.4
		{"gpt-5.1", false},
		{"gpt-5.2-pro", false},
		{"gpt-5.3-codex", false},
		// o-series and non-reasoning models
		{"o1", false},
		{"o3-pro", false},
		{"gpt-4o", false},
		// families that accept all_turns
		{"gpt-5.4", true},
		{"azure/eu/gpt-5.4", true},
		{"gpt-5.4-mini-2026-03-17", true},
		{"gpt-5.5-pro-2026-04-23", true},
		{"gpt-5.6-terra", true},
		{"openai.gpt-5.6-sol", true},
		{"gpt-6", true},
	}
	for _, c := range cases {
		if got := acceptsAllTurnsContext(c.model); got != c.want {
			t.Errorf("acceptsAllTurnsContext(%q) = %v, want %v", c.model, got, c.want)
		}
		contexts := defaultReasoningContexts(c.model)
		if !slices.Contains(contexts, schemas.ReasoningContextAuto) || !slices.Contains(contexts, schemas.ReasoningContextCurrentTurn) {
			t.Errorf("defaultReasoningContexts(%q) = %v, must always carry auto and current_turn", c.model, contexts)
		}
		if got := slices.Contains(contexts, schemas.ReasoningContextAllTurns); got != c.want {
			t.Errorf("defaultReasoningContexts(%q) lists all_turns = %v, want %v", c.model, got, c.want)
		}
	}
}

// TestToOpenAIResponsesRequest_OpenRouterCacheControlBreakpoint is the
// Responses-path parallel of TestToOpenAIChatRequest_CacheControl_OpenRouterOnly
// (added by the Chat-path fix in #4203). Regression test for #6290.
//
// OpenRouter does NOT expose Anthropic-style per-block cache_control through
// /v1/responses. The documented Responses equivalent is prompt_cache_breakpoint
// on an individual input_text block, which OpenRouter converts into a default
// Anthropic cache_control breakpoint when the request routes to Claude:
// https://openrouter.ai/docs/features/prompt-caching#anthropic-claude
//
// Both OpenRouterProvider.Responses and OpenRouterProvider.ResponsesStream build
// their outbound body through ToOpenAIResponsesRequest + MarshalJSON, so
// asserting on the marshalled body covers streaming and non-streaming alike.
func TestToOpenAIResponsesRequest_OpenRouterCacheControlBreakpoint(t *testing.T) {
	newBifrostReq := func(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    model,
			Input: []schemas.ResponsesMessage{
				{
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type:         schemas.ResponsesInputMessageContentBlockTypeText,
								Text:         schemas.Ptr("REUSABLE_PREFIX"),
								CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
							},
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeText,
								Text: schemas.Ptr("Reply with OK."),
							},
						},
					},
				},
			},
		}
	}

	// contentBlocks marshals the request and digs out input[0].content[] so the
	// assertions read against the exact bytes that go on the wire.
	contentBlocks := func(t *testing.T, bifrostReq *schemas.BifrostResponsesRequest) ([]any, string) {
		t.Helper()
		request := ToOpenAIResponsesRequest(nil, bifrostReq)
		if request == nil {
			t.Fatal("expected non-nil request")
		}
		jsonBytes, err := request.MarshalJSON()
		if err != nil {
			t.Fatalf("failed to marshal responses request: %v", err)
		}
		raw := string(jsonBytes)

		var jsonMap map[string]any
		if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
			t.Fatalf("failed to parse marshaled JSON: %v\nraw=%s", err, raw)
		}
		input, ok := jsonMap["input"].([]any)
		if !ok || len(input) == 0 {
			t.Fatalf("expected input array on the wire; raw=%s", raw)
		}
		msg, ok := input[0].(map[string]any)
		if !ok {
			t.Fatalf("expected input[0] to be an object; raw=%s", raw)
		}
		blocks, ok := msg["content"].([]any)
		if !ok || len(blocks) != 2 {
			t.Fatalf("expected 2 content blocks on input[0]; raw=%s", raw)
		}
		return blocks, raw
	}

	t.Run("openrouter converts cache_control to prompt_cache_breakpoint", func(t *testing.T) {
		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenRouter, "anthropic/claude-sonnet-4"))

		marked, ok := blocks[0].(map[string]any)
		if !ok {
			t.Fatalf("expected content[0] to be an object; raw=%s", raw)
		}

		// The caching intent must survive in the form OpenRouter's Responses
		// endpoint actually accepts.
		bp, ok := marked["prompt_cache_breakpoint"].(map[string]any)
		if !ok {
			t.Fatalf("OpenRouter Responses: cache_control must be converted to prompt_cache_breakpoint on the marked text block; raw=%s", raw)
		}
		if mode, _ := bp["mode"].(string); mode != "explicit" {
			t.Errorf("prompt_cache_breakpoint.mode = %q, want \"explicit\"; raw=%s", mode, raw)
		}

		// Per-block cache_control is not exposed through the Responses API, so
		// it must not remain on the wire once translated.
		if _, present := marked["cache_control"]; present {
			t.Errorf("OpenRouter Responses: per-block cache_control must not be forwarded; raw=%s", raw)
		}

		// Only the marked block becomes a breakpoint; an unmarked block must
		// not acquire one (that would move the cached prefix boundary).
		unmarked, ok := blocks[1].(map[string]any)
		if !ok {
			t.Fatalf("expected content[1] to be an object; raw=%s", raw)
		}
		if _, present := unmarked["prompt_cache_breakpoint"]; present {
			t.Errorf("unmarked block must not receive a prompt_cache_breakpoint; raw=%s", raw)
		}
	})

	t.Run("openrouter non-claude model strips cache_control and adds no breakpoint", func(t *testing.T) {
		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenRouter, "openai/gpt-5.4"))

		for i, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				t.Fatalf("expected content[%d] to be an object; raw=%s", i, raw)
			}
			if _, present := block["cache_control"]; present {
				t.Errorf("OpenRouter gpt-5.4: cache_control must be stripped on content[%d]; raw=%s", i, raw)
			}
			if _, present := block["prompt_cache_breakpoint"]; present {
				t.Errorf("OpenRouter gpt-5.4: upstream rejects prompt_cache_breakpoint, none may be synthesized on content[%d]; raw=%s", i, raw)
			}
		}
	})

	t.Run("openrouter gpt-5.6 converts cache_control to prompt_cache_breakpoint", func(t *testing.T) {
		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenRouter, "openai/gpt-5.6"))

		marked, _ := blocks[0].(map[string]any)
		if _, ok := marked["prompt_cache_breakpoint"].(map[string]any); !ok {
			t.Fatalf("OpenRouter gpt-5.6: cache_control must be converted to prompt_cache_breakpoint; raw=%s", raw)
		}
	})

	t.Run("datasheet can disable breakpoints on an openrouter claude model", func(t *testing.T) {
		no := false
		setToolChoiceCaps(t, schemas.OpenRouter, "anthropic/claude-sonnet-4", schemas.ModelCapabilities{SupportsPromptCacheBreakpoints: &no})

		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenRouter, "anthropic/claude-sonnet-4"))
		for i, b := range blocks {
			block, _ := b.(map[string]any)
			if _, present := block["prompt_cache_breakpoint"]; present {
				t.Errorf("datasheet false must suppress prompt_cache_breakpoint on content[%d]; raw=%s", i, raw)
			}
		}
	})

	t.Run("datasheet can enable breakpoints on an openrouter model the fallback rejects", func(t *testing.T) {
		yes := true
		setToolChoiceCaps(t, schemas.OpenRouter, "openai/gpt-5.4", schemas.ModelCapabilities{SupportsPromptCacheBreakpoints: &yes})

		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenRouter, "openai/gpt-5.4"))
		marked, _ := blocks[0].(map[string]any)
		if _, ok := marked["prompt_cache_breakpoint"].(map[string]any); !ok {
			t.Fatalf("datasheet true must produce prompt_cache_breakpoint; raw=%s", raw)
		}
	})

	t.Run("openai still strips cache_control and adds no breakpoint", func(t *testing.T) {
		blocks, raw := contentBlocks(t, newBifrostReq(schemas.OpenAI, "gpt-4o"))

		for i, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				t.Fatalf("expected content[%d] to be an object; raw=%s", i, raw)
			}
			if _, present := block["cache_control"]; present {
				t.Errorf("OpenAI Responses: cache_control must still be stripped on content[%d]; raw=%s", i, raw)
			}
			if _, present := block["prompt_cache_breakpoint"]; present {
				t.Errorf("OpenAI Responses: no prompt_cache_breakpoint may be synthesized on content[%d]; raw=%s", i, raw)
			}
		}
	})
}

// openRouterCacheReq builds a single user message whose input_text blocks each
// carry an Anthropic cache_control marker, one per entry in texts.
func openRouterCacheReq(texts ...string) *schemas.BifrostResponsesRequest {
	blocks := make([]schemas.ResponsesMessageContentBlock, 0, len(texts))
	for _, text := range texts {
		blocks = append(blocks, schemas.ResponsesMessageContentBlock{
			Type:         schemas.ResponsesInputMessageContentBlockTypeText,
			Text:         schemas.Ptr(text),
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
		})
	}
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenRouter,
		Model:    "anthropic/claude-sonnet-4",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks},
			},
		},
	}
}

// breakpointModes returns the prompt_cache_breakpoint.mode of every block in
// input[0].content, using "" for a block that carries no breakpoint.
func breakpointModes(t *testing.T, bifrostReq *schemas.BifrostResponsesRequest) ([]string, string) {
	t.Helper()
	return breakpointModesCtx(t, nil, bifrostReq)
}

// breakpointModesCtx is breakpointModes with a caller-supplied context, for cases
// that depend on context flags such as extra-params passthrough.
func breakpointModesCtx(t *testing.T, ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest) ([]string, string) {
	t.Helper()
	request := ToOpenAIResponsesRequest(ctx, bifrostReq)
	if request == nil {
		t.Fatal("expected non-nil request")
	}
	jsonBytes, err := request.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to marshal responses request: %v", err)
	}
	raw := string(jsonBytes)

	var jsonMap map[string]any
	if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
		t.Fatalf("failed to parse marshaled JSON: %v\nraw=%s", err, raw)
	}
	input, _ := jsonMap["input"].([]any)
	if len(input) == 0 {
		t.Fatalf("expected input array; raw=%s", raw)
	}
	msg, _ := input[0].(map[string]any)
	blocks, _ := msg["content"].([]any)
	modes := make([]string, 0, len(blocks))
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		bp, ok := block["prompt_cache_breakpoint"].(map[string]any)
		if !ok {
			modes = append(modes, "")
			continue
		}
		mode, _ := bp["mode"].(string)
		modes = append(modes, mode)
	}
	return modes, raw
}

// TestToOpenAIResponsesRequest_OpenRouterClampsCacheBreakpoints pins the clamp
// that makes the #6290 fix safe to ship. OpenRouter turns each
// prompt_cache_breakpoint into an Anthropic cache_control block, and Anthropic
// rejects a request carrying more than four outright ("A maximum of 4 blocks
// with cache_control may be provided. Found 5.") rather than degrading. Before
// the fix, unconditional stripping hid that; converting every marker without a
// clamp would turn today's silent cache miss into a hard upstream error.
//
// The earliest markers are the ones dropped: caching is cumulative up to each
// breakpoint, so a later marker anchors a strictly longer prefix.
func TestToOpenAIResponsesRequest_OpenRouterClampsCacheBreakpoints(t *testing.T) {
	modes, raw := breakpointModes(t, openRouterCacheReq("p1", "p2", "p3", "p4", "p5"))
	if len(modes) != 5 {
		t.Fatalf("expected 5 content blocks, got %d; raw=%s", len(modes), raw)
	}

	want := []string{"", "explicit", "explicit", "explicit", "explicit"}
	for i, wantMode := range want {
		if modes[i] != wantMode {
			t.Errorf("block %d breakpoint mode = %q, want %q (earliest marker must be the one dropped); raw=%s",
				i, modes[i], wantMode, raw)
		}
	}
}

// TestToOpenAIResponsesRequest_OpenRouterRespectsCallerBreakpoints verifies the
// conversion neither overwrites a breakpoint the caller set explicitly nor
// spends budget the caller has already committed. A caller who fills the
// four-breakpoint ceiling by hand gets their request forwarded as written; the
// converter declines to push it over the edge.
func TestToOpenAIResponsesRequest_OpenRouterRespectsCallerBreakpoints(t *testing.T) {
	t.Run("caller breakpoint is not overwritten", func(t *testing.T) {
		bifrostReq := openRouterCacheReq("p1", "p2")
		// Caller marked the first block themselves, and also left a cache_control
		// on it; the explicit breakpoint wins and is left untouched.
		bifrostReq.Input[0].Content.ContentBlocks[0].PromptCacheBreakpoint = &schemas.PromptCacheBreakpoint{
			Mode: schemas.Ptr(PromptCacheBreakpointModeExplicit),
		}

		modes, raw := breakpointModes(t, bifrostReq)
		if len(modes) != 2 {
			t.Fatalf("expected 2 content blocks, got %d; raw=%s", len(modes), raw)
		}
		for i, mode := range modes {
			if mode != "explicit" {
				t.Errorf("block %d breakpoint mode = %q, want \"explicit\"; raw=%s", i, mode, raw)
			}
		}
	})

	t.Run("caller-filled ceiling leaves no budget", func(t *testing.T) {
		// Five blocks: the first four already carry caller breakpoints, so the
		// fifth block's cache_control has no budget left and must not be
		// converted. Converting it would make five, which Anthropic rejects.
		bifrostReq := openRouterCacheReq("p1", "p2", "p3", "p4", "p5")
		for i := 0; i < 4; i++ {
			bifrostReq.Input[0].Content.ContentBlocks[i].CacheControl = nil
			bifrostReq.Input[0].Content.ContentBlocks[i].PromptCacheBreakpoint = &schemas.PromptCacheBreakpoint{
				Mode: schemas.Ptr(PromptCacheBreakpointModeExplicit),
			}
		}

		modes, raw := breakpointModes(t, bifrostReq)
		want := []string{"explicit", "explicit", "explicit", "explicit", ""}
		for i, wantMode := range want {
			if modes[i] != wantMode {
				t.Errorf("block %d breakpoint mode = %q, want %q; raw=%s", i, modes[i], wantMode, raw)
			}
		}
	})
}

// TestToOpenAIResponsesRequest_OpenRouterDoesNotMutateInput guards the
// copy-on-write in applyOpenRouterCacheBreakpoints. The ResponsesMessage
// Content pointer and its block array are shared with the caller's
// BifrostResponsesRequest, which plugins and the fallback chain reuse. Writing a
// breakpoint in place would leak an OpenRouter-only field into a retry against a
// different provider.
func TestToOpenAIResponsesRequest_OpenRouterDoesNotMutateInput(t *testing.T) {
	bifrostReq := openRouterCacheReq("p1", "p2")

	request := ToOpenAIResponsesRequest(nil, bifrostReq)
	if request == nil {
		t.Fatal("expected non-nil request")
	}
	if _, err := request.MarshalJSON(); err != nil {
		t.Fatalf("failed to marshal responses request: %v", err)
	}

	for i, block := range bifrostReq.Input[0].Content.ContentBlocks {
		if block.PromptCacheBreakpoint != nil {
			t.Errorf("caller input block %d was mutated: prompt_cache_breakpoint written back onto the source request", i)
		}
		if block.CacheControl == nil {
			t.Errorf("caller input block %d was mutated: cache_control removed from the source request", i)
		}
	}
}

// TestToOpenAIResponsesRequest_OpenRouterIgnoresNonEphemeralCacheControl pins the
// type guard on the conversion. "ephemeral" is the only cache type Anthropic
// defines, and nothing upstream of ToOpenAIResponsesRequest validates the field -
// schemas.CacheControl.Type is a bare string with no allowed-value check. Without
// the guard, a malformed marker such as {"cache_control": {}} would be upgraded
// into a valid prompt_cache_breakpoint that the caller never asked for, and would
// consume budget against the four-breakpoint ceiling.
//
// The Chat path forwards cache_control verbatim and lets upstream reject a bad
// value; the Responses path must not be more permissive just because it rewrites
// the field.
func TestToOpenAIResponsesRequest_OpenRouterIgnoresNonEphemeralCacheControl(t *testing.T) {
	cases := []struct {
		name string
		cc   *schemas.CacheControl
		want string // expected prompt_cache_breakpoint.mode, "" for none
	}{
		{name: "empty type is not converted", cc: &schemas.CacheControl{}, want: ""},
		{name: "unknown type is not converted", cc: &schemas.CacheControl{Type: "persistent"}, want: ""},
		{name: "ephemeral type is converted", cc: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}, want: "explicit"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bifrostReq := openRouterCacheReq("p1")
			bifrostReq.Input[0].Content.ContentBlocks[0].CacheControl = tc.cc

			modes, raw := breakpointModes(t, bifrostReq)
			if len(modes) != 1 {
				t.Fatalf("expected 1 content block, got %d; raw=%s", len(modes), raw)
			}
			if modes[0] != tc.want {
				t.Errorf("breakpoint mode = %q, want %q for cache_control %+v; raw=%s",
					modes[0], tc.want, tc.cc, raw)
			}

			// Whatever the type, the marker itself must never reach the wire:
			// per-block cache_control is not exposed on OpenRouter Responses.
			if strings.Contains(raw, "cache_control") {
				t.Errorf("cache_control must not be forwarded regardless of type; raw=%s", raw)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_OpenRouterNonEphemeralDoesNotSpendClampBudget
// verifies the type guard also keeps malformed markers from displacing valid
// ones. Five blocks carry cache_control but only the last four are ephemeral, so
// all four valid markers must survive - a naive nil-only guard would count the
// malformed first block toward the ceiling and drop a real breakpoint.
func TestToOpenAIResponsesRequest_OpenRouterNonEphemeralDoesNotSpendClampBudget(t *testing.T) {
	bifrostReq := openRouterCacheReq("p1", "p2", "p3", "p4", "p5")
	bifrostReq.Input[0].Content.ContentBlocks[0].CacheControl = &schemas.CacheControl{Type: "bogus"}

	modes, raw := breakpointModes(t, bifrostReq)
	want := []string{"", "explicit", "explicit", "explicit", "explicit"}
	if len(modes) != len(want) {
		t.Fatalf("expected %d content blocks, got %d; raw=%s", len(want), len(modes), raw)
	}
	for i, wantMode := range want {
		if modes[i] != wantMode {
			t.Errorf("block %d breakpoint mode = %q, want %q; raw=%s", i, modes[i], wantMode, raw)
		}
	}
}

// gpt56CacheReq builds a Responses request whose first input_text block carries an
// Anthropic-style cache_control marker, with no prompt_cache_options of its own.
func gpt56CacheReq(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{
						Type:         schemas.ResponsesInputMessageContentBlockTypeText,
						Text:         schemas.Ptr("REUSABLE_PREFIX"),
						CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
					},
					{
						Type: schemas.ResponsesInputMessageContentBlockTypeText,
						Text: schemas.Ptr("Reply with OK."),
					},
				},
			},
		}},
	}
}

// marshalResponses returns the outbound body as a generic map plus the raw bytes.
func marshalResponses(t *testing.T, bifrostReq *schemas.BifrostResponsesRequest) (map[string]any, string) {
	t.Helper()
	request := ToOpenAIResponsesRequest(nil, bifrostReq)
	if request == nil {
		t.Fatal("expected non-nil request")
	}
	jsonBytes, err := request.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to marshal responses request: %v", err)
	}
	raw := string(jsonBytes)
	var m map[string]any
	if err := sonic.Unmarshal(jsonBytes, &m); err != nil {
		t.Fatalf("failed to parse marshaled JSON: %v\nraw=%s", err, raw)
	}
	return m, raw
}

// firstBlock digs out input[0].content[idx].
func firstBlock(t *testing.T, m map[string]any, idx int, raw string) map[string]any {
	t.Helper()
	input, ok := m["input"].([]any)
	if !ok || len(input) == 0 {
		t.Fatalf("expected input array; raw=%s", raw)
	}
	msg, _ := input[0].(map[string]any)
	blocks, ok := msg["content"].([]any)
	if !ok || idx >= len(blocks) {
		t.Fatalf("expected content block %d; raw=%s", idx, raw)
	}
	block, _ := blocks[idx].(map[string]any)
	return block
}

// TestToOpenAIResponsesRequest_GPT56CacheBreakpoint extends the #6290 OpenRouter
// translation to the gpt-5.6 family (#6180). These models define
// prompt_cache_breakpoint natively, so a cache_control marker becomes one. The request
// stays in the default implicit mode, which honours explicit breakpoints and also looks
// back over earlier message endings; explicit-only mode would drop that lookback
// (https://developers.openai.com/api/docs/guides/prompt-caching).
func TestToOpenAIResponsesRequest_GPT56CacheBreakpoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
	}{
		{"openai", schemas.OpenAI, "gpt-5.6-sol"},
		{"azure", schemas.Azure, "eu/gpt-5.6-sol"},
		{"bedrock mantle", schemas.BedrockMantle, "openai.gpt-5.6-terra"},
		{"openai gpt-6", schemas.OpenAI, "gpt-6-astra"},
		{"azure gpt-6", schemas.Azure, "gpt-6-astra"},
		{"bedrock mantle gpt-6", schemas.BedrockMantle, "openai.gpt-6-astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, raw := marshalResponses(t, gpt56CacheReq(tc.provider, tc.model))

			marked := firstBlock(t, m, 0, raw)
			bp, ok := marked["prompt_cache_breakpoint"].(map[string]any)
			if !ok {
				t.Fatalf("cache_control must be translated to prompt_cache_breakpoint on gpt-5.6; raw=%s", raw)
			}
			if mode, _ := bp["mode"].(string); mode != "explicit" {
				t.Errorf("prompt_cache_breakpoint.mode = %q, want \"explicit\"; raw=%s", mode, raw)
			}
			if _, present := marked["cache_control"]; present {
				t.Errorf("cache_control must not be forwarded to an OpenAI-shaped endpoint; raw=%s", raw)
			}

			if _, present := m["prompt_cache_options"]; present {
				t.Errorf("a translated marker must not switch the request to explicit-only caching; raw=%s", raw)
			}

			unmarked := firstBlock(t, m, 1, raw)
			if _, present := unmarked["prompt_cache_breakpoint"]; present {
				t.Errorf("unmarked block must not receive a breakpoint; raw=%s", raw)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_CacheBreakpointTTLPreserved pins that a client's
// prompt_cache_breakpoint.ttl ("12h", gpt-5.6+) reaches the wire; the field used to
// be dropped at ingress, so every breakpoint fell back to the 30m default.
func TestToOpenAIResponsesRequest_CacheBreakpointTTL(t *testing.T) {
	inputJSON := `[{"role":"developer","content":[{"type":"input_text","text":"STABLE","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]},` +
		`{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"hello","prompt_cache_breakpoint":{"mode":"explicit","ttl":"30m"}}]},` +
		`{"role":"user","content":[{"type":"input_text","text":"go"}]}]`
	// Bedrock Mantle rejects ttl on every model (live 400 "Unknown parameter"), so
	// it is dropped there and on Bedrock, which routes OpenAI models to Mantle.
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		keepTTL  bool
	}{
		{"openai", schemas.OpenAI, "gpt-5.6-sol", true},
		{"azure", schemas.Azure, "gpt-6.1-luna", true},
		{"bedrock mantle", schemas.BedrockMantle, "openai.gpt-5.6-terra", false},
		{"bedrock", schemas.Bedrock, "openai.gpt-5.6-terra", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input []schemas.ResponsesMessage
			if err := sonic.Unmarshal([]byte(inputJSON), &input); err != nil {
				t.Fatal(err)
			}
			req := &schemas.BifrostResponsesRequest{Provider: tc.provider, Model: tc.model, Input: input, Params: &schemas.ResponsesParameters{}}
			_, raw := marshalResponses(t, req)
			want12h, want30m := "12h", "30m"
			if !tc.keepTTL {
				want12h, want30m = "", ""
			}
			if got := gjson.Get(raw, "input.0.content.0.prompt_cache_breakpoint.mode").String(); got != "explicit" {
				t.Errorf("developer block breakpoint dropped; raw=%s", raw)
			}
			if got := gjson.Get(raw, "input.0.content.0.prompt_cache_breakpoint.ttl").String(); got != want12h {
				t.Errorf("developer block breakpoint ttl = %q, want %q; raw=%s", got, want12h, raw)
			}
			if got := gjson.Get(raw, "input.2.output.0.prompt_cache_breakpoint.ttl").String(); got != want30m {
				t.Errorf("function_call_output block breakpoint ttl = %q, want %q; raw=%s", got, want30m, raw)
			}
			if input[0].Content.ContentBlocks[0].PromptCacheBreakpoint.TTL == nil {
				t.Error("caller input must not be mutated")
			}
		})
	}
}

// Bedrock Mantle accepts only "30m" for prompt_cache_options.ttl (live 400 "Invalid
// value: '12h'"), so a request-level 12h is dropped there and on Bedrock; 30m passes.
func TestToOpenAIResponsesRequest_RequestLevelCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		ttl      string
		wantTTL  string
	}{
		{"openai 12h", schemas.OpenAI, "gpt-5.6-sol", "12h", "12h"},
		{"azure 12h", schemas.Azure, "gpt-6.1-luna", "12h", "12h"},
		{"bedrock mantle 12h", schemas.BedrockMantle, "openai.gpt-5.6-terra", "12h", ""},
		{"bedrock mantle 30m", schemas.BedrockMantle, "openai.gpt-5.6-terra", "30m", "30m"},
		{"bedrock 12h", schemas.Bedrock, "openai.gpt-5.6-terra", "12h", ""},
		{"bedrock 30m", schemas.Bedrock, "openai.gpt-5.6-terra", "30m", "30m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := &schemas.PromptCacheOptions{Mode: schemas.Ptr("explicit"), TTL: schemas.Ptr(tc.ttl)}
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params:   &schemas.ResponsesParameters{PromptCacheOptions: opts},
			}
			_, raw := marshalResponses(t, req)
			if got := gjson.Get(raw, "prompt_cache_options.ttl").String(); got != tc.wantTTL {
				t.Errorf("prompt_cache_options.ttl = %q, want %q; raw=%s", got, tc.wantTTL, raw)
			}
			if got := gjson.Get(raw, "prompt_cache_options.mode").String(); got != "explicit" {
				t.Errorf("prompt_cache_options.mode dropped; raw=%s", raw)
			}
			if opts.TTL == nil || *opts.TTL != tc.ttl {
				t.Error("caller PromptCacheOptions must not be mutated")
			}
		})
	}
}

// TestToOpenAIResponsesRequest_PreGPT56DropsPromptCacheOptions pins that every host
// A dropped prewarm turns a cache-warming request into a billed generation, and a dropped
// background_options runs a discounted 2h/8h request at the standard rate.
func TestToOpenAIResponsesRequest_PrewarmAndBackgroundOptionsReachWire(t *testing.T) {
	const body = `{"model":"%s","input":"hi","background":true,` +
		`"background_options":{"completion_window":"2h","continuation_id":"run-1"},` +
		`"prompt_cache_options":{"prewarm":true,"comparison_response_id":"resp_123","ttl":"30m"}}`
	for _, model := range []string{"openai/gpt-6.2-sol", "openai/gpt-6.2-astra", "azure/gpt-6.2-sol"} {
		t.Run(model, func(t *testing.T) {
			var wire OpenAIResponsesRequest
			if err := sonic.UnmarshalString(fmt.Sprintf(body, model), &wire); err != nil {
				t.Fatal(err)
			}
			_, raw := marshalResponses(t, wire.ToBifrostResponsesRequest(nil))
			for path, want := range map[string]string{
				"prompt_cache_options.prewarm":                "true",
				"prompt_cache_options.comparison_response_id": "resp_123",
				"prompt_cache_options.ttl":                    "30m",
				"background_options.completion_window":        "2h",
				"background_options.continuation_id":          "run-1",
			} {
				if got := gjson.Get(raw, path).String(); got != want {
					t.Errorf("%s = %q, want %q; raw=%s", path, got, want, raw)
				}
			}
		})
	}

	t.Run("datasheet can mark background_options unsupported", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-6.2-sol", &schemas.ModelCapabilities{UnsupportedFields: map[string]bool{"background_options": true}})
		var wire OpenAIResponsesRequest
		if err := sonic.UnmarshalString(fmt.Sprintf(body, "openai/gpt-6.2-sol"), &wire); err != nil {
			t.Fatal(err)
		}
		bifrostReq := wire.ToBifrostResponsesRequest(nil)
		_, raw := marshalResponses(t, bifrostReq)
		if gjson.Get(raw, "background_options").Exists() {
			t.Errorf("background_options must be dropped; raw=%s", raw)
		}
		if caller, _ := sonic.MarshalString(bifrostReq.Params); !gjson.Get(caller, "background_options").Exists() {
			t.Error("caller params must not be mutated")
		}
	})

	t.Run("absent stays absent", func(t *testing.T) {
		var wire OpenAIResponsesRequest
		if err := sonic.UnmarshalString(`{"model":"openai/gpt-6.2-sol","input":"hi"}`, &wire); err != nil {
			t.Fatal(err)
		}
		_, raw := marshalResponses(t, wire.ToBifrostResponsesRequest(nil))
		if gjson.Get(raw, "background_options").Exists() || gjson.Get(raw, "prompt_cache_options").Exists() {
			t.Errorf("nothing may be synthesized; raw=%s", raw)
		}
	})
}

// drops prompt_cache_options below gpt-5.6, the first generation documented to accept
// it, and keeps it on any host serving gpt-5.6 or later.
func TestToOpenAIResponsesRequest_PreGPT56DropsPromptCacheOptions(t *testing.T) {
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		keep     bool
	}{
		{schemas.OpenAI, "gpt-5-mini", false},
		{schemas.OpenAI, "gpt-5.5", false},
		{schemas.Azure, "gpt-4o", false},
		{schemas.OpenAI, "gpt-5.6-luna", true},
		{schemas.Azure, "gpt-6-luna", true},
		{schemas.OpenRouter, "openai/gpt-4o-mini", false},
		{schemas.BedrockMantle, "openai.gpt-5.6-luna", true},
		{schemas.BedrockMantle, "openai.gpt-oss-120b", false},
		{schemas.Bedrock, "openai.gpt-oss-120b", false},
		{schemas.Groq, "openai/gpt-oss-20b", false},
		{schemas.XAI, "grok-4", false},
	} {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			opts := &schemas.PromptCacheOptions{Mode: new("implicit")}
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params:   &schemas.ResponsesParameters{PromptCacheOptions: opts},
			}
			_, raw := marshalResponses(t, req)
			if got := gjson.Get(raw, "prompt_cache_options").Exists(); got != tc.keep {
				t.Errorf("prompt_cache_options present = %v, want %v; raw=%s", got, tc.keep, raw)
			}
			if req.Params.PromptCacheOptions != opts {
				t.Error("caller PromptCacheOptions must not be mutated")
			}
		})
	}

	// A custom provider reports its own name; the model gate applies all the same.
	for _, base := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure, schemas.Groq} {
		t.Run("custom "+string(base)+" base", func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyIsCustomProvider, true)
			ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, base)
			for _, tc := range []struct {
				model string
				keep  bool
			}{{"gpt-5-mini", false}, {"gpt-5.6-luna", true}} {
				out := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
					Provider: "my-" + base,
					Model:    tc.model,
					Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
					Params:   &schemas.ResponsesParameters{PromptCacheOptions: &schemas.PromptCacheOptions{Mode: new("implicit")}},
				})
				if got := out.PromptCacheOptions != nil; got != tc.keep {
					t.Errorf("%s: prompt_cache_options present = %v, want %v", tc.model, got, tc.keep)
				}
			}
		})
	}
}

// TestToOpenAIResponsesRequest_PromptCacheOptionsCatalogRow is the Responses counterpart
// of TestToOpenAIChatRequest_PromptCacheOptionsCatalogRow.
func TestToOpenAIResponsesRequest_PromptCacheOptionsCatalogRow(t *testing.T) {
	installCapabilityRecord(t, "gpt-5.6-luna", &schemas.ModelCapabilities{
		UnsupportedFields: map[string]bool{schemas.FieldPromptCacheOptions: true},
	})
	_, raw := marshalResponses(t, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5.6-luna",
		Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		Params:   &schemas.ResponsesParameters{PromptCacheOptions: &schemas.PromptCacheOptions{Mode: new("implicit")}},
	})
	if gjson.Get(raw, "prompt_cache_options").Exists() {
		t.Errorf("catalog row ignored; raw=%s", raw)
	}
}

// TestToOpenAIResponsesRequest_OpenRouterOmitsImplicitCacheMode pins that OpenRouter's
// Responses endpoint, which accepts prompt_cache_options only with mode "explicit" (live
// 400 "expected \"explicit\"" for implicit, for no mode with ttl or prewarm, 2026-11-26),
// receives the object only in explicit mode. Implicit caching is what OpenRouter does when
// the object is absent, so dropping it degrades the request instead of failing it.
func TestToOpenAIResponsesRequest_OpenRouterOmitsImplicitCacheMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts *schemas.PromptCacheOptions
		want string
	}{
		{"implicit only", &schemas.PromptCacheOptions{Mode: new("implicit")}, ""},
		{"implicit with ttl", &schemas.PromptCacheOptions{Mode: new("implicit"), TTL: new("30m")}, ""},
		{"implicit with prewarm", &schemas.PromptCacheOptions{Mode: new("implicit"), Prewarm: new(true)}, ""},
		{"implicit with comparison id", &schemas.PromptCacheOptions{Mode: new("implicit"), ComparisonResponseID: new("resp_1")}, ""},
		{"no mode with ttl", &schemas.PromptCacheOptions{TTL: new("5m")}, ""},
		{"no mode with prewarm", &schemas.PromptCacheOptions{Prewarm: new(true)}, ""},
		{"explicit", &schemas.PromptCacheOptions{Mode: new("explicit")}, `{"mode":"explicit"}`},
		{"explicit with prewarm and ttl", &schemas.PromptCacheOptions{Mode: new("explicit"), TTL: new("5m"), Prewarm: new(true)}, `{"mode":"explicit","ttl":"5m","prewarm":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenRouter,
				Model:    "openai/gpt-5.6",
				Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params:   &schemas.ResponsesParameters{PromptCacheOptions: tc.opts},
			}
			before, err := json.Marshal(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			_, raw := marshalResponses(t, req)
			if got := gjson.Get(raw, "prompt_cache_options").Raw; got != tc.want {
				t.Errorf("prompt_cache_options = %s, want %s; raw=%s", got, tc.want, raw)
			}
			after, err := json.Marshal(req.Params.PromptCacheOptions)
			if err != nil {
				t.Fatal(err)
			}
			if req.Params.PromptCacheOptions != tc.opts || string(after) != string(before) {
				t.Errorf("caller PromptCacheOptions must not be mutated: before %s, after %s", before, after)
			}
		})
	}

	// OpenAI itself keeps the explicit default it was sent.
	_, raw := marshalResponses(t, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-5.6-luna",
		Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
		Params:   &schemas.ResponsesParameters{PromptCacheOptions: &schemas.PromptCacheOptions{Mode: new("implicit")}},
	})
	if got := gjson.Get(raw, "prompt_cache_options.mode").String(); got != "implicit" {
		t.Errorf("openai: mode = %q, want implicit; raw=%s", got, raw)
	}
}

// TestToOpenAIResponsesRequest_PreGPT56Unaffected pins the negative. Earlier OpenAI
// models have no prompt_cache_breakpoint field at all, so translating into it would
// send an unknown key; the serializer's existing strip is the right behaviour there.
func TestToOpenAIResponsesRequest_PreGPT56Unaffected(t *testing.T) {
	for _, model := range []string{"gpt-4o", "gpt-5.5", "gpt-5"} {
		t.Run(model, func(t *testing.T) {
			m, raw := marshalResponses(t, gpt56CacheReq(schemas.OpenAI, model))

			marked := firstBlock(t, m, 0, raw)
			if _, present := marked["prompt_cache_breakpoint"]; present {
				t.Errorf("%s predates prompt_cache_breakpoint; nothing may be synthesized. raw=%s", model, raw)
			}
			if _, present := marked["cache_control"]; present {
				t.Errorf("cache_control must still be stripped for %s; raw=%s", model, raw)
			}
			if _, present := m["prompt_cache_options"]; present {
				t.Errorf("%s must not gain prompt_cache_options; raw=%s", model, raw)
			}
		})
	}
}

// TestToOpenAIResponsesRequest_CacheBreakpointGateReadsDatasheet pins that the
// datasheet's supports_prompt_cache_breakpoint beats the model-name fallback in both
// directions.
func TestToOpenAIResponsesRequest_CacheBreakpointGateReadsDatasheet(t *testing.T) {
	t.Run("false_disables_a_named_family", func(t *testing.T) {
		installCapabilityRecord(t, "gpt-5.6-sol", &schemas.ModelCapabilities{SupportsPromptCacheBreakpoint: new(false)})
		m, raw := marshalResponses(t, gpt56CacheReq(schemas.OpenAI, "gpt-5.6-sol"))
		if _, present := firstBlock(t, m, 0, raw)["prompt_cache_breakpoint"]; present {
			t.Errorf("datasheet false must suppress the breakpoint; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("datasheet false must suppress prompt_cache_options; raw=%s", raw)
		}
	})

	t.Run("true_enables_an_unnamed_model", func(t *testing.T) {
		installCapabilityRecord(t, "future-openai-model", &schemas.ModelCapabilities{SupportsPromptCacheBreakpoint: new(true)})
		m, raw := marshalResponses(t, gpt56CacheReq(schemas.OpenAI, "future-openai-model"))
		if _, present := firstBlock(t, m, 0, raw)["prompt_cache_breakpoint"]; !present {
			t.Errorf("datasheet true must enable the breakpoint; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("an enabled breakpoint must not switch the request to explicit-only caching; raw=%s", raw)
		}
	})
}

// TestToOpenAIResponsesRequest_VertexCacheBreakpointDefaultsOff pins that GPT-6 on Vertex,
// which rejects prompt_cache_breakpoint and prompt_cache_options, gets neither while its
// datasheet says nothing: cache_control is stripped and the caller's prompt_cache_options is
// dropped, while prompt_cache_key and prompt_cache_retention pass through. A datasheet true
// turns both on.
func TestToOpenAIResponsesRequest_VertexCacheBreakpointDefaultsOff(t *testing.T) {
	cacheParams := func() *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{
			PromptCacheOptions:   &schemas.PromptCacheOptions{Mode: schemas.Ptr("implicit")},
			PromptCacheKey:       schemas.Ptr("session-1"),
			PromptCacheRetention: schemas.Ptr("24h"),
		}
	}

	// The caller marks the second block with a breakpoint of its own.
	callerBreakpoint := func(req *schemas.BifrostResponsesRequest) {
		req.Input[0].Content.ContentBlocks[1].PromptCacheBreakpoint = &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr(PromptCacheBreakpointModeExplicit)}
	}

	t.Run("no_row", func(t *testing.T) {
		req := gpt56CacheReq(schemas.Vertex, "gpt-6.2-sol")
		req.Params = cacheParams()
		callerBreakpoint(req)
		m, raw := marshalResponses(t, req)
		if _, present := firstBlock(t, m, 1, raw)["prompt_cache_breakpoint"]; present {
			t.Errorf("a caller's own prompt_cache_breakpoint must not reach Vertex; raw=%s", raw)
		}
		if req.Input[0].Content.ContentBlocks[1].PromptCacheBreakpoint == nil {
			t.Errorf("the caller's request must be left as it was")
		}
		marked := firstBlock(t, m, 0, raw)
		if _, present := marked["prompt_cache_breakpoint"]; present {
			t.Errorf("Vertex must not receive prompt_cache_breakpoint; raw=%s", raw)
		}
		if _, present := marked["cache_control"]; present {
			t.Errorf("cache_control must not reach Vertex; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("Vertex must not receive prompt_cache_options; raw=%s", raw)
		}
		if m["prompt_cache_key"] != "session-1" || m["prompt_cache_retention"] != "24h" {
			t.Errorf("prompt_cache_key and prompt_cache_retention must pass through; raw=%s", raw)
		}
	})

	t.Run("datasheet_true", func(t *testing.T) {
		installProviderCapabilityRecords(t, "gpt-6.2-sol", map[schemas.ModelProvider]*schemas.ModelCapabilities{
			schemas.Vertex: {SupportsPromptCacheBreakpoint: new(true)},
		})
		req := gpt56CacheReq(schemas.Vertex, "gpt-6.2-sol")
		req.Params = cacheParams()
		callerBreakpoint(req)
		m, raw := marshalResponses(t, req)
		if _, present := firstBlock(t, m, 0, raw)["prompt_cache_breakpoint"]; !present {
			t.Errorf("datasheet true must enable the breakpoint on Vertex; raw=%s", raw)
		}
		if _, present := firstBlock(t, m, 1, raw)["prompt_cache_breakpoint"]; !present {
			t.Errorf("datasheet true must keep the caller's own breakpoint on Vertex; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; !present {
			t.Errorf("datasheet true must keep the caller's prompt_cache_options on Vertex; raw=%s", raw)
		}
	})
}

// TestToOpenAIResponsesRequest_GPT56RespectsCallerCacheOptions verifies Bifrost does
// not overwrite a caller that already made a caching decision.
func TestToOpenAIResponsesRequest_GPT56RespectsCallerCacheOptions(t *testing.T) {
	req := gpt56CacheReq(schemas.OpenAI, "gpt-5.6-sol")
	req.Params = &schemas.ResponsesParameters{
		PromptCacheOptions: &schemas.PromptCacheOptions{
			Mode: schemas.Ptr("implicit"),
			TTL:  schemas.Ptr("30m"),
		},
	}

	m, raw := marshalResponses(t, req)

	opts, ok := m["prompt_cache_options"].(map[string]any)
	if !ok {
		t.Fatalf("caller's prompt_cache_options disappeared; raw=%s", raw)
	}
	if mode, _ := opts["mode"].(string); mode != "implicit" {
		t.Errorf("caller's mode was overwritten: got %q, want \"implicit\"; raw=%s", mode, raw)
	}
	if ttl, _ := opts["ttl"].(string); ttl != "30m" {
		t.Errorf("caller's ttl was lost: got %q; raw=%s", ttl, raw)
	}
}

// TestToOpenAIResponsesRequest_GPT56ClampLeavesImplicitSlot pins the marker budget on
// the OpenAI family. A request can create up to four cache writes, and in implicit mode
// the implicit breakpoint takes one of them, leaving three for explicit markers. A
// caller that sets explicit mode itself has no implicit breakpoint and keeps all four.
// OpenRouter is unaffected and keeps four (TestToOpenAIResponsesRequest_OpenRouterClampsCacheBreakpoints).
func TestToOpenAIResponsesRequest_GPT56ClampLeavesImplicitSlot(t *testing.T) {
	overMarked := func() *schemas.BifrostResponsesRequest {
		req := openRouterCacheReq("p1", "p2", "p3", "p4", "p5")
		req.Provider = schemas.Bedrock
		req.Model = "openai.gpt-5.6-sol"
		return req
	}

	t.Run("implicit mode keeps the latest three", func(t *testing.T) {
		modes, raw := breakpointModes(t, overMarked())
		want := []string{"", "", "explicit", "explicit", "explicit"}
		if !slices.Equal(modes, want) {
			t.Errorf("breakpoint modes = %q, want %q; raw=%s", modes, want, raw)
		}
	})

	t.Run("caller explicit mode keeps the latest four", func(t *testing.T) {
		req := overMarked()
		req.Params = &schemas.ResponsesParameters{
			PromptCacheOptions: &schemas.PromptCacheOptions{Mode: schemas.Ptr("explicit")},
		}
		modes, raw := breakpointModes(t, req)
		want := []string{"", "explicit", "explicit", "explicit", "explicit"}
		if !slices.Equal(modes, want) {
			t.Errorf("breakpoint modes = %q, want %q; raw=%s", modes, want, raw)
		}
	})

	// Only mode "explicit" frees the implicit slot. Options that set just a ttl leave
	// the request in the default implicit mode, so the clamp stays at three.
	t.Run("caller options without a mode keep the latest three", func(t *testing.T) {
		req := overMarked()
		req.Params = &schemas.ResponsesParameters{
			PromptCacheOptions: &schemas.PromptCacheOptions{TTL: schemas.Ptr("30m")},
		}
		modes, raw := breakpointModes(t, req)
		want := []string{"", "", "explicit", "explicit", "explicit"}
		if !slices.Equal(modes, want) {
			t.Errorf("breakpoint modes = %q, want %q; raw=%s", modes, want, raw)
		}
	})

	// With passthrough on, prompt_cache_options in ExtraParams is merged into the wire
	// body after serialization (the Anthropic ingress puts it there), so it decides
	// the mode the provider sees and has to decide the ceiling too.
	t.Run("passthrough explicit mode keeps the latest four", func(t *testing.T) {
		req := overMarked()
		req.Params = &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{
				"prompt_cache_options": map[string]interface{}{"mode": "explicit"},
			},
		}
		ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
		defer cancel()
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
		modes, raw := breakpointModesCtx(t, ctx, req)
		want := []string{"", "explicit", "explicit", "explicit", "explicit"}
		if !slices.Equal(modes, want) {
			t.Errorf("breakpoint modes = %q, want %q; raw=%s", modes, want, raw)
		}
	})

	t.Run("extra params without passthrough do not change the ceiling", func(t *testing.T) {
		req := overMarked()
		req.Params = &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{
				"prompt_cache_options": map[string]interface{}{"mode": "explicit"},
			},
		}
		modes, raw := breakpointModes(t, req)
		want := []string{"", "", "explicit", "explicit", "explicit"}
		if !slices.Equal(modes, want) {
			t.Errorf("breakpoint modes = %q, want %q; raw=%s", modes, want, raw)
		}
	})
}

// TestToOpenAIResponsesRequest_GPT56NoBreakpointNoExplicitMode guards a footgun:
// switching a request to explicit mode with no breakpoint anywhere opts it out of
// caching entirely, which is strictly worse than the implicit default it replaced.
func TestToOpenAIResponsesRequest_GPT56NoBreakpointNoExplicitMode(t *testing.T) {
	req := gpt56CacheReq(schemas.OpenAI, "gpt-5.6-sol")
	req.Input[0].Content.ContentBlocks[0].CacheControl = nil // nothing to translate

	m, raw := marshalResponses(t, req)

	if _, present := m["prompt_cache_options"]; present {
		t.Errorf("explicit mode without a breakpoint disables caching outright; raw=%s", raw)
	}
}

// TestToOpenAIResponsesRequest_GPT56MarkerTTLIsNotCarried pins the decision NOT to
// translate a marker's TTL onto prompt_cache_options.ttl, which is a request-wide
// field and not a per-block one.
//
// There is no valid value to carry. OpenAI documents that on prompt_cache_options.ttl
// "The only supported value, 30m, is also the default"
// (https://developers.openai.com/api/docs/guides/prompt-caching), while a cache_control
// marker carries either nothing (5m) or "1h"
// (https://platform.claude.com/docs/en/build-with-claude/prompt-caching). So "30m"
// never arrives and would be inert if it did, and forwarding the "1h" that does arrive
// would send a value OpenAI rejects, turning a working request into a 400.
func TestToOpenAIResponsesRequest_GPT56MarkerTTLIsNotCarried(t *testing.T) {
	req := gpt56CacheReq(schemas.OpenAI, "gpt-5.6-sol")
	req.Input[0].Content.ContentBlocks[0].CacheControl = &schemas.CacheControl{
		Type: schemas.CacheControlTypeEphemeral,
		TTL:  schemas.Ptr("1h"),
	}

	m, raw := marshalResponses(t, req)

	if opts, present := m["prompt_cache_options"]; present {
		t.Errorf("a marker TTL must not become prompt_cache_options (got %v); OpenAI accepts "+
			"only \"30m\" as ttl and rejects \"1h\"; raw=%s", opts, raw)
	}
	if strings.Contains(raw, "\"ttl\"") {
		t.Errorf("no ttl may reach an OpenAI-shaped endpoint from a cache_control marker; raw=%s", raw)
	}
}

// TestToOpenAIResponsesRequest_CustomProviderResolvesBaseForCacheBreakpoints pins the
// gate on the breakpoint translation to the BASE provider rather than the key the
// request arrived under.
//
// A custom provider reports its own name. Matching the raw name against a switch that
// only knows "openai"/"azure"/"bedrock_mantle"/"openrouter" sends every such request to
// the default branch, where the serializer strips cache_control and puts nothing in its
// place - so the caller's explicit breakpoint vanishes and the request silently drops
// back to the implicit caching that #6180 exists to escape. Nothing in the response
// says so; it is only visible on the wire.
//
// The failure is invisible to any test that names a standard provider, which is how it
// survived: the injector (core/bifrost.go) and providers/utils both resolve the base
// first, and this call site was the odd one out.
func TestToOpenAIResponsesRequest_CustomProviderResolvesBaseForCacheBreakpoints(t *testing.T) {
	newReq := func(provider schemas.ModelProvider) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    "gpt-5.6-sol",
			Input: []schemas.ResponsesMessage{
				{
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type:         schemas.ResponsesInputMessageContentBlockTypeText,
								Text:         schemas.Ptr("REUSABLE_PREFIX"),
								CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
							},
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeText,
								Text: schemas.Ptr("Reply with OK."),
							},
						},
					},
				},
			},
		}
	}

	// wire marshals the request and returns both the parsed body and the raw bytes, so
	// a failure message shows exactly what the provider would have received.
	wire := func(t *testing.T, ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest) (map[string]any, string) {
		t.Helper()
		request := ToOpenAIResponsesRequest(ctx, bifrostReq)
		if request == nil {
			t.Fatal("expected non-nil request")
		}
		jsonBytes, err := request.MarshalJSON()
		if err != nil {
			t.Fatalf("failed to marshal responses request: %v", err)
		}
		raw := string(jsonBytes)
		var jsonMap map[string]any
		if err := sonic.Unmarshal(jsonBytes, &jsonMap); err != nil {
			t.Fatalf("failed to parse marshaled JSON: %v\nraw=%s", err, raw)
		}
		return jsonMap, raw
	}

	markedBlock := func(t *testing.T, jsonMap map[string]any, raw string) map[string]any {
		t.Helper()
		input, ok := jsonMap["input"].([]any)
		if !ok || len(input) == 0 {
			t.Fatalf("expected input array on the wire; raw=%s", raw)
		}
		msg, ok := input[0].(map[string]any)
		if !ok {
			t.Fatalf("expected input[0] to be an object; raw=%s", raw)
		}
		blocks, ok := msg["content"].([]any)
		if !ok || len(blocks) != 2 {
			t.Fatalf("expected 2 content blocks on input[0]; raw=%s", raw)
		}
		block, ok := blocks[0].(map[string]any)
		if !ok {
			t.Fatalf("expected content[0] to be an object; raw=%s", raw)
		}
		return block
	}

	assertTranslated := func(t *testing.T, jsonMap map[string]any, raw string) {
		t.Helper()
		block := markedBlock(t, jsonMap, raw)
		if _, present := block["cache_control"]; present {
			t.Errorf("cache_control must never reach an OpenAI-shaped endpoint; raw=%s", raw)
		}
		bp, ok := block["prompt_cache_breakpoint"].(map[string]any)
		if !ok {
			t.Fatalf("cache_control must be translated to prompt_cache_breakpoint on the marked block; raw=%s", raw)
		}
		if mode, _ := bp["mode"].(string); mode != "explicit" {
			t.Errorf("prompt_cache_breakpoint.mode = %q, want \"explicit\"; raw=%s", mode, raw)
		}
		if _, present := jsonMap["prompt_cache_options"]; present {
			t.Errorf("a translated marker must not switch the request to explicit-only caching; raw=%s", raw)
		}
	}

	t.Run("standard openai translates", func(t *testing.T) {
		jsonMap, raw := wire(t, nil, newReq(schemas.OpenAI))
		assertTranslated(t, jsonMap, raw)
	})

	t.Run("custom provider on an openai base translates identically", func(t *testing.T) {
		ctx := schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
			schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
		jsonMap, raw := wire(t, ctx, newReq(schemas.ModelProvider("openai_pc_auto")))
		assertTranslated(t, jsonMap, raw)
	})

	t.Run("custom provider on an azure base translates identically", func(t *testing.T) {
		ctx := schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
			schemas.BifrostContextKeyBaseProviderType, schemas.Azure)
		jsonMap, raw := wire(t, ctx, newReq(schemas.ModelProvider("azure_pc_auto")))
		assertTranslated(t, jsonMap, raw)
	})

	// The resolution must not become a blanket "translate for everyone": a base that
	// genuinely has no breakpoint field still gets the strip, which is correct there.
	t.Run("a base without breakpoints is still left alone", func(t *testing.T) {
		ctx := schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline,
			schemas.BifrostContextKeyBaseProviderType, schemas.Anthropic)
		jsonMap, raw := wire(t, ctx, newReq(schemas.ModelProvider("anthropic_pc_auto")))
		block := markedBlock(t, jsonMap, raw)
		if _, present := block["prompt_cache_breakpoint"]; present {
			t.Errorf("an Anthropic-based provider must not gain a prompt_cache_breakpoint; raw=%s", raw)
		}
		if _, present := jsonMap["prompt_cache_options"]; present {
			t.Errorf("an Anthropic-based provider must not gain prompt_cache_options; raw=%s", raw)
		}
	})
}

// Gemini's per-part media resolution rides on the shared ResponsesMessageContentBlock, and
// OpenAI's Responses input is those blocks marshalled straight onto the wire behind a denylist.
// A /genai request that falls back to OpenAI must therefore have the field stripped, exactly as
// cache_control and citations are, or OpenAI 400s with "Unknown parameter".
func TestOpenAIResponsesRequest_MarshalJSON_StripsMediaResolution(t *testing.T) {
	messageType := schemas.ResponsesMessageTypeMessage
	role := schemas.ResponsesInputMessageRoleUser
	imageURL := "data:image/jpeg;base64,/9j/4AAQSkZJRg=="
	callID := "call_1"

	input := OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type: &messageType,
				Role: &role,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{{
						Type: schemas.ResponsesInputMessageContentBlockTypeImage,
						ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
							ImageURL: &imageURL,
						},
						MediaResolution: &schemas.MediaResolution{Level: "MEDIA_RESOLUTION_ULTRA_HIGH"},
					}},
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
							Type: schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
								ImageURL: &imageURL,
							},
							MediaResolution: &schemas.MediaResolution{Level: "MEDIA_RESOLUTION_HIGH"},
						}},
					},
				},
			},
		},
	}

	data, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON returned error: %v", err)
	}
	if strings.Contains(string(data), "media_resolution") {
		t.Errorf("media_resolution must not reach OpenAI's wire, got: %s", string(data))
	}
	if !strings.Contains(string(data), "image_url") {
		t.Errorf("stripping media_resolution must not drop the image itself, got: %s", string(data))
	}

	// The source request is shared across retries and fallbacks, so sanitizing must copy.
	if input.OpenAIResponsesRequestInputArray[0].Content.ContentBlocks[0].MediaResolution == nil {
		t.Error("sanitization must not mutate the caller's request")
	}
}

// Gemini's per-part video_metadata rides on the same shared block as media_resolution, so a
// /genai video request that falls back to OpenAI must have it stripped for the same reason.
func TestOpenAIResponsesRequest_MarshalJSON_StripsVideoMetadata(t *testing.T) {
	messageType := schemas.ResponsesMessageTypeMessage
	role := schemas.ResponsesInputMessageRoleUser
	fileURL := "https://www.youtube.com/watch?v=abc123"
	callID := "call_1"
	videoBlock := func() schemas.ResponsesMessageContentBlock {
		return schemas.ResponsesMessageContentBlock{
			Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
			ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL},
			VideoMetadata:                         &schemas.VideoMetadata{StartOffset: new("2s"), EndOffset: new("12s")},
		}
	}

	input := OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type:    &messageType,
				Role:    &role,
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{videoBlock()}},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{videoBlock()},
					},
				},
			},
		},
	}

	data, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON returned error: %v", err)
	}
	if strings.Contains(string(data), "video_metadata") {
		t.Errorf("video_metadata must not reach OpenAI's wire, got: %s", string(data))
	}
	// Each block is checked at its own path, so dropping either one fails.
	for _, path := range []string{"0.content.0.file_url", "1.output.0.file_url"} {
		if got := gjson.GetBytes(data, path).String(); got != fileURL {
			t.Errorf("%s = %q, want %q: stripping video_metadata must not drop the file, got: %s", path, got, fileURL, string(data))
		}
	}
	// The source request is shared across retries and fallbacks, so neither block may be mutated.
	if input.OpenAIResponsesRequestInputArray[0].Content.ContentBlocks[0].VideoMetadata == nil {
		t.Error("sanitization must not mutate the caller's message block")
	}
	if input.OpenAIResponsesRequestInputArray[1].ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].VideoMetadata == nil {
		t.Error("sanitization must not mutate the caller's tool-output block")
	}
}

// TestToOpenAIResponsesRequest_ForwardsOpenAIToolFields pins that async,
// output_schema and tunnel_id reach the OpenAI wire unchanged.
func TestToOpenAIResponsesRequest_ForwardsOpenAIToolFields(t *testing.T) {
	var tools []schemas.ResponsesTool
	if err := sonic.Unmarshal([]byte(`[
		{"type":"function","name":"get_weather","async":true,"parameters":{"type":"object","properties":{}},"strict":true,"output_schema":{"type":"string"}},
		{"type":"custom","name":"run_job","async":true},
		{"type":"mcp","server_label":"internal","tunnel_id":"tunnel_0123456789abcdef0123456789abcdef"}
	]`), &tools); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	m, raw := marshalResponses(t, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-6-astra",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
		Params: &schemas.ResponsesParameters{Tools: tools},
	})
	wireTools, _ := m["tools"].([]any)
	if len(wireTools) != 3 {
		t.Fatalf("expected 3 tools; raw=%s", raw)
	}
	fn, _ := wireTools[0].(map[string]any)
	if fn["async"] != true {
		t.Errorf("function async lost; raw=%s", raw)
	}
	if schema, _ := fn["output_schema"].(map[string]any); schema["type"] != "string" {
		t.Errorf("function output_schema lost; raw=%s", raw)
	}
	if custom, _ := wireTools[1].(map[string]any); custom["async"] != true {
		t.Errorf("custom async lost; raw=%s", raw)
	}
	if mcp, _ := wireTools[2].(map[string]any); mcp["tunnel_id"] != "tunnel_0123456789abcdef0123456789abcdef" {
		t.Errorf("mcp tunnel_id lost; raw=%s", raw)
	}
}

// TestToOpenAIResponsesRequest_ForwardsAsyncOnReplayedCalls pins that a replayed
// pending async call keeps async on the OpenAI wire; without it OpenAI rejects the
// request with "No tool output found for function call" (live-verified on gpt-6-astra).
func TestToOpenAIResponsesRequest_ForwardsAsyncOnReplayedCalls(t *testing.T) {
	var input []schemas.ResponsesMessage
	if err := sonic.Unmarshal([]byte(`[
		{"role":"user","content":"Check the weather in Paris."},
		{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}","async":true},
		{"role":"user","content":"Thanks. Also, what is 2+2?"}
	]`), &input); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	m, raw := marshalResponses(t, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-6-astra",
		Input:    input,
	})
	items, _ := m["input"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 input items; raw=%s", raw)
	}
	if call, _ := items[1].(map[string]any); call["async"] != true {
		t.Errorf("async dropped from replayed function_call; raw=%s", raw)
	}
}

// TestToOpenAIResponsesRequest_StripsAsyncForUnsupportedModels pins the async gate:
// models without async tool calling 400 on async in tool definitions and in replayed
// call items (live-verified on gpt-5.6), so it is stripped there and kept on gpt-6.
// The datasheet wins over the name fallback, and the caller's request is not mutated.
func TestToOpenAIResponsesRequest_StripsAsyncForUnsupportedModels(t *testing.T) {
	newReq := func(t *testing.T, model string) *schemas.BifrostResponsesRequest {
		t.Helper()
		var tools []schemas.ResponsesTool
		if err := sonic.Unmarshal([]byte(`[
			{"type":"function","name":"get_weather","async":true,"parameters":{"type":"object","properties":{}},"strict":true},
			{"type":"custom","name":"run_job","async":true},
			{"type":"namespace","name":"jobs","description":"Jobs","tools":[{"type":"function","name":"start","async":true,"parameters":{"type":"object","properties":{}},"strict":true}]}
		]`), &tools); err != nil {
			t.Fatalf("unmarshal tools: %v", err)
		}
		var input []schemas.ResponsesMessage
		if err := sonic.Unmarshal([]byte(`[
			{"role":"user","content":"Check the weather in Paris."},
			{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{}","async":true},
			{"type":"function_call_output","call_id":"call_1","output":"{\"t\":20}"}
		]`), &input); err != nil {
			t.Fatalf("unmarshal input: %v", err)
		}
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    model,
			Input:    input,
			Params:   &schemas.ResponsesParameters{Tools: tools},
		}
	}

	for _, tc := range []struct {
		name   string
		model  string
		record *schemas.ModelCapabilities
		keep   bool
	}{
		{name: "gpt-5.6 strips by name", model: "gpt-5.6"},
		{name: "gpt-6-astra keeps by name", model: "gpt-6-astra", keep: true},
		{name: "datasheet true keeps", model: "gpt-5.6", record: &schemas.ModelCapabilities{SupportsAsyncTools: new(true)}, keep: true},
		{name: "datasheet false strips", model: "gpt-6-astra", record: &schemas.ModelCapabilities{SupportsAsyncTools: new(false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.record != nil {
				installCapabilityRecord(t, tc.model, tc.record)
			}
			req := newReq(t, tc.model)
			_, raw := marshalResponses(t, req)
			if got := strings.Count(raw, `"async":true`); tc.keep && got != 4 || !tc.keep && got != 0 {
				t.Fatalf("async occurrences = %d, keep=%v; raw=%s", got, tc.keep, raw)
			}

			tools := req.Params.Tools
			if !*tools[0].Async || !*tools[1].Async || !*tools[2].ResponsesToolNamespace.Tools[0].Async || !*req.Input[1].ResponsesToolMessage.Async {
				t.Fatal("caller's request was mutated")
			}
		})
	}
}

func TestToOpenAIResponsesRequest_StripsAsyncFromUnsupportedToolKinds(t *testing.T) {
	var tools []schemas.ResponsesTool
	if err := sonic.Unmarshal([]byte(`[
		{"type":"function","name":"run_job","async":true,"parameters":{"type":"object"}},
		{"type":"web_search","async":true}
	]`), &tools); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	var input []schemas.ResponsesMessage
	if err := sonic.Unmarshal([]byte(`[
		{"type":"function_call","call_id":"call_1","name":"run_job","arguments":"{}","async":true},
		{"type":"function_call_output","call_id":"call_1","output":"done","async":true}
	]`), &input); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}

	_, raw := marshalResponses(t, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-6-astra",
		Input:    input,
		Params:   &schemas.ResponsesParameters{Tools: tools},
	})
	if got := strings.Count(raw, `"async":true`); got != 2 {
		t.Fatalf("async occurrences = %d, want 2 on function declaration/call only; raw=%s", got, raw)
	}
	if tools[1].Async == nil || input[1].ResponsesToolMessage.Async == nil {
		t.Fatal("caller's request was mutated")
	}
}

// reasoning.type is an Anthropic thinking type; it must never reach the wire of
// OpenAI or the OpenAI-compatible providers that share this converter.
func TestToOpenAIResponsesRequest_DoesNotEmitReasoningType(t *testing.T) {
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure, schemas.Groq, schemas.OpenRouter, schemas.XAI} {
		req := &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    "gpt-5",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			}},
			Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{
				Type:   schemas.Ptr("between_tools"),
				Effort: schemas.Ptr("medium"),
			}},
		}
		out := ToOpenAIResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
		if out == nil {
			t.Fatalf("%s: expected request", provider)
		}
		body, err := sonic.Marshal(out)
		if err != nil {
			t.Fatalf("%s: marshal failed: %v", provider, err)
		}
		if strings.Contains(string(body), "between_tools") {
			t.Errorf("%s: reasoning.type leaked: %s", provider, body)
		}
	}
}

// functionCallOutputCacheReq models the item Claude Code sends after a tool call:
// an Anthropic tool_result block carrying cache_control, which the Anthropic
// converter lands on the function_call_output message itself (message-level
// CacheControl) with the tool body as a bare string.
func functionCallOutputCacheReq(provider schemas.ModelProvider, model string, output *schemas.ResponsesToolMessageOutputStruct, msgMarker *schemas.CacheControl) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{{
						Type: schemas.ResponsesInputMessageContentBlockTypeText,
						Text: schemas.Ptr("Say hello via the tool."),
					}},
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("call_1"),
					Name:      schemas.Ptr("echo"),
					Arguments: schemas.Ptr(`{"text":"hello"}`),
				},
			},
			{
				Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				Status:       schemas.Ptr("completed"),
				CacheControl: msgMarker,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_1"),
					Output: output,
				},
			},
		},
	}
}

// functionCallOutputBlocks digs out input[2].output as a block array, failing if
// it was flattened to a string.
func functionCallOutputBlocks(t *testing.T, m map[string]any, raw string) []any {
	t.Helper()
	input, ok := m["input"].([]any)
	if !ok || len(input) < 3 {
		t.Fatalf("expected 3 input items; raw=%s", raw)
	}
	item, _ := input[2].(map[string]any)
	if item["type"] != "function_call_output" {
		t.Fatalf("input[2] must be the function_call_output; raw=%s", raw)
	}
	blocks, ok := item["output"].([]any)
	if !ok {
		t.Fatalf("function_call_output.output must stay a block array so it can carry prompt_cache_breakpoint; got %T; raw=%s", item["output"], raw)
	}
	return blocks
}

// TestToOpenAIResponsesRequest_FunctionCallOutputCacheBreakpoint pins the agent-loop
// turn Claude Code produces against gpt-6 through the Anthropic surface: the last
// block of the conversation is a tool_result, so that is where cache_control lands.
// OpenAI's Responses reference accepts prompt_cache_breakpoint on the input_text
// content parts of a function_call_output, so the marker has a wire-level home; the
// converter must render the output as blocks and mark the last one, instead of
// flattening the body to a string and stripping the marker with nothing in its place.
func TestToOpenAIResponsesRequest_FunctionCallOutputCacheBreakpoint(t *testing.T) {
	ephemeral := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}

	t.Run("string output with message-level marker", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider schemas.ModelProvider
			model    string
		}{
			{"openai gpt-6", schemas.OpenAI, "gpt-6-sol"},
			{"openai gpt-6.1", schemas.OpenAI, "gpt-6.1-luna"},
			{"azure gpt-5.6", schemas.Azure, "gpt-5.6-sol"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := functionCallOutputCacheReq(tc.provider, tc.model,
					&schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("hello")},
					ephemeral)
				m, raw := marshalResponses(t, req)

				blocks := functionCallOutputBlocks(t, m, raw)
				if len(blocks) != 1 {
					t.Fatalf("string output must become exactly one input_text block; got %d; raw=%s", len(blocks), raw)
				}
				last, _ := blocks[0].(map[string]any)
				if last["type"] != "input_text" || last["text"] != "hello" {
					t.Errorf("block must be input_text \"hello\"; got %v; raw=%s", last, raw)
				}
				bp, ok := last["prompt_cache_breakpoint"].(map[string]any)
				if !ok {
					t.Fatalf("tool_result cache_control must become prompt_cache_breakpoint on the function_call_output block; raw=%s", raw)
				}
				if mode, _ := bp["mode"].(string); mode != "explicit" {
					t.Errorf("prompt_cache_breakpoint.mode = %q, want \"explicit\"; raw=%s", mode, raw)
				}
				if _, present := last["cache_control"]; present {
					t.Errorf("cache_control must not reach an OpenAI-shaped endpoint; raw=%s", raw)
				}
				// The rolling tool_result marker moves every turn; only implicit mode's
				// lookback finds the previous turn's entry.
				if _, present := m["prompt_cache_options"]; present {
					t.Errorf("a function_call_output breakpoint must not switch the request to explicit-only caching; raw=%s", raw)
				}
				// The caller's request must not be rewritten: fallbacks replay it.
				if req.Input[2].ResponsesToolMessage.Output.ResponsesToolCallOutputStr == nil {
					t.Errorf("caller's string output was mutated in place")
				}
			})
		}
	})

	t.Run("block output with marker on last block is not flattened", func(t *testing.T) {
		req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-6-sol",
			&schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("line one")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("line two"), CacheControl: ephemeral},
			}},
			nil)
		m, raw := marshalResponses(t, req)

		blocks := functionCallOutputBlocks(t, m, raw)
		if len(blocks) != 2 {
			t.Fatalf("marked block output must keep both blocks; got %d; raw=%s", len(blocks), raw)
		}
		first, _ := blocks[0].(map[string]any)
		if _, present := first["prompt_cache_breakpoint"]; present {
			t.Errorf("unmarked block must not receive a breakpoint; raw=%s", raw)
		}
		last, _ := blocks[1].(map[string]any)
		if bp, ok := last["prompt_cache_breakpoint"].(map[string]any); !ok || bp["mode"] != "explicit" {
			t.Errorf("marked block must carry prompt_cache_breakpoint explicit; got %v; raw=%s", last, raw)
		}
		if _, present := last["cache_control"]; present {
			t.Errorf("cache_control must be stripped; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("request must stay in implicit mode; raw=%s", raw)
		}
	})

	t.Run("unmarked block output still flattens to a string", func(t *testing.T) {
		req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-6-sol",
			&schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("hello")},
			}},
			nil)
		m, raw := marshalResponses(t, req)
		input, _ := m["input"].([]any)
		item, _ := input[2].(map[string]any)
		if out, ok := item["output"].(string); !ok || out != "hello" {
			t.Errorf("unmarked text-only output must still flatten to \"hello\"; got %v; raw=%s", item["output"], raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("no marker anywhere must not add prompt_cache_options; raw=%s", raw)
		}
	})

	t.Run("pre-breakpoint model strips the marker and flattens", func(t *testing.T) {
		req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-5",
			&schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("hello")},
			ephemeral)
		m, raw := marshalResponses(t, req)
		input, _ := m["input"].([]any)
		item, _ := input[2].(map[string]any)
		if out, ok := item["output"].(string); !ok || out != "hello" {
			t.Errorf("gpt-5 has no prompt_cache_breakpoint; output must stay the string \"hello\"; got %v; raw=%s", item["output"], raw)
		}
		if _, present := item["cache_control"]; present {
			t.Errorf("cache_control must be stripped for gpt-5; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("gpt-5 must not gain prompt_cache_options; raw=%s", raw)
		}
	})
}

// TestToOpenAIResponsesRequest_ImageAndFileCacheBreakpoints pins the two block
// types besides input_text that OpenAI's Responses reference lets carry a
// breakpoint: input_image and input_file, both in a message and inside a
// function_call_output. A marker on either used to be stripped with nothing put in
// its place.
func TestToOpenAIResponsesRequest_ImageAndFileCacheBreakpoints(t *testing.T) {
	ephemeral := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	imageURL := "https://example.com/a.png"
	fileURL := "https://example.com/a.pdf"

	t.Run("input_image and input_file in a user message", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-6-sol",
			Input: []schemas.ResponsesMessage{{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeImage, CacheControl: ephemeral,
						ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL}},
					{Type: schemas.ResponsesInputMessageContentBlockTypeFile, CacheControl: ephemeral,
						ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL}},
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Describe both.")},
				}},
			}},
		}
		m, raw := marshalResponses(t, req)
		for idx, typ := range []string{"input_image", "input_file"} {
			b := firstBlock(t, m, idx, raw)
			if b["type"] != typ {
				t.Fatalf("block %d type = %v, want %s; raw=%s", idx, b["type"], typ, raw)
			}
			if bp, ok := b["prompt_cache_breakpoint"].(map[string]any); !ok || bp["mode"] != "explicit" {
				t.Errorf("%s must carry prompt_cache_breakpoint explicit; got %v; raw=%s", typ, b, raw)
			}
			if _, present := b["cache_control"]; present {
				t.Errorf("cache_control must be stripped from %s; raw=%s", typ, raw)
			}
		}
		if _, present := firstBlock(t, m, 2, raw)["prompt_cache_breakpoint"]; present {
			t.Errorf("unmarked text block must not receive a breakpoint; raw=%s", raw)
		}
		if _, present := m["prompt_cache_options"]; present {
			t.Errorf("request must stay in implicit mode; raw=%s", raw)
		}
	})

	t.Run("openrouter still marks only input_text", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenRouter,
			Model:    "anthropic/claude-sonnet-4.6",
			Input: []schemas.ResponsesMessage{{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeImage, CacheControl: ephemeral,
						ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL}},
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Describe."), CacheControl: ephemeral},
				}},
			}},
		}
		m, raw := marshalResponses(t, req)
		if _, present := firstBlock(t, m, 0, raw)["prompt_cache_breakpoint"]; present {
			t.Errorf("OpenRouter documents no image breakpoint; none may be synthesized; raw=%s", raw)
		}
		if _, ok := firstBlock(t, m, 1, raw)["prompt_cache_breakpoint"].(map[string]any); !ok {
			t.Errorf("OpenRouter input_text breakpoint must still be translated; raw=%s", raw)
		}
	})

	t.Run("file part inside a function_call_output", func(t *testing.T) {
		req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-6-sol",
			&schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("see attached")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeFile, CacheControl: ephemeral,
					ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL}},
			}},
			nil)
		m, raw := marshalResponses(t, req)
		blocks := functionCallOutputBlocks(t, m, raw)
		if len(blocks) != 2 {
			t.Fatalf("expected 2 output blocks; got %d; raw=%s", len(blocks), raw)
		}
		file, _ := blocks[1].(map[string]any)
		if bp, ok := file["prompt_cache_breakpoint"].(map[string]any); !ok || bp["mode"] != "explicit" {
			t.Errorf("input_file part of a tool output must carry the breakpoint; got %v; raw=%s", file, raw)
		}
		if _, present := file["cache_control"]; present {
			t.Errorf("cache_control must be stripped; raw=%s", raw)
		}
	})

	t.Run("message-level marker lands on a trailing image part", func(t *testing.T) {
		req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-6-sol",
			&schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("screenshot")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeImage,
					ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &imageURL}},
			}},
			ephemeral)
		m, raw := marshalResponses(t, req)
		blocks := functionCallOutputBlocks(t, m, raw)
		text, _ := blocks[0].(map[string]any)
		if _, present := text["prompt_cache_breakpoint"]; present {
			t.Errorf("only the last part marks the end of the item; raw=%s", raw)
		}
		image, _ := blocks[1].(map[string]any)
		if bp, ok := image["prompt_cache_breakpoint"].(map[string]any); !ok || bp["mode"] != "explicit" {
			t.Errorf("trailing input_image must carry the breakpoint; got %v; raw=%s", image, raw)
		}
	})
}

// TestToOpenAIResponsesRequest_InjectedToolOutputMarkerReachesWire closes the loop
// between the operator-level injector and the converter: a provider configured with
// an injection point on the last message, on a turn that ends in a tool result, must
// come out of the gpt-5.6 serializer with the breakpoint on the function_call_output.
func TestToOpenAIResponsesRequest_InjectedToolOutputMarkerReachesWire(t *testing.T) {
	req := functionCallOutputCacheReq(schemas.OpenAI, "gpt-5.6-sol",
		&schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("hello")}, nil)
	cfg := &schemas.PromptCacheConfig{InjectionPoints: []schemas.CacheControlInjectionPoint{
		{Location: schemas.CacheControlInjectionLocationMessage, Index: schemas.Ptr(-1)},
	}}
	req.Input = providerUtils.InjectResponsesCacheBreakpoints(cfg, req.Input)
	if req.Input[2].CacheControl == nil {
		t.Fatal("injector must mark the trailing function_call_output")
	}

	m, raw := marshalResponses(t, req)
	blocks := functionCallOutputBlocks(t, m, raw)
	last, _ := blocks[len(blocks)-1].(map[string]any)
	if bp, ok := last["prompt_cache_breakpoint"].(map[string]any); !ok || bp["mode"] != "explicit" {
		t.Errorf("injected marker must reach the wire as prompt_cache_breakpoint; got %v; raw=%s", last, raw)
	}
	if _, present := m["prompt_cache_options"]; present {
		t.Errorf("request must stay in implicit mode; raw=%s", raw)
	}
}

// Assistant history with output_text "annotations": [] but no logprobs must reach the
// provider without "logprobs": null, which strict Responses backends reject with a 400.
func TestOpenAIResponsesRequest_MarshalJSON_HistoryOutputTextDoesNotGainNullLogProbs(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"input": [
			{"type": "message", "role": "assistant", "content": [
				{"type": "output_text", "text": "Previous answer.", "annotations": []}
			]},
			{"role": "user", "content": "Continue."}
		],
		"stream": true
	}`)
	var req OpenAIResponsesRequest
	if err := sonic.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, err := providerUtils.MarshalProviderRequest(&req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	block := gjson.GetBytes(out, "input.0.content.0")
	if !block.Exists() {
		t.Fatalf("history block missing from provider body: %s", out)
	}
	if lp := block.Get("logprobs"); lp.Exists() {
		t.Fatalf("history output_text gained logprobs=%s; want it omitted. block=%s", lp.Raw, block.Raw)
	}
	if ann := block.Get("annotations"); !ann.IsArray() {
		t.Fatalf("annotations must stay an array, got %q. block=%s", ann.Raw, block.Raw)
	}
}

// A file a tool returned reaches OpenAI as a data URL: function_call_output has no file_type, and bare
// base64 in file_data is rejected, exactly as for a file in an input message.
func TestOpenAIResponsesRequestInput_MarshalJSON_FunctionCallOutputFileBecomesDataURL(t *testing.T) {
	pdf := "JVBERi0xLjQK" // "%PDF-1.4\n"
	for _, fileType := range []*string{schemas.Ptr("application/pdf"), nil} {
		name := "without file_type"
		if fileType != nil {
			name = "with file_type"
		}
		t.Run(name, func(t *testing.T) { assertFunctionCallOutputFileIsDataURL(t, pdf, fileType) })
	}
}

func assertFunctionCallOutputFileIsDataURL(t *testing.T, pdf string, fileType *string) {
	t.Helper()
	input := &OpenAIResponsesRequestInput{
		OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_report"),
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{{
						Type: schemas.ResponsesInputMessageContentBlockTypeFile,
						ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
							FileData: schemas.Ptr(pdf), FileType: fileType, Filename: schemas.Ptr("report.pdf"),
						},
					}}},
				},
			},
		},
	}
	jsonBytes, err := input.MarshalJSON()
	if err != nil {
		t.Fatalf("Failed to marshal: %v", err)
	}
	raw := string(jsonBytes)
	if !strings.Contains(raw, `"file_data":"data:application/pdf;base64,`+pdf+`"`) {
		t.Fatalf("file_data must be a data URL; raw=%s", raw)
	}
	if strings.Contains(raw, "file_type") {
		t.Fatalf("file_type must not reach OpenAI; raw=%s", raw)
	}
}

// A Gemini server search replays with its definitions on the output item and no references on the
// call. The supplied output is kept, so the tools it loaded are there for the call that follows.
func TestToOpenAIResponsesRequest_KeepsSuppliedToolSearchOutput(t *testing.T) {
	input := []schemas.ResponsesMessage{
		toolSearchUserTurn(),
		{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("ts_1"), Execution: schemas.Ptr("server"), Arguments: schemas.Ptr(`{"query":"fx"}`)},
		},
		{
			Type:                  schemas.Ptr(schemas.ResponsesMessageTypeToolSearchOutput),
			ToolSearchOutputTools: json.RawMessage(`[{"type":"function","name":"convert_currency","parameters":{"type":"object","properties":{}}}]`),
			ResponsesToolMessage:  &schemas.ResponsesToolMessage{CallID: schemas.Ptr("ts_1"), Execution: schemas.Ptr("server")},
		},
	}
	raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, input)
	outs := wireItemsOfType(wireInput, "tool_search_output")
	if len(outs) != 1 || outs[0].Get("tools.0.name").String() != "convert_currency" || outs[0].Get("execution").String() != "server" {
		t.Fatalf("want one hosted tool_search_output with the supplied definition, got %s", raw)
	}
	if outs[0].Get("call_id").Exists() {
		t.Errorf("a hosted output carries no call_id: %s", outs[0].Raw)
	}
}

// A caller that replays Gemini's signed search items sends them as JSON, which is kept verbatim. They
// are rebuilt in OpenAI's hosted shape, which has no call_id, with the definitions the search loaded.
// An item without a signature is the caller's own OpenAI item and stays as it was sent.
func TestToOpenAIResponsesRequest_RebuildsSignedToolSearchReplay(t *testing.T) {
	decode := func(items ...string) []schemas.ResponsesMessage {
		input := []schemas.ResponsesMessage{toolSearchUserTurn()}
		for _, itemJSON := range items {
			var item schemas.ResponsesMessage
			if err := schemas.Unmarshal([]byte(itemJSON), &item); err != nil {
				t.Fatal(err)
			}
			input = append(input, item)
		}
		return input
	}
	const tools = `"tools":[{"type":"function","name":"convert_currency","parameters":{"type":"object","properties":{}}}]`
	input := decode(
		`{"type":"tool_search_call","id":"ts_1","call_id":"ts_1","execution":"server","status":"completed","arguments":{"function_names":["convert_currency"]},"encrypted_content":"c2ln"}`,
		`{"type":"tool_search_output","call_id":"ts_1","execution":"server","status":"completed",`+tools+`,"encrypted_content":"c2ln"}`,
		`{"type":"function_call","call_id":"fc_1","name":"convert_currency","arguments":"{}"}`,
		`{"type":"function_call","call_id":"fc_2","name":"get_time","arguments":"{}"}`,
	)
	raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, input)
	calls, outs := wireItemsOfType(wireInput, "tool_search_call"), wireItemsOfType(wireInput, "tool_search_output")
	if len(calls) != 1 || len(outs) != 1 {
		t.Fatalf("want one call and one output, got %s", raw)
	}
	if calls[0].Get("call_id").Exists() || outs[0].Get("call_id").Exists() || strings.Contains(string(raw), "c2ln") {
		t.Errorf("hosted items carry no call_id and no signature: %s", raw)
	}
	if calls[0].Get("arguments.function_names.0").String() != "convert_currency" || outs[0].Get("tools.0.name").String() != "convert_currency" {
		t.Errorf("the search and the definitions it loaded are kept: %s", raw)
	}
	if !outs[0].Get("tools.0.defer_loading").Bool() {
		t.Errorf("OpenAI refuses a loaded tool that is not deferred: %s", raw)
	}

	fcs := wireItemsOfType(wireInput, "function_call")
	if len(fcs) != 2 || fcs[0].Get("namespace").String() != "convert_currency" || fcs[1].Get("namespace").Exists() {
		t.Errorf("a call to a loaded function names its namespace, and no other call does: %s", raw)
	}
	if input[3].ResponsesToolMessage != nil && input[3].Namespace != nil {
		t.Errorf("the caller's items are not modified")
	}

	// The pair is found by the id its items share, before a long one is shortened for OpenAI.
	long := "ts_" + strings.Repeat("x", 20) + "_ts_" + strings.Repeat("s", MaxToolCallIDLength)
	raw, _, wireInput = toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, decode(
		`{"type":"tool_search_call","call_id":"`+long+`","execution":"server","status":"completed","arguments":{"function_names":["convert_currency"]},"encrypted_content":"c2ln"}`,
		`{"type":"tool_search_output","call_id":"`+long+`","execution":"server","status":"completed",`+tools+`}`))
	if outs := wireItemsOfType(wireInput, "tool_search_output"); len(outs) != 1 || outs[0].Get("call_id").Exists() {
		t.Errorf("the output of a signed call with a long id is rebuilt too: %s", raw)
	}

	// A pair is rebuilt whole when either item is signed.
	const callItem, outputItem = `{"type":"tool_search_call","call_id":"ts_1","execution":"server","status":"completed","arguments":{"function_names":["convert_currency"]}`, `{"type":"tool_search_output","call_id":"ts_1","execution":"server","status":"completed",` + tools
	for _, pair := range [][]string{{callItem + `,"encrypted_content":"c2ln"}`, outputItem + `}`}, {callItem + `}`, outputItem + `,"encrypted_content":"c2ln"}`}} {
		raw, _, wireInput := toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, decode(append(pair, `{"type":"function_call","call_id":"fc_1","name":"convert_currency","arguments":"{}"}`)...))
		outs, fcs := wireItemsOfType(wireInput, "tool_search_output"), wireItemsOfType(wireInput, "function_call")
		if len(wireItemsOfType(wireInput, "tool_search_call")) != 1 || len(outs) != 1 || outs[0].Get("call_id").Exists() || outs[0].Get("tools.0.name").String() != "convert_currency" || fcs[0].Get("namespace").String() != "convert_currency" {
			t.Errorf("one signed item of a pair: %s", raw)
		}
	}

	const own = `{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"completed",` + tools + `}`
	raw, _, _ = toolSearchWire(t, schemas.OpenAI, "gpt-6-sol", []schemas.ResponsesTool{deferredWeatherTool()}, decode(own))
	if !strings.Contains(string(raw), own) {
		t.Errorf("an unsigned item is sent as it came: %s", raw)
	}
}

// A Gemini tool search item's signature goes only to Google. It is removed on OpenAI egress from
// the typed field and from the bytes a verbatim item is re-emitted from, for every model.
func TestToOpenAIResponsesRequest_StripsToolSearchSignature(t *testing.T) {
	for _, model := range []string{"gpt-4o", "gpt-6-sol"} {
		for _, itemJSON := range []string{
			`{"type":"tool_search_output","execution":"server","call_id":"ts_1","status":"completed","tools":[{"type":"function","name":"f"}],"encrypted_content":"c2ln"}`,
			`{"type":"tool_search_call","execution":"server","call_id":"ts_1","status":"completed","arguments":{"query":"x"},"encrypted_content":"c2ln"}`,
		} {
			var item schemas.ResponsesMessage
			if err := schemas.Unmarshal([]byte(itemJSON), &item); err != nil {
				t.Fatal(err)
			}
			input := []schemas.ResponsesMessage{toolSearchUserTurn(), item}
			raw, _, _ := toolSearchWire(t, schemas.OpenAI, model, []schemas.ResponsesTool{deferredWeatherTool()}, input)
			if strings.Contains(string(raw), "c2ln") {
				t.Errorf("%s: the signature reached OpenAI: %s", model, raw)
			}
			kept, err := schemas.Marshal(input[1])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(kept), "c2ln") {
				t.Errorf("the caller's item lost its signature: %s", kept)
			}
		}
	}
}

func TestClaudeHistoryLongMessageID(t *testing.T) {
	long := "msg_" + strings.Repeat("a", 61) + "_item_0"
	short := "msg_" + strings.Repeat("b", 60)
	role := schemas.ResponsesInputMessageRoleAssistant
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-5", Input: []schemas.ResponsesMessage{
		{ID: &long, Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Earlier answer")}},
		{ID: &short, Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Another answer")}},
	}}
	out := ToOpenAIResponsesRequest(nil, req)
	raw, err := schemas.MarshalSorted(out)
	require.NoError(t, err)
	require.NotContains(t, string(raw), long)
	require.Contains(t, string(raw), short)
	require.Contains(t, string(raw), "Earlier answer")
	require.Equal(t, long, *req.Input[0].ID)
}

// BenchmarkOpenAIResponsesInputMarshal measures the input marshal, which strips Gemini-only block
// fields, on a message and a tool output without them and with video_metadata.
func BenchmarkOpenAIResponsesInputMarshal(b *testing.B) {
	build := func(vm *schemas.VideoMetadata) OpenAIResponsesRequestInput {
		fileURL, text, callID := "https://example.com/clip.mp4", "describe", "call_1"
		file := func() schemas.ResponsesMessageContentBlock {
			return schemas.ResponsesMessageContentBlock{
				Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &fileURL},
				VideoMetadata:                         vm,
			}
		}
		return OpenAIResponsesRequestInput{OpenAIResponsesRequestInputArray: []schemas.ResponsesMessage{
			{
				Type: new(schemas.ResponsesMessageTypeMessage),
				Role: new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: &text}, file(),
				}},
			},
			{
				Type: new(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{file()}},
				},
			},
		}}
	}
	for _, c := range []struct {
		name  string
		input OpenAIResponsesRequestInput
	}{
		{"no_gemini_fields", build(nil)},
		{"video_metadata", build(&schemas.VideoMetadata{StartOffset: new("2s"), EndOffset: new("12s")})},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.input.MarshalJSON(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
