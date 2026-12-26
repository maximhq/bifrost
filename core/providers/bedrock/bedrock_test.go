package bedrock_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Native ingress is covered by the HTTP integration tests; these cover the neutral SDK types.
func TestDocumentCitationsRequestRoundTrip(t *testing.T) {
	const chunks = `[{"type":"text","text":"Budget: $4.2M."},{"type":"text","text":"Audit: 3 March."}]`
	for _, route := range []string{"responses", "chat"} {
		t.Run(route, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var req *schemas.BifrostResponsesRequest
			switch route {
			case "responses":
				req = &schemas.BifrostResponsesRequest{}
				require.NoError(t, json.Unmarshal([]byte(`{"provider":"bedrock","model":"global.anthropic.claude-haiku-5-5","input":[{"role":"user","content":[{"type":"input_file","filename":"pack","file_content":`+chunks+`,"citations":{"enabled":true}},{"type":"input_text","text":"Cite the budget."}]}]}`), req))
			default:
				file := `{"type":"file","file":{"filename":"pack","file_content":` + chunks + `},"citations":{"enabled":true}}`
				var in schemas.BifrostChatRequest
				require.NoError(t, json.Unmarshal([]byte(`{"provider":"bedrock","model":"global.anthropic.claude-haiku-5-5","input":[{"role":"user","content":[`+file+`,{"type":"text","text":"Cite the budget."}]}]}`), &in))
				in.Params = &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(128), Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("none")}}
				out, err := bedrock.ToBedrockChatCompletionRequest(ctx, &in)
				require.NoError(t, err)
				wire, err := providerUtils.MarshalSorted(out)
				require.NoError(t, err)
				assert.True(t, gjson.GetBytes(wire, "messages.0.content.0.document.citations.enabled").Bool(), "%s", wire)
				assert.Equal(t, "Audit: 3 March.", gjson.GetBytes(wire, "messages.0.content.0.document.source.content.1.text").Str, "%s", wire)
				req = in.ToResponsesRequest()
			}
			if req.Params == nil {
				req.Params = &schemas.ResponsesParameters{}
			}
			req.Params.Reasoning = &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")}
			req.Params.MaxOutputTokens = schemas.Ptr(128)
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			wire, err := providerUtils.MarshalSorted(out)
			require.NoError(t, err)
			doc := gjson.GetBytes(wire, "messages.0.content.0.document")
			assert.True(t, doc.Get("citations.enabled").Bool(), "%s", wire)
			assert.Equal(t, "Budget: $4.2M.", doc.Get("source.content.0.text").Str, "%s", wire)
			assert.Equal(t, "Audit: 3 March.", doc.Get("source.content.1.text").Str, "%s", wire)
			assert.False(t, doc.Get("format").Exists(), "custom content must not inherit the PDF default: %s", wire)
		})
	}
}

func TestDocumentCitationsS3Ingress(t *testing.T) {
	var in bedrock.BedrockConverseRequest
	require.NoError(t, json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"document":{"format":"pdf","name":"pack","source":{"s3Location":{"uri":"s3://bucket/key.pdf"}}}}]}]}`), &in))
	in.ModelID = "us.amazon.nova-2-lite-v1:0"
	req, err := in.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	require.Equal(t, schemas.Ptr("s3://bucket/key.pdf"), req.Input[0].Content.ContentBlocks[0].FileURL)
}

func TestDocumentCitationsConfigIngressRoundTrip(t *testing.T) {
	for _, config := range []string{"", `,"citations":{}`, `,"citations":{"enabled":false}`, `,"citations":{"enabled":true}`} {
		var native bedrock.BedrockConverseRequest
		require.NoError(t, json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"document":{"format":"txt","name":"pack","source":{"text":"Budget: $4.2M."}`+config+`}},{"text":"Read the document."}]}]}`), &native))
		native.ModelID = "global.anthropic.claude-haiku-5-5"
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := native.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		citations := req.Input[0].Content.ContentBlocks[0].Citations
		if config == "" {
			require.Nil(t, citations)
			// An empty neutral config is equivalent to omission.
			req.Input[0].Content.ContentBlocks[0].Citations = &schemas.Citations{}
		} else {
			require.NotNil(t, citations)
			require.NotNil(t, citations.Enabled)
			require.Equal(t, strings.Contains(config, "true"), *citations.Enabled)
		}
		out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		wire, err := providerUtils.MarshalSorted(out)
		require.NoError(t, err)
		got := gjson.GetBytes(wire, "messages.0.content.0.document.citations")
		if config == "" {
			require.False(t, got.Exists())
		} else {
			require.True(t, got.Get("enabled").Exists(), "explicit false must not disappear")
			require.Equal(t, *citations.Enabled, got.Get("enabled").Bool())
		}
	}
}

func TestDocumentCitationsResponseRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		location, kind, start, end string
		first, last                int
	}{
		{"documentChunk", "content_block_location", "start_block_index", "end_block_index", 0, 1},
		{"documentChar", "char_location", "start_char_index", "end_char_index", 0, 14},
		{"documentPage", "page_location", "start_page_number", "end_page_number", 1, 2},
	} {
		t.Run(tc.location, func(t *testing.T) {
			citation := fmt.Sprintf(`{"title":"pack","sourceContent":[{"text":"Budget: "},{"text":"$4.2M."}],"location":{"%s":{"documentIndex":0,"start":%d,"end":%d}}}`, tc.location, tc.first, tc.last)
			var in bedrock.BedrockConverseResponse
			require.NoError(t, sonic.Unmarshal([]byte(`{"output":{"message":{"role":"assistant","content":[{"citationsContent":{"content":[{"text":"The budget is $4.2M."}],"citations":[`+citation+`]}}]}},"stopReason":"end_turn"}`), &in))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, err := in.ToBifrostResponsesResponse(ctx)
			require.NoError(t, err)
			chat, err := in.ToBifrostChatResponse(ctx, "global.anthropic.claude-haiku-5-5")
			require.NoError(t, err)
			require.NotNil(t, chat.Choices[0].Message.Content.ContentStr)
			require.Equal(t, "The budget is $4.2M.", *chat.Choices[0].Message.Content.ContentStr)
			require.NotEmpty(t, resp.Output, "generated text in citationsContent was discarded")
			block := resp.Output[0].Content.ContentBlocks[0]
			require.Equal(t, "The budget is $4.2M.", *block.Text)
			require.Len(t, block.Annotations, 1)
			assert.Equal(t, tc.kind, block.Annotations[0].Type)
			assert.Equal(t, "Budget: $4.2M.", *block.Annotations[0].Text)
			native := anthropic.ToAnthropicResponsesResponse(ctx, resp)
			wire, err := providerUtils.MarshalSorted(native)
			require.NoError(t, err)
			ann := gjson.GetBytes(wire, "content.0.citations.0")
			assert.Equal(t, tc.kind, ann.Get("type").Str, "%s", wire)
			assert.Equal(t, "pack", ann.Get("document_title").Str)
			assert.True(t, ann.Get(tc.start).Exists(), "zero index lost: %s", wire)
			assert.Equal(t, int64(tc.first), ann.Get(tc.start).Int())
			assert.Equal(t, int64(tc.last), ann.Get(tc.end).Int())
			out, err := bedrock.ToBedrockConverseResponse(resp)
			require.NoError(t, err)
			wire, err = providerUtils.MarshalSorted(out)
			require.NoError(t, err)
			nativeBlock := gjson.GetBytes(wire, "output.message.content.0.citationsContent")
			assert.Equal(t, "The budget is $4.2M.", nativeBlock.Get("content.0.text").Str, "%s", wire)
			assert.JSONEq(t, citation, nativeBlock.Get("citations.0").Raw)
		})
	}
}

func TestDocumentCitationsChatRejectsConflictingSources(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostChatRequest{Model: "global.anthropic.claude-haiku-5-5", Input: []schemas.ChatMessage{{
		Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
			Type:      schemas.ChatContentBlockTypeFile,
			File:      &schemas.ChatInputFile{FileContent: json.RawMessage(`"Budget."`), FileData: schemas.Ptr("QnVkZ2V0Lg==")},
			Citations: &schemas.Citations{Enabled: schemas.Ptr(true)},
		}}},
	}}}
	_, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	bad, ok := providerUtils.AsBifrostBadRequestError(err)
	require.True(t, ok, "got %v", err)
	require.Equal(t, 400, *bad.StatusCode)
	require.Contains(t, bad.Error.Message, "cannot be combined")
}

// An empty file_data beside file_content is no second source: it is ignored, as on the Anthropic path.
func TestDocumentCitationsEmptyFileDataIsNotAConflict(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostChatRequest{Model: "global.anthropic.claude-haiku-5-5", Input: []schemas.ChatMessage{{
		Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
			Type:      schemas.ChatContentBlockTypeFile,
			File:      &schemas.ChatInputFile{FileContent: json.RawMessage(`"Budget."`), FileData: schemas.Ptr(""), Filename: schemas.Ptr("pack")},
			Citations: &schemas.Citations{Enabled: schemas.Ptr(true)},
		}}},
	}}}
	out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)
	wire, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)
	assert.Equal(t, "Budget.", gjson.GetBytes(wire, "messages.0.content.#(document).document.source.content.0.text").Str, "%s", wire)
}

// A citationsContent block whose content carries no text adds no empty message: its citations
// annotate the preceding text, like the content-less Nova web citations.
func TestDocumentCitationsWithoutGeneratedTextAnnotatePrecedingText(t *testing.T) {
	for name, content := range map[string]string{"no text field": `[{}]`, "empty text": `[{"text":""}]`, "empty fragments": `[{"text":""},{}]`} {
		t.Run(name, func(t *testing.T) {
			var in bedrock.BedrockConverseResponse
			require.NoError(t, sonic.Unmarshal([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"The budget is $4.2M."},`+
				`{"citationsContent":{"content":`+content+`,"citations":[{"title":"pack","sourceContent":[{"text":"Budget: $4.2M."}],"location":{"documentChunk":{"documentIndex":0,"start":0,"end":1}}}]}}]}},"stopReason":"end_turn"}`), &in))
			resp, err := in.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			require.NoError(t, err)
			require.Len(t, resp.Output, 1, "no empty text message may be added")
			block := resp.Output[0].Content.ContentBlocks[0]
			require.Equal(t, "The budget is $4.2M.", *block.Text)
			require.Len(t, block.Annotations, 1)
			assert.Equal(t, "content_block_location", block.Annotations[0].Type)
		})
	}
}

// A citation-only item (a stream that closed a block holding a citation and no text) keeps its
// citations when the completed response is rendered as Converse.
func TestDocumentCitationsCitationOnlyItemRendersAsConverse(t *testing.T) {
	resp := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr(""),
			ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{{
				Type: "content_block_location", Index: schemas.Ptr(0), StartBlockIndex: schemas.Ptr(0), EndBlockIndex: schemas.Ptr(1),
				Filename: schemas.Ptr("pack"), SourceContent: []string{"Budget: $4.2M."},
			}}},
		}}},
	}}}
	out, err := bedrock.ToBedrockConverseResponse(resp)
	require.NoError(t, err)
	wire, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)
	citation := gjson.GetBytes(wire, "output.message.content.#(citationsContent).citationsContent.citations.0")
	require.True(t, citation.Exists(), "citation-only item lost its citations: %s", wire)
	assert.Equal(t, int64(1), citation.Get("location.documentChunk.end").Int())
	assert.Equal(t, "Budget: $4.2M.", citation.Get("sourceContent.0.text").Str)

	// Converting the rendered Converse response back keeps the citation, though no text precedes it.
	var back bedrock.BedrockConverseResponse
	require.NoError(t, sonic.Unmarshal(wire, &back))
	round, err := back.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	require.Len(t, round.Output, 1, "%s", wire)
	block := round.Output[0].Content.ContentBlocks[0]
	require.Len(t, block.Annotations, 1, "citation-only block lost its citation on the way back")
	assert.Equal(t, "content_block_location", block.Annotations[0].Type)
	assert.Equal(t, "", *block.Text)
}

func TestDocumentCitationsPreserveLegacyWeb(t *testing.T) {
	var in bedrock.BedrockConverseResponse
	raw := `{"output":{"message":{"role":"assistant","content":[{"text":"Answer"},{"citationsContent":{"citations":[{"location":{"web":{"url":"https://example.com","domain":"example.com"}}}]}}]}},"stopReason":"end_turn"}`
	require.NoError(t, json.Unmarshal([]byte(raw), &in))
	resp, err := in.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	require.Len(t, resp.Output[0].Content.ContentBlocks[0].Annotations, 1)
	require.Equal(t, "url_citation", resp.Output[0].Content.ContentBlocks[0].Annotations[0].Type)
	out, err := bedrock.ToBedrockConverseResponse(resp)
	require.NoError(t, err)
	wire, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)
	require.JSONEq(t, gjson.Get(raw, "output.message").Raw, gjson.GetBytes(wire, "output.message").Raw)

	state := bedrock.NewBedrockResponsesStreamState()
	start, bErr, _ := (&bedrock.BedrockStreamEvent{ContentBlockIndex: schemas.Ptr(0), Start: &bedrock.BedrockContentBlockStart{
		ToolUse: &bedrock.BedrockToolUseStart{ToolUseID: "grounding", Name: string(bedrock.BedrockSystemToolNovaGrounding)},
	}}).ToBifrostResponsesStream(0, state)
	require.Nil(t, bErr)
	events, bErr, _ := (&bedrock.BedrockStreamEvent{ContentBlockIndex: schemas.Ptr(0), Delta: &bedrock.BedrockContentBlockDelta{
		Citation: &in.Output.Message.Content[1].CitationsContent.Citations[0],
	}}).ToBifrostResponsesStream(len(start), state)
	require.Nil(t, bErr)
	require.Len(t, events, 1)
	require.Equal(t, "url_citation", events[0].Annotation.Type)
	final := bedrock.FinalizeBedrockStream(state, len(start)+len(events), &schemas.ResponsesResponseUsage{}, nil)
	output := final[len(final)-1].Response.Output
	require.Len(t, output, 1)
	sources := output[0].Action.ResponsesWebSearchToolCallAction.Sources
	require.Len(t, sources, 1)
	require.Equal(t, "https://example.com", sources[0].URL)
}

func BenchmarkOrdinaryDocumentConversion(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock, Model: "global.anthropic.claude-haiku-5-5",
		Input: []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
				ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{Filename: schemas.Ptr("pack.txt"), FileType: schemas.Ptr("text/plain"), FileData: schemas.Ptr("Budget: $4.2M.")},
			}}},
		}},
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := bedrock.ToBedrockResponsesRequest(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDocumentCitationsNativeRequest(b *testing.B) {
	var request bedrock.BedrockConverseRequest
	if err := json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"document":{"name":"pack","source":{"content":[{"text":"Budget: $4.2M."},{"text":"Audit: March."}]},"citations":{"enabled":true}}},{"text":"Cite it."}]}]}`), &request); err != nil {
		b.Fatal(err)
	}
	request.ModelID = "global.anthropic.claude-haiku-5-5"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := request.ToBifrostResponsesRequest(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func mustMarshalJSON(v interface{}) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic("mustMarshalJSON: " + err.Error())
	}
	return json.RawMessage(b)
}

// jsonEqual compares two json.RawMessage values semantically (ignoring key order).
func jsonEqual(t *testing.T, expected, actual json.RawMessage, msgAndArgs ...interface{}) {
	t.Helper()
	if expected == nil && actual == nil {
		return
	}
	var e, a interface{}
	if err := json.Unmarshal(expected, &e); err != nil {
		t.Errorf("failed to unmarshal expected JSON: %v", err)
		return
	}
	if err := json.Unmarshal(actual, &a); err != nil {
		t.Errorf("failed to unmarshal actual JSON: %v", err)
		return
	}
	assert.Equal(t, e, a, msgAndArgs...)
}

// mustMarshalToolParams marshals ToolFunctionParameters to json.RawMessage,
// matching the conversion code path for deterministic output.
func mustMarshalToolParams(params *schemas.ToolFunctionParameters) json.RawMessage {
	b, err := json.Marshal(params)
	if err != nil {
		panic("mustMarshalToolParams: " + err.Error())
	}
	return json.RawMessage(b)
}

// Common test variables
var (
	testMaxTokens = 100
	testTemp      = 0.7
	testTopP      = 0.9
	testStop      = []string{"STOP"}
	testTrace     = "enabled"
	testLatency   = "optimized"
	testProps     = *schemas.NewOrderedMapFromPairs(
		schemas.KV("location", map[string]interface{}{
			"type":        "string",
			"description": "The city name",
		}),
	)
	// testPropsFromJSON is the same as testProps but with nested values as *OrderedMap
	// (as produced by json.Unmarshal -> OrderedMap.UnmarshalJSON)
	testPropsFromJSON = *schemas.NewOrderedMapFromPairs(
		schemas.KV("location", schemas.NewOrderedMapFromPairs(
			schemas.KV("type", "string"),
			schemas.KV("description", "The city name"),
		)),
	)
)

// assertBedrockRequestEqual compares two BedrockConverseRequest objects
// but ignores the order of tools in ToolConfig
func assertBedrockRequestEqual(t *testing.T, expected, actual *bedrock.BedrockConverseRequest) {
	t.Helper()

	assert.Equal(t, expected.ModelID, actual.ModelID)
	assert.Equal(t, expected.Messages, actual.Messages)
	assert.Equal(t, expected.System, actual.System)
	assert.Equal(t, expected.InferenceConfig, actual.InferenceConfig)
	assert.Equal(t, expected.GuardrailConfig, actual.GuardrailConfig)
	assert.Equal(t, expected.AdditionalModelRequestFields, actual.AdditionalModelRequestFields)
	assert.Equal(t, expected.AdditionalModelResponseFieldPaths, actual.AdditionalModelResponseFieldPaths)
	assert.Equal(t, expected.PerformanceConfig, actual.PerformanceConfig)
	assert.Equal(t, expected.PromptVariables, actual.PromptVariables)
	assert.Equal(t, expected.RequestMetadata, actual.RequestMetadata)
	assert.Equal(t, expected.ServiceTier, actual.ServiceTier)
	assert.Equal(t, expected.Stream, actual.Stream)
	assert.Equal(t, expected.ExtraParams, actual.ExtraParams)
	assert.Equal(t, expected.Fallbacks, actual.Fallbacks)

	if expected.ToolConfig == nil {
		assert.Nil(t, actual.ToolConfig)
		return
	}

	require.NotNil(t, actual.ToolConfig)
	assert.Equal(t, expected.ToolConfig.ToolChoice, actual.ToolConfig.ToolChoice)

	expectedTools := expected.ToolConfig.Tools
	actualTools := actual.ToolConfig.Tools

	assert.Equal(t, len(expectedTools), len(actualTools), "Tool count mismatch")

	expectedToolMap := make(map[string]bedrock.BedrockTool)
	for _, tool := range expectedTools {
		if tool.ToolSpec != nil {
			expectedToolMap[tool.ToolSpec.Name] = tool
		}
	}

	actualToolMap := make(map[string]bedrock.BedrockTool)
	for _, tool := range actualTools {
		if tool.ToolSpec != nil {
			actualToolMap[tool.ToolSpec.Name] = tool
		}
	}

	for name, expectedTool := range expectedToolMap {
		actualTool, exists := actualToolMap[name]
		assert.True(t, exists, "Tool %s not found in actual tools", name)
		if exists {
			// Compare tool specs field-by-field, using JSON-semantic comparison
			// for InputSchema to handle key ordering differences from sorted marshaling
			if expectedTool.ToolSpec != nil && actualTool.ToolSpec != nil {
				assert.Equal(t, expectedTool.ToolSpec.Name, actualTool.ToolSpec.Name, "Tool %s name differs", name)
				assert.Equal(t, expectedTool.ToolSpec.Description, actualTool.ToolSpec.Description, "Tool %s description differs", name)
				jsonEqual(t, expectedTool.ToolSpec.InputSchema.JSON, actualTool.ToolSpec.InputSchema.JSON, "Tool %s input schema differs", name)
			} else {
				assert.Equal(t, expectedTool, actualTool, "Tool %s differs", name)
			}
		}
	}
}

func TestBedrock(t *testing.T) {
	t.Parallel()

	if strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")) == "" || strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")) == "" {
		t.Skip("Skipping Bedrock tests because AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	// Get Bedrock-specific configuration from environment
	s3Bucket := os.Getenv("AWS_S3_BUCKET")
	roleArn := os.Getenv("AWS_BEDROCK_ROLE_ARN")
	rerankModelARN := strings.TrimSpace(os.Getenv("AWS_BEDROCK_RERANK_MODEL_ARN"))
	// Live Nova Sonic speech session (e.g. amazon.nova-2-sonic-v1:0); skipped unless set, since
	// the model is only enabled in some regions and accounts.
	novaSonicModel := strings.TrimSpace(os.Getenv("AWS_BEDROCK_NOVA_SONIC_MODEL"))

	// Build extra params for batch and file operations
	var batchExtraParams map[string]interface{}
	var fileExtraParams map[string]interface{}

	if s3Bucket != "" {
		fileExtraParams = map[string]interface{}{
			"s3_bucket": s3Bucket,
		}
		batchExtraParams = map[string]interface{}{
			"output_s3_uri": "s3://" + s3Bucket + "/batch-output/",
		}
		if roleArn != "" {
			batchExtraParams["role_arn"] = roleArn
		}
	}

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:    schemas.Bedrock,
		ChatModel:   "claude-4.6-sonnet",
		VisionModel: "claude-4.6-sonnet",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Bedrock, Model: "claude-4-sonnet"},
			{Provider: schemas.Bedrock, Model: "claude-4.5-sonnet"},
		},
		EmbeddingModel:           "cohere.embed-v4:0",
		RerankModel:              rerankModelARN,
		RealtimeModel:            novaSonicModel,
		ReasoningModel:           "claude-4.5-sonnet",
		PromptCachingModel:       "claude-4.5-sonnet",
		ImageEditModel:           "us.stability.stable-image-inpaint-v1:0", // nova-canvas reached end of life
		ImageVariationModel:      "",                                       // nova-canvas reached end of life and no other Bedrock model supports image variations
		InterleavedThinkingModel: "claude-opus-4-5",
		CompactionModel:          "claude-4.6-sonnet", // compact_20260112 routes to InvokeModel (#6825); Sonnet 4.6 is on the AWS compaction model list
		ToolSearchModel:          "claude-4.6-sonnet", // tool_search routes to InvokeModel (#6825)
		BatchExtraParams:         batchExtraParams,
		FileExtraParams:          fileExtraParams,
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             false, // Not supported
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   false, // Bedrock doesn't support image URL
			ImageBase64:                true,
			MultipleImages:             false, // Since one of the image is URL
			FileBase64:                 true,
			FileURL:                    false, // S3 urls supported for nova models
			CompleteEnd2End:            true,
			Embedding:                  true,
			Rerank:                     rerankModelARN != "",
			ListModels:                 true,
			Reasoning:                  true,
			PromptCaching:              true,
			BatchCreate:                true,
			BatchList:                  true,
			BatchRetrieve:              true,
			BatchCancel:                true,
			BatchResults:               true,
			FileUpload:                 true,
			FileList:                   true,
			FileRetrieve:               true,
			FileDelete:                 true,
			FileContent:                true,
			FileBatchInput:             true,
			CountTokens:                true,
			ImageEdit:                  true,
			ImageVariation:             false, // no Bedrock model supports image variations since nova-canvas EOL
			StructuredOutputs:          true,
			InterleavedThinking:        true,
			EagerInputStreaming:        true, // fine-grained-tool-streaming-2025-05-14 (per B-header)
			Compaction:                 true, // InvokeModel path, see the InvokeModel section of bedrock.go
			ToolSearch:                 true, // InvokeModel path, see the InvokeModel section of bedrock.go
			Realtime:                   novaSonicModel != "",
			// ServerToolsViaOpenAIEndpoint: Bedrock does not support web_search / web_fetch /
			// code_execution server tools per Table 20, so no cases would run. Left off.
		},
	}

	t.Run("BedrockTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})

	// BedrockOpus47Tests subtree: live end-to-end repro of the user-reported
	// regression on Claude Opus 4.7. GA structured outputs (output_config.format
	// with json_schema) against Opus 4.7 on Bedrock currently fails with
	// `output_config.format: Extra inputs are not permitted` after PR #3053
	// (commit 7df13ab45) tunneled `anthropic_beta: ["structured-outputs-2025-11-13"]`
	// into additionalModelRequestFields.
	//
	// This subtree reuses the existing structured-output scenarios from
	// core/internal/llmtests (RunStructuredOutputChatTest +
	// RunStructuredOutputResponsesTest) so we exercise the SAME wire path the
	// user's snippet (`client.messages.create(... output_config={"format":...})`)
	// takes: Anthropic SDK -> /v1/messages -> ToBifrostResponsesRequest ->
	// ToBedrockResponsesRequest.
	//
	// Naming places the leaf test at
	//   TestBedrock/BedrockOpus47Tests/TestBedrockOpus47StructuredOutputRegression
	// so the Makefile's TESTCASE convention works:
	//   make test-core PROVIDER=bedrock TESTCASE=TestBedrockOpus47StructuredOutputRegression
	//
	// Skipped unless BEDROCK_OPUS_47_MODEL_ID is set to the exact Bedrock model
	// id (or alias) for Claude Opus 4.7. We don't default this because per
	// Anthropic's docs
	// (cite: https://platform.claude.com/docs/en/docs/build-with-claude/structured-outputs)
	// "Claude Opus 4.7 ... [is] available through Claude in Amazon Bedrock
	// (the Messages-API Bedrock endpoint)" - i.e. not Converse - and the exact
	// inference-profile id depends on the caller's Bedrock entitlements.
	t.Run("BedrockOpus47Tests", func(t *testing.T) {
		t.Run("TestBedrockOpus47StructuredOutputRegression", func(t *testing.T) {
			modelID := strings.TrimSpace(os.Getenv("BEDROCK_OPUS_47_MODEL_ID"))
			if modelID == "" {
				t.Skip("Skipping Bedrock Opus 4.7 repro because BEDROCK_OPUS_47_MODEL_ID is not set (e.g. 'anthropic.claude-opus-4-7' or the inference-profile id you have entitlements for)")
			}
			t.Logf("Running Opus 4.7 structured-output repro against Bedrock model id: %s", modelID)

			// Mirror the user's failing Python snippet exactly:
			//   - Anthropic SDK call with system as a structured array (text block
			//     + cache_control: ephemeral)
			//   - user content as an array of text blocks
			//   - max_tokens: 4096
			//   - output_config.format with json_schema and anyOf-style nullable
			//     fields (`{"anyOf":[{"type":"string"},{"type":"null"}]}`)
			//   - NO outer `anthropic-beta` HTTP header (the SDK does not auto-set
			//     it for GA output_config; the existing llmtests scenarios DO set
			//     it, which is why those scenarios pass on Opus 4.7 even today)
			outputFormatJSON := json.RawMessage(`{
				"type": "json_schema",
				"schema": {
					"type": "object",
					"properties": {
						"isNewTopic": {"type": "boolean"},
						"title":      {"anyOf": [{"type": "string"}, {"type": "null"}]},
						"result":     {"anyOf": [{"type": "number"}, {"type": "null"}]}
					},
					"required": ["isNewTopic", "title", "result"],
					"additionalProperties": false
				}
			}`)

			anthropicReq := &anthropic.AnthropicMessageRequest{
				Model:     modelID,
				MaxTokens: 4096,
				System: &anthropic.AnthropicContent{
					ContentBlocks: []anthropic.AnthropicContentBlock{
						{
							Type:         anthropic.AnthropicContentBlockTypeText,
							Text:         schemas.Ptr("You are an AI assistant. Analyze the user's message and respond with structured JSON."),
							CacheControl: &schemas.CacheControl{Type: "ephemeral"},
						},
					},
				},
				Messages: []anthropic.AnthropicMessage{
					{
						Role: anthropic.AnthropicMessageRoleUser,
						Content: anthropic.AnthropicContent{
							ContentBlocks: []anthropic.AnthropicContentBlock{
								{
									Type: anthropic.AnthropicContentBlockTypeText,
									Text: schemas.Ptr("Hello, what's the result of 678*132?"),
								},
							},
						},
					},
				},
				OutputConfig: &anthropic.AnthropicOutputConfig{
					Format: outputFormatJSON,
				},
			}

			// Convert via the SAME entry point the HTTP integration uses
			// (transports/bifrost-http/integrations/anthropic.go RequestConverter
			// at lines 92-100 calls anthropicReq.ToBifrostResponsesRequest(ctx)).
			reqCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
			bifrostReq := anthropicReq.ToBifrostResponsesRequest(reqCtx)
			require.NotNil(t, bifrostReq, "ToBifrostResponsesRequest returned nil")
			bifrostReq.Provider = schemas.Bedrock
			bifrostReq.Model = modelID

			// Send. NO BifrostContextKeyExtraHeaders — this is the key delta
			// from llmtests.RunStructuredOutputResponsesTest (which sets
			// `anthropic-beta: structured-outputs-2025-11-13` outer header
			// at structured_outputs.go:411-418, masking the regression).
			resp, bifrostErr := client.ResponsesRequest(reqCtx, bifrostReq)

			if bifrostErr != nil {
				// Repro hit. Surface the full error for the user to confirm
				// it matches the reported "output_config.format: Extra inputs
				// are not permitted" Bedrock validator response.
				t.Fatalf("Bedrock Opus 4.7 structured-output request failed (this is the regression repro): %s", llmtests.GetErrorMessage(bifrostErr))
			}
			require.NotNil(t, resp, "expected non-nil response when error is nil")
			t.Logf("Bedrock Opus 4.7 structured-output request SUCCEEDED. Response id=%v", resp.ID)
		})
	})
}

// TestBifrostToBedrockRequestConversion tests the conversion from Bifrost request to Bedrock request
func TestBifrostToBedrockRequestConversion(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if model == "claude-3-sonnet" {
			return &schemas.ModelCapabilities{ServiceTiers: []string{"priority"}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	maxTokens := testMaxTokens
	temp := testTemp
	topP := testTopP
	stop := testStop
	trace := testTrace
	latency := testLatency
	serviceTier := schemas.BifrostServiceTierPriority
	props := testProps

	tests := []struct {
		name     string
		input    *schemas.BifrostChatRequest
		expected *bedrock.BedrockConverseRequest
		wantErr  bool
	}{
		{
			name: "BasicTextMessage",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello, world!"),
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello, world!"),
							},
						},
					},
				},
			},
		},
		{
			name: "SystemMessage",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleSystem,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("System message 1"),
						},
					},
					{
						Role: schemas.ChatMessageRoleSystem,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("System message 2"),
						},
					},
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello!"),
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				System: []bedrock.BedrockSystemMessage{
					{
						Text: schemas.Ptr("System message 1"),
					},
					{
						Text: schemas.Ptr("System message 2"),
					},
				},
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
			},
		},
		{
			name: "InferenceParameters",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello!"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: &maxTokens,
					Temperature:         &temp,
					TopP:                &topP,
					Stop:                stop,
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{
					MaxTokens:     &maxTokens,
					Temperature:   &temp,
					TopP:          &topP,
					StopSequences: stop,
				},
			},
		},
		{
			name: "ServiceTierProvided",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello!"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ServiceTier: &serviceTier,
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{},
				ServiceTier: &bedrock.BedrockServiceTier{
					Type: bedrock.BedrockServiceTierTypePriority,
				},
			},
		},
		{
			name: "ServiceTierNotProvided",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello!"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Temperature: &temp,
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{
					Temperature: &temp,
				},
			},
		},
		{
			name: "Tools",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("What's the weather?"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "get_weather",
								Description: schemas.Ptr("Get weather information"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("location", map[string]interface{}{
											"type":        "string",
											"description": "The city name",
										}),
									),
									Required: []string{"location"},
								},
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("What's the weather?"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{},
				ToolConfig: &bedrock.BedrockToolConfig{
					Tools: []bedrock.BedrockTool{
						{
							ToolSpec: &bedrock.BedrockToolSpec{
								Name:        "get_weather",
								Description: schemas.Ptr("Get weather information"),
								InputSchema: bedrock.BedrockToolInputSchema{
									JSON: mustMarshalToolParams(&schemas.ToolFunctionParameters{
										Type:       "object",
										Properties: &props,
										Required:   []string{"location"},
									}),
								},
							},
						},
					},
				},
			},
		},
		{
			name: "AllExtraParams",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello!"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ExtraParams: map[string]interface{}{
						"guardrailConfig": map[string]interface{}{
							"guardrailIdentifier": "test-guardrail",
							"guardrailVersion":    "1",
							"trace":               trace,
						},
						"performanceConfig": map[string]interface{}{
							"latency": "optimized",
						},
						"promptVariables": map[string]interface{}{
							"username": map[string]interface{}{
								"text": "John",
							},
						},
						"requestMetadata": map[string]string{
							"user": "test-user",
						},
						"additionalModelRequestFieldPaths": map[string]interface{}{
							"customField": "customValue",
						},
						"additionalModelResponseFieldPaths": []interface{}{"field1", "field2"},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{},
				GuardrailConfig: &bedrock.BedrockGuardrailConfig{
					GuardrailIdentifier: "test-guardrail",
					GuardrailVersion:    "1",
					Trace:               &trace,
				},
				PerformanceConfig: &bedrock.BedrockPerformanceConfig{
					Latency: &latency,
				},
				PromptVariables: map[string]bedrock.BedrockPromptVariable{
					"username": {
						Text: schemas.Ptr("John"),
					},
				},
				RequestMetadata: map[string]string{
					"user": "test-user",
				},
				AdditionalModelRequestFields: schemas.NewOrderedMapFromPairs(
					schemas.KV("customField", "customValue"),
				),
				AdditionalModelResponseFieldPaths: []string{"field1", "field2"},
			},
		},
		{
			name: "ParallelToolCalls",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Invoke all tools in parallel that are available to you"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("I'll invoke both available tools in parallel for you."),
						},
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									Index: 0,
									Type:  schemas.Ptr("function"),
									ID:    schemas.Ptr("tooluse_Yl388l8ES0G_3TQtDcKq_g"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("hello"),
										Arguments: "{}",
									},
								},
								{
									Index: 1,
									Type:  schemas.Ptr("function"),
									ID:    schemas.Ptr("tooluse_eARDw2iqRXak8uyRC2KxXw"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("world"),
										Arguments: "{}",
									},
								},
							},
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello"),
						},
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("tooluse_Yl388l8ES0G_3TQtDcKq_g"),
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("World"),
						},
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("tooluse_eARDw2iqRXak8uyRC2KxXw"),
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Invoke all tools in parallel that are available to you"),
							},
						},
					},
					{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("I'll invoke both available tools in parallel for you."),
							},
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "tooluse_Yl388l8ES0G_3TQtDcKq_g",
									Name:      "hello",
									Input:     json.RawMessage("{}"),
								},
							},
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "tooluse_eARDw2iqRXak8uyRC2KxXw",
									Name:      "world",
									Input:     json.RawMessage("{}"),
								},
							},
						},
					},
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "tooluse_Yl388l8ES0G_3TQtDcKq_g",
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("Hello"),
										},
									},
									Status: schemas.Ptr("success"),
								},
							},
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "tooluse_eARDw2iqRXak8uyRC2KxXw",
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("World"),
										},
									},
									Status: schemas.Ptr("success"),
								},
							},
						},
					},
				},
				ToolConfig: &bedrock.BedrockToolConfig{
					Tools: []bedrock.BedrockTool{
						{
							ToolSpec: &bedrock.BedrockToolSpec{
								Name:        "hello",
								Description: schemas.Ptr("Tool extracted from conversation history"),
								InputSchema: bedrock.BedrockToolInputSchema{
									JSON: mustMarshalJSON(map[string]interface{}{
										"type":       "object",
										"properties": map[string]interface{}{},
									}),
								},
							},
						},
						{
							ToolSpec: &bedrock.BedrockToolSpec{
								Name:        "world",
								Description: schemas.Ptr("Tool extracted from conversation history"),
								InputSchema: bedrock.BedrockToolInputSchema{
									JSON: mustMarshalJSON(map[string]interface{}{
										"type":       "object",
										"properties": map[string]interface{}{},
									}),
								},
							},
						},
					},
				},
			},
		},
		{
			name:    "NilRequest",
			input:   nil,
			wantErr: true,
		},
		{
			name: "EmptyMessages",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID:  "claude-3-sonnet",
				Messages: nil,
			},
		},
		{
			name: "ArrayToolMessage",
			input: &schemas.BifrostChatRequest{
				Model: "claude-3-sonnet",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("What's the weather like in New York?"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("I'll invoke get_weather tool to know the weather in New York."),
						},
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									Index: 0,
									Type:  schemas.Ptr("function"),
									ID:    schemas.Ptr("tooluse_Yl388l8ES0G_3TQtDcKq_g"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("get_weather"),
										Arguments: `{"location":"New York"}`,
									},
								},
							},
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr(`[{"period":"now","weather":"sunny"},{"period":"next_1_hour","weather":"cloudy"}]`),
						},
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("tooluse_Yl388l8ES0G_3TQtDcKq_g"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "get_weather",
								Description: schemas.Ptr("Get weather information"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("location", map[string]interface{}{
											"type":        "string",
											"description": "The city name",
										}),
									),
									Required: []string{"location"},
								},
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseRequest{
				ModelID: "claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("What's the weather like in New York?"),
							},
						},
					},
					{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("I'll invoke get_weather tool to know the weather in New York."),
							},
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "tooluse_Yl388l8ES0G_3TQtDcKq_g",
									Name:      "get_weather",
									Input:     json.RawMessage(`{"location":"New York"}`),
								},
							},
						},
					},
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "tooluse_Yl388l8ES0G_3TQtDcKq_g",
									Content: []bedrock.BedrockContentBlock{
										{
											JSON: mustMarshalJSON(map[string]any{
												"results": []any{
													any(map[string]any{"period": "now", "weather": "sunny"}),
													any(map[string]any{"period": "next_1_hour", "weather": "cloudy"}),
												},
											}),
										},
									},
									Status: schemas.Ptr("success"),
								},
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{},
				ToolConfig: &bedrock.BedrockToolConfig{
					Tools: []bedrock.BedrockTool{
						{
							ToolSpec: &bedrock.BedrockToolSpec{
								Name:        "get_weather",
								Description: schemas.Ptr("Get weather information"),
								InputSchema: bedrock.BedrockToolInputSchema{
									JSON: mustMarshalToolParams(&schemas.ToolFunctionParameters{
										Type:       "object",
										Properties: &props,
										Required:   []string{"location"},
									}),
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			actual, err := bedrock.ToBedrockChatCompletionRequest(ctx, tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, actual)
				if tt.input == nil {
					assert.Contains(t, err.Error(), "nil")
				}
			} else {
				require.NoError(t, err)
				if tt.expected.InferenceConfig == nil {
					tt.expected.InferenceConfig = &bedrock.BedrockInferenceConfig{}
				}
				if tt.expected.InferenceConfig.MaxTokens == nil {
					tt.expected.InferenceConfig.MaxTokens = schemas.Ptr(4096)
				}
				assertBedrockRequestEqual(t, tt.expected, actual)
			}
		})
	}
}

// TestBedrockToBifrostRequestConversion tests the conversion from Bedrock request to Bifrost request
func TestBedrockToBifrostRequestConversion(t *testing.T) {
	maxTokens := testMaxTokens
	temp := testTemp
	topP := testTopP
	trace := testTrace
	latency := testLatency
	props := testProps
	_ = props // used in input construction

	// Build expected params via JSON round-trip so keyOrder and nested OrderedMap match
	expectedParamsJSON := mustMarshalJSON(map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"location": map[string]interface{}{
				"type":        "string",
				"description": "The city name",
			},
		},
		"required": []string{"location"},
	})
	var expectedParams schemas.ToolFunctionParameters
	_ = json.Unmarshal(expectedParamsJSON, &expectedParams)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	tests := []struct {
		name     string
		input    *bedrock.BedrockConverseRequest
		expected *schemas.BifrostResponsesRequest
		wantErr  bool
	}{
		{
			name: "BasicTextMessage",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello, world!"),
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("Hello, world!"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{},
			},
		},
		{
			name: "SystemMessage",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				System: []bedrock.BedrockSystemMessage{
					{
						Text: schemas.Ptr("You are a helpful assistant."),
					},
				},
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("You are a helpful assistant."),
								},
							},
						},
					},
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{},
			},
		},
		{
			name: "InferenceParameters",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{
					MaxTokens:   &maxTokens,
					Temperature: &temp,
					TopP:        &topP,
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					MaxOutputTokens: &maxTokens,
					Temperature:     &temp,
					TopP:            &topP,
				},
			},
		},
		{
			name: "InferenceParametersWithStopSequences",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				InferenceConfig: &bedrock.BedrockInferenceConfig{
					MaxTokens:     &maxTokens,
					Temperature:   &temp,
					TopP:          &topP,
					StopSequences: testStop,
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					MaxOutputTokens: &maxTokens,
					Temperature:     &temp,
					TopP:            &topP,
					ExtraParams: map[string]interface{}{
						"stop": testStop,
					},
				},
			},
		},
		{
			name: "Tools",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("What's the weather?"),
							},
						},
					},
				},
				ToolConfig: &bedrock.BedrockToolConfig{
					Tools: []bedrock.BedrockTool{
						{
							ToolSpec: &bedrock.BedrockToolSpec{
								Name:        "get_weather",
								Description: schemas.Ptr("Get weather information"),
								InputSchema: bedrock.BedrockToolInputSchema{
									JSON: mustMarshalJSON(map[string]interface{}{
										"type": "object",
										"properties": map[string]interface{}{
											"location": map[string]interface{}{
												"type":        "string",
												"description": "The city name",
											},
										},
										"required": []string{"location"},
									}),
								},
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("What's the weather?"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type:        schemas.ResponsesToolTypeFunction,
							Name:        schemas.Ptr("get_weather"),
							Description: schemas.Ptr("Get weather information"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &expectedParams,
							},
						},
					},
				},
			},
		},
		{
			name: "AllExtraParams",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				GuardrailConfig: &bedrock.BedrockGuardrailConfig{
					GuardrailIdentifier: "test-guardrail",
					GuardrailVersion:    "1",
					Trace:               &trace,
				},
				PerformanceConfig: &bedrock.BedrockPerformanceConfig{
					Latency: &latency,
				},
				PromptVariables: map[string]bedrock.BedrockPromptVariable{
					"username": {
						Text: schemas.Ptr("John"),
					},
				},
				RequestMetadata: map[string]string{
					"user": "test-user",
				},
				AdditionalModelRequestFields: schemas.NewOrderedMapFromPairs(
					schemas.KV("customField", "customValue"),
				),
				AdditionalModelResponseFieldPaths: []string{"field1", "field2"},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					ExtraParams: map[string]interface{}{
						"guardrailConfig": map[string]interface{}{
							"guardrailIdentifier": "test-guardrail",
							"guardrailVersion":    "1",
							"trace":               trace,
						},
						"performanceConfig": map[string]interface{}{
							"latency": latency,
						},
						"promptVariables": map[string]interface{}{
							"username": map[string]interface{}{
								"text": "John",
							},
						},
						"requestMetadata": map[string]string{
							"user": "test-user",
						},
						"additionalModelRequestFieldPaths": schemas.NewOrderedMapFromPairs(
							schemas.KV("customField", "customValue"),
						),
						"additionalModelResponseFieldPaths": []string{"field1", "field2"},
					},
				},
			},
		},
		{
			name: "MessageWithToolUse",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "tool-use-123",
									Name:      "get_weather",
									Input:     json.RawMessage(`{"location":"NYC"}`),
								},
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("tool-use-123"),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{"location":"NYC"}`),
						},
					},
				},
				Params: &schemas.ResponsesParameters{},
			},
		},
		{
			name: "MessageWithToolResult",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "tool-use-123",
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("The weather in NYC is sunny, 72°F"),
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("tool-use-123"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr("The weather in NYC is sunny, 72°F"),
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{},
			},
		},
		{
			name: "MessageWithBothToolUseAndToolResult",
			input: &bedrock.BedrockConverseRequest{
				ModelID: "bedrock/claude-3-sonnet",
				Messages: []bedrock.BedrockMessage{
					{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "tool-use-456",
									Name:      "calculate",
									Input:     json.RawMessage(`{"expression":"2+2"}`),
								},
							},
						},
					},
					{
						Role: bedrock.BedrockMessageRoleUser,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "tool-use-456",
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("4"),
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "claude-3-sonnet",
				Input: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("tool-use-456"),
							Name:      schemas.Ptr("calculate"),
							Arguments: schemas.Ptr(`{"expression":"2+2"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("tool-use-456"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr("4"),
							},
						},
					},
				},
				Params: &schemas.ResponsesParameters{},
			},
		},
		{
			name:    "NilRequest",
			input:   nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var actual *schemas.BifrostResponsesRequest
			var err error
			if tt.input == nil {
				var bedrockReq *bedrock.BedrockConverseRequest
				actual, err = bedrockReq.ToBifrostResponsesRequest(ctx)
			} else {
				actual, err = tt.input.ToBifrostResponsesRequest(ctx)
			}
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, actual)
				if tt.input == nil {
					assert.Contains(t, err.Error(), "nil")
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, actual)
			}
		})
	}
}

// TestBifrostToBedrockResponseConversion tests the conversion from Bifrost Responses response to Bedrock response
func TestBifrostToBedrockResponseConversion(t *testing.T) {
	inputTokens := 10
	outputTokens := 20
	totalTokens := 30
	latency := int64(100)
	callID := "call-123"
	toolName := "get_weather"
	arguments := `{"location":"NYC"}`
	reason := "max_tokens"

	tests := []struct {
		name     string
		input    *schemas.BifrostResponsesResponse
		expected *bedrock.BedrockConverseResponse
		wantErr  bool
	}{
		{
			name: "BasicTextResponse",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello, world!"),
								},
							},
						},
					},
				},
				// IncompleteDetails is nil, so should default to "end_turn"
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn", // Default stop reason when IncompleteDetails is nil
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello, world!"),
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithUsage",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				Usage: &schemas.ResponsesResponseUsage{
					InputTokens:  inputTokens,
					OutputTokens: outputTokens,
					TotalTokens:  totalTokens,
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				Usage: &bedrock.BedrockTokenUsage{
					InputTokens:  inputTokens,
					OutputTokens: outputTokens,
					TotalTokens:  totalTokens,
				},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolUse",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &callID,
							Name:      &toolName,
							Arguments: &arguments,
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "tool_use",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: callID,
									Name:      toolName,
									Input:     json.RawMessage(`{"location":"NYC"}`),
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolUseInvalidJSON",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &callID,
							Name:      &toolName,
							Arguments: schemas.Ptr("invalid json {"),
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "tool_use",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: callID,
									Name:      toolName,
									Input:     json.RawMessage("invalid json {"), // Should fallback to raw string
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolUseNilArguments",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &callID,
							Name:      &toolName,
							Arguments: nil,
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "tool_use",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: callID,
									Name:      toolName,
									Input:     json.RawMessage("{}"), // Should default to empty map
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithMetrics",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				ExtraFields: schemas.BifrostResponseExtraFields{
					Latency: latency,
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				Usage: &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{
					LatencyMs: latency,
				},
			},
		},
		{
			name: "ResponseWithIncompleteDetails",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello!"),
								},
							},
						},
					},
				},
				IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{
					Reason: reason, // This should be used as stop reason instead of default "end_turn"
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: reason, // Should use IncompleteDetails.Reason when present
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolResultString",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call-123"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr("Tool result text"),
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "call-123",
									Status:    schemas.Ptr("success"),
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("Tool result text"),
										},
									},
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolResultJSON",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call-456"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature": 72, "location": "NYC"}`),
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "call-456",
									Status:    schemas.Ptr("success"),
									Content: []bedrock.BedrockContentBlock{
										{
											JSON: mustMarshalJSON(map[string]interface{}{
												"temperature": float64(72),
												"location":    "NYC",
											}),
										},
									},
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolResultContentBlocks",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call-789"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
									{
										Type: schemas.ResponsesOutputMessageContentTypeText,
										Text: schemas.Ptr("Result from tool"),
									},
								},
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "call-789",
									Status:    schemas.Ptr("success"),
									Content: []bedrock.BedrockContentBlock{
										{
											Text: schemas.Ptr("Result from tool"),
										},
									},
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolUseAndToolResult",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call-111"),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{"location": "NYC"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call-111"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature": 72}`),
							},
						},
					},
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: "tool_use",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: "call-111",
									Name:      "get_weather",
									Input:     json.RawMessage(`{"location":"NYC"}`),
								},
							},
							{
								ToolResult: &bedrock.BedrockToolResult{
									ToolUseID: "call-111",
									Status:    schemas.Ptr("success"),
									Content: []bedrock.BedrockContentBlock{
										{
											JSON: mustMarshalJSON(map[string]interface{}{
												"temperature": float64(72),
											}),
										},
									},
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name: "ResponseWithToolUseAndIncompleteDetails",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &callID,
							Name:      &toolName,
							Arguments: &arguments,
						},
					},
				},
				IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{
					Reason: reason, // IncompleteDetails should take priority over tool_use
				},
			},
			expected: &bedrock.BedrockConverseResponse{
				StopReason: reason, // Should use IncompleteDetails.Reason even when tool use is present
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: callID,
									Name:      toolName,
									Input:     json.RawMessage(`{"location":"NYC"}`),
								},
							},
						},
					},
				},
				Usage:   &bedrock.BedrockTokenUsage{},
				Metrics: &bedrock.BedrockConverseMetrics{},
			},
		},
		{
			name:    "NilResponse",
			input:   nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := bedrock.ToBedrockConverseResponse(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, actual)
				if tt.input == nil {
					assert.Contains(t, err.Error(), "nil")
				}
			} else {
				require.NoError(t, err)
				// Compare structure instead of exact equality since IDs may be generated
				if tt.expected != nil && actual != nil {
					assert.Equal(t, tt.expected.StopReason, actual.StopReason)
					assert.Equal(t, tt.expected.Output.Message.Role, actual.Output.Message.Role)
					assert.Equal(t, len(tt.expected.Output.Message.Content), len(actual.Output.Message.Content))
					if tt.expected.Usage != nil {
						assert.Equal(t, tt.expected.Usage.InputTokens, actual.Usage.InputTokens)
						assert.Equal(t, tt.expected.Usage.OutputTokens, actual.Usage.OutputTokens)
						assert.Equal(t, tt.expected.Usage.TotalTokens, actual.Usage.TotalTokens)
					}
					if tt.expected.Metrics != nil {
						assert.Equal(t, tt.expected.Metrics.LatencyMs, actual.Metrics.LatencyMs)
					}
				} else {
					assert.Equal(t, tt.expected, actual)
				}
			}
		})
	}
}

// TestBedrockToBifrostResponseConversion tests the conversion from Bedrock response to Bifrost Responses response
func TestBedrockToBifrostResponseConversion(t *testing.T) {
	inputTokens := 10
	outputTokens := 20
	totalTokens := 30
	toolUseID := "call-123"
	toolName := "get_weather"
	toolInput := json.RawMessage(`{"location":"NYC"}`)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	tests := []struct {
		name     string
		input    *bedrock.BedrockConverseResponse
		expected *schemas.BifrostResponsesResponse
		wantErr  bool
	}{
		{
			name: "BasicTextResponse",
			input: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello, world!"),
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello, world!"),
									ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
										Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
										LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "ResponseWithUsage",
			input: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Text: schemas.Ptr("Hello!"),
							},
						},
					},
				},
				Usage: &bedrock.BedrockTokenUsage{
					InputTokens:  inputTokens,
					OutputTokens: outputTokens,
					TotalTokens:  totalTokens,
				},
			},
			expected: &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Hello!"),
									ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
										Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
										LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
									},
								},
							},
						},
					},
				},
				Usage: &schemas.ResponsesResponseUsage{
					InputTokens:  inputTokens,
					OutputTokens: outputTokens,
					TotalTokens:  totalTokens,
				},
			},
		},
		{
			name: "ResponseWithToolUse",
			input: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								ToolUse: &bedrock.BedrockToolUse{
									ToolUseID: toolUseID,
									Name:      toolName,
									Input:     toolInput,
								},
							},
						},
					},
				},
			},
			expected: &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{
					{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &toolUseID,
							Name:      &toolName,
							Arguments: schemas.Ptr(string(toolInput)),
						},
					},
				},
			},
		},
		{
			name:    "NilResponse",
			input:   nil,
			wantErr: true,
		},
		{
			name: "EmptyOutput",
			input: &bedrock.BedrockConverseResponse{
				StopReason: "end_turn",
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role:    bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{},
					},
				},
			},
			expected: &schemas.BifrostResponsesResponse{
				Output: nil, // Empty content blocks result in nil output
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var actual *schemas.BifrostResponsesResponse
			var err error
			if tt.input == nil {
				var bedrockResp *bedrock.BedrockConverseResponse
				actual, err = bedrockResp.ToBifrostResponsesResponse(ctx)
			} else {
				actual, err = tt.input.ToBifrostResponsesResponse(ctx)
			}
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, actual)
				if tt.input == nil {
					assert.Contains(t, err.Error(), "nil")
				}
			} else {
				require.NoError(t, err)
				// Note: CreatedAt and IDs are set at runtime, so compare structure instead
				if actual != nil {
					assert.Greater(t, actual.CreatedAt, 0)
					actual.CreatedAt = tt.expected.CreatedAt

					// For output messages, IDs are generated, so we need to compare by value not identity
					if len(actual.Output) > 0 && len(tt.expected.Output) > 0 {
						assert.Equal(t, len(tt.expected.Output), len(actual.Output))
						for i := range actual.Output {
							assert.Equal(t, tt.expected.Output[i].Type, actual.Output[i].Type)
							assert.Equal(t, tt.expected.Output[i].Role, actual.Output[i].Role)
							assert.Equal(t, tt.expected.Output[i].Status, actual.Output[i].Status)
							if tt.expected.Output[i].ResponsesToolMessage != nil {
								assert.NotNil(t, actual.Output[i].ResponsesToolMessage)
								require.NotNil(t, actual.Output[i].ResponsesToolMessage.Name)
								require.NotNil(t, actual.Output[i].ResponsesToolMessage.CallID)
								require.NotNil(t, actual.Output[i].ResponsesToolMessage.Arguments)
								assert.Equal(t, *tt.expected.Output[i].ResponsesToolMessage.Name, *actual.Output[i].ResponsesToolMessage.Name)
								assert.Equal(t, *tt.expected.Output[i].ResponsesToolMessage.CallID, *actual.Output[i].ResponsesToolMessage.CallID)
								assert.Equal(t, *tt.expected.Output[i].ResponsesToolMessage.Arguments, *actual.Output[i].ResponsesToolMessage.Arguments)
							}
							if tt.expected.Output[i].Content != nil {
								assert.Equal(t, tt.expected.Output[i].Content, actual.Output[i].Content)
							}
						}
					}

					// Compare usage if present
					if tt.expected.Usage != nil {
						assert.NotNil(t, actual.Usage)
						assert.Equal(t, tt.expected.Usage.InputTokens, actual.Usage.InputTokens)
						assert.Equal(t, tt.expected.Usage.OutputTokens, actual.Usage.OutputTokens)
						assert.Equal(t, tt.expected.Usage.TotalTokens, actual.Usage.TotalTokens)
					}
				}
			}
		})
	}
}

func TestToBedrockResponsesRequest_AdditionalFields(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{
				"additionalModelRequestFieldPaths": map[string]interface{}{
					"top_k": 200,
				},
				"additionalModelResponseFieldPaths": []string{
					"/amazon-bedrock-invocationMetrics/inputTokenCount",
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	// Convert OrderedMap to map[string]interface{} for comparison
	expectedFields := map[string]interface{}{"top_k": 200}
	actualFields := bedrockReq.AdditionalModelRequestFields.ToMap()
	assert.Equal(t, expectedFields, actualFields)
	assert.Equal(t, []string{"/amazon-bedrock-invocationMetrics/inputTokenCount"}, bedrockReq.AdditionalModelResponseFieldPaths)
}

func TestToBedrockResponsesRequest_AdditionalFields_InterfaceSlice(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{
				"additionalModelResponseFieldPaths": []interface{}{
					"/amazon-bedrock-invocationMetrics/inputTokenCount",
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	assert.Equal(t, []string{"/amazon-bedrock-invocationMetrics/inputTokenCount"}, bedrockReq.AdditionalModelResponseFieldPaths)
}

// TestToBedrockResponsesRequest_GuardrailConfig verifies that guardrailConfig in ExtraParams
// is extracted into BedrockConverseRequest.GuardrailConfig (Responses path fix).
func TestToBedrockResponsesRequest_GuardrailConfig(t *testing.T) {
	trace := testTrace
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{
				"guardrailConfig": map[string]interface{}{
					"guardrailIdentifier": "test-guardrail-id",
					"guardrailVersion":    "DRAFT",
					"trace":               trace,
				},
			},
		},
	}

	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	require.NotNil(t, bedrockReq.GuardrailConfig, "GuardrailConfig must be set from ExtraParams")
	assert.Equal(t, "test-guardrail-id", bedrockReq.GuardrailConfig.GuardrailIdentifier)
	assert.Equal(t, "DRAFT", bedrockReq.GuardrailConfig.GuardrailVersion)
	require.NotNil(t, bedrockReq.GuardrailConfig.Trace)
	assert.Equal(t, trace, *bedrockReq.GuardrailConfig.Trace)
	// guardrailConfig must be removed from ExtraParams so it is not double-sent
	assert.Nil(t, bedrockReq.ExtraParams)
}

// TestToBedrockResponsesRequest_InstructionsLeadSystemInput: top-level instructions and
// system/developer input both reach system, instructions first (OpenAI places instructions
// ahead of input). Previously instructions were dropped whenever the input carried system content.
func TestToBedrockResponsesRequest_InstructionsLeadSystemInput(t *testing.T) {
	user := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
	}
	developer := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("DEVELOPER_MUST_SURVIVE")},
	}

	tests := []struct {
		name         string
		instructions *string
		input        []schemas.ResponsesMessage
		want         []string
	}{
		{"instructions and developer input both reach system, instructions first", schemas.Ptr("BASE_MUST_SURVIVE"), []schemas.ResponsesMessage{developer, user}, []string{"BASE_MUST_SURVIVE", "DEVELOPER_MUST_SURVIVE"}},
		{"instructions alone", schemas.Ptr("BASE_MUST_SURVIVE"), []schemas.ResponsesMessage{user}, []string{"BASE_MUST_SURVIVE"}},
		{"developer input alone", nil, []schemas.ResponsesMessage{developer, user}, []string{"DEVELOPER_MUST_SURVIVE"}},
		{"empty instructions add nothing", schemas.Ptr(""), []schemas.ResponsesMessage{developer, user}, []string{"DEVELOPER_MUST_SURVIVE"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Model:  "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
				Input:  tc.input,
				Params: &schemas.ResponsesParameters{Instructions: tc.instructions},
			})
			require.NoError(t, err)

			var got []string
			for _, sys := range bedrockReq.System {
				require.NotNil(t, sys.Text, "unexpected non-text system block: %+v", sys)
				got = append(got, *sys.Text)
			}
			assert.Equal(t, tc.want, got)
			require.Len(t, bedrockReq.Messages, 1)
			assert.Equal(t, bedrock.BedrockMessageRoleUser, bedrockReq.Messages[0].Role)
		})
	}
}

// TestBedrockToBifrostResponse_TraceStoredInProviderExtraFields verifies that
// ToBifrostResponsesResponse carries guardrail trace in ProviderExtraFields.
func TestBedrockToBifrostResponse_TraceStoredInProviderExtraFields(t *testing.T) {
	action := "BLOCKED"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	input := &bedrock.BedrockConverseResponse{
		StopReason: "guardrail_intervened",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role:    bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{},
			},
		},
		Trace: &bedrock.BedrockConverseTrace{
			Guardrail: &bedrock.BedrockGuardrailTrace{
				Action: &action,
			},
		},
	}

	bifrostResp, err := input.ToBifrostResponsesResponse(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostResp)

	require.NotNil(t, bifrostResp.ProviderExtraFields, "ProviderExtraFields must be set when trace is present")
	traceData, ok := bifrostResp.ProviderExtraFields["trace"]
	require.True(t, ok, "trace key must exist in ProviderExtraFields")
	trace, ok := traceData.(*bedrock.BedrockConverseTrace)
	require.True(t, ok, "trace must be *BedrockConverseTrace")
	require.NotNil(t, trace.Guardrail)
	assert.Equal(t, action, *trace.Guardrail.Action)
}

// TestBifrostToBedrockResponse_TraceRestoredFromProviderExtraFields verifies that
// ToBedrockConverseResponse restores trace from ProviderExtraFields (round-trip).
func TestBifrostToBedrockResponse_TraceRestoredFromProviderExtraFields(t *testing.T) {
	outputMsg := []schemas.ResponsesMessage{
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("blocked")},
				},
			},
		},
	}

	t.Run("TypedPointer", func(t *testing.T) {
		action := "BLOCKED"
		input := &schemas.BifrostResponsesResponse{
			Output: outputMsg,
			ProviderExtraFields: map[string]interface{}{
				"trace": &bedrock.BedrockConverseTrace{
					Guardrail: &bedrock.BedrockGuardrailTrace{Action: &action},
				},
			},
		}
		resp, err := bedrock.ToBedrockConverseResponse(input)
		require.NoError(t, err)
		require.NotNil(t, resp.Trace, "Trace must be restored from typed pointer")
		require.NotNil(t, resp.Trace.Guardrail)
		assert.Equal(t, action, *resp.Trace.Guardrail.Action)
	})

	t.Run("JSONDecodedMap", func(t *testing.T) {
		// Simulates ProviderExtraFields["trace"] after a JSON round-trip (e.g. async
		// job retrieval), where sonic.Unmarshal produces map[string]interface{}.
		input := &schemas.BifrostResponsesResponse{
			Output: outputMsg,
			ProviderExtraFields: map[string]interface{}{
				"trace": map[string]interface{}{
					"guardrail": map[string]interface{}{
						"action": "INTERVENED",
					},
				},
			},
		}
		resp, err := bedrock.ToBedrockConverseResponse(input)
		require.NoError(t, err)
		require.NotNil(t, resp.Trace, "Trace must be restored from JSON-decoded map")
		require.NotNil(t, resp.Trace.Guardrail)
		require.NotNil(t, resp.Trace.Guardrail.Action)
		assert.Equal(t, "INTERVENED", *resp.Trace.Guardrail.Action)
	})
}

// TestFinalizeBedrockStream_WithTrace verifies that a guardrail trace captured mid-stream
// is included in the response.completed event's ProviderExtraFields.
func TestFinalizeBedrockStream_WithTrace(t *testing.T) {
	action := "BLOCKED"
	trace := &bedrock.BedrockConverseTrace{
		Guardrail: &bedrock.BedrockGuardrailTrace{
			Action: &action,
		},
	}

	state := bedrock.NewBedrockResponsesStreamState()
	usage := &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 10, TotalTokens: 15}

	finalResponses := bedrock.FinalizeBedrockStream(state, 0, usage, trace)
	require.NotEmpty(t, finalResponses)

	// The last event must be response.completed
	completed := finalResponses[len(finalResponses)-1]
	require.Equal(t, schemas.ResponsesStreamResponseTypeCompleted, completed.Type)
	require.NotNil(t, completed.Response)
	require.NotNil(t, completed.Response.ProviderExtraFields, "ProviderExtraFields must be set when trace is present")

	traceData, ok := completed.Response.ProviderExtraFields["trace"]
	require.True(t, ok)
	restoredTrace, ok := traceData.(*bedrock.BedrockConverseTrace)
	require.True(t, ok)
	require.NotNil(t, restoredTrace.Guardrail)
	assert.Equal(t, action, *restoredTrace.Guardrail.Action)
}

// TestGuardrailConfigRequestRoundTrip verifies the full guardrailConfig request round-trip:
//
//	BedrockConverseRequest.GuardrailConfig
//	  → ToBifrostResponsesRequest  (stored as ExtraParams["guardrailConfig"])
//	  → ToBedrockResponsesRequest  (extracted back to BedrockConverseRequest.GuardrailConfig)
//
// This is the regression path for the bug where guardrailConfig was silently
// dropped by ToBedrockResponsesRequest.
func TestGuardrailConfigRequestRoundTrip(t *testing.T) {
	trace := testTrace
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	original := &bedrock.BedrockConverseRequest{
		ModelID: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Messages: []bedrock.BedrockMessage{
			{
				Role:    bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Hello")}},
			},
		},
		GuardrailConfig: &bedrock.BedrockGuardrailConfig{
			GuardrailIdentifier: "test-guardrail-id",
			GuardrailVersion:    "DRAFT",
			Trace:               &trace,
		},
	}

	// Step 1: BedrockConverseRequest → BifrostResponsesRequest
	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq.Params)
	require.NotNil(t, bifrostReq.Params.ExtraParams)
	_, hasGuardrail := bifrostReq.Params.ExtraParams["guardrailConfig"]
	require.True(t, hasGuardrail, "guardrailConfig must be present in ExtraParams after ToBifrostResponsesRequest")

	// Step 2: BifrostResponsesRequest → BedrockConverseRequest
	result, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result.GuardrailConfig, "GuardrailConfig must survive the round-trip through Bifrost")
	assert.Equal(t, original.GuardrailConfig.GuardrailIdentifier, result.GuardrailConfig.GuardrailIdentifier)
	assert.Equal(t, original.GuardrailConfig.GuardrailVersion, result.GuardrailConfig.GuardrailVersion)
	require.NotNil(t, result.GuardrailConfig.Trace)
	assert.Equal(t, trace, *result.GuardrailConfig.Trace)
	// guardrailConfig must be removed from ExtraParams after extraction
	assert.Nil(t, result.ExtraParams, "ExtraParams should be nil after all keys are extracted")
}

// TestContentFilterMapsToIncomplete verifies that a Bedrock content-filter /
// guardrail stop reason (which returns no output message and zero usage) is
// surfaced as Responses status "incomplete" with incomplete_details.reason
// "content_filter", instead of being normalized to a successful empty "completed"
// result that downstream agents cannot distinguish from a genuine empty turn.
func TestContentFilterMapsToIncomplete(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	cases := []struct {
		name             string
		bedrockStop      string
		expectStopReason string
	}{
		{"content_filtered", "content_filtered", "content_filter"},
		{"guardrail_intervened", "guardrail_intervened", "guardrail_intervened"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := &bedrock.BedrockConverseResponse{
				StopReason: tc.bedrockStop,
			}

			bifrostResp, err := original.ToBifrostResponsesResponse(ctx)
			require.NoError(t, err)
			require.NotNil(t, bifrostResp.Status, "status must be set, not left to default to completed")
			assert.Equal(t, schemas.ResponsesResponseStatusIncomplete, *bifrostResp.Status)
			require.NotNil(t, bifrostResp.IncompleteDetails)
			assert.Equal(t, schemas.ResponsesResponseIncompleteReasonContentFilter, bifrostResp.IncompleteDetails.Reason)
			require.NotNil(t, bifrostResp.StopReason)
			assert.Equal(t, tc.expectStopReason, *bifrostResp.StopReason)
		})
	}
}

// TestGuardrailTraceResponseRoundTrip verifies the full trace response round-trip:
//
//	BedrockConverseResponse.Trace
//	  → ToBifrostResponsesResponse  (stored in ProviderExtraFields["trace"])
//	  → ToBedrockConverseResponse   (restored to BedrockConverseResponse.Trace)
//
// This is the regression path for the bug where response.Trace was dropped
// by ToBifrostResponsesResponse, making it invisible to callers.
func TestGuardrailTraceResponseRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("ConversePath_ActionReason", func(t *testing.T) {
		// Converse (non-streaming) returns actionReason, not action
		actionReason := "Guardrail blocked."
		original := &bedrock.BedrockConverseResponse{
			StopReason: "guardrail_intervened",
			Output: &bedrock.BedrockConverseOutput{
				Message: &bedrock.BedrockMessage{
					Role:    bedrock.BedrockMessageRoleAssistant,
					Content: []bedrock.BedrockContentBlock{},
				},
			},
			Trace: &bedrock.BedrockConverseTrace{
				Guardrail: &bedrock.BedrockGuardrailTrace{
					ActionReason: &actionReason,
				},
			},
		}

		bifrostResp, err := original.ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		require.NotNil(t, bifrostResp.ProviderExtraFields)
		_, hasTrace := bifrostResp.ProviderExtraFields["trace"]
		require.True(t, hasTrace)

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		require.NotNil(t, result.Trace, "Trace must survive round-trip")
		require.NotNil(t, result.Trace.Guardrail)
		require.NotNil(t, result.Trace.Guardrail.ActionReason)
		assert.Equal(t, actionReason, *result.Trace.Guardrail.ActionReason)
	})

	t.Run("StreamPath_Action", func(t *testing.T) {
		// ConverseStream returns action (enum), not actionReason
		action := "INTERVENED"
		original := &bedrock.BedrockConverseResponse{
			StopReason: "guardrail_intervened",
			Output: &bedrock.BedrockConverseOutput{
				Message: &bedrock.BedrockMessage{
					Role:    bedrock.BedrockMessageRoleAssistant,
					Content: []bedrock.BedrockContentBlock{},
				},
			},
			Trace: &bedrock.BedrockConverseTrace{
				Guardrail: &bedrock.BedrockGuardrailTrace{
					Action: &action,
				},
			},
		}

		bifrostResp, err := original.ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		require.NotNil(t, bifrostResp.ProviderExtraFields)

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		require.NotNil(t, result.Trace)
		require.NotNil(t, result.Trace.Guardrail)
		require.NotNil(t, result.Trace.Guardrail.Action)
		assert.Equal(t, action, *result.Trace.Guardrail.Action)
	})

	t.Run("JSONDecodedMap", func(t *testing.T) {
		// Simulates the async-job-retrieval path where ProviderExtraFields["trace"]
		// has been JSON-decoded into map[string]interface{} instead of *BedrockConverseTrace.
		// extractBedrockTrace must fall back to the sonic marshal/unmarshal path.
		bifrostResp := &schemas.BifrostResponsesResponse{
			ProviderExtraFields: map[string]interface{}{
				"trace": map[string]interface{}{
					"guardrail": map[string]interface{}{
						"action": "INTERVENED",
					},
				},
			},
		}

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		require.NotNil(t, result.Trace, "Trace must be restored from JSON-decoded map")
		require.NotNil(t, result.Trace.Guardrail)
		require.NotNil(t, result.Trace.Guardrail.Action)
		assert.Equal(t, "INTERVENED", *result.Trace.Guardrail.Action)
	})
}

// converseStopSequenceResponse is the Converse body Bedrock returns when Claude stops on a
// caller stop sequence and the request asked for additionalModelResponseFieldPaths ["/stop_sequence"].
func converseStopSequenceResponse(stopReason string, fields json.RawMessage) *bedrock.BedrockConverseResponse {
	return &bedrock.BedrockConverseResponse{
		StopReason: stopReason,
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role:    bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("one, two, ")}},
			},
		},
		Usage:                         &bedrock.BedrockTokenUsage{InputTokens: 20, OutputTokens: 6, TotalTokens: 26},
		Metrics:                       &bedrock.BedrockConverseMetrics{LatencyMs: 100},
		AdditionalModelResponseFields: fields,
	}
}

// TestConverseResponseStopSequenceRoundTrip pins that the /bedrock/model/{model}/converse
// egress returns the native stopReason and additionalModelResponseFields Bedrock sent:
// stop_sequence folds into Bifrost's "stop", which maps back to end_turn unless the native
// reason is kept, and additionalModelResponseFields had no slot in the Bifrost response.
func TestConverseResponseStopSequenceRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("BedrockUpstream_StopSequenceAndFields", func(t *testing.T) {
		fields := json.RawMessage(`{"stop_sequence":"three"}`)
		bifrostResp, err := converseStopSequenceResponse("stop_sequence", fields).ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		require.NotNil(t, bifrostResp.StopReason)
		assert.Equal(t, "stop", *bifrostResp.StopReason)
		require.NotNil(t, bifrostResp.StopSequence, "the matched sequence reported in additionalModelResponseFields must reach StopSequence")
		assert.Equal(t, "three", *bifrostResp.StopSequence)

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		assert.Equal(t, "stop_sequence", result.StopReason)
		assert.JSONEq(t, `{"stop_sequence":"three"}`, string(result.AdditionalModelResponseFields))
	})

	t.Run("ChatCompletions_StopSequenceOnChoice", func(t *testing.T) {
		chatResp, err := converseStopSequenceResponse("stop_sequence", json.RawMessage(`{"stop_sequence":"three"}`)).ToBifrostChatResponse(ctx, "anthropic.claude-haiku-4-5")
		require.NoError(t, err)
		require.Len(t, chatResp.Choices, 1)
		choice := chatResp.Choices[0]
		require.NotNil(t, choice.FinishReason)
		assert.Equal(t, "stop", *choice.FinishReason)
		require.NotNil(t, choice.StopSequence, "/v1/chat/completions must report the matched sequence like /v1/responses does")
		assert.Equal(t, "three", *choice.StopSequence)
		require.NotNil(t, choice.ChatNonStreamResponseChoice)
		require.NotNil(t, choice.StopString, "deprecated stop mirrors stop_sequence")
		assert.Equal(t, "three", *choice.StopString)

		endTurn, err := converseStopSequenceResponse("end_turn", json.RawMessage(`{"stop_sequence":"three"}`)).ToBifrostChatResponse(ctx, "anthropic.claude-haiku-4-5")
		require.NoError(t, err)
		assert.Nil(t, endTurn.Choices[0].StopSequence, "a natural end reports no matched sequence")
	})

	t.Run("BedrockUpstream_StopSequenceWithoutFields", func(t *testing.T) {
		bifrostResp, err := converseStopSequenceResponse("stop_sequence", nil).ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		assert.Nil(t, bifrostResp.StopSequence, "no matched sequence is invented when Bedrock did not report one")

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		assert.Equal(t, "stop_sequence", result.StopReason)
		assert.Empty(t, result.AdditionalModelResponseFields)
	})

	t.Run("BedrockUpstream_JSONDecodedProviderExtraFields", func(t *testing.T) {
		bifrostResp, err := converseStopSequenceResponse("stop_sequence", json.RawMessage(`{"stop_sequence":"three"}`)).ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		raw, err := json.Marshal(bifrostResp)
		require.NoError(t, err)
		var decoded schemas.BifrostResponsesResponse
		require.NoError(t, json.Unmarshal(raw, &decoded))

		result, err := bedrock.ToBedrockConverseResponse(&decoded)
		require.NoError(t, err)
		assert.Equal(t, "stop_sequence", result.StopReason)
		assert.JSONEq(t, `{"stop_sequence":"three"}`, string(result.AdditionalModelResponseFields))
	})

	t.Run("BedrockUpstream_EndTurnKeepsProviderExtraFieldsNil", func(t *testing.T) {
		bifrostResp, err := converseStopSequenceResponse("end_turn", nil).ToBifrostResponsesResponse(ctx)
		require.NoError(t, err)
		assert.Nil(t, bifrostResp.ProviderExtraFields, "a round-trippable stop reason adds nothing to the response")

		result, err := bedrock.ToBedrockConverseResponse(bifrostResp)
		require.NoError(t, err)
		assert.Equal(t, "end_turn", result.StopReason)
	})

	t.Run("AnthropicUpstream_StopSequence", func(t *testing.T) {
		// The Anthropic converter reports a stop-sequence finish as StopReason "stop" plus StopSequence.
		result, err := bedrock.ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
			StopReason:   schemas.Ptr("stop"),
			StopSequence: schemas.Ptr("three"),
		})
		require.NoError(t, err)
		assert.Equal(t, "stop_sequence", result.StopReason)
	})

	t.Run("OpenAIStyleStop_StaysEndTurn", func(t *testing.T) {
		result, err := bedrock.ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{StopReason: schemas.Ptr("stop")})
		require.NoError(t, err)
		assert.Equal(t, "end_turn", result.StopReason)
	})
}

// BenchmarkConverseResponseRoundTripEndTurn measures the common Converse round trip
// (upstream body -> Bifrost -> /bedrock converse egress) with a plain end_turn finish.
func BenchmarkConverseResponseRoundTripEndTurn(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	upstream := converseStopSequenceResponse("end_turn", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bifrostResp, err := upstream.ToBifrostResponsesResponse(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := bedrock.ToBedrockConverseResponse(bifrostResp); err != nil {
			b.Fatal(err)
		}
	}
}

func TestToBedrockResponsesRequest_AnthropicTextFormatUsesOutputConfig(t *testing.T) {
	schemaObj := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(
			schemas.KV("topic", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
			)),
		)),
		schemas.KV("required", []string{"topic"}),
	)

	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Params: &schemas.ResponsesParameters{
			Text: &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_schema",
					Name: schemas.Ptr("classification"),
					JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
						Schema: &schemas.JSONSchemaOrBool{SchemaMap: schemaObj},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	// PR #3184 moved Anthropic structured output off native output_config.format
	// (rejected by Opus 4.7) onto the synthetic bf_so_* tool path used by all
	// Bedrock models. The test now asserts the synthetic tool reached
	// toolConfig.tools.
	require.NotNil(t, bedrockReq.ToolConfig, "expected toolConfig for structured output")
	foundSyntheticTool := false
	for _, tool := range bedrockReq.ToolConfig.Tools {
		if tool.ToolSpec != nil && strings.HasPrefix(tool.ToolSpec.Name, "bf_so_") {
			foundSyntheticTool = true
			break
		}
	}
	require.True(t, foundSyntheticTool, "expected synthetic bf_so_* tool for structured output")
}

func TestToBedrockResponsesRequest_NonAnthropicTextFormatStillUsesToolConversion(t *testing.T) {
	schemaObj := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(
			schemas.KV("topic", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
			)),
		)),
		schemas.KV("required", []string{"topic"}),
	)

	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/amazon.nova-pro-v1:0",
		Params: &schemas.ResponsesParameters{
			Text: &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_schema",
					Name: schemas.Ptr("classification"),
					JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
						Schema: &schemas.JSONSchemaOrBool{SchemaMap: schemaObj},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	if bedrockReq.AdditionalModelRequestFields != nil {
		_, hasOutputConfig := bedrockReq.AdditionalModelRequestFields.Get("output_config")
		assert.False(t, hasOutputConfig, "expected no output_config for non-anthropic responses structured output")
	}

	require.NotNil(t, bedrockReq.ToolConfig, "expected tool_config for non-anthropic responses structured output")
	require.NotEmpty(t, bedrockReq.ToolConfig.Tools, "expected synthetic structured output tool to be added")
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice, "expected structured output tool choice to be forced")
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice.Tool, "expected structured output tool choice to target the synthetic tool")
	assert.Contains(t, bedrockReq.ToolConfig.ToolChoice.Tool.Name, "bf_so_", "expected forced tool choice to target the synthetic structured output tool")
}

func TestToBedrockResponsesRequest_NonAnthropicTextFormatPreservedWithUserTools(t *testing.T) {
	schemaObj := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(
			schemas.KV("topic", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
			)),
		)),
		schemas.KV("required", []string{"topic"}),
	)

	toolParams := schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("city", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
			)),
		),
	}

	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/amazon.nova-pro-v1:0",
		Params: &schemas.ResponsesParameters{
			Text: &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_schema",
					Name: schemas.Ptr("classification"),
					JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
						Schema: &schemas.JSONSchemaOrBool{SchemaMap: schemaObj},
					},
				},
			},
			Tools: []schemas.ResponsesTool{
				{
					Type:        schemas.ResponsesToolTypeFunction,
					Name:        schemas.Ptr("get_weather"),
					Description: schemas.Ptr("Get weather information"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &toolParams,
					},
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("get_weather"),
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)
	require.NotNil(t, bedrockReq.ToolConfig, "expected tool_config to be initialized")
	require.Len(t, bedrockReq.ToolConfig.Tools, 2, "expected synthetic structured output tool plus user tool")
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice, "expected structured output tool choice to be forced")
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice.Tool, "expected structured output tool choice to target the synthetic tool")
	assert.Equal(t, "bf_so_classification", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
	assert.Equal(t, "bf_so_classification", bedrockReq.ToolConfig.Tools[0].ToolSpec.Name)
	assert.Equal(t, "get_weather", bedrockReq.ToolConfig.Tools[1].ToolSpec.Name)
}

// TestToBedrockResponsesRequest_DropsMCPToolKeepsFunction is the regression
// guard for issue #3795: a /v1/responses request to Bedrock carrying a
// Bifrost-hosted `mcp` server tool alongside function tools must no longer fail
// conversion ("tool type 'mcp' is not supported by provider 'bedrock'"). The
// unsupported mcp tool is silently dropped; function tools survive; and the
// inbound request's tool slice is never mutated.
func TestToBedrockResponsesRequest_DropsMCPToolKeepsFunction(t *testing.T) {
	toolParams := schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("city", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
			)),
		),
	}

	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/eu.anthropic.claude-sonnet-4-6",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type:        schemas.ResponsesToolTypeFunction,
					Name:        schemas.Ptr("get_weather"),
					Description: schemas.Ptr("Get weather information"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &toolParams,
					},
				},
				{
					// Bifrost-hosted MCP server tool — server_url points back at
					// Bifrost itself; Bedrock's Converse API can't consume it.
					Type: schemas.ResponsesToolTypeMCP,
					ResponsesToolMCP: &schemas.ResponsesToolMCP{
						ServerLabel: "mongodb",
						ServerURL:   schemas.Ptr("https://bifrost.example.com/mcp/mongodb"),
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err, "mcp tool must be dropped, not error the conversion (issue #3795)")
	require.NotNil(t, bedrockReq)
	require.NotNil(t, bedrockReq.ToolConfig, "function tool must still produce a tool_config")
	require.Len(t, bedrockReq.ToolConfig.Tools, 1, "only the function tool should reach Bedrock; mcp dropped")
	assert.Equal(t, "get_weather", bedrockReq.ToolConfig.Tools[0].ToolSpec.Name)

	// The inbound request must not be mutated by the filtering.
	require.Len(t, req.Params.Tools, 2, "inbound Params.Tools must be left untouched")
	assert.Equal(t, schemas.ResponsesToolTypeMCP, req.Params.Tools[1].Type)
}

// TestToBedrockResponsesRequest_AllToolsDroppedNoToolConfig verifies that when
// every tool is provider-unsupported (e.g. a lone mcp tool), conversion still
// succeeds and simply emits no tool_config.
func TestToBedrockResponsesRequest_AllToolsDroppedNoToolConfig(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Model: "bedrock/eu.anthropic.claude-sonnet-4-6",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeMCP, ResponsesToolMCP: &schemas.ResponsesToolMCP{ServerLabel: "mongodb"}},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)
	assert.Nil(t, bedrockReq.ToolConfig, "no supported tools means no tool_config")
}

// TestToolResultJSONParsingResponsesAPI tests that tool results are correctly parsed and wrapped based on JSON type
// Tests only Responses API.
func TestToolResultJSONParsingResponsesAPI(t *testing.T) {
	tests := []struct {
		name                string
		toolResultContent   string
		expectedContentType string // "text" or "json"
		expectedJSON        json.RawMessage
		expectedText        *string
	}{
		{
			name:                "PlainTextResult",
			toolResultContent:   "Hello there! This is plain text, not JSON.",
			expectedContentType: "text",
			expectedText:        schemas.Ptr("Hello there! This is plain text, not JSON."),
		},
		{
			name:                "InvalidJSONResult",
			toolResultContent:   "{invalid json syntax",
			expectedContentType: "text",
			expectedText:        schemas.Ptr("{invalid json syntax"),
		},
		{
			name:                "JSONObjectResult",
			toolResultContent:   `{"location":"NYC","temperature":72}`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"location": "NYC", "temperature": float64(72)}),
		},
		{
			name:                "JSONArrayResult",
			toolResultContent:   `[{"period":"now","weather":"sunny"},{"period":"next_1_hour","weather":"cloudy"}]`,
			expectedContentType: "json",
			expectedJSON: mustMarshalJSON(map[string]any{
				"results": []any{
					map[string]any{"period": "now", "weather": "sunny"},
					map[string]any{"period": "next_1_hour", "weather": "cloudy"},
				},
			}),
		},
		{
			name:                "JSONPrimitiveNumberResult",
			toolResultContent:   `42`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"value": float64(42)}),
		},
		{
			name:                "JSONPrimitiveStringResult",
			toolResultContent:   `"hello world"`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"value": "hello world"}),
		},
		{
			name:                "JSONPrimitiveBooleanResult",
			toolResultContent:   `true`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"value": true}),
		},
		{
			name:                "JSONPrimitiveNullResult",
			toolResultContent:   `null`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"value": nil}),
		},
		{
			name:                "EmptyJSONObjectResult",
			toolResultContent:   `{}`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{}),
		},
		{
			name:                "EmptyJSONArrayResult",
			toolResultContent:   `[]`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"results": []any{}}),
		},
		// Converse rejects a json document containing an empty-string object key with
		// "The format of the value at ...toolResult.content.N.json is invalid" (verified
		// live against us.anthropic.claude-haiku-4-5). Cursor's list_directory results
		// carry such keys for extensionless files, so these payloads must fall back to a
		// text block holding the original JSON string.
		{
			name:                "EmptyKeyObjectFallsBackToText",
			toolResultContent:   `{"success":{"fullSubtreeExtensionCounts":{"":2,".md":1},"numFiles":3}}`,
			expectedContentType: "text",
			expectedText:        schemas.Ptr(`{"success":{"fullSubtreeExtensionCounts":{"":2,".md":1},"numFiles":3}}`),
		},
		{
			name:                "EmptyKeyInsideArrayFallsBackToText",
			toolResultContent:   `[{"path":"/repo","counts":{"":1}}]`,
			expectedContentType: "text",
			expectedText:        schemas.Ptr(`[{"path":"/repo","counts":{"":1}}]`),
		},
		{
			// An empty string as a VALUE is fine; only empty keys are rejected.
			name:                "EmptyStringValueStaysJSON",
			toolResultContent:   `{"a":""}`,
			expectedContentType: "json",
			expectedJSON:        mustMarshalJSON(map[string]any{"a": ""}),
		},
		{
			// Empty string value followed by an empty key: the detector must not
			// confuse a value in key position with a key.
			name:                "EmptyValueThenEmptyKeyFallsBackToText",
			toolResultContent:   `{"a":"","":1}`,
			expectedContentType: "text",
			expectedText:        schemas.Ptr(`{"a":"","":1}`),
		},
		{
			// Empty key appearing after a nested container in the same object: the
			// detector must keep checking sibling keys after descending.
			name:                "EmptyKeyAfterNestedContainerFallsBackToText",
			toolResultContent:   `{"a":{"b":[1,2]},"":2}`,
			expectedContentType: "text",
			expectedText:        schemas.Ptr(`{"a":{"b":[1,2]},"":2}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a Responses API message with function call output (tool result)
			input := []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("tooluse_test_123"),
						Output: &schemas.ResponsesToolMessageOutputStruct{
							ResponsesToolCallOutputStr: schemas.Ptr(tt.toolResultContent),
						},
					},
				},
			}

			messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, false)
			require.NoError(t, err)
			require.Len(t, messages, 1)

			// The tool result should be in a user message
			toolResultMsg := messages[0]
			assert.Equal(t, bedrock.BedrockMessageRoleUser, toolResultMsg.Role)
			require.Len(t, toolResultMsg.Content, 1)

			toolResult := toolResultMsg.Content[0].ToolResult
			require.NotNil(t, toolResult)
			assert.Equal(t, "tooluse_test_123", toolResult.ToolUseID)
			require.Len(t, toolResult.Content, 1)

			resultContent := toolResult.Content[0]
			if tt.expectedContentType == "text" {
				assert.NotNil(t, resultContent.Text, "Expected text content")
				assert.Nil(t, resultContent.JSON, "Expected no JSON content")
				assert.Equal(t, tt.expectedText, resultContent.Text)
			} else {
				assert.Nil(t, resultContent.Text, "Expected no text content")
				assert.Equal(t, tt.expectedJSON, resultContent.JSON)
			}
		})
	}
}

// TestConvertBifrostResponsesMessageContentBlocksToBedrockContentBlocks_EmptyBlocks tests that
// empty ContentBlocks are not created when required fields are missing, preventing the Bedrock API error:
// "ContentBlock object at messages.1.content.0 must set one of the following keys: text, image, toolUse, toolResult, document, video, cachePoint, reasoningContent, citationsContent, searchResult."
func TestConvertBifrostResponsesMessageContentBlocksToBedrockContentBlocks_EmptyBlocks(t *testing.T) {
	tests := []struct {
		name           string
		input          *schemas.BifrostResponsesResponse
		expectedBlocks int // Expected number of ContentBlocks in the output
		expectError    bool
		description    string
	}{
		{
			name: "ImageBlockWithNilImageURL_ShouldNotCreateEmptyBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeImage,
									ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
										ImageURL: nil, // Missing ImageURL - should not create empty block
									},
								},
							},
						},
					},
				},
			},
			expectedBlocks: 0,
			description:    "Image block with nil ImageURL should not create an empty ContentBlock",
		},
		{
			name: "ImageBlockWithNilImageBlock_ShouldNotCreateEmptyBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
									ResponsesInputMessageContentBlockImage: nil, // Missing image block - should not create empty block
								},
							},
						},
					},
				},
			},
			expectedBlocks: 0,
			description:    "Image block with nil ResponsesInputMessageContentBlockImage should not create an empty ContentBlock",
		},
		{
			name: "ReasoningBlockWithNilText_ShouldNotCreateEmptyBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeReasoning,
									Text: nil, // Missing Text - should not create empty block
								},
							},
						},
					},
				},
			},
			expectedBlocks: 0,
			description:    "Reasoning block with nil Text should not create an empty ContentBlock",
		},
		{
			name: "FileBlockWithNilFileData_ShouldReturnError",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeFile,
									ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
										FileData: nil, // Missing FileData - should not create empty block
										Filename: schemas.Ptr("test.pdf"),
										FileType: schemas.Ptr("application/pdf"),
									},
								},
							},
						},
					},
				},
			},
			expectError: true,
			description: "File block with neither FileData nor FileURL should return an error instead of silently dropping the document",
		},
		{
			name: "FileBlockWithNilFileBlock_ShouldNotCreateEmptyBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
									ResponsesInputMessageContentBlockFile: nil, // Missing file block - should not create empty block
								},
							},
						},
					},
				},
			},
			expectedBlocks: 0,
			description:    "File block with nil ResponsesInputMessageContentBlockFile should not create an empty ContentBlock",
		},
		{
			name: "ValidTextBlock_ShouldCreateBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Valid text content"),
								},
							},
						},
					},
				},
			},
			expectedBlocks: 1,
			description:    "Valid text block should create a ContentBlock",
		},
		{
			name: "ValidReasoningBlock_ShouldCreateBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeReasoning,
									Text: schemas.Ptr("Valid reasoning content"),
								},
							},
						},
					},
				},
			},
			expectedBlocks: 1,
			description:    "Valid reasoning block should create a ContentBlock",
		},
		{
			name: "ValidFileBlock_ShouldCreateBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeFile,
									ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
										FileData: schemas.Ptr("dGVzdCBmaWxlIGRhdGE="), // base64 encoded "test file data"
										Filename: schemas.Ptr("test.pdf"),
										FileType: schemas.Ptr("application/pdf"),
									},
								},
							},
						},
					},
				},
			},
			// Converse rejects a message carrying a document block with no
			// accompanying text block ("If you include a ContentBlock with a
			// document field in the array, you must also include a ContentBlock
			// with a text field" — API_runtime_Converse), so a document-only
			// message gets a placeholder text block injected ahead of it. See
			// bedrockDocumentPlaceholderText and document_placeholder_test.go.
			expectedBlocks: 2,
			description:    "Valid file block should create a document ContentBlock plus the required placeholder text block",
		},
		{
			name: "MixedValidAndSourceLessFileBlocks_ShouldReturnError",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Valid text"),
								},
								{
									Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
									ResponsesInputMessageContentBlockImage: nil, // Invalid - should be skipped
								},
								{
									Type: schemas.ResponsesOutputMessageContentTypeReasoning,
									Text: schemas.Ptr("Valid reasoning"),
								},
								{
									Type: schemas.ResponsesInputMessageContentBlockTypeFile,
									ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
										FileData: nil, // Invalid - should be skipped
									},
								},
							},
						},
					},
				},
			},
			expectError: true,
			description: "A source-less document should fail the message conversion instead of being removed from otherwise valid content",
		},
		{
			name: "CacheControlBlock_ShouldCreateCachePointBlock",
			input: &schemas.BifrostResponsesResponse{
				CreatedAt: 1234567890,
				Output: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeText,
									Text: schemas.Ptr("Text with cache control"),
									CacheControl: &schemas.CacheControl{
										Type: schemas.CacheControlTypeEphemeral,
									},
								},
							},
						},
					},
				},
			},
			expectedBlocks: 2, // Text block + CachePoint block
			description:    "ContentBlock with CacheControl should create both content and CachePoint blocks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := bedrock.ToBedrockConverseResponse(tt.input)
			if tt.expectError {
				require.Error(t, err, tt.description)
				return
			}
			require.NoError(t, err, "Conversion should not error")
			require.NotNil(t, actual, "Response should not be nil")
			require.NotNil(t, actual.Output, "Output should not be nil")
			require.NotNil(t, actual.Output.Message, "Message should not be nil")

			actualBlocks := len(actual.Output.Message.Content)
			assert.Equal(t, tt.expectedBlocks, actualBlocks, tt.description)

			// Verify that all created blocks have at least one required field set
			for i, block := range actual.Output.Message.Content {
				hasRequiredField := block.Text != nil ||
					block.Image != nil ||
					block.Document != nil ||
					block.ToolUse != nil ||
					block.ToolResult != nil ||
					block.ReasoningContent != nil ||
					block.CachePoint != nil ||
					block.JSON != nil ||
					block.GuardContent != nil

				assert.True(t, hasRequiredField,
					"ContentBlock at index %d must have at least one required field set (text, image, toolUse, toolResult, document, video, cachePoint, reasoningContent, citationsContent, searchResult)",
					i)
			}
		})
	}
}

// TestToolResultDeduplication tests that duplicate tool results are properly handled
func TestToolResultDeduplication(t *testing.T) {
	t.Run("DuplicateResultInPendingResults", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		// tool call and result
		manager.RegisterToolCall("call-123", "get_weather", `{"location":"NYC"}`, nil)
		content1 := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("First result")}}
		manager.RegisterToolResult("call-123", content1, "success", nil)

		// duplicate result with different content
		content2 := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Duplicate result")}}
		manager.RegisterToolResult("call-123", content2, "success", nil)

		// Deduplicated regardless of content. Practically same ID should not ever has diff content.
		results := manager.GetPendingResults()
		require.Len(t, results, 1)
		require.NotNil(t, results["call-123"])
		assert.Equal(t, "First result", *results["call-123"].Content[0].Text)
	})

	t.Run("DuplicateResultAfterEmission", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		// Register and emit a tool call
		manager.RegisterToolCall("call-456", "calculate", `{"x":1,"y":2}`, nil)
		callIDs := manager.EmitPendingToolCalls()
		require.Len(t, callIDs, 1)
		manager.MarkToolCallsEmitted(callIDs, 0)

		// register and emit the result
		content1 := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("3")}}
		manager.RegisterToolResult("call-456", content1, "success", nil)
		manager.MarkResultsEmitted([]string{"call-456"})

		// Register a duplicate
		content2 := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Duplicate")}}
		manager.RegisterToolResult("call-456", content2, "success", nil)

		// Not added due to it being duplicated with the emitted result
		results := manager.GetPendingResults()
		assert.Empty(t, results)
	})

	t.Run("MultipleToolCallsWithDuplicateResults", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		// Register multiple tool calls
		manager.RegisterToolCall("call-a", "tool_a", `{}`, nil)
		manager.RegisterToolCall("call-b", "tool_b", `{}`, nil)

		// Register results for both
		contentA := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Result A")}}
		contentB := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Result B")}}
		manager.RegisterToolResult("call-a", contentA, "success", nil)
		manager.RegisterToolResult("call-b", contentB, "success", nil)

		// Try to register duplicates
		contentADup := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Result A")}}
		contentBDup := []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Result B")}}
		manager.RegisterToolResult("call-a", contentADup, "success", nil)
		manager.RegisterToolResult("call-b", contentBDup, "success", nil)

		// Verify original results are preserved
		results := manager.GetPendingResults()
		require.Len(t, results, 2)
		assert.Equal(t, "Result A", *results["call-a"].Content[0].Text)
		assert.Equal(t, "Result B", *results["call-b"].Content[0].Text)
	})
}

// TestToolCallDeduplication tests that duplicate tool calls are properly handled
func TestToolCallDeduplication(t *testing.T) {
	t.Run("DuplicateToolCallIgnored", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		manager.RegisterToolCall("call-123", "get_weather", `{"location":"NYC"}`, nil)
		manager.RegisterToolCall("call-123", "get_weather", `{"location":"NYC"}`, nil)

		// Deduplicated regardless of content.
		callIDs := manager.EmitPendingToolCalls()
		require.Len(t, callIDs, 1)
		assert.Equal(t, "call-123", callIDs[0])
	})

	t.Run("MultipleDistinctToolCalls", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		// initial registration
		manager.RegisterToolCall("call-a", "tool_a", `{"x":1}`, nil)
		manager.RegisterToolCall("call-b", "tool_b", `{"y":2}`, nil)
		manager.RegisterToolCall("call-c", "tool_c", `{"z":3}`, nil)

		// duplications
		manager.RegisterToolCall("call-a", "tool_a", `{"x":1}`, nil)
		manager.RegisterToolCall("call-b", "tool_b", `{"y":2}`, nil)
		manager.RegisterToolCall("call-c", "tool_c", `{"z":3}`, nil)

		// no duplicates
		callIDs := manager.EmitPendingToolCalls()
		require.Len(t, callIDs, 3)
		assert.Contains(t, callIDs, "call-a")
		assert.Contains(t, callIDs, "call-b")
		assert.Contains(t, callIDs, "call-c")
	})

	t.Run("DuplicateToolCallAfterEmission", func(t *testing.T) {
		manager := bedrock.NewToolCallStateManager()

		// register and emit a tool call
		manager.RegisterToolCall("call-789", "calculator", `{"expr":"1+1"}`, nil)
		callIDs := manager.EmitPendingToolCalls()
		require.Len(t, callIDs, 1)
		manager.MarkToolCallsEmitted(callIDs, 0)

		// register the same tool call again after emission
		manager.RegisterToolCall("call-789", "calculator", `{"expr":"1+1"}`, nil)

		// duplicate was rejected
		newCallIDs := manager.EmitPendingToolCalls()
		assert.Empty(t, newCallIDs)
	})
}

// toolIDTurn is one assistant turn and the user turn answering it, for TestConflictingToolIDs.
type toolIDTurn struct {
	calls   [][3]string // id, name, JSON arguments
	results [][2]string // id, text
}

// toolIDRoutes renders the same history on every route that reaches the Converse request
// converter and returns the converted request.
var toolIDRoutes = map[string]func(t *testing.T, turns []toolIDTurn) (*bedrock.BedrockConverseRequest, error){
	"v1/responses": func(t *testing.T, turns []toolIDTurn) (*bedrock.BedrockConverseRequest, error) {
		input := []map[string]any{{"type": "message", "role": "user", "content": "What time is it?"}}
		for _, turn := range turns {
			for _, call := range turn.calls {
				input = append(input, map[string]any{"type": "function_call", "call_id": call[0], "name": call[1], "arguments": call[2]})
			}
			for _, result := range turn.results {
				input = append(input, map[string]any{"type": "function_call_output", "call_id": result[0], "output": result[1]})
			}
		}
		body, err := json.Marshal(map[string]any{"provider": "bedrock", "model": "us.anthropic.claude-sonnet-4-6", "input": input})
		require.NoError(t, err)
		req := &schemas.BifrostResponsesRequest{}
		require.NoError(t, json.Unmarshal(body, req))
		return bedrock.ToBedrockResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
	},
	"anthropic/v1/messages": func(t *testing.T, turns []toolIDTurn) (*bedrock.BedrockConverseRequest, error) {
		body, err := json.Marshal(map[string]any{"model": "bedrock/us.anthropic.claude-sonnet-4-6", "max_tokens": 32, "messages": toolIDAnthropicMessages(turns)})
		require.NoError(t, err)
		var in anthropic.AnthropicMessageRequest
		require.NoError(t, json.Unmarshal(body, &in))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		return bedrock.ToBedrockResponsesRequest(ctx, in.ToBifrostResponsesRequest(ctx))
	},
	"bedrock/invoke": func(t *testing.T, turns []toolIDTurn) (*bedrock.BedrockConverseRequest, error) {
		body, err := json.Marshal(map[string]any{"anthropic_version": "bedrock-2023-05-31", "max_tokens": 32, "messages": toolIDAnthropicMessages(turns)})
		require.NoError(t, err)
		var in bedrock.BedrockInvokeRequest
		require.NoError(t, json.Unmarshal(body, &in))
		native := in.ToBedrockConverseRequest()
		native.ModelID = "bedrock/us.anthropic.claude-sonnet-4-6"
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := native.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		return bedrock.ToBedrockResponsesRequest(ctx, req)
	},
	"bedrock/converse": func(t *testing.T, turns []toolIDTurn) (*bedrock.BedrockConverseRequest, error) {
		messages := []map[string]any{{"role": "user", "content": []map[string]any{{"text": "What time is it?"}}}}
		for _, turn := range turns {
			var calls, results []map[string]any
			for _, call := range turn.calls {
				calls = append(calls, map[string]any{"toolUse": map[string]any{"toolUseId": call[0], "name": call[1], "input": json.RawMessage(call[2])}})
			}
			for _, result := range turn.results {
				results = append(results, map[string]any{"toolResult": map[string]any{"toolUseId": result[0], "content": []map[string]any{{"text": result[1]}}}})
			}
			messages = append(messages, map[string]any{"role": "assistant", "content": calls}, map[string]any{"role": "user", "content": results})
		}
		body, err := json.Marshal(map[string]any{"messages": messages})
		require.NoError(t, err)
		var in bedrock.BedrockConverseRequest
		require.NoError(t, json.Unmarshal(body, &in))
		in.ModelID = "bedrock/us.anthropic.claude-sonnet-4-6"
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := in.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		return bedrock.ToBedrockResponsesRequest(ctx, req)
	},
}

func toolIDAnthropicMessages(turns []toolIDTurn) []map[string]any {
	messages := []map[string]any{{"role": "user", "content": "What time is it?"}}
	for _, turn := range turns {
		var calls, results []map[string]any
		for _, call := range turn.calls {
			calls = append(calls, map[string]any{"type": "tool_use", "id": call[0], "name": call[1], "input": json.RawMessage(call[2])})
		}
		for _, result := range turn.results {
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": result[0], "content": result[1]})
		}
		messages = append(messages, map[string]any{"role": "assistant", "content": calls}, map[string]any{"role": "user", "content": results})
	}
	return messages
}

// TestConflictingToolIDs covers #9540: a turn that repeats a tool call ID with different data was
// reduced to the first call or result and answered 200, where Bedrock answers 400. An exact repeat
// is still sent once (TestToolCallDeduplication, TestToolResultDeduplication).
func TestConflictingToolIDs(t *testing.T) {
	cases := []struct {
		name    string
		turns   []toolIDTurn
		wantErr string // substring of the 400, empty when the request must convert
	}{
		{
			name: "same call with different results is refused",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"dup1", "get_time", `{}`}, {"dup1", "get_time", `{}`}},
				results: [][2]string{{"dup1", "12:00"}, {"dup1", "12:01"}},
			}},
			wantErr: `tool result for call ID "dup1"`,
		},
		{
			name: "different arguments are refused",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"dup1", "get_time", `{"tz":"UTC"}`}, {"dup1", "get_time", `{"tz":"IST"}`}},
				results: [][2]string{{"dup1", "12:00"}},
			}},
			wantErr: `tool call ID "dup1"`,
		},
		{
			name: "different tools are refused",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"dup1", "get_time", `{}`}, {"dup1", "get_date", `{}`}},
				results: [][2]string{{"dup1", "12:00"}},
			}},
			wantErr: `tool call ID "dup1"`,
		},
		{
			// These two integers are the same float64.
			name: "arguments that differ only in a large integer are refused",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"dup1", "get_order", `{"id":9007199254740992}`}, {"dup1", "get_order", `{"id":9007199254740993}`}},
				results: [][2]string{{"dup1", "12:00"}},
			}},
			wantErr: `tool call ID "dup1"`,
		},
		{
			name: "a conflict in a later turn is refused",
			turns: []toolIDTurn{
				{calls: [][3]string{{"ok", "get_time", `{}`}}, results: [][2]string{{"ok", "12:00"}}},
				{calls: [][3]string{{"dup1", "get_time", `{}`}}, results: [][2]string{{"dup1", "12:00"}, {"dup1", "12:01"}}},
			},
			wantErr: `tool result for call ID "dup1"`,
		},
		{
			name: "an exact repeat is still sent once",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"dup1", "get_time", `{"tz":"UTC","h24":true}`}, {"dup1", "get_time", `{ "h24": true, "tz": "UTC" }`}},
				results: [][2]string{{"dup1", "12:00"}, {"dup1", "12:00"}},
			}},
		},
		{
			name: "distinct IDs are untouched",
			turns: []toolIDTurn{{
				calls:   [][3]string{{"a", "get_time", `{"tz":"UTC"}`}},
				results: [][2]string{{"a", "12:00"}},
			}},
		},
		{
			// Some models number their calls per turn, so an ID coming back later is not a conflict.
			name: "an ID reused in a later turn is not refused",
			turns: []toolIDTurn{
				{calls: [][3]string{{"call_0", "get_time", `{"tz":"UTC"}`}}, results: [][2]string{{"call_0", "12:00"}}},
				{calls: [][3]string{{"call_0", "get_time", `{"tz":"IST"}`}}, results: [][2]string{{"call_0", "17:30"}}},
			},
		},
	}
	for route, convert := range toolIDRoutes {
		for _, tc := range cases {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				req, err := convert(t, tc.turns)
				if tc.wantErr != "" {
					require.Error(t, err, "conflicting data under one tool call ID must not be dropped")
					assert.True(t, providerUtils.IsInvalidRequestError(err), "must be a caller-fault 400, got %v", err)
					assert.Contains(t, err.Error(), tc.wantErr)
					return
				}
				require.NoError(t, err)
				var toolUses, toolResults int
				for _, block := range req.Messages[1].Content {
					if block.ToolUse != nil {
						toolUses++
					}
				}
				for _, block := range req.Messages[2].Content {
					if block.ToolResult != nil {
						toolResults++
					}
				}
				assert.Equal(t, 1, toolUses)
				assert.Equal(t, 1, toolResults)
			})
		}
	}
}

// BenchmarkToolIDConflictCheck measures the request conversion of a history with 20 turns of one
// tool call each and of a history with 20 turns of four parallel calls each.
func BenchmarkToolIDConflictCheck(b *testing.B) {
	for _, parallel := range []int{1, 4} {
		b.Run(fmt.Sprintf("parallel=%d", parallel), func(b *testing.B) {
			items := []string{`{"type":"message","role":"user","content":"hi"}`}
			for turn := range 20 {
				for call := range parallel {
					items = append(items, fmt.Sprintf(`{"type":"function_call","call_id":"c%d_%d","name":"get_time","arguments":"{}"}`, turn, call))
				}
				for call := range parallel {
					items = append(items, fmt.Sprintf(`{"type":"function_call_output","call_id":"c%d_%d","output":"12:00"}`, turn, call))
				}
			}
			req := &schemas.BifrostResponsesRequest{}
			require.NoError(b, json.Unmarshal([]byte(`{"provider":"bedrock","model":"us.anthropic.claude-sonnet-4-6","input":[`+strings.Join(items, ",")+`]}`), req))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := bedrock.ToBedrockResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestConflictingToolIDsAcrossMessages covers the messages that can sit between two entries with one
// ID. User text does not end a turn's results and assistant text does not end its calls, while a
// call left without a result does not reach into the next turn.
func TestConflictingToolIDsAcrossMessages(t *testing.T) {
	const (
		userText      = `{"type":"message","role":"user","content":"and?"}`
		assistantText = `{"type":"message","role":"assistant","content":"Let me check."}`
		callUTC       = `{"type":"function_call","call_id":"dup1","name":"get_time","arguments":"{\"tz\":\"UTC\"}"}`
		callIST       = `{"type":"function_call","call_id":"dup1","name":"get_time","arguments":"{\"tz\":\"IST\"}"}`
		noon          = `{"type":"function_call_output","call_id":"dup1","output":"12:00"}`
		afterNoon     = `{"type":"function_call_output","call_id":"dup1","output":"12:01"}`
	)
	for _, tc := range []struct {
		name    string
		input   []string
		refused bool
	}{
		{"user text between two results", []string{callUTC, noon, userText, afterNoon}, true},
		{"assistant text between two calls", []string{callUTC, assistantText, callIST, noon}, true},
		{"user text between two equal results", []string{callUTC, noon, userText, noon}, false},
		{"unanswered call before the next turn", []string{callUTC, userText, callIST, noon}, false},
		{"assistant reply between two turns' results", []string{callUTC, noon, assistantText, afterNoon}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{}
			require.NoError(t, json.Unmarshal([]byte(`{"provider":"bedrock","model":"us.anthropic.claude-sonnet-4-6","input":[`+userText+","+strings.Join(tc.input, ",")+`]}`), req))
			_, err := bedrock.ToBedrockResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			if tc.refused {
				require.Error(t, err)
				assert.True(t, providerUtils.IsInvalidRequestError(err), "must be a caller-fault 400, got %v", err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestConflictingToolIDsCompareConverseStatus covers a repeat whose status is spelled differently:
// it is a conflict only when Converse would get another status.
func TestConflictingToolIDsCompareConverseStatus(t *testing.T) {
	for _, tc := range []struct {
		status  string
		refused bool
	}{{"completed", false}, {"success", false}, {"incomplete", true}, {"error", true}} {
		t.Run(tc.status, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{}
			require.NoError(t, json.Unmarshal([]byte(`{"provider":"bedrock","model":"us.anthropic.claude-sonnet-4-6","input":[
				{"type":"message","role":"user","content":"What time is it?"},
				{"type":"function_call","call_id":"dup1","name":"get_time","arguments":"{}"},
				{"type":"function_call_output","call_id":"dup1","output":"12:00"},
				{"type":"function_call_output","call_id":"dup1","output":"12:00","status":"`+tc.status+`"}
			]}`), req))
			_, err := bedrock.ToBedrockResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			if tc.refused {
				require.Error(t, err)
				assert.True(t, providerUtils.IsInvalidRequestError(err), "must be a caller-fault 400, got %v", err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestConflictingToolIDsIgnoreCacheControl covers a repeat that differs only in where the client
// put its cache breakpoint: the result is the same, so it is not a conflict.
func TestConflictingToolIDsIgnoreCacheControl(t *testing.T) {
	for _, marker := range []string{`"cache_control":{"type":"ephemeral"}`, `"prompt_cache_breakpoint":{"mode":"explicit"}`} {
		t.Run(marker, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{}
			require.NoError(t, json.Unmarshal([]byte(`{"provider":"bedrock","model":"us.anthropic.claude-sonnet-4-6","input":[
				{"type":"message","role":"user","content":"What time is it?"},
				{"type":"function_call","call_id":"dup1","name":"get_time","arguments":"{}"},
				{"type":"function_call_output","call_id":"dup1","output":[{"type":"input_text","text":"12:00"}]},
				{"type":"function_call_output","call_id":"dup1","output":[{"type":"input_text","text":"12:00",`+marker+`}]}
			]}`), req))
			_, err := bedrock.ToBedrockResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			require.NoError(t, err)
		})
	}
}

// TestAnthropicReasoningConfigUsesThinkinField verifies that Anthropic models use
// the "thinking" field (not "reasoning_config") in additionalModelRequestFields
// for the Bedrock Converse API.
func TestAnthropicReasoningConfigUsesThinkingField(t *testing.T) {
	tests := []struct {
		name                     string
		model                    string
		effort                   *string
		maxTokens                *int
		expectedFieldName        string
		expectedType             string
		expectBudgetTokens       bool
		expectNoOutputConfig     bool
		expectOutputConfigEffort string // expected effort value in output_config (empty string means no output_config expected)
	}{
		{
			name:                     "Opus4.6_AdaptiveThinking_UsesThinkingField",
			model:                    "anthropic.claude-opus-4-6-v1",
			effort:                   schemas.Ptr("high"),
			expectedFieldName:        "thinking",
			expectedType:             "adaptive",
			expectBudgetTokens:       false,
			expectNoOutputConfig:     false,
			expectOutputConfigEffort: "high",
		},
		{
			name:                 "Opus4.5_NativeEffort_UsesThinkingField",
			model:                "anthropic.claude-opus-4-5-v1",
			effort:               schemas.Ptr("high"),
			expectedFieldName:    "thinking",
			expectedType:         "enabled",
			expectBudgetTokens:   true,
			expectNoOutputConfig: true,
		},
		{
			name:                 "Sonnet3.7_OlderModel_UsesThinkingField",
			model:                "anthropic.claude-3-7-sonnet-v1",
			effort:               schemas.Ptr("medium"),
			expectedFieldName:    "thinking",
			expectedType:         "enabled",
			expectBudgetTokens:   true,
			expectNoOutputConfig: true,
		},
		{
			name:                 "Anthropic_MaxTokens_UsesThinkingField",
			model:                "anthropic.claude-3-7-sonnet-v1",
			maxTokens:            schemas.Ptr(2048),
			expectedFieldName:    "thinking",
			expectedType:         "enabled",
			expectBudgetTokens:   true,
			expectNoOutputConfig: true,
		},
		{
			name:                 "Anthropic_DisabledReasoning_UsesThinkingField",
			model:                "anthropic.claude-3-7-sonnet-v1",
			effort:               schemas.Ptr("none"),
			expectedFieldName:    "thinking",
			expectedType:         "disabled",
			expectBudgetTokens:   false,
			expectNoOutputConfig: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reasoning := &schemas.ChatReasoning{}
			if tt.effort != nil {
				reasoning.Effort = tt.effort
			}
			if tt.maxTokens != nil {
				reasoning.MaxTokens = tt.maxTokens
			}

			bifrostReq := &schemas.BifrostChatRequest{
				Model: tt.model,
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Hello"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Reasoning: reasoning,
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.AdditionalModelRequestFields)

			// Verify the correct field name is used
			thinkingConfig, hasThinking := result.AdditionalModelRequestFields.Get(tt.expectedFieldName)
			assert.True(t, hasThinking, "expected field %q in AdditionalModelRequestFields", tt.expectedFieldName)

			// Verify reasoning_config is NOT used for Anthropic models
			_, hasReasoningConfig := result.AdditionalModelRequestFields.Get("reasoning_config")
			assert.False(t, hasReasoningConfig, "reasoning_config should NOT be set for Anthropic models")

			// Verify output_config handling
			if tt.expectNoOutputConfig {
				_, hasOutputConfig := result.AdditionalModelRequestFields.Get("output_config")
				assert.False(t, hasOutputConfig, "output_config should NOT be set for this model")
			} else if tt.expectOutputConfigEffort != "" {
				// Opus 4.6+ should have output_config.effort set
				outputConfig, hasOutputConfig := result.AdditionalModelRequestFields.Get("output_config")
				assert.True(t, hasOutputConfig, "output_config should be set for Opus 4.6+")
				if outputConfigMap, ok := outputConfig.(map[string]any); ok {
					effortStr, _ := outputConfigMap["effort"].(string)
					assert.Equal(t, tt.expectOutputConfigEffort, effortStr, "output_config.effort should match expected value")
				}
			}

			// Verify the type
			if configMap, ok := thinkingConfig.(map[string]any); ok {
				typeStr, _ := configMap["type"].(string)
				assert.Equal(t, tt.expectedType, typeStr)

				if tt.expectBudgetTokens {
					_, hasBudget := configMap["budget_tokens"]
					assert.True(t, hasBudget, "expected budget_tokens in thinking config")
				}
			} else if configMap, ok := thinkingConfig.(map[string]string); ok {
				assert.Equal(t, tt.expectedType, configMap["type"])
			}
		})
	}
}

func TestAnthropicOrderedOutputConfigRoundTripsReasoning(t *testing.T) {
	request := &bedrock.BedrockConverseRequest{
		ModelID: "anthropic.claude-opus-4-6-v1",
		Messages: []bedrock.BedrockMessage{
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{
						Text: schemas.Ptr("Hello"),
					},
				},
			},
		},
		AdditionalModelRequestFields: schemas.NewOrderedMapFromPairs(
			schemas.KV("thinking", map[string]any{
				"type":          "adaptive",
				"budget_tokens": 2048,
			}),
			schemas.KV("output_config", schemas.NewOrderedMapFromPairs(
				schemas.KV("effort", "medium"),
			)),
		),
		ExtraParams: map[string]any{
			"reasoning_summary": "auto",
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := request.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Params)
	require.NotNil(t, result.Params.Reasoning)
	require.NotNil(t, result.Params.Reasoning.Effort)
	assert.Equal(t, "medium", *result.Params.Reasoning.Effort)
	require.NotNil(t, result.Params.Reasoning.MaxTokens)
	assert.Equal(t, 2048, *result.Params.Reasoning.MaxTokens)
	require.NotNil(t, result.Params.Reasoning.Summary)
	assert.Equal(t, "auto", *result.Params.Reasoning.Summary)
}

func TestAnthropicOutputConfigFormatStillFallsBackToBudgetTokensForReasoning(t *testing.T) {
	request := &bedrock.BedrockConverseRequest{
		ModelID: "anthropic.claude-opus-4-6-v1",
		Messages: []bedrock.BedrockMessage{
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{
						Text: schemas.Ptr("Hello"),
					},
				},
			},
		},
		AdditionalModelRequestFields: schemas.NewOrderedMapFromPairs(
			schemas.KV("thinking", map[string]any{
				"type":          "adaptive",
				"budget_tokens": 2048,
			}),
			schemas.KV("output_config", schemas.NewOrderedMapFromPairs(
				schemas.KV("format", schemas.NewOrderedMapFromPairs(
					schemas.KV("type", "json_schema"),
					schemas.KV("schema", schemas.NewOrderedMapFromPairs(
						schemas.KV("type", "object"),
					)),
				)),
			)),
		),
		ExtraParams: map[string]any{
			"reasoning_summary": "auto",
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := request.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Params)
	require.NotNil(t, result.Params.Reasoning)
	require.NotNil(t, result.Params.Reasoning.Effort)
	// Effort is inferred from budget_tokens (2048) against the model-specific max output tokens
	// (128K for claude-opus-4-6) minus Anthropic's minimum reasoning budget (1024). That ratio
	// (~0.008) falls in the "low" bucket — see providerUtils.GetReasoningEffortFromBudgetTokens.
	assert.Equal(t, "low", *result.Params.Reasoning.Effort)
	require.NotNil(t, result.Params.Reasoning.MaxTokens)
	assert.Equal(t, 2048, *result.Params.Reasoning.MaxTokens)
	require.NotNil(t, result.Params.Reasoning.Summary)
	assert.Equal(t, "auto", *result.Params.Reasoning.Summary)
}

// TestAnthropicStructuredOutputUsesOutputConfigWithoutForcedToolChoice ensures
// Anthropic Bedrock structured output uses native output_config.format and does
// not synthesize a forced tool choice, while keeping reasoning (thinking) active.
func TestAnthropicStructuredOutputUsesOutputConfigWithoutForcedToolChoice(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "classification",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic": map[string]any{
						"type": "string",
					},
				},
				"required": []any{"topic"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "anthropic.claude-3-7-sonnet-v1",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Classify this"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
			Reasoning: &schemas.ChatReasoning{
				MaxTokens: schemas.Ptr(2048),
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.AdditionalModelRequestFields)

	// PR #3184 moved Anthropic structured output off native output_config.format
	// onto the synthetic bf_so_* tool path used by all Bedrock models.
	require.NotNil(t, result.ToolConfig, "expected toolConfig for structured output")
	foundSyntheticTool := false
	for _, tool := range result.ToolConfig.Tools {
		if tool.ToolSpec != nil && strings.HasPrefix(tool.ToolSpec.Name, "bf_so_") {
			foundSyntheticTool = true
			break
		}
	}
	require.True(t, foundSyntheticTool, "expected synthetic bf_so_* tool for structured output")

	// reasoning should still be preserved for anthropic
	thinkingRaw, hasThinking := result.AdditionalModelRequestFields.Get("thinking")
	require.True(t, hasThinking, "expected thinking field for anthropic reasoning")
	thinking, ok := thinkingRaw.(map[string]any)
	require.True(t, ok, "expected thinking to be a map")
	assert.Equal(t, "enabled", thinking["type"])
}

func TestAnthropicStructuredOutputAcceptsOrderedMaps(t *testing.T) {
	responseFormat := any(schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "json_schema"),
		schemas.KV("json_schema", schemas.NewOrderedMapFromPairs(
			schemas.KV("name", "classification"),
			schemas.KV("schema", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("description", "Return structured classification"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(
					schemas.KV("topic", schemas.NewOrderedMapFromPairs(
						schemas.KV("type", "string"),
					)),
				)),
				schemas.KV("required", []any{"topic"}),
			)),
		)),
	))

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "anthropic.claude-3-7-sonnet-v1",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Classify this"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
			Reasoning: &schemas.ChatReasoning{
				MaxTokens: schemas.Ptr(2048),
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.AdditionalModelRequestFields)

	// PR #3184 moved Anthropic structured output off native output_config.format
	// onto the synthetic bf_so_* tool path. Test asserts the synthetic tool path
	// accepts OrderedMap-shaped response_format input without dropping the schema.
	require.NotNil(t, result.ToolConfig, "expected toolConfig for structured output")
	var syntheticTool *bedrock.BedrockTool
	for i, tool := range result.ToolConfig.Tools {
		if tool.ToolSpec != nil && strings.HasPrefix(tool.ToolSpec.Name, "bf_so_") {
			syntheticTool = &result.ToolConfig.Tools[i]
			break
		}
	}
	require.NotNil(t, syntheticTool, "expected synthetic bf_so_* tool for structured output")
	require.NotEmpty(t, syntheticTool.ToolSpec.InputSchema.JSON, "expected synthetic tool schema bytes")
}

// betaListContains reports whether the OrderedMap's anthropic_beta entry
// (regardless of slice element type) contains the given header value.
// Mirrors the multiple shapes appendAnthropicBetaToFields can leave behind
// (string, []string, []interface{}) so each test covers all three.
func betaListContains(t *testing.T, fields *schemas.OrderedMap, header string) bool {
	t.Helper()
	if fields == nil {
		return false
	}
	raw, ok := fields.Get("anthropic_beta")
	if !ok {
		return false
	}
	switch v := raw.(type) {
	case string:
		return v == header
	case []string:
		for _, s := range v {
			if s == header {
				return true
			}
		}
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok && s == header {
				return true
			}
		}
	default:
		t.Logf("unexpected anthropic_beta type %T: %#v", v, v)
	}
	return false
}

// TestBedrockAnthropicChatStructuredOutputUsesNativeOutputConfig: Opus 4.7, which once rejected
// additionalModelRequestFields.output_config.format, takes the schema natively through
// Converse outputConfig.textFormat (verified live), with no bf_so_* tool and no beta.
func TestBedrockAnthropicChatStructuredOutputUsesNativeOutputConfig(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "classification",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"isNewTopic": map[string]any{"type": "boolean"},
					"title":      map[string]any{"type": "string"},
					"result":     map[string]any{"type": "number"},
				},
				"required": []any{"isNewTopic", "title", "result"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "anthropic.claude-opus-4-7-v1:0",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Hello, what's the result of 678*132?"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)
	assertNativeOutputConfigOnly(t, ctx, result, "classification")
}

// assertNativeOutputConfigOnly checks a Claude request carries the schema only in typed
// outputConfig: no output_config tunnel, no structured-outputs beta, no synthetic tool.
func assertNativeOutputConfigOnly(t *testing.T, ctx *schemas.BifrostContext, result *bedrock.BedrockConverseRequest, name string) {
	t.Helper()
	if result.AdditionalModelRequestFields != nil {
		_, hasOutputConfig := result.AdditionalModelRequestFields.Get("output_config")
		assert.False(t, hasOutputConfig, "the schema travels in typed outputConfig, not additionalModelRequestFields")
		assert.False(t, betaListContains(t, result.AdditionalModelRequestFields, "structured-outputs-2025-11-13"))
	}
	assert.Nil(t, result.ToolConfig, "no synthetic bf_so_* tool")
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName))
	assert.Equal(t, name, gjson.GetBytes(result.OutputConfig, "textFormat.structure.jsonSchema.name").String())
	schema := gjson.GetBytes(result.OutputConfig, "textFormat.structure.jsonSchema.schema").String()
	assert.Equal(t, gjson.False, gjson.Get(schema, "additionalProperties").Type, "Claude requires the object closed")
	assert.True(t, gjson.Get(schema, "properties.isNewTopic").Exists())
}

// TestToBedrockResponsesRequest_AnthropicStructuredOutputUsesNativeOutputConfig is the Responses
// twin, the path /anthropic/v1/messages output_config.format arrives on.
func TestToBedrockResponsesRequest_AnthropicStructuredOutputUsesNativeOutputConfig(t *testing.T) {
	schemaObj := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(
			schemas.KV("isNewTopic", schemas.NewOrderedMapFromPairs(schemas.KV("type", "boolean"))),
			schemas.KV("title", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
			schemas.KV("result", schemas.NewOrderedMapFromPairs(schemas.KV("type", "number"))),
		)),
		schemas.KV("required", []string{"isNewTopic", "title", "result"}),
	)

	req := &schemas.BifrostResponsesRequest{
		Model: "anthropic.claude-opus-4-7-v1:0",
		Params: &schemas.ResponsesParameters{
			Text: &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_schema",
					Name: schemas.Ptr("classification"),
					JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
						Schema: &schemas.JSONSchemaOrBool{SchemaMap: schemaObj},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)
	assertNativeOutputConfigOnly(t, ctx, bedrockReq, "classification")
}

// TestNonAnthropicStructuredOutputStillUsesToolConversion ensures Bedrock models
// other than Anthropic continue to use the legacy response_format->tool path.
func TestNonAnthropicStructuredOutputStillUsesToolConversion(t *testing.T) {
	responseFormat := any(schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "json_schema"),
		schemas.KV("json_schema", schemas.NewOrderedMapFromPairs(
			schemas.KV("name", "classification"),
			schemas.KV("schema", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("description", "Return structured classification"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(
					schemas.KV("topic", schemas.NewOrderedMapFromPairs(
						schemas.KV("type", "string"),
					)),
				)),
				schemas.KV("required", []any{"topic"}),
			)),
		)),
	))

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "amazon.nova-pro-v1",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Classify this"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Non-Anthropic models should not use output_config.format.
	if result.AdditionalModelRequestFields != nil {
		_, hasOutputConfig := result.AdditionalModelRequestFields.Get("output_config")
		assert.False(t, hasOutputConfig, "expected no output_config for non-anthropic structured output")
	}

	require.NotNil(t, result.ToolConfig, "expected tool_config for non-anthropic structured output")
	require.NotEmpty(t, result.ToolConfig.Tools, "expected synthetic structured output tool to be added")
	require.NotNil(t, result.ToolConfig.ToolChoice, "expected structured output tool choice to be forced")
	require.NotNil(t, result.ToolConfig.ToolChoice.Tool, "expected structured output tool choice to target the synthetic tool")
	assert.Equal(t, "bf_so_classification", result.ToolConfig.ToolChoice.Tool.Name)
	assert.Equal(t, "bf_so_classification", result.ToolConfig.Tools[0].ToolSpec.Name)

	schemaRaw := result.ToolConfig.Tools[0].ToolSpec.InputSchema.JSON
	var schema schemas.OrderedMap
	require.NoError(t, schema.UnmarshalJSON(schemaRaw))
	schemaType, ok := schema.Get("type")
	require.True(t, ok, "expected tool schema type")
	assert.Equal(t, "object", schemaType)
}

// TestAnthropicStructuredOutputMergesAdditionalModelRequestFieldPaths ensures
// additionalModelRequestFieldPaths are merged into existing AdditionalModelRequestFields
// and output_config is deep-merged instead of overwritten.
func TestAnthropicStructuredOutputMergesAdditionalModelRequestFieldPaths(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "classification",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic": map[string]any{
						"type": "string",
					},
				},
				"required": []any{"topic"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "anthropic.claude-3-7-sonnet-v1",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Classify this"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
			Reasoning: &schemas.ChatReasoning{
				MaxTokens: schemas.Ptr(2048),
			},
			ExtraParams: map[string]any{
				"additionalModelRequestFieldPaths": schemas.NewOrderedMapFromPairs(
					schemas.KV("output_config", map[string]any{
						"foo": "bar",
					}),
					schemas.KV("customField", "customValue"),
				),
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.AdditionalModelRequestFields)

	// Structured output is routed through the synthetic bf_so_* tool path on all
	// Bedrock models (see PR #3184 and utils.go:1172). Native output_config.format
	// is intentionally not written for any Bedrock model, so the merge test
	// asserts the synthetic tool reached toolConfig.tools instead.
	require.NotNil(t, result.ToolConfig, "expected toolConfig for structured output")
	foundSyntheticTool := false
	for _, tool := range result.ToolConfig.Tools {
		if tool.ToolSpec != nil && strings.HasPrefix(tool.ToolSpec.Name, "bf_so_") {
			foundSyntheticTool = true
			break
		}
	}
	require.True(t, foundSyntheticTool, "expected synthetic bf_so_* tool for structured output")

	// Incoming additionalModelRequestFieldPaths.output_config key must be merged
	// into AdditionalModelRequestFields.output_config even though the structured
	// output path no longer writes output_config.format itself.
	outputConfigRaw, hasOutputConfig := result.AdditionalModelRequestFields.Get("output_config")
	require.True(t, hasOutputConfig, "expected output_config to exist from user-provided fields")
	outputConfig, ok := outputConfigRaw.(*schemas.OrderedMap)
	require.True(t, ok, "expected output_config to be an ordered map")
	foo, hasFoo := outputConfig.Get("foo")
	require.True(t, hasFoo, "expected output_config.foo to be preserved")
	assert.Equal(t, "bar", foo)

	// Existing top-level field (thinking) must not be lost.
	_, hasThinking := result.AdditionalModelRequestFields.Get("thinking")
	assert.True(t, hasThinking, "expected thinking to be preserved")

	// Incoming top-level keys must be merged.
	customField, hasCustomField := result.AdditionalModelRequestFields.Get("customField")
	require.True(t, hasCustomField, "expected customField to be merged")
	assert.Equal(t, "customValue", customField)
}

// TestBedrockAdditionalModelRequestFieldPathsUnionsAnthropicBeta pins that a
// caller's additionalModelRequestFieldPaths.anthropic_beta is unioned with the
// betas the gateway derives (fine-grained tool streaming, server tools) instead
// of replacing them, on both the Chat and Responses Converse paths.
func TestBedrockAdditionalModelRequestFieldPathsUnionsAnthropicBeta(t *testing.T) {
	const (
		eagerBeta  = "fine-grained-tool-streaming-2025-05-14"
		memoryBeta = "context-management-2025-06-27"
		callerBeta = "context-1m-2025-08-07"
	)
	params := func() *schemas.ToolFunctionParameters {
		return &schemas.ToolFunctionParameters{
			Type:       "object",
			Properties: schemas.NewOrderedMapFromPairs(schemas.KV("content", map[string]interface{}{"type": "string"})),
		}
	}
	betaList := func(t *testing.T, fields *schemas.OrderedMap) []string {
		t.Helper()
		require.NotNil(t, fields)
		raw, ok := fields.Get("anthropic_beta")
		require.True(t, ok, "anthropic_beta missing")
		encoded, err := json.Marshal(raw)
		require.NoError(t, err)
		var out []string
		require.NoError(t, json.Unmarshal(encoded, &out), "anthropic_beta is not a string list: %s", encoded)
		return out
	}

	cases := []struct {
		name        string
		callerBetas any
		eager       bool
		serverTool  bool
		want        []string
	}{
		{name: "caller list keeps the eager beta", callerBetas: []interface{}{callerBeta}, eager: true, want: []string{callerBeta, eagerBeta}},
		{name: "caller string keeps the eager beta", callerBetas: callerBeta, eager: true, want: []string{callerBeta, eagerBeta}},
		{name: "caller repeating the eager beta is not duplicated", callerBetas: []string{eagerBeta, callerBeta}, eager: true, want: []string{eagerBeta, callerBeta}},
		{name: "caller list keeps server-tool betas", callerBetas: []string{callerBeta}, serverTool: true, want: []string{callerBeta, memoryBeta}},
		{name: "caller list alone is forwarded unchanged", callerBetas: []string{callerBeta}, want: []string{callerBeta}},
	}

	for _, tc := range cases {
		extra := func() map[string]any {
			return map[string]any{
				"additionalModelRequestFieldPaths": schemas.NewOrderedMapFromPairs(schemas.KV("anthropic_beta", tc.callerBetas)),
			}
		}

		t.Run(tc.name+"/chat", func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Model:  "anthropic.claude-sonnet-4-5-20250929-v1:0",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("write the file")}}},
				Params: &schemas.ChatParameters{ExtraParams: extra()},
			}
			if tc.eager {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{
					Type:                schemas.ChatToolTypeFunction,
					Function:            &schemas.ChatToolFunction{Name: "Write", Description: schemas.Ptr("Write a file"), Parameters: params()},
					EagerInputStreaming: schemas.Ptr(true),
				})
			}
			if tc.serverTool {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{Type: "memory_20250818", Name: "memory"})
			}
			bedrockReq, err := bedrock.ToBedrockChatCompletionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, betaList(t, bedrockReq.AdditionalModelRequestFields))
		})

		if tc.serverTool {
			continue // server tools are tunneled only on the Chat path
		}
		t.Run(tc.name+"/responses", func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Model:  "anthropic.claude-sonnet-4-5-20250929-v1:0",
				Input:  []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("write the file")}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra()},
			}
			if tc.eager {
				req.Params.Tools = append(req.Params.Tools, schemas.ResponsesTool{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("Write"),
					Description:           schemas.Ptr("Write a file"),
					EagerInputStreaming:   schemas.Ptr(true),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params()},
				})
			}
			bedrockReq, err := bedrock.ToBedrockResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, betaList(t, bedrockReq.AdditionalModelRequestFields))
		})
	}
}

// TestNovaReasoningConfigUsesReasoningConfigField verifies that Nova models use
// the "reasoningConfig" field (camelCase) and NOT "thinking".
func TestNovaReasoningConfigUsesReasoningConfigField(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Model: "amazon.nova-pro-v1",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("Hello"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{
				Effort: schemas.Ptr("medium"),
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.AdditionalModelRequestFields)

	// Nova should use reasoningConfig (camelCase)
	_, hasReasoningConfig := result.AdditionalModelRequestFields.Get("reasoningConfig")
	assert.True(t, hasReasoningConfig, "Nova models should use reasoningConfig field")

	// Nova should NOT use "thinking"
	_, hasThinking := result.AdditionalModelRequestFields.Get("thinking")
	assert.False(t, hasThinking, "Nova models should NOT use thinking field")
}

// TestNovaReasoningEffortClamped verifies efforts above Nova's enum (xhigh/max)
// are clamped to "high" so Nova doesn't 400 on an invalid maxReasoningEffort.
func TestNovaReasoningEffortClamped(t *testing.T) {
	cases := map[string]string{
		"xhigh":   "high",
		"max":     "high",
		"high":    "high",
		"medium":  "medium",
		"minimal": "low",
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			bifrostReq := &schemas.BifrostChatRequest{
				Model: "amazon.nova-pro-v1",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
				},
				Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(in)}},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
			require.NoError(t, err)

			cfg, ok := result.AdditionalModelRequestFields.Get("reasoningConfig")
			require.True(t, ok, "expected reasoningConfig")
			cfgMap, ok := cfg.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, want, cfgMap["maxReasoningEffort"], "effort %q should map to %q", in, want)
		})
	}
}

func TestConverseFlatReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		model, effort, want string
	}{
		{"global.moonshotai.kimi-k3.1", "minimal", "low"},
		{"global.moonshotai.kimi-k3.1", "max", "max"},
		{"global.moonshotai.Kimi-K3.1", "high", "high"},
		{"global.zai.glm-5.3", "xhigh", "xhigh"},
		{"global.zai.glm-5.3", "minimal", "low"},
		{"global.zai.glm-5.3", "none", ""},
		{"global.zai.glm-5.3", "", ""},
		{"kimi-next", "none", "none"},
		// Leave K2 Thinking effort out until its Bedrock support is verified.
		{"moonshot.kimi-k2-thinking", "high", ""},
		{"moonshot.Kimi-K2-Thinking", "high", ""},
		{"moonshot.kimi-k2-thinking", "none", ""},
		{"moonshot.kimi-k2-thinking", "", ""},
		{"glm-next", "high", "high"},
	} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		t.Run("chat/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			req := converseEffortChatRequest(t, ctx, tc.model, tc.effort)
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, out, tc.want)
		})
		t.Run("responses/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			req := converseEffortResponsesRequest(t, ctx, tc.model, tc.effort)
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, out, tc.want)
		})
	}

	t.Run("chat/reasoning without effort", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := converseEffortChatRequest(t, ctx, "global.zai.glm-5.3", "")
		req.Params.Reasoning = &schemas.ChatReasoning{}
		out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
		require.NoError(t, err)
		assertConverseFlatReasoningEffort(t, out, "")
	})

	t.Run("responses/summary without effort", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := converseEffortResponsesRequest(t, ctx, "global.zai.glm-5.3", "")
		req.Params.Reasoning = &schemas.ResponsesParametersReasoning{Summary: new("auto")}
		out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		assertConverseFlatReasoningEffort(t, out, "")
	})

	t.Run("empty string effort omitted", func(t *testing.T) {
		for _, model := range []string{"global.zai.glm-5.3", "global.moonshotai.kimi-k3.1"} {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			chatReq := converseEffortChatRequest(t, ctx, model, "")
			chatReq.Params.Reasoning = &schemas.ChatReasoning{Effort: schemas.Ptr("")}
			chatOut, err := bedrock.ToBedrockChatCompletionRequest(ctx, chatReq)
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, chatOut, "")

			responsesReq := converseEffortResponsesRequest(t, ctx, model, "")
			responsesReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("")}
			responsesOut, err := bedrock.ToBedrockResponsesRequest(ctx, responsesReq)
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, responsesOut, "")
		}
	})

	t.Run("datasheet supports_reasoning_disable overrides family default", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			model      string
			canDisable bool
			want       string
		}{
			{"glm allows none via datasheet", "global.zai.glm-5.3", true, "none"},
			{"kimi forbids none via datasheet", "global.moonshotai.kimi-k3.1", false, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
					if model == tc.model {
						return &schemas.ModelCapabilities{SupportsReasoningDisable: schemas.Ptr(tc.canDisable)}
					}
					return nil
				})
				t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				chatOut, err := bedrock.ToBedrockChatCompletionRequest(ctx, converseEffortChatRequest(t, ctx, tc.model, "none"))
				require.NoError(t, err)
				assertConverseFlatReasoningEffort(t, chatOut, tc.want)

				responsesOut, err := bedrock.ToBedrockResponsesRequest(ctx, converseEffortResponsesRequest(t, ctx, tc.model, "none"))
				require.NoError(t, err)
				assertConverseFlatReasoningEffort(t, responsesOut, tc.want)
			})
		}
	})

	for _, tc := range []struct {
		alias, model, wire, want string
	}{
		{"coding-model", "global.moonshotai.kimi-k3.1", "opaque-profile-id", "low"},
		{"gpt-4o", "global.moonshotai.kimi-k3.1", "global.moonshotai.kimi-k3.1", "low"},
		{"gpt-4o", "global.zai.glm-5.3", "global.zai.glm-5.3", "low"},
		{"gpt-4o", "moonshot.kimi-k2-thinking", "opaque-profile-id", ""},
	} {
		t.Run("alias/"+tc.alias+"/"+tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
				Key: tc.alias,
				Config: &schemas.AliasConfig{
					ModelID: tc.wire, ModelName: &tc.model,
				},
			})
			chat, err := bedrock.ToBedrockChatCompletionRequest(ctx, converseEffortChatRequest(t, ctx, tc.alias, "minimal"))
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, chat, tc.want)
			responses, err := bedrock.ToBedrockResponsesRequest(ctx, converseEffortResponsesRequest(t, ctx, tc.alias, "minimal"))
			require.NoError(t, err)
			assertConverseFlatReasoningEffort(t, responses, tc.want)
		})
	}

	for _, model := range []struct {
		name, budgetWant, noneWant string
	}{
		{"global.moonshotai.kimi-k3.1", "medium", "none"},
		{"global.zai.glm-5.3", "medium", ""},
		{"moonshot.kimi-k2-thinking", "", ""},
	} {
		for _, tc := range []struct {
			name   string
			effort *string
			budget int
			want   string
		}{
			{"budget only", nil, 2048, model.budgetWant},
			{"none with budget", schemas.Ptr("none"), 2048, model.noneWant},
			{"none with dynamic budget", schemas.Ptr("none"), -1, model.noneWant},
			{"zero budget", nil, 0, model.noneWant},
			{"none with zero budget", schemas.Ptr("none"), 0, model.noneWant},
			{"high with zero budget", schemas.Ptr("high"), 0, model.noneWant},
		} {
			t.Run(model.name+"/"+tc.name, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				chatReq := converseEffortChatRequest(t, ctx, model.name, "")
				chatReq.Params.MaxCompletionTokens = new(4096)
				chatReq.Params.Reasoning = &schemas.ChatReasoning{Effort: tc.effort, MaxTokens: &tc.budget}
				chat, err := bedrock.ToBedrockChatCompletionRequest(ctx, chatReq)
				require.NoError(t, err)
				assertConverseFlatReasoningEffort(t, chat, tc.want)
				responsesReq := converseEffortResponsesRequest(t, ctx, model.name, "")
				responsesReq.Params.MaxOutputTokens = new(4096)
				responsesReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{Effort: tc.effort, MaxTokens: &tc.budget}
				responses, err := bedrock.ToBedrockResponsesRequest(ctx, responsesReq)
				require.NoError(t, err)
				assertConverseFlatReasoningEffort(t, responses, tc.want)
			})
		}
	}

	t.Run("anthropic/messages", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		var req anthropic.AnthropicMessageRequest
		require.NoError(t, json.Unmarshal([]byte(`{
			"model":"bedrock/global.zai.glm-5.3","max_tokens":256,
			"messages":[{"role":"user","content":"Say ok."}],"output_config":{"effort":"low"}
		}`), &req))
		out, err := bedrock.ToBedrockResponsesRequest(ctx, req.ToBifrostResponsesRequest(ctx))
		require.NoError(t, err)
		assertConverseFlatReasoningEffort(t, out, "low")
	})

	t.Run("native converse preserves flat effort", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := bedrock.BedrockConverseRequest{ModelID: "bedrock/global.zai.glm-5.3"}
		require.NoError(t, json.Unmarshal([]byte(`{
			"messages":[{"role":"user","content":[{"text":"Say ok."}]}],
			"additionalModelRequestFields":{"reasoning_effort":"max"}
		}`), &req))
		neutral, err := req.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		out, err := bedrock.ToBedrockResponsesRequest(ctx, neutral)
		require.NoError(t, err)
		assertConverseFlatReasoningEffort(t, out, "max")
	})
}

func assertConverseFlatReasoningEffort(t *testing.T, req *bedrock.BedrockConverseRequest, want string) {
	t.Helper()
	body, err := providerUtils.MarshalSorted(req)
	require.NoError(t, err)
	fields := gjson.GetBytes(body, "additionalModelRequestFields")
	if want == "" {
		assert.False(t, fields.Get("reasoning_effort").Exists(), "outbound body: %s", body)
	} else {
		effort := fields.Get("reasoning_effort")
		assert.Equal(t, gjson.String, effort.Type, "outbound body: %s", body)
		assert.Equal(t, want, effort.String(), "outbound body: %s", body)
	}
	assert.False(t, fields.Get("reasoning.effort").Exists(), "outbound body: %s", body)
}

func converseEffortChatRequest(tb testing.TB, ctx *schemas.BifrostContext, model, effort string) *schemas.BifrostChatRequest {
	tb.Helper()
	var req openai.OpenAIChatRequest
	payload := `{"model":"bedrock/` + model + `","messages":[{"role":"user","content":"Say ok."}]`
	if effort != "" {
		payload += `,"reasoning_effort":"` + effort + `"`
	}
	require.NoError(tb, json.Unmarshal([]byte(payload+"}"), &req))
	return req.ToBifrostChatRequest(ctx)
}

func converseEffortResponsesRequest(tb testing.TB, ctx *schemas.BifrostContext, model, effort string) *schemas.BifrostResponsesRequest {
	tb.Helper()
	var req openai.OpenAIResponsesRequest
	payload := `{"model":"bedrock/` + model + `","input":"Say ok."`
	if effort != "" {
		payload += `,"reasoning":{"effort":"` + effort + `"}`
	}
	require.NoError(tb, json.Unmarshal([]byte(payload+"}"), &req))
	return req.ToBifrostResponsesRequest(ctx)
}

func BenchmarkConverseReasoningEffort(b *testing.B) {
	for _, tc := range []struct {
		name, model, effort string
		reasoningOnly       bool
		budget              *int
	}{
		{"omitted", "global.zai.glm-5.3", "", false, nil},
		{"existing", "openai.gpt-oss-120b-1:0", "high", false, nil},
		{"flat", "global.zai.glm-5.3", "high", false, nil},
		{"flat-none", "global.zai.glm-5.3", "none", false, nil},
		{"openai-default", "global.openai.gpt-5.6-luna", "", true, nil},
		{"grok-default", "us.xai.grok-4.6", "", true, nil},
		{"flat-budget", "global.zai.glm-5.3", "", false, new(2048)},
		{"flat-none-budget", "global.zai.glm-5.3", "none", false, new(2048)},
		{"flat-zero-budget", "global.zai.glm-5.3", "", false, new(0)},
		{"kimi", "global.moonshotai.kimi-k3.1", "high", false, nil},
		{"kimi-thinking", "moonshot.kimi-k2-thinking", "high", false, nil},
		{"kimi-thinking-budget", "moonshot.kimi-k2-thinking", "", false, new(2048)},
	} {
		b.Run("chat/"+tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := converseEffortChatRequest(b, ctx, tc.model, tc.effort)
			if tc.reasoningOnly {
				req.Params.Reasoning = &schemas.ChatReasoning{}
			}
			if tc.budget != nil {
				if req.Params.Reasoning == nil {
					req.Params.Reasoning = &schemas.ChatReasoning{}
				}
				req.Params.Reasoning.MaxTokens = tc.budget
				req.Params.MaxCompletionTokens = new(4096)
			}
			for b.Loop() {
				if _, err := bedrock.ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("responses/"+tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := converseEffortResponsesRequest(b, ctx, tc.model, tc.effort)
			if tc.reasoningOnly {
				req.Params.Reasoning = &schemas.ResponsesParametersReasoning{Summary: new("auto")}
			}
			if tc.budget != nil {
				if req.Params.Reasoning == nil {
					req.Params.Reasoning = &schemas.ResponsesParametersReasoning{}
				}
				req.Params.Reasoning.MaxTokens = tc.budget
				req.Params.MaxOutputTokens = new(4096)
			}
			for b.Loop() {
				if _, err := bedrock.ToBedrockResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestToBedrockResponsesRequest_PerMessageEffortRunsTheReplyAtThatLevel is the /anthropic ->
// Bedrock Converse regression: Pi pins the top level to "low" for caching and puts the active
// level in a trailing effort-only system message. Converse has no per-message form, so the
// level in effect has to reach additionalModelRequestFields.output_config.effort.
func TestToBedrockResponsesRequest_PerMessageEffortRunsTheReplyAtThatLevel(t *testing.T) {
	for _, tc := range []struct{ model, want string }{
		{"global.anthropic.claude-opus-5-5", "xhigh"},
		// Opus 4.6 has no xhigh: the level snaps onto its ladder (ties round up) instead of a 400.
		{"global.anthropic.claude-opus-4-6-v1", "max"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			body := `{"model":"` + tc.model + `","max_tokens":16384,"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},` +
				`"messages":[{"role":"user","content":"Review this diff for subtle concurrency bugs."},{"role":"system","content":[],"output_config":{"effort":"xhigh"}}]}`
			var in anthropic.AnthropicMessageRequest
			require.NoError(t, json.Unmarshal([]byte(body), &in))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := in.ToBifrostResponsesRequest(ctx)
			req.Provider = schemas.Bedrock

			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			fields, err := json.Marshal(out.AdditionalModelRequestFields)
			require.NoError(t, err)
			assert.Equal(t, tc.want, gjson.GetBytes(fields, "output_config.effort").String(), "additionalModelRequestFields: %s", fields)
			assert.Len(t, out.Messages, 1, "the effort-only system message must not reach Converse")
			assert.Equal(t, "low", *req.Params.Reasoning.Effort, "caller's request was modified")
		})
	}
}

// TestReasoningSignatureEchoedOnlyWhenNonEmpty verifies that an empty reasoning
// signature is dropped before sending to Bedrock (MiniMax emits ""), while a real
// signature is preserved. Runs on a Nova id: on Claude an unsigned block is not
// sent at all (#6624), which TestUnsignedReasoningReplay_Chat pins.
func TestReasoningSignatureEchoedOnlyWhenNonEmpty(t *testing.T) {
	cases := map[string]struct {
		in   *string
		want *string
	}{
		"empty signature dropped":  {in: schemas.Ptr(""), want: nil},
		"nil signature dropped":    {in: nil, want: nil},
		"real signature preserved": {in: schemas.Ptr("ErUBCkYI"), want: schemas.Ptr("ErUBCkYI")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostChatRequest{
				Model: "amazon.nova-pro-v1:0",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
					{
						Role:    schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ok")},
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ReasoningDetails: []schemas.ChatReasoningDetails{
								{Type: schemas.BifrostReasoningDetailsTypeText, Text: schemas.Ptr("thinking"), Signature: tc.in},
							},
						},
					},
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
			require.NoError(t, err)

			var got *string
			for _, m := range result.Messages {
				for _, b := range m.Content {
					if b.ReasoningContent != nil && b.ReasoningContent.ReasoningText != nil {
						got = b.ReasoningContent.ReasoningText.Signature
					}
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestStandaloneCachePointBlockHandling tests that standalone cachePoint content blocks
// (those with only cachePoint field and no type) are properly converted.
func TestStandaloneCachePointBlockHandling(t *testing.T) {
	t.Run("UserMessage_WithStandaloneCachePoint", func(t *testing.T) {
		bifrostReq := &schemas.BifrostChatRequest{
			Model: "anthropic.claude-3-sonnet-20240229-v1:0",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: []schemas.ChatContentBlock{
							{
								Type: schemas.ChatContentBlockTypeText,
								Text: schemas.Ptr("Hello, this is a test message"),
							},
							{
								// Standalone cachePoint block (no type, just cachePoint)
								CachePoint: &schemas.CachePoint{
									Type: "default",
								},
							},
						},
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Len(t, result.Messages, 1)
		require.Len(t, result.Messages[0].Content, 2)

		// First block should be text
		assert.NotNil(t, result.Messages[0].Content[0].Text)
		assert.Equal(t, "Hello, this is a test message", *result.Messages[0].Content[0].Text)

		// Second block should be cachePoint
		assert.NotNil(t, result.Messages[0].Content[1].CachePoint)
		assert.Equal(t, bedrock.BedrockCachePointTypeDefault, result.Messages[0].Content[1].CachePoint.Type)
	})

	t.Run("BedrockNativeFormat_TextWithoutType", func(t *testing.T) {
		// This tests the Bedrock native format where text blocks don't have a "type" field
		// Example: {"text": "hello"} instead of {"type": "text", "text": "hello"}
		bifrostReq := &schemas.BifrostChatRequest{
			Model: "anthropic.claude-3-sonnet-20240229-v1:0",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: []schemas.ChatContentBlock{
							{
								// No Type field set, but Text is present (Bedrock native format)
								Text: schemas.Ptr("hello this is a test request"),
							},
							{
								// Standalone cachePoint block
								CachePoint: &schemas.CachePoint{
									Type: "default",
								},
							},
						},
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Len(t, result.Messages, 1)
		require.Len(t, result.Messages[0].Content, 2)

		// First block should be text (even without explicit type)
		assert.NotNil(t, result.Messages[0].Content[0].Text)
		assert.Equal(t, "hello this is a test request", *result.Messages[0].Content[0].Text)

		// Second block should be cachePoint
		assert.NotNil(t, result.Messages[0].Content[1].CachePoint)
		assert.Equal(t, bedrock.BedrockCachePointTypeDefault, result.Messages[0].Content[1].CachePoint.Type)
	})

	t.Run("SystemMessage_WithStandaloneCachePoint", func(t *testing.T) {
		bifrostReq := &schemas.BifrostChatRequest{
			Model: "anthropic.claude-3-sonnet-20240229-v1:0",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleSystem,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: []schemas.ChatContentBlock{
							{
								Type: schemas.ChatContentBlockTypeText,
								Text: schemas.Ptr("You are a helpful assistant"),
							},
							{
								// Standalone cachePoint block
								CachePoint: &schemas.CachePoint{
									Type: "default",
								},
							},
							{
								Type: schemas.ChatContentBlockTypeText,
								Text: schemas.Ptr("Additional system instructions"),
							},
						},
					},
				},
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Hello"),
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.System)
		require.Len(t, result.System, 3) // Two text blocks + one cachePoint

		// First system message should be text
		assert.NotNil(t, result.System[0].Text)
		assert.Equal(t, "You are a helpful assistant", *result.System[0].Text)

		// Second should be cachePoint
		assert.NotNil(t, result.System[1].CachePoint)

		// Third should be text
		assert.NotNil(t, result.System[2].Text)
		assert.Equal(t, "Additional system instructions", *result.System[2].Text)
	})
}

func TestMultiTurnReasoningContentPassthrough(t *testing.T) {
	t.Parallel()

	t.Run("AssistantMessage_WithReasoningDetails_ConvertsToBedrockReasoningContent", func(t *testing.T) {
		reasoningText := "Let me think step by step..."
		signature := "abc123signature"
		assistantContent := "The answer is 42."

		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-opus-4-6-v1",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("What is the meaning of life?"),
					},
				},
				{
					Role: schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{
						ContentStr: &assistantContent,
					},
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ReasoningDetails: []schemas.ChatReasoningDetails{
							{
								Index:     0,
								Type:      schemas.BifrostReasoningDetailsTypeText,
								Text:      &reasoningText,
								Signature: &signature,
							},
						},
					},
				},
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Can you elaborate?"),
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)

		// The assistant message (index 1) should have reasoning content blocks
		require.Len(t, result.Messages, 3) // user, assistant, user
		assistantMsg := result.Messages[1]
		assert.Equal(t, bedrock.BedrockMessageRoleAssistant, assistantMsg.Role)

		// Should have text block + reasoning content block
		require.GreaterOrEqual(t, len(assistantMsg.Content), 2)

		// Find the reasoning content block
		var foundReasoning bool
		for _, block := range assistantMsg.Content {
			if block.ReasoningContent != nil {
				foundReasoning = true
				require.NotNil(t, block.ReasoningContent.ReasoningText)
				assert.Equal(t, &reasoningText, block.ReasoningContent.ReasoningText.Text)
				assert.Equal(t, &signature, block.ReasoningContent.ReasoningText.Signature)
			}
		}
		assert.True(t, foundReasoning, "Expected reasoning content block in assistant message")
	})

	t.Run("AssistantMessage_WithReasoningAndToolCalls_ReasoningComesFirst", func(t *testing.T) {
		reasoningText := "I need to call a tool to answer this."
		signature := "sig_abc123"
		assistantContent := "Let me check that for you."
		toolCallID := "tooluse_abc123"

		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-sonnet-4-6",
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What time is it?")},
				},
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentStr: &assistantContent},
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ReasoningDetails: []schemas.ChatReasoningDetails{
							{
								Index:     0,
								Type:      schemas.BifrostReasoningDetailsTypeText,
								Text:      &reasoningText,
								Signature: &signature,
							},
						},
						ToolCalls: []schemas.ChatAssistantMessageToolCall{
							{
								ID:   &toolCallID,
								Type: schemas.Ptr("function"),
								Function: schemas.ChatAssistantMessageToolCallFunction{
									Name:      schemas.Ptr("get_time"),
									Arguments: "{}",
								},
							},
						},
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)

		assistantMsg := result.Messages[1]
		// reasoning + text + tool_use = at least 3 blocks
		require.GreaterOrEqual(t, len(assistantMsg.Content), 3)

		// Reasoning MUST be the first block
		assert.NotNil(t, assistantMsg.Content[0].ReasoningContent,
			"reasoning block must be first content block; got %+v", assistantMsg.Content[0])

		// tool_use must appear after reasoning
		var foundToolUse bool
		for _, block := range assistantMsg.Content[1:] {
			if block.ToolUse != nil {
				foundToolUse = true
				break
			}
		}
		assert.True(t, foundToolUse, "tool_use block must appear after reasoning block")
	})

	t.Run("AssistantMessage_WithoutReasoningDetails_NoReasoningContent", func(t *testing.T) {
		assistantContent := "Simple response"

		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-opus-4-6-v1",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Hello"),
					},
				},
				{
					Role: schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{
						ContentStr: &assistantContent,
					},
				},
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Hi again"),
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)

		assistantMsg := result.Messages[1]
		for _, block := range assistantMsg.Content {
			assert.Nil(t, block.ReasoningContent, "Should not have reasoning content without ReasoningDetails")
		}
	})
}

func TestDocumentFormatMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		fileType       string
		expectedFormat string
	}{
		{"PDF_MimeType", "application/pdf", "pdf"},
		{"PDF_Short", "pdf", "pdf"},
		{"TXT_MimeType", "text/plain", "txt"},
		{"TXT_Short", "txt", "txt"},
		{"Markdown_MimeType", "text/markdown", "md"},
		{"Markdown_Short", "md", "md"},
		{"HTML_MimeType", "text/html", "html"},
		{"HTML_Short", "html", "html"},
		{"CSV_MimeType", "text/csv", "csv"},
		{"CSV_Short", "csv", "csv"},
		{"DOC_MimeType", "application/msword", "doc"},
		{"DOC_Short", "doc", "doc"},
		{"DOCX_MimeType", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "docx"},
		{"DOCX_Short", "docx", "docx"},
		{"XLS_MimeType", "application/vnd.ms-excel", "xls"},
		{"XLS_Short", "xls", "xls"},
		{"XLSX_MimeType", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "xlsx"},
		{"XLSX_Short", "xlsx", "xlsx"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fileData := "Hello World" // plain text; base64 requires a data: URL prefix
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "anthropic.claude-3-5-sonnet-v2",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentBlocks: []schemas.ChatContentBlock{
								{
									Type: schemas.ChatContentBlockTypeFile,
									File: &schemas.ChatInputFile{
										Filename: schemas.Ptr("testfile"),
										FileType: &tt.fileType,
										FileData: &fileData,
									},
								},
							},
						},
					},
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, result.Messages, 1)
			// A document-only message gets a placeholder text block injected
			// ahead of the document: Converse rejects a document ContentBlock
			// that isn't accompanied by a text ContentBlock
			// (API_runtime_Converse). See document_placeholder_test.go.
			require.Len(t, result.Messages[0].Content, 2)
			require.NotNil(t, result.Messages[0].Content[0].Text, "placeholder text block must lead")
			require.NotNil(t, result.Messages[0].Content[1].Document)
			assert.Equal(t, tt.expectedFormat, result.Messages[0].Content[1].Document.Format,
				"File type %q should map to format %q", tt.fileType, tt.expectedFormat)
		})
	}
}

// chatFileBlockDocument converts a single OpenAI-style file content block and
// returns the resulting Bedrock document.
func chatFileBlockDocument(t *testing.T, file *schemas.ChatInputFile) *bedrock.BedrockDocumentSource {
	t.Helper()

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Summarize this document.")},
						{Type: schemas.ChatContentBlockTypeFile, File: file},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.Len(t, result.Messages, 1)
	require.Len(t, result.Messages[0].Content, 2)
	require.NotNil(t, result.Messages[0].Content[1].Document)

	return result.Messages[0].Content[1].Document
}

// A file content block carrying cache_control must be followed by a standalone
// cachePoint block, exactly as text and image blocks already are (#7613). Without it
// the document is billed as fresh input on every request and the client's cache
// breakpoint is silently lost on the wire.
func TestDocumentBlockCacheControlEmitsCachePoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		ttl         *string
		expectedTTL *string
	}{
		{"DefaultTTL", nil, nil},
		{"OneHourTTL", schemas.Ptr("1h"), schemas.Ptr("1h")},
		{"UnsupportedTTLDropsToDefault", schemas.Ptr("1m"), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentBlocks: []schemas.ChatContentBlock{
								{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Summarise the attached document.")},
								{
									Type: schemas.ChatContentBlockTypeFile,
									File: &schemas.ChatInputFile{
										Filename: schemas.Ptr("a.pdf"),
										FileData: schemas.Ptr("data:application/pdf;base64,JVBERi0xLjQK"),
									},
									CacheControl: &schemas.CacheControl{
										Type: schemas.CacheControlTypeEphemeral,
										TTL:  tt.ttl,
									},
								},
							},
						},
					},
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.Len(t, result.Messages, 1)

			content := result.Messages[0].Content
			require.Len(t, content, 3, "expected text, document, cachePoint; got %+v", content)
			require.NotNil(t, content[0].Text)
			require.NotNil(t, content[1].Document)
			require.NotNil(t, content[2].CachePoint, "cache_control on a file block must emit a trailing cachePoint block")
			assert.Equal(t, bedrock.BedrockCachePointTypeDefault, content[2].CachePoint.Type)
			assert.Equal(t, tt.expectedTTL, content[2].CachePoint.TTL)
		})
	}
}

// The standard OpenAI chat `type:"file"` part carries the document's MIME type only
// inside the file_data data URL - file_type is a Bifrost extension normal clients
// don't send. Without reading it, every non-PDF document was labeled format "pdf"
// and Bedrock rejected it with "The PDF specified was not valid".
func TestDocumentFormatFromDataURL(t *testing.T) {
	t.Parallel()

	const payload = "UEsDBBQABgAI"

	tests := []struct {
		name           string
		mediaType      string
		filename       string
		expectedFormat string
	}{
		{"XLSX", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "sheet.xlsx", "xlsx"},
		{"DOCX", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "report.docx", "docx"},
		{"XLS", "application/vnd.ms-excel", "legacy.xls", "xls"},
		{"DOC", "application/msword", "legacy.doc", "doc"},
		{"CSV", "text/csv", "rows.csv", "csv"},
		{"Markdown", "text/markdown", "notes.md", "md"},
		{"PDF", "application/pdf", "paper.pdf", "pdf"},
		{"MediaTypeWithParameter", "text/plain;charset=utf-8", "notes.txt", "txt"},
		{"UppercaseMediaType", "APPLICATION/PDF", "paper.pdf", "pdf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
				Filename: schemas.Ptr(tt.filename),
				FileData: schemas.Ptr("data:" + tt.mediaType + ";base64," + payload),
			})

			assert.Equal(t, tt.expectedFormat, doc.Format,
				"data URL media type %q should map to format %q", tt.mediaType, tt.expectedFormat)
			require.NotNil(t, doc.Source.Bytes)
			assert.Equal(t, payload, *doc.Source.Bytes, "data URL prefix must be stripped from source.bytes")
			assert.Nil(t, doc.Source.Text, "Converse rejects a text-only document source")
		})
	}
}

// Format resolution order: file_type, then the data URL media type, then the
// filename extension, then the historical "pdf" default.
func TestDocumentFormatResolutionPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("FileTypeWinsOverDataURL", func(t *testing.T) {
		doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
			Filename: schemas.Ptr("sheet.xlsx"),
			FileType: schemas.Ptr("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"),
			FileData: schemas.Ptr("data:application/octet-stream;base64,UEsDBBQABgAI"),
		})
		assert.Equal(t, "xlsx", doc.Format)
	})

	t.Run("FilenameExtensionWhenMediaTypeIsOpaque", func(t *testing.T) {
		doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
			Filename: schemas.Ptr("report.docx"),
			FileData: schemas.Ptr("data:application/octet-stream;base64,UEsDBBQABgAI"),
		})
		assert.Equal(t, "docx", doc.Format)
	})

	t.Run("UnidentifiableDocumentKeepsPDFDefault", func(t *testing.T) {
		doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
			Filename: schemas.Ptr("blob"),
			FileData: schemas.Ptr("data:application/octet-stream;base64,UEsDBBQABgAI"),
		})
		assert.Equal(t, "pdf", doc.Format)
	})
}

// A non-base64 data URL carries percent-encoded text, not base64 - sending it
// verbatim as source.bytes shipped the whole "data:..." string to Bedrock.
func TestDocumentInlineTextDataURL(t *testing.T) {
	t.Parallel()

	doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
		Filename: schemas.Ptr("notes.txt"),
		FileData: schemas.Ptr("data:text/plain,Hello%20World"),
	})

	assert.Equal(t, "txt", doc.Format)
	require.NotNil(t, doc.Source.Bytes)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("Hello World")), *doc.Source.Bytes)
	assert.Nil(t, doc.Source.Text, "Converse rejects a text-only document source")

	// A binary format never gets source.text, matching the raw file_data path.
	doc = chatFileBlockDocument(t, &schemas.ChatInputFile{
		Filename: schemas.Ptr("paper.pdf"),
		FileData: schemas.Ptr("data:application/pdf,%25PDF-1.4"),
	})

	assert.Equal(t, "pdf", doc.Format)
	assert.Nil(t, doc.Source.Text, "binary documents must not carry source.text")
	require.NotNil(t, doc.Source.Bytes)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")), *doc.Source.Bytes)
}

// Converse rejects a text-only document source, so text formats ship as base64 bytes.
func TestTextDocumentUsesBytesSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		fileType       string
		expectedFormat string
	}{
		{"PlainText", "text/plain", "txt"},
		{"Markdown", "text/markdown", "md"},
		{"CSV", "text/csv", "csv"},
		{"HTML", "text/html", "html"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := chatFileBlockDocument(t, &schemas.ChatInputFile{
				Filename: schemas.Ptr("notes." + tt.expectedFormat),
				FileType: schemas.Ptr(tt.fileType),
				FileData: schemas.Ptr("hello world"),
			})

			assert.Equal(t, tt.expectedFormat, doc.Format)
			require.NotNil(t, doc.Source.Bytes)
			assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("hello world")), *doc.Source.Bytes)
			assert.Nil(t, doc.Source.Text, "Converse rejects a text-only document source")
		})
	}
}

// A non-base64 data URL payload is percent-encoded by definition, so a malformed
// escape is malformed input, not content. Swallowing the PathUnescape error sent
// the literal "%ZZ" bytes to Bedrock as if the caller had asked for them.
func TestDocumentInlineTextDataURLRejectsMalformedEscape(t *testing.T) {
	t.Parallel()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("Chat", func(t *testing.T) {
		t.Parallel()

		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: []schemas.ChatContentBlock{
							{
								Type: schemas.ChatContentBlockTypeFile,
								File: &schemas.ChatInputFile{
									Filename: schemas.Ptr("notes.txt"),
									FileData: schemas.Ptr("data:text/plain,%ZZ"),
								},
							},
						},
					},
				},
			},
		}

		_, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.Error(t, err, "a malformed percent escape must not be forwarded verbatim")
		assert.Contains(t, err.Error(), "percent-encoded")
	})

	t.Run("Responses", func(t *testing.T) {
		t.Parallel()

		bifrostReq := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeFile,
								ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
									Filename: schemas.Ptr("notes.txt"),
									FileData: schemas.Ptr("data:text/plain,%ZZ"),
								},
							},
						},
					},
				},
			},
		}

		_, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
		require.Error(t, err, "a malformed percent escape must not be forwarded verbatim")
		assert.Contains(t, err.Error(), "percent-encoded")
	})
}

// The Responses path had its own copy of the format mapping with the same defect.
func TestToBedrockResponsesRequest_DocumentFormatFromDataURL(t *testing.T) {
	t.Parallel()

	const payload = "UEsDBBQABgAI"
	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Summarize this document.")},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeFile,
							ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
								Filename: schemas.Ptr("sheet.xlsx"),
								FileData: schemas.Ptr("data:application/vnd.openxmlformats-officedocument.spreadsheetml.sheet;base64," + payload),
							},
						},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.Len(t, result.Messages, 1)

	var doc *bedrock.BedrockDocumentSource
	for _, contentBlock := range result.Messages[0].Content {
		if contentBlock.Document != nil {
			doc = contentBlock.Document
		}
	}
	require.NotNil(t, doc)
	assert.Equal(t, "xlsx", doc.Format)
	require.NotNil(t, doc.Source.Bytes)
	assert.Equal(t, payload, *doc.Source.Bytes)
}

// The Responses path ignored file_url entirely, emitting a document block with an
// empty source. It now inlines the bytes like the chat path does, so an unreachable
// URL surfaces as an error instead of silently shipping an empty document.
func TestToBedrockResponsesRequest_DocumentFileURLIsFetched(t *testing.T) {
	t.Parallel()

	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Summarize this document.")},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeFile,
							ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
								Filename: schemas.Ptr("sheet.xlsx"),
								FileURL:  schemas.Ptr("http://127.0.0.1:1/sheet.xlsx"),
							},
						},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.Error(t, err, "file_url must be fetched, not silently dropped")
}

func TestBedrockStopReasonMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		bedrockStopReason string
		expectedBifrost   string
	}{
		{"EndTurn", "end_turn", "stop"},
		{"MaxTokens", "max_tokens", "length"},
		{"StopSequence", "stop_sequence", "stop"},
		{"ToolUse", "tool_use", "tool_calls"},
		{"GuardrailIntervened", "guardrail_intervened", "guardrail_intervened"}, // no clean mapping — passes through
		{"ContentFiltered", "content_filtered", "content_filter"},
		{"UnknownReason", "some_unknown_reason", "some_unknown_reason"}, // no clean mapping — passes through
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := &bedrock.BedrockConverseResponse{
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{Text: schemas.Ptr("Response text")},
						},
					},
				},
				StopReason: tt.bedrockStopReason,
				Usage: &bedrock.BedrockTokenUsage{
					InputTokens:  10,
					OutputTokens: 5,
					TotalTokens:  15,
				},
			}

			bifrostResp, err := response.ToBifrostChatResponse(context.Background(), "test-model")
			require.NoError(t, err)
			require.NotNil(t, bifrostResp)
			require.Len(t, bifrostResp.Choices, 1)
			require.NotNil(t, bifrostResp.Choices[0].FinishReason)
			assert.Equal(t, tt.expectedBifrost, *bifrostResp.Choices[0].FinishReason,
				"Bedrock stop reason %q should map to %q", tt.bedrockStopReason, tt.expectedBifrost)
		})
	}
}

// TestBedrockStopReasonMappingResponsesPath tests stop reason normalisation for
// the Responses API path (BedrockConverseResponse.ToBifrostResponsesResponse).
func TestBedrockStopReasonMappingResponsesPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                      string
		bedrockReason             string
		expectedBifrost           string
		expectedStatus            string // "" means Status should be nil
		expectedIncompleteDetails string // "" means IncompleteDetails should be nil
	}{
		{"EndTurn", "end_turn", "stop", "completed", ""},
		{"MaxTokens", "max_tokens", "length", "incomplete", "max_output_tokens"},
		{"StopSequence", "stop_sequence", "stop", "completed", ""},
		{"ToolUse", "tool_use", "tool_calls", "completed", ""},
		{"ContentFiltered", "content_filtered", "content_filter", "incomplete", "content_filter"},               // filtered → incomplete + content_filter
		{"GuardrailIntervened", "guardrail_intervened", "guardrail_intervened", "incomplete", "content_filter"}, // guardrail block → incomplete + content_filter
		{"UnknownReason", "some_unknown_reason", "some_unknown_reason", "", ""},                                 // no clean mapping — passes through, no Status
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := &bedrock.BedrockConverseResponse{
				StopReason: tt.bedrockReason,
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{Text: schemas.Ptr("Response text")},
						},
					},
				},
			}

			bifrostResp, err := response.ToBifrostResponsesResponse(ctx)
			require.NoError(t, err)
			require.NotNil(t, bifrostResp)
			require.NotNil(t, bifrostResp.StopReason, "StopReason should be set")
			assert.Equal(t, tt.expectedBifrost, *bifrostResp.StopReason,
				"Bedrock stop reason %q should map to %q in responses path", tt.bedrockReason, tt.expectedBifrost)

			// Status + IncompleteDetails mirror the OpenAI Responses-API spec.
			// Truncation must surface as Status="incomplete" with the canonical
			// IncompleteDetails.Reason; clean completions get Status="completed";
			// unmapped reasons leave both unset (preserves prior behavior).
			if tt.expectedStatus == "" {
				assert.Nil(t, bifrostResp.Status, "Status must be nil for unmapped stop reasons")
				assert.Nil(t, bifrostResp.IncompleteDetails, "IncompleteDetails must be nil for unmapped stop reasons")
			} else {
				require.NotNil(t, bifrostResp.Status, "Status must be set for mapped stop reason %q", tt.bedrockReason)
				assert.Equal(t, tt.expectedStatus, *bifrostResp.Status)
			}
			if tt.expectedIncompleteDetails == "" {
				assert.Nil(t, bifrostResp.IncompleteDetails)
			} else {
				require.NotNil(t, bifrostResp.IncompleteDetails)
				assert.Equal(t, tt.expectedIncompleteDetails, bifrostResp.IncompleteDetails.Reason)
			}
		})
	}
}

// TestFinalizeBedrockStream_MaxTokensTruncation guards the streaming counterpart:
// when Bedrock's stopReason is "max_tokens", the terminal SSE event must be
// response.incomplete (not response.completed) and the embedded response must
// carry Status="incomplete" + IncompleteDetails.Reason="max_output_tokens" so
// streaming consumers can detect truncation.
func TestFinalizeBedrockStream_MaxTokensTruncation(t *testing.T) {
	state := bedrock.NewBedrockResponsesStreamState()
	state.StopReason = schemas.Ptr("length") // mapped from bedrock's "max_tokens"
	usage := &schemas.ResponsesResponseUsage{InputTokens: 30, OutputTokens: 15, TotalTokens: 45}

	finalResponses := bedrock.FinalizeBedrockStream(state, 0, usage, nil)
	require.NotEmpty(t, finalResponses)

	terminal := finalResponses[len(finalResponses)-1]
	assert.Equal(t, schemas.ResponsesStreamResponseTypeIncomplete, terminal.Type,
		"terminal event must be response.incomplete on max_output_tokens truncation")
	require.NotNil(t, terminal.Response)
	require.NotNil(t, terminal.Response.Status)
	assert.Equal(t, "incomplete", *terminal.Response.Status)
	require.NotNil(t, terminal.Response.IncompleteDetails)
	assert.Equal(t, "max_output_tokens", terminal.Response.IncompleteDetails.Reason)
}

// TestFinalizeBedrockStream_CleanCompletionUnaffected verifies non-truncation
// stop reasons still produce response.completed with Status="completed".
func TestFinalizeBedrockStream_CleanCompletionUnaffected(t *testing.T) {
	state := bedrock.NewBedrockResponsesStreamState()
	state.StopReason = schemas.Ptr("stop")
	usage := &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 10, TotalTokens: 15}

	finalResponses := bedrock.FinalizeBedrockStream(state, 0, usage, nil)
	require.NotEmpty(t, finalResponses)

	terminal := finalResponses[len(finalResponses)-1]
	assert.Equal(t, schemas.ResponsesStreamResponseTypeCompleted, terminal.Type)
	require.NotNil(t, terminal.Response)
	require.NotNil(t, terminal.Response.Status)
	assert.Equal(t, "completed", *terminal.Response.Status)
	assert.Nil(t, terminal.Response.IncompleteDetails)
}

// An empty Converse turn (messageStart then messageStop, no content, which Claude
// returns after a tool result) must stream output: [] on every lifecycle event. A null
// output on response.completed crashes clients that iterate it (pydantic-ai: TypeError).
func TestFinalizeBedrockStream_EmptyTurnSendsEmptyOutputArray(t *testing.T) {
	state := bedrock.NewBedrockResponsesStreamState()
	events, bifrostErr, _ := (&bedrock.BedrockStreamEvent{Role: new("assistant")}).ToBifrostResponsesStream(0, state)
	require.Nil(t, bifrostErr)
	state.StopReason = new("stop")
	events = append(events, bedrock.FinalizeBedrockStream(state, len(events), &schemas.ResponsesResponseUsage{InputTokens: 12, TotalTokens: 12}, nil)...)

	var lifecycle []schemas.ResponsesStreamResponseType
	for _, event := range events {
		if event.Response == nil {
			continue
		}
		lifecycle = append(lifecycle, event.Type)
		data, err := schemas.Marshal(event)
		require.NoError(t, err)
		var wire struct {
			Response map[string]json.RawMessage `json:"response"`
		}
		require.NoError(t, json.Unmarshal(data, &wire))
		assert.Equal(t, "[]", string(wire.Response["output"]), "%s must carry output: [] — %s", event.Type, data)
	}
	assert.Equal(t, []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeCreated,
		schemas.ResponsesStreamResponseTypeInProgress,
		schemas.ResponsesStreamResponseTypeCompleted,
	}, lifecycle)
}

// TestFinalizeBedrockStream_UnmappedReasonLeavesStatusUnset keeps the streaming
// path aligned with the non-streaming mapping: an unmapped stop reason ends the
// stream as response.completed but must leave Status unset rather than asserting
// "completed".
func TestFinalizeBedrockStream_UnmappedReasonLeavesStatusUnset(t *testing.T) {
	state := bedrock.NewBedrockResponsesStreamState()
	state.StopReason = schemas.Ptr("some_unknown_reason")
	usage := &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 10, TotalTokens: 15}

	finalResponses := bedrock.FinalizeBedrockStream(state, 0, usage, nil)
	require.NotEmpty(t, finalResponses)

	terminal := finalResponses[len(finalResponses)-1]
	assert.Equal(t, schemas.ResponsesStreamResponseTypeCompleted, terminal.Type)
	require.NotNil(t, terminal.Response)
	assert.Nil(t, terminal.Response.Status, "unmapped stop reasons must leave Status unset, matching the non-streaming path")
	assert.Nil(t, terminal.Response.IncompleteDetails)
}

// TestFinalizeBedrockStream_ContentFilterIncomplete guards the streaming
// counterpart of the content-filter fix: when Bedrock's stopReason maps to
// content_filter / guardrail_intervened, the terminal SSE event must be
// response.incomplete carrying Status="incomplete" + IncompleteDetails.Reason
// "content_filter", so streaming consumers can detect the filtered turn instead
// of seeing a successful-looking response.completed.
func TestFinalizeBedrockStream_ContentFilterIncomplete(t *testing.T) {
	for _, stopReason := range []string{"content_filter", "guardrail_intervened"} {
		t.Run(stopReason, func(t *testing.T) {
			state := bedrock.NewBedrockResponsesStreamState()
			state.StopReason = schemas.Ptr(stopReason)
			usage := &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 0, TotalTokens: 5}

			finalResponses := bedrock.FinalizeBedrockStream(state, 0, usage, nil)
			require.NotEmpty(t, finalResponses)

			terminal := finalResponses[len(finalResponses)-1]
			assert.Equal(t, schemas.ResponsesStreamResponseTypeIncomplete, terminal.Type)
			require.NotNil(t, terminal.Response)
			require.NotNil(t, terminal.Response.Status)
			assert.Equal(t, schemas.ResponsesResponseStatusIncomplete, *terminal.Response.Status)
			require.NotNil(t, terminal.Response.IncompleteDetails)
			assert.Equal(t, schemas.ResponsesResponseIncompleteReasonContentFilter, terminal.Response.IncompleteDetails.Reason)
		})
	}
}

// TestBifrostToBedrockStopReasonReverseMapping tests the reverse conversion
// (BifrostResponsesResponse.StopReason → BedrockConverseResponse.StopReason).
func TestBifrostToBedrockStopReasonReverseMapping(t *testing.T) {
	t.Parallel()

	textOutput := []schemas.ResponsesMessage{
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{
						Type: schemas.ResponsesOutputMessageContentTypeText,
						Text: schemas.Ptr("Hello"),
					},
				},
			},
		},
	}

	tests := []struct {
		name              string
		stopReason        *string
		incompleteDetails *schemas.ResponsesResponseIncompleteDetails
		expectedBedrock   string
	}{
		{"Stop", schemas.Ptr("stop"), nil, "end_turn"},
		{"Length", schemas.Ptr("length"), nil, "max_tokens"},
		{"ToolCalls", schemas.Ptr("tool_calls"), nil, "tool_use"},
		{"ContentFilter", schemas.Ptr("content_filter"), nil, "content_filtered"},
		{"GuardrailIntervened", schemas.Ptr("guardrail_intervened"), nil, "guardrail_intervened"}, // passes through
		{"UnknownPassthrough", schemas.Ptr("some_unknown_reason"), nil, "some_unknown_reason"},    // passes through
		{
			// StopReason takes priority over IncompleteDetails
			name:              "StopReasonOverridesIncompleteDetails",
			stopReason:        schemas.Ptr("stop"),
			incompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: "max_tokens"},
			expectedBedrock:   "end_turn",
		},
		{
			// IncompleteDetails is used when StopReason is nil
			name:              "IncompleteDetailsFallback",
			stopReason:        nil,
			incompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: "max_tokens"},
			expectedBedrock:   "max_tokens",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := &schemas.BifrostResponsesResponse{
				Output:            textOutput,
				StopReason:        tt.stopReason,
				IncompleteDetails: tt.incompleteDetails,
			}

			actual, err := bedrock.ToBedrockConverseResponse(input)
			require.NoError(t, err)
			require.NotNil(t, actual)
			assert.Equal(t, tt.expectedBedrock, actual.StopReason,
				"Bifrost stop reason %v should reverse-map to Bedrock %q", tt.stopReason, tt.expectedBedrock)
		})
	}
}

func TestGuardrailConfigStreamProcessingMode(t *testing.T) {
	t.Parallel()

	t.Run("WithStreamProcessingMode", func(t *testing.T) {
		mode := "async"
		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Hello"),
					},
				},
			},
			Params: &schemas.ChatParameters{
				ExtraParams: map[string]interface{}{
					"guardrailConfig": map[string]interface{}{
						"guardrailIdentifier":  "test-guardrail",
						"guardrailVersion":     "1",
						"trace":                "enabled",
						"streamProcessingMode": mode,
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.GuardrailConfig)
		assert.Equal(t, "test-guardrail", result.GuardrailConfig.GuardrailIdentifier)
		assert.Equal(t, "1", result.GuardrailConfig.GuardrailVersion)
		require.NotNil(t, result.GuardrailConfig.Trace)
		assert.Equal(t, "enabled", *result.GuardrailConfig.Trace)
		require.NotNil(t, result.GuardrailConfig.StreamProcessingMode)
		assert.Equal(t, mode, *result.GuardrailConfig.StreamProcessingMode)
	})

	t.Run("WithoutStreamProcessingMode", func(t *testing.T) {
		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("Hello"),
					},
				},
			},
			Params: &schemas.ChatParameters{
				ExtraParams: map[string]interface{}{
					"guardrailConfig": map[string]interface{}{
						"guardrailIdentifier": "test-guardrail",
						"guardrailVersion":    "1",
					},
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.GuardrailConfig)
		assert.Nil(t, result.GuardrailConfig.StreamProcessingMode)
	})
}

func TestToolChoiceAutoHandling(t *testing.T) {
	t.Parallel()

	t.Run("AutoToolChoice_OmitsToolChoice", func(t *testing.T) {
		autoStr := "auto"
		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("What's the weather?"),
					},
				},
			},
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{
					{
						Type: schemas.ChatToolTypeFunction,
						Function: &schemas.ChatToolFunction{
							Name:        "get_weather",
							Description: schemas.Ptr("Get weather"),
							Parameters: &schemas.ToolFunctionParameters{
								Type:       "object",
								Properties: &testProps,
							},
						},
					},
				},
				ToolChoice: &schemas.ChatToolChoice{
					ChatToolChoiceStr: &autoStr,
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.ToolConfig)
		assert.Nil(t, result.ToolConfig.ToolChoice, "Auto tool choice should be omitted (nil) as it's the default")
	})

	t.Run("RequiredToolChoice_SetsAny", func(t *testing.T) {
		requiredStr := "required"
		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr("What's the weather?"),
					},
				},
			},
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{
					{
						Type: schemas.ChatToolTypeFunction,
						Function: &schemas.ChatToolFunction{
							Name:        "get_weather",
							Description: schemas.Ptr("Get weather"),
							Parameters: &schemas.ToolFunctionParameters{
								Type:       "object",
								Properties: &testProps,
							},
						},
					},
				},
				ToolChoice: &schemas.ChatToolChoice{
					ChatToolChoiceStr: &requiredStr,
				},
			},
		}

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.ToolConfig)
		require.NotNil(t, result.ToolConfig.ToolChoice)
		assert.NotNil(t, result.ToolConfig.ToolChoice.Any, "Required tool choice should map to Any")
	})
}

func TestDocumentFormatResponseMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		bedrockFormat    string
		expectedMimeType string
	}{
		{"PDF", "pdf", "application/pdf"},
		{"TXT", "txt", "text/plain"},
		{"Markdown", "md", "text/markdown"},
		{"HTML", "html", "text/html"},
		{"CSV", "csv", "text/csv"},
		{"DOC", "doc", "application/msword"},
		{"DOCX", "docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"XLS", "xls", "application/vnd.ms-excel"},
		{"XLSX", "xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{"Unknown", "xyz", "application/pdf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docBytes := "SGVsbG8=" // base64 "Hello"
			response := &bedrock.BedrockConverseResponse{
				Output: &bedrock.BedrockConverseOutput{
					Message: &bedrock.BedrockMessage{
						Role: bedrock.BedrockMessageRoleAssistant,
						Content: []bedrock.BedrockContentBlock{
							{
								Document: &bedrock.BedrockDocumentSource{
									Format: tt.bedrockFormat,
									Name:   "testdoc",
									Source: &bedrock.BedrockDocumentSourceData{
										Bytes: &docBytes,
									},
								},
							},
						},
					},
				},
				StopReason: "end_turn",
				Usage: &bedrock.BedrockTokenUsage{
					InputTokens:  10,
					OutputTokens: 5,
					TotalTokens:  15,
				},
			}

			bifrostResp, err := response.ToBifrostChatResponse(context.Background(), "test-model")
			require.NoError(t, err)
			require.NotNil(t, bifrostResp)
			require.Len(t, bifrostResp.Choices, 1)

			choice := bifrostResp.Choices[0]
			require.NotNil(t, choice.ChatNonStreamResponseChoice)
			require.NotNil(t, choice.ChatNonStreamResponseChoice.Message)
			require.NotNil(t, choice.ChatNonStreamResponseChoice.Message.Content)

			blocks := choice.ChatNonStreamResponseChoice.Message.Content.ContentBlocks
			require.Len(t, blocks, 1)
			assert.Equal(t, schemas.ChatContentBlockTypeFile, blocks[0].Type)
			require.NotNil(t, blocks[0].File)
			require.NotNil(t, blocks[0].File.FileType)
			assert.Equal(t, tt.expectedMimeType, *blocks[0].File.FileType,
				"Bedrock format %q should map to MIME type %q", tt.bedrockFormat, tt.expectedMimeType)
		})
	}
}

// TestDocumentFormatResponsesPathRoundTrip verifies that the Bedrock Converse
// responses path (Bedrock -> Bifrost -> Bedrock) preserves the document format
// for every Bedrock-supported format. This guards against the regression where
// xlsx/xls/doc/docx (and md/html/csv) collapsed to "pdf"/"txt" because the
// responses-path converters lagged behind the chat path. See issue #4622.
func TestDocumentFormatResponsesPathRoundTrip(t *testing.T) {
	t.Parallel()

	formats := []string{"pdf", "txt", "md", "html", "csv", "doc", "docx", "xls", "xlsx"}

	for _, format := range formats {
		t.Run(format, func(t *testing.T) {
			docBytes := "UEsDBA==" // arbitrary base64; only the format mapping is under test
			bedrockMessages := []bedrock.BedrockMessage{
				{
					Role: bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{
						{
							Document: &bedrock.BedrockDocumentSource{
								Format: format,
								Name:   "testdoc",
								Source: &bedrock.BedrockDocumentSourceData{
									Bytes: &docBytes,
								},
							},
						},
					},
				},
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			// Inbound: Bedrock -> Bifrost responses messages
			bifrostMessages := bedrock.ConvertBedrockMessagesToBifrostMessages(ctx, bedrockMessages, nil, false)
			require.NotEmpty(t, bifrostMessages, "expected at least one Bifrost message")

			// Outbound: Bifrost responses messages -> Bedrock
			roundTripped, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(ctx, anthropicModel, bifrostMessages, false)
			require.NoError(t, err)
			require.NotEmpty(t, roundTripped, "expected at least one Bedrock message after round-trip")

			// Locate the document block in the round-tripped output.
			var doc *bedrock.BedrockDocumentSource
			for _, msg := range roundTripped {
				for _, block := range msg.Content {
					if block.Document != nil {
						doc = block.Document
					}
				}
			}
			require.NotNil(t, doc, "document block should survive the round-trip")
			assert.Equal(t, format, doc.Format,
				"format %q should be preserved through the responses path, got %q", format, doc.Format)
		})
	}
}

// TestBedrockToolInputKeyOrderPreservation verifies that multiple parallel tool calls
// preserve the client's original key ordering after conversion to Bedrock format.
func TestBedrockToolInputKeyOrderPreservation(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Model: "anthropic.claude-3-sonnet",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							Index: 0,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_001"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"description":"Find references quickly","timeout":30000,"command":"grep -r auth_injector ."}`,
							},
						},
						{
							Index: 1,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_002"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"git diff main...HEAD --stat","description":"Show diff of commits"}`,
							},
						},
						{
							Index: 2,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_003"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"git log main..HEAD","description":"Show commits in branch"}`,
							},
						},
					},
				},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)

	// Collect all tool use content blocks from assistant messages
	var toolUseInputs []interface{}
	for _, msg := range result.Messages {
		for _, block := range msg.Content {
			if block.ToolUse != nil {
				toolUseInputs = append(toolUseInputs, block.ToolUse.Input)
			}
		}
	}

	require.Len(t, toolUseInputs, 3, "expected 3 tool use blocks")

	// Block 0: keys should be description, timeout, command (NOT alphabetical)
	json0, _ := json.Marshal(toolUseInputs[0])
	s0 := string(json0)
	descIdx0 := strings.Index(s0, `"description"`)
	timeIdx0 := strings.Index(s0, `"timeout"`)
	cmdIdx0 := strings.Index(s0, `"command"`)
	if descIdx0 < 0 || timeIdx0 < 0 || cmdIdx0 < 0 {
		t.Fatalf("block 0: missing expected key(s) in: %s", s0)
	}
	assert.True(t, descIdx0 < timeIdx0 && timeIdx0 < cmdIdx0,
		"block 0: key order not preserved, expected description < timeout < command in: %s", s0)

	// Block 1: keys should be command, description (NOT alphabetical)
	json1, _ := json.Marshal(toolUseInputs[1])
	s1 := string(json1)
	cmdIdx1 := strings.Index(s1, `"command"`)
	descIdx1 := strings.Index(s1, `"description"`)
	if cmdIdx1 < 0 || descIdx1 < 0 {
		t.Fatalf("block 1: missing expected key(s) in: %s", s1)
	}
	assert.True(t, cmdIdx1 < descIdx1,
		"block 1: key order not preserved, expected command < description in: %s", s1)

	// Block 2: keys should be command, description
	json2, _ := json.Marshal(toolUseInputs[2])
	s2 := string(json2)
	cmdIdx2 := strings.Index(s2, `"command"`)
	descIdx2 := strings.Index(s2, `"description"`)
	if cmdIdx2 < 0 || descIdx2 < 0 {
		t.Fatalf("block 2: missing expected key(s) in: %s", s2)
	}
	assert.True(t, cmdIdx2 < descIdx2,
		"block 2: key order not preserved, expected command < description in: %s", s2)
}

// TestToBedrockInvokeMessagesStreamResponse_NoDuplicateContentBlockStop verifies that
// ContentPartDone does not emit a content_block_stop event (only OutputItemDone does),
// preventing duplicate content_block_stop events in the stream. (Issue #2293)
func TestToBedrockInvokeMessagesStreamResponse_NoDuplicateContentBlockStop(t *testing.T) {
	ctx := &schemas.BifrostContext{}
	contentIdx := 0
	model := "anthropic.claude-sonnet-4-5-20250929-v1:0"

	// Simulate the sequence FinalizeBedrockStream emits for a text block:
	// 1. OutputTextDone  — should be skipped
	// 2. ContentPartDone — should be skipped (was previously emitting content_block_stop)
	// 3. OutputItemDone  — should emit content_block_stop
	events := []*schemas.BifrostResponsesStreamResponse{
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDone,
			ContentIndex: &contentIdx,
			ExtraFields:  schemas.BifrostResponseExtraFields{OriginalModelRequested: model},
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeContentPartDone,
			ContentIndex: &contentIdx,
			ExtraFields:  schemas.BifrostResponseExtraFields{OriginalModelRequested: model},
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			ContentIndex: &contentIdx,
			ExtraFields:  schemas.BifrostResponseExtraFields{OriginalModelRequested: model},
		},
	}

	type bedrockChunk struct {
		InvokeModelRawChunks [][]byte `json:"invokeModelRawChunks"`
	}

	var stopCount int
	for _, ev := range events {
		_, result, err := bedrock.ToBedrockInvokeMessagesStreamResponse(ctx, ev)
		require.NoError(t, err)
		if result == nil {
			continue
		}
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		var chunk bedrockChunk
		require.NoError(t, json.Unmarshal(raw, &chunk))
		for _, rawChunk := range chunk.InvokeModelRawChunks {
			if strings.Contains(string(rawChunk), "content_block_stop") {
				stopCount++
			}
		}
	}

	assert.Equal(t, 1, stopCount, "expected exactly one content_block_stop event, got %d", stopCount)
}

func TestToolResultImageContentResponsesAPI(t *testing.T) {
	// Minimal 1x1 red PNG
	pngBase64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"

	t.Run("ImageBlockPreservedInToolResult", func(t *testing.T) {
		input := []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tooluse_screenshot_001"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeImage,
								ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
									ImageURL: schemas.Ptr("data:image/png;base64," + pngBase64),
								},
							},
						},
					},
				},
			},
		}

		messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, false)
		require.NoError(t, err)
		require.Len(t, messages, 1)

		toolResultMsg := messages[0]
		assert.Equal(t, bedrock.BedrockMessageRoleUser, toolResultMsg.Role)
		require.Len(t, toolResultMsg.Content, 1)

		toolResult := toolResultMsg.Content[0].ToolResult
		require.NotNil(t, toolResult, "expected tool result in content block")
		assert.Equal(t, "tooluse_screenshot_001", toolResult.ToolUseID)
		require.Len(t, toolResult.Content, 1, "tool result should contain exactly one content block")

		imageBlock := toolResult.Content[0]
		require.NotNil(t, imageBlock.Image, "tool result content should be an image")
		assert.Equal(t, "png", imageBlock.Image.Format)
		require.NotNil(t, imageBlock.Image.Source.Bytes)
		assert.Equal(t, pngBase64, *imageBlock.Image.Source.Bytes)
	})

	t.Run("MixedTextAndImageBlocksPreserved", func(t *testing.T) {
		input := []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tooluse_mixed_002"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesOutputMessageContentTypeText,
								Text: schemas.Ptr("Screenshot captured successfully"),
							},
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeImage,
								ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
									ImageURL: schemas.Ptr("data:image/png;base64," + pngBase64),
								},
							},
						},
					},
				},
			},
		}

		messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, false)
		require.NoError(t, err)
		require.Len(t, messages, 1)

		toolResult := messages[0].Content[0].ToolResult
		require.NotNil(t, toolResult)
		require.Len(t, toolResult.Content, 2, "both text and image blocks should be preserved")

		assert.NotNil(t, toolResult.Content[0].Text, "first block should be text")
		assert.NotNil(t, toolResult.Content[1].Image, "second block should be image")
		assert.Equal(t, "png", toolResult.Content[1].Image.Format)
	})

	t.Run("RemoteURLImageGracefullyDropped", func(t *testing.T) {
		input := []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tooluse_remote_003"),
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeImage,
								ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
									ImageURL: schemas.Ptr("https://example.com/screenshot.png"),
								},
							},
						},
					},
				},
			},
		}

		messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, false)
		require.NoError(t, err)
		require.Len(t, messages, 1)

		toolResult := messages[0].Content[0].ToolResult
		require.NotNil(t, toolResult)
		assert.Empty(t, toolResult.Content, "remote URL image should be dropped (Bedrock only supports base64)")
	})
}

// TestBedrockLlamaChatStructuredOutputOmitsForcedToolChoice locks in the
// per-model gate for Meta Llama on Bedrock. Bedrock Converse rejects
// `toolConfig.toolChoice.tool` on Llama variants with HTTP 400
// ("This model doesn't support the toolConfig.toolChoice.tool field. Remove
// toolConfig.toolChoice.tool and try again."). The synthetic `bf_so_*` tool
// is still injected — Llama receives a single tool to call — but no forced
// tool_choice is emitted. With one tool bound and Bedrock's default "auto"
// behavior, the structured-output contract is preserved (the model has
// exactly one tool it can call, so "any" and "the named one" converge).
//
// See per-model support matrix at
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
// and the langchain-aws ChatBedrockConverse implementation
// (`supports_tool_choice_values`) for prior art that ships the same gate.
func TestBedrockLlamaChatStructuredOutputOmitsForcedToolChoice(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "PlannerOutput",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent": map[string]any{"type": "string"},
				},
				"required": []any{"intent"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "us.meta.llama4-maverick-17b-instruct-v1:0",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("classify this message"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Positive: synthetic bf_so_* tool still injected so the model has the
	// schema available to call.
	require.NotNil(t, result.ToolConfig, "expected toolConfig with synthetic bf_so_* tool")
	require.NotEmpty(t, result.ToolConfig.Tools, "expected at least one tool (the synthetic bf_so_*)")
	require.NotNil(t, result.ToolConfig.Tools[0].ToolSpec, "expected ToolSpec on synthetic tool")
	assert.Contains(t, result.ToolConfig.Tools[0].ToolSpec.Name, "bf_so_", "expected synthetic bf_so_* tool to be present")
	assert.Equal(t, "bf_so_PlannerOutput", result.ToolConfig.Tools[0].ToolSpec.Name)

	// Negative: NO forced tool_choice on Llama. With one tool bound, Bedrock's
	// default "auto" produces equivalent behavior without triggering the
	// 400 ValidationException.
	assert.Nil(t, result.ToolConfig.ToolChoice, "expected NO forced tool_choice on Llama (Bedrock Converse rejects toolChoice.tool)")
}

// TestBedrockNonLlamaChatStructuredOutputForcesToolChoice is the regression
// guard for the non-Llama side of the gate added in
// TestBedrockLlamaChatStructuredOutputOmitsForcedToolChoice. Non-Llama models
// (Anthropic, Nova, etc.) MUST continue to receive the forced tool_choice
// pinning the synthetic bf_so_* tool — that's the contract that makes
// structured output reliable on those families.
func TestBedrockNonLlamaChatStructuredOutputForcesToolChoice(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "PlannerOutput",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent": map[string]any{"type": "string"},
				},
				"required": []any{"intent"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Model: "us.amazon.nova-pro-v1:0",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("classify this message"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)

	require.NotNil(t, result.ToolConfig, "expected toolConfig with synthetic bf_so_* tool")
	require.NotEmpty(t, result.ToolConfig.Tools, "expected at least one tool")
	require.NotNil(t, result.ToolConfig.ToolChoice, "expected forced tool_choice on non-Llama models")
	require.NotNil(t, result.ToolConfig.ToolChoice.Tool, "expected tool_choice to target a specific tool")
	assert.Equal(t, "bf_so_PlannerOutput", result.ToolConfig.ToolChoice.Tool.Name)
}

// TestToBedrockResponsesRequest_LlamaStructuredOutputOmitsForcedToolChoice
// is the responses-path twin of
// TestBedrockLlamaChatStructuredOutputOmitsForcedToolChoice. The OpenAI
// Responses API surface routes structured output via Params.Text.Format
// rather than Params.ResponseFormat, but lands at the same Bedrock Converse
// constraint: toolChoice.tool is rejected on Llama.
func TestToBedrockResponsesRequest_LlamaStructuredOutputOmitsForcedToolChoice(t *testing.T) {
	schemaObj := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(
			schemas.KV("intent", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
		)),
		schemas.KV("required", []string{"intent"}),
	)

	req := &schemas.BifrostResponsesRequest{
		Model: "us.meta.llama4-maverick-17b-instruct-v1:0",
		Params: &schemas.ResponsesParameters{
			Text: &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_schema",
					Name: schemas.Ptr("PlannerOutput"),
					JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
						Schema: &schemas.JSONSchemaOrBool{SchemaMap: schemaObj},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	// Positive: synthetic bf_so_* tool still injected.
	require.NotNil(t, bedrockReq.ToolConfig, "expected toolConfig with synthetic bf_so_* tool")
	require.NotEmpty(t, bedrockReq.ToolConfig.Tools, "expected at least one tool (the synthetic bf_so_*)")
	require.NotNil(t, bedrockReq.ToolConfig.Tools[0].ToolSpec, "expected ToolSpec on synthetic tool")
	assert.Contains(t, bedrockReq.ToolConfig.Tools[0].ToolSpec.Name, "bf_so_", "expected synthetic bf_so_* tool to be present")

	// Negative: no forced tool_choice on Llama for the Responses API path either.
	assert.Nil(t, bedrockReq.ToolConfig.ToolChoice, "expected NO forced tool_choice on Llama (Bedrock Converse rejects toolChoice.tool)")
}

// TestBedrockLlamaConvertToolConfigOmitsForcedToolChoice exercises the
// defense-in-depth gate at the bind_tools entry point. Callers that pass an
// explicit `tool_choice = {"type": "function", "function": {"name": "X"}}`
// (the OpenAI SDK shape; emitted by some LangChain bind_tools callers) hit
// `convertToolChoice` -> `BedrockToolChoice{Tool: ...}` rather than the
// synthetic-tool path. The same Llama 400 applies, and the same gate
// applies: drop the forced specific-tool pin and let the model "auto"
// choose from the bound tool list.
func TestBedrockLlamaConvertToolConfigOmitsForcedToolChoice(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Model: "us.meta.llama4-maverick-17b-instruct-v1:0",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr("classify this message"),
				},
			},
		},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:        "PlannerOutput",
						Description: schemas.Ptr("Return the planner output as JSON"),
					},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type: schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{
						Name: "PlannerOutput",
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Positive: tools list survives intact.
	require.NotNil(t, result.ToolConfig)
	require.Len(t, result.ToolConfig.Tools, 1)
	require.NotNil(t, result.ToolConfig.Tools[0].ToolSpec)
	assert.Equal(t, "PlannerOutput", result.ToolConfig.Tools[0].ToolSpec.Name)

	// Negative: forced specific-tool selection dropped on Llama.
	assert.Nil(t, result.ToolConfig.ToolChoice, "expected NO forced tool_choice on Llama (Bedrock Converse rejects toolChoice.tool)")
}

// TestToBedrockResponsesRequest_LlamaConvertResponsesToolChoiceOmitsForcedToolChoice
// is the responses-path twin of
// TestBedrockLlamaConvertToolConfigOmitsForcedToolChoice. The Responses API
// surface routes explicit tool_choice through
// `convertResponsesToolChoice`, which yields `BedrockToolChoice{Tool: ...}`
// for `{"type": "function", "name": "X"}`. The same Llama 400 applies, and
// the same gate must apply: drop the forced specific-tool pin so the request
// passes Bedrock's per-model toolChoice support matrix.
func TestToBedrockResponsesRequest_LlamaConvertResponsesToolChoiceOmitsForcedToolChoice(t *testing.T) {
	toolName := "PlannerOutput"
	req := &schemas.BifrostResponsesRequest{
		Model: "us.meta.llama4-maverick-17b-instruct-v1:0",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: &toolName,
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{
							Type:       "object",
							Properties: &schemas.OrderedMap{},
						},
					},
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: &toolName,
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	// Positive: explicit tools list still present.
	require.NotNil(t, bedrockReq.ToolConfig)
	require.Len(t, bedrockReq.ToolConfig.Tools, 1)
	require.NotNil(t, bedrockReq.ToolConfig.Tools[0].ToolSpec)
	assert.Equal(t, toolName, bedrockReq.ToolConfig.Tools[0].ToolSpec.Name)

	// Negative: forced specific-tool selection dropped on Llama.
	assert.Nil(t, bedrockReq.ToolConfig.ToolChoice, "expected NO forced tool_choice on Llama (Bedrock Converse rejects toolChoice.tool)")
}

// TestToBedrockResponsesRequest_NonLlamaConvertResponsesToolChoiceForcesToolChoice
// is the regression guard for the Llama gate above: Nova / Anthropic must
// still receive the explicit forced tool_choice when callers ask for it on
// the Responses API path.
func TestToBedrockResponsesRequest_NonLlamaConvertResponsesToolChoiceForcesToolChoice(t *testing.T) {
	toolName := "PlannerOutput"
	req := &schemas.BifrostResponsesRequest{
		Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: &toolName,
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{
							Type:       "object",
							Properties: &schemas.OrderedMap{},
						},
					},
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: &toolName,
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, bedrockReq)

	// Anthropic / Nova still get the forced specific-tool selection — the
	// Llama gate must not over-fire on supported model families.
	require.NotNil(t, bedrockReq.ToolConfig)
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice)
	require.NotNil(t, bedrockReq.ToolConfig.ToolChoice.Tool, "expected forced tool_choice for non-Llama models")
	assert.Equal(t, toolName, bedrockReq.ToolConfig.ToolChoice.Tool.Name)
}

func TestToBedrockChatCompletionRequest_AliasesLongMCPToolNames(t *testing.T) {
	toolName := "mcp__plugin_chrome-devtools-mcp_chrome-devtools__list_network_requests"
	req := &schemas.BifrostChatRequest{
		Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("use devtools")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        toolName,
					Description: schemas.Ptr("List network requests"),
				},
			}},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: toolName},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.ToolConfig)
	require.Len(t, result.ToolConfig.Tools, 1)

	alias := result.ToolConfig.Tools[0].ToolSpec.Name
	require.LessOrEqual(t, len(alias), 64)
	assert.NotEqual(t, toolName, alias)
	assert.Contains(t, alias, "_list_network_requests")
	assert.Regexp(t, `^[A-Za-z0-9_-]{1,64}$`, alias)
	assert.Regexp(t, `^t[0-9a-f]{8}_`, alias)
	require.NotNil(t, result.ToolConfig.ToolChoice)
	require.NotNil(t, result.ToolConfig.ToolChoice.Tool)
	assert.Equal(t, alias, result.ToolConfig.ToolChoice.Tool.Name)
}

func TestToBedrockChatCompletionRequest_AliasesToolNamesWithInvalidChars(t *testing.T) {
	// Short name (<=64 chars) but with characters disallowed by Bedrock's
	// `[a-zA-Z0-9_-]{1,64}` tool-name pattern. It must still be aliased into a
	// Bedrock-valid name rather than passed through unchanged.
	toolName := "search files/in dir:now.fast"
	require.LessOrEqual(t, len(toolName), 64)
	req := &schemas.BifrostChatRequest{
		Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("search")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        toolName,
					Description: schemas.Ptr("Search files"),
				},
			}},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: toolName},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.ToolConfig)
	require.Len(t, result.ToolConfig.Tools, 1)

	alias := result.ToolConfig.Tools[0].ToolSpec.Name
	assert.NotEqual(t, toolName, alias, "name with disallowed chars must be aliased")
	assert.Regexp(t, `^[A-Za-z0-9_-]{1,64}$`, alias)
	assert.Regexp(t, `^t[0-9a-f]{8}_`, alias)
	require.NotNil(t, result.ToolConfig.ToolChoice)
	require.NotNil(t, result.ToolConfig.ToolChoice.Tool)
	assert.Equal(t, alias, result.ToolConfig.ToolChoice.Tool.Name)
}

func TestBedrockToBifrostChatResponse_RestoresAliasedToolName(t *testing.T) {
	toolName := "mcp__plugin_chrome-devtools-mcp_chrome-devtools__list_network_requests"
	req := &schemas.BifrostChatRequest{
		Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("use devtools")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: toolName},
			}},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)
	alias := result.ToolConfig.Tools[0].ToolSpec.Name

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{{
					ToolUse: &bedrock.BedrockToolUse{
						ToolUseID: "tooluse_123",
						Name:      alias,
						Input:     json.RawMessage(`{"limit":10}`),
					},
				}},
			},
		},
	}

	converted, err := response.ToBifrostChatResponse(ctx, req.Model)
	require.NoError(t, err)
	require.Len(t, converted.Choices, 1)
	toolCalls := converted.Choices[0].ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ToolCalls
	require.Len(t, toolCalls, 1)
	require.NotNil(t, toolCalls[0].Function.Name)
	assert.Equal(t, toolName, *toolCalls[0].Function.Name)
}

func TestToBedrockResponsesRequest_AliasesLongMCPToolNames(t *testing.T) {
	toolName := "mcp__bifrost-this-is-imp-nasdkjadk-kanbsdjkabdkjbaskjdbasdaskjdbajksdkas__notion-notion-search"
	req := &schemas.BifrostResponsesRequest{
		Model: "us.anthropic.claude-opus-4-7",
		Input: []schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{
				ContentStr: schemas.Ptr("search docs for openai"),
			},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:        schemas.ResponsesToolTypeFunction,
				Name:        &toolName,
				Description: schemas.Ptr("Search Notion"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{
					Parameters: &schemas.ToolFunctionParameters{
						Type:       "object",
						Properties: schemas.NewOrderedMap(),
					},
				},
			}},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: &toolName,
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.ToolConfig)
	require.Len(t, result.ToolConfig.Tools, 1)

	alias := result.ToolConfig.Tools[0].ToolSpec.Name
	require.LessOrEqual(t, len(alias), 64)
	assert.NotEqual(t, toolName, alias)
	assert.Contains(t, alias, "_notion-notion-search")
	assert.Regexp(t, `^[A-Za-z0-9_-]{1,64}$`, alias)
	assert.Regexp(t, `^t[0-9a-f]{8}_`, alias)
	require.NotNil(t, result.ToolConfig.ToolChoice)
	require.NotNil(t, result.ToolConfig.ToolChoice.Tool)
	assert.Equal(t, alias, result.ToolConfig.ToolChoice.Tool.Name)
}

func TestBedrockToBifrostResponsesResponse_RestoresAliasedToolName(t *testing.T) {
	toolName := "mcp__bifrost-this-is-imp-nasdkjadk-kanbsdjkabdkjbaskjdbasdaskjdbajksdkas__notion-notion-search"
	req := &schemas.BifrostResponsesRequest{
		Model: "us.anthropic.claude-opus-4-7",
		Input: []schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{
				ContentStr: schemas.Ptr("search docs for openai"),
			},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  &toolName,
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			}},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)
	alias := result.ToolConfig.Tools[0].ToolSpec.Name

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{{
					ToolUse: &bedrock.BedrockToolUse{
						ToolUseID: "tooluse_456",
						Name:      alias,
						Input:     json.RawMessage(`{"query":"openai"}`),
					},
				}},
			},
		},
	}

	converted, err := response.ToBifrostResponsesResponse(ctx)
	require.NoError(t, err)
	require.Len(t, converted.Output, 1)
	require.NotNil(t, converted.Output[0].ResponsesToolMessage)
	require.NotNil(t, converted.Output[0].ResponsesToolMessage.Name)
	assert.Equal(t, toolName, *converted.Output[0].ResponsesToolMessage.Name)
}

// ---------------------------------------------------------------------------
// Structured output (response_format: json_schema) round-trip tests – Bedrock
// ---------------------------------------------------------------------------

// TestBedrockToBifrostChatResponse_StructuredOutput_FinishReasonStop verifies that when
// the model returns only the synthetic bf_so_* tool block (no real tool calls),
// finish_reason is mapped to "stop", not "tool_calls".
func TestBedrockToBifrostChatResponse_StructuredOutput_FinishReasonStop(t *testing.T) {
	const soToolName = "bf_so_my_schema"

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_001",
							Name:      soToolName,
							Input:     json.RawMessage(`{"color":"blue","animal":"fox"}`),
						},
					},
				},
			},
		},
		Usage: &bedrock.BedrockTokenUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result, err := response.ToBifrostChatResponse(ctx, "claude-opus-4-6")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Choices, 1, "expected exactly one choice")

	choice := result.Choices[0]
	require.NotNil(t, choice.ChatNonStreamResponseChoice, "expected non-streaming response choice")

	// Content must be the JSON from the SO tool.
	msg := choice.ChatNonStreamResponseChoice.Message
	assert.NotNil(t, msg.Content.ContentStr, "expected ContentStr to be set from SO tool input")

	// No real tool calls should be surfaced.
	if msg.ChatAssistantMessage != nil {
		assert.Empty(t, msg.ChatAssistantMessage.ToolCalls, "expected no tool calls in output")
	}

	// Finish reason must be "stop", not "tool_calls".
	require.NotNil(t, choice.FinishReason)
	assert.Equal(t, string(schemas.BifrostFinishReasonStop), *choice.FinishReason,
		"expected finish_reason=stop when only SO tool was consumed")
}

// TestBedrockToBifrostChatResponse_StructuredOutput_MixedWithRealTools verifies that
// when both the SO tool and a real tool call appear in the response, finish_reason
// remains "tool_calls" so the caller knows to handle the real tool.
func TestBedrockToBifrostChatResponse_StructuredOutput_MixedWithRealTools(t *testing.T) {
	const soToolName = "bf_so_my_schema"

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_001",
							Name:      soToolName,
							Input:     json.RawMessage(`{"color":"blue","animal":"fox"}`),
						},
					},
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_real_001",
							Name:      "get_weather",
							Input:     json.RawMessage(`{"location":"NYC"}`),
						},
					},
				},
			},
		},
		Usage: &bedrock.BedrockTokenUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result, err := response.ToBifrostChatResponse(ctx, "claude-opus-4-6")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Choices, 1, "expected exactly one choice")

	choice := result.Choices[0]
	require.NotNil(t, choice.ChatNonStreamResponseChoice, "expected non-streaming response choice")

	// The real tool call must be surfaced.
	msg := choice.ChatNonStreamResponseChoice.Message
	require.NotNil(t, msg.ChatAssistantMessage)
	assert.NotEmpty(t, msg.ChatAssistantMessage.ToolCalls, "expected real tool calls to be present")

	// Finish reason must remain "tool_calls".
	require.NotNil(t, choice.FinishReason)
	assert.Equal(t, string(schemas.BifrostFinishReasonToolCalls), *choice.FinishReason,
		"expected finish_reason=tool_calls when real tool calls are also present")
}

// TestBedrockToBifrostResponsesResponse_StructuredOutput_FinishReasonStop verifies that
// ToBifrostResponsesResponse maps stop_reason to "stop" (not "tool_calls") when only the
// synthetic SO tool was consumed.
func TestBedrockToBifrostResponsesResponse_StructuredOutput_FinishReasonStop(t *testing.T) {
	const soToolName = "bf_so_user_info"

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_001",
							Name:      soToolName,
							Input:     json.RawMessage(`{"name":"John Doe","age":28,"city":"Pune"}`),
						},
					},
				},
			},
		},
		Usage: &bedrock.BedrockTokenUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result, err := response.ToBifrostResponsesResponse(ctx)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.StopReason)
	assert.Equal(t, "stop", *result.StopReason,
		"expected stop_reason=stop when only SO tool was consumed")
}

// TestBedrockToBifrostResponsesResponse_StructuredOutput_MixedWithRealTools verifies that
// stop_reason stays "tool_calls" when both the SO tool and a real tool call are present.
func TestBedrockToBifrostResponsesResponse_StructuredOutput_MixedWithRealTools(t *testing.T) {
	const soToolName = "bf_so_user_info"

	response := &bedrock.BedrockConverseResponse{
		StopReason: "tool_use",
		Output: &bedrock.BedrockConverseOutput{
			Message: &bedrock.BedrockMessage{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_001",
							Name:      soToolName,
							Input:     json.RawMessage(`{"name":"John Doe","age":28,"city":"Pune"}`),
						},
					},
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "toolu_real_001",
							Name:      "get_weather",
							Input:     json.RawMessage(`{"location":"Pune"}`),
						},
					},
				},
			},
		},
		Usage: &bedrock.BedrockTokenUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result, err := response.ToBifrostResponsesResponse(ctx)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.StopReason)
	assert.Equal(t, "tool_calls", *result.StopReason,
		"expected stop_reason=tool_calls when real tool calls are also present")
}

// TestBedrockSearchResultToolResultRoundTrip is the regression gate for
// https://github.com/maximhq/bifrost/issues/3537 — a Bedrock-native passthrough
// request containing toolResult.content[].searchResult must survive
// ToBifrostResponsesRequest → ToBedrockResponsesRequest with all fields intact.
// Pre-fix, the SearchResult field is dropped during JSON unmarshal and the
// outbound request shows toolResult.content = [{"text": ""}].
func TestBedrockSearchResultToolResultRoundTrip(t *testing.T) {
	original := &bedrock.BedrockConverseRequest{
		ModelID: "anthropic.claude-sonnet-4-5",
		Messages: []bedrock.BedrockMessage{
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{Text: schemas.Ptr("What is Apptio?")},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "tooluse_a4rBqeZNRTKj2lTskvaO4H",
							Name:      "RAGRequest",
							Input:     json.RawMessage(`{"query":"What is Apptio?"}`),
						},
					},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolResult: &bedrock.BedrockToolResult{
							ToolUseID: "tooluse_a4rBqeZNRTKj2lTskvaO4H",
							Status:    schemas.Ptr("success"),
							Content: []bedrock.BedrockContentBlock{
								{
									SearchResult: &bedrock.BedrockSearchResultBlock{
										Source: "Great Source of Information About Apptio",
										Title:  "12adbd74-46bd-4a88-88b2-0048755f6eb5",
										Content: []bedrock.BedrockSearchResultContent{
											{Text: "Apptio is a company that makes calls to Bedrock using passthrough APIs via Bifrost"},
										},
										Citations: &bedrock.BedrockCitationsConfig{Enabled: true},
									},
								},
							},
						},
					},
				},
			},
		},
		System: []bedrock.BedrockSystemMessage{
			{Text: schemas.Ptr("Do not rely on your knowledge to answer. Use only the tool results.")},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// First leg: Bedrock → Bifrost intermediate.
	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)

	// Second leg: Bifrost intermediate → Bedrock.
	rebuilt, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, rebuilt)

	// Locate the rebuilt toolResult content block (its position may shift
	// because the converter groups assistant tool calls and user tool results
	// by state-machine emission, but a toolResult with our toolUseId must exist).
	var got *bedrock.BedrockSearchResultBlock
	for _, msg := range rebuilt.Messages {
		for _, block := range msg.Content {
			if block.ToolResult == nil {
				continue
			}
			if block.ToolResult.ToolUseID != "tooluse_a4rBqeZNRTKj2lTskvaO4H" {
				continue
			}
			for _, c := range block.ToolResult.Content {
				if c.SearchResult != nil {
					got = c.SearchResult
					break
				}
			}
		}
	}

	require.NotNil(t, got, "expected toolResult.content[].searchResult to round-trip; got nil (regression of #3537)")
	assert.Equal(t, "Great Source of Information About Apptio", got.Source)
	assert.Equal(t, "12adbd74-46bd-4a88-88b2-0048755f6eb5", got.Title)
	require.Len(t, got.Content, 1)
	assert.Equal(t, "Apptio is a company that makes calls to Bedrock using passthrough APIs via Bifrost", got.Content[0].Text)
	require.NotNil(t, got.Citations)
	assert.True(t, got.Citations.Enabled)
}

// TestBedrockVideoToolResultRoundTrip verifies that a video block inside
// toolResult.content survives ToBifrostResponsesRequest → ToBedrockResponsesRequest
// via the same sentinel-envelope mechanism that preserves searchResult. Without
// the schema fix + envelope trigger extension, Video is silently dropped at JSON
// unmarshal and the outbound request carries an empty text block instead.
func TestBedrockVideoToolResultRoundTrip(t *testing.T) {
	// Smallest plausible base64 payload — content doesn't matter for the round-trip,
	// only that the Video struct is preserved verbatim.
	videoBytes := "AAAA"

	original := &bedrock.BedrockConverseRequest{
		ModelID: "anthropic.claude-sonnet-4-5",
		Messages: []bedrock.BedrockMessage{
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{Text: schemas.Ptr("Describe the attached clip.")},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "tooluse_video_xyz",
							Name:      "FetchClip",
							Input:     json.RawMessage(`{"id":"abc"}`),
						},
					},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolResult: &bedrock.BedrockToolResult{
							ToolUseID: "tooluse_video_xyz",
							Status:    schemas.Ptr("success"),
							Content: []bedrock.BedrockContentBlock{
								{
									Video: &bedrock.BedrockVideoBlock{
										Format: "mp4",
										Source: bedrock.BedrockVideoSource{
											Bytes: &videoBytes,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)

	rebuilt, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, rebuilt)

	var got *bedrock.BedrockVideoBlock
	for _, msg := range rebuilt.Messages {
		for _, block := range msg.Content {
			if block.ToolResult == nil || block.ToolResult.ToolUseID != "tooluse_video_xyz" {
				continue
			}
			for _, c := range block.ToolResult.Content {
				if c.Video != nil {
					got = c.Video
					break
				}
			}
		}
	}

	require.NotNil(t, got, "expected toolResult.content[].video to round-trip; got nil")
	assert.Equal(t, "mp4", got.Format)
	require.NotNil(t, got.Source.Bytes)
	assert.Equal(t, videoBytes, *got.Source.Bytes)
	assert.Nil(t, got.Source.S3Location, "expected union member s3Location to be nil when bytes is set")
}

// TestBedrockMixedBlockToolResultRoundTrip covers a toolResult.content array that
// mixes a representable block (text) with an unrepresentable one (searchResult).
// Because the envelope path triggers on *any* unrepresentable block and serializes
// the entire content array, the whole array is bundled and must be decoded back
// intact — both blocks, in order. This guards against the decode leg dropping the
// representable block (or vice-versa) when the two are interleaved.
func TestBedrockMixedBlockToolResultRoundTrip(t *testing.T) {
	original := &bedrock.BedrockConverseRequest{
		ModelID: "anthropic.claude-sonnet-4-5",
		Messages: []bedrock.BedrockMessage{
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{Text: schemas.Ptr("What is Apptio?")},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleAssistant,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolUse: &bedrock.BedrockToolUse{
							ToolUseID: "tooluse_mixed_blocks",
							Name:      "RAGRequest",
							Input:     json.RawMessage(`{"query":"What is Apptio?"}`),
						},
					},
				},
			},
			{
				Role: bedrock.BedrockMessageRoleUser,
				Content: []bedrock.BedrockContentBlock{
					{
						ToolResult: &bedrock.BedrockToolResult{
							ToolUseID: "tooluse_mixed_blocks",
							Status:    schemas.Ptr("success"),
							Content: []bedrock.BedrockContentBlock{
								{Text: schemas.Ptr("Summary: Apptio is a Bedrock passthrough customer.")},
								{
									SearchResult: &bedrock.BedrockSearchResultBlock{
										Source: "Great Source of Information About Apptio",
										Title:  "12adbd74-46bd-4a88-88b2-0048755f6eb5",
										Content: []bedrock.BedrockSearchResultContent{
											{Text: "Apptio is a company that makes calls to Bedrock using passthrough APIs via Bifrost"},
										},
										Citations: &bedrock.BedrockCitationsConfig{Enabled: true},
									},
								},
							},
						},
					},
				},
			},
		},
		System: []bedrock.BedrockSystemMessage{
			{Text: schemas.Ptr("Do not rely on your knowledge to answer. Use only the tool results.")},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)

	rebuilt, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, rebuilt)

	// Locate the rebuilt toolResult content array for our toolUseId.
	var gotContent []bedrock.BedrockContentBlock
	for _, msg := range rebuilt.Messages {
		for _, block := range msg.Content {
			if block.ToolResult == nil || block.ToolResult.ToolUseID != "tooluse_mixed_blocks" {
				continue
			}
			gotContent = block.ToolResult.Content
		}
	}

	require.NotNil(t, gotContent, "expected toolResult with our toolUseId to round-trip; got nil")
	require.Len(t, gotContent, 2, "expected both the text and searchResult blocks to survive the round-trip")

	// Order is preserved: the envelope is a JSON array, so block[0] is the text
	// block and block[1] is the searchResult block.
	require.NotNil(t, gotContent[0].Text, "expected first block to remain a text block")
	assert.Equal(t, "Summary: Apptio is a Bedrock passthrough customer.", *gotContent[0].Text)
	assert.Nil(t, gotContent[0].SearchResult, "text block must not gain a searchResult")

	got := gotContent[1].SearchResult
	require.NotNil(t, got, "expected second block to remain a searchResult block")
	assert.Nil(t, gotContent[1].Text, "searchResult block must not gain a text field")
	assert.Equal(t, "Great Source of Information About Apptio", got.Source)
	assert.Equal(t, "12adbd74-46bd-4a88-88b2-0048755f6eb5", got.Title)
	require.Len(t, got.Content, 1)
	assert.Equal(t, "Apptio is a company that makes calls to Bedrock using passthrough APIs via Bifrost", got.Content[0].Text)
	require.NotNil(t, got.Citations)
	assert.True(t, got.Citations.Enabled)
}

// systemReminderTextMsg builds a role=system message with a single text block.
func systemReminderTextMsg(text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr(text)},
			},
		},
	}
}

// userReminderTextMsg builds a role=user message with a single text block.
func userReminderTextMsg(text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr(text)},
			},
		},
	}
}

// TestMidConversationSystemReminderStaysInline verifies that only the leading run of
// role=system messages is hoisted into Bedrock's top-level system block. Reminders that
// Claude Code injects mid-conversation (also role=system) must stay inline as user
// messages, otherwise they grow the system block in front of the cached conversation
// prefix and break Bedrock prompt caching (collapsing reads to the tools/system floor).
func TestMidConversationSystemReminderStaysInline(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."), // leading system prompt
		userReminderTextMsg("first user turn"),
		systemReminderTextMsg("The task tools haven't been used recently."), // injected reminder
		userReminderTextMsg("second user turn"),
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	// Only the leading system prompt should be hoisted into the system block.
	require.Len(t, systemMessages, 1, "only the leading system prompt belongs in the system block")
	require.NotNil(t, systemMessages[0].Text)
	assert.Equal(t, "You are Claude Code.", *systemMessages[0].Text)

	// The injected reminder stays inline as user content. Because it is rendered as a user
	// message between two user turns, the consecutive-same-role merge folds all three into a
	// single user message — preserving order. The key invariant is that the reminder text is
	// NOT in the system block and appears in chronological order in the conversation.
	require.Len(t, messages, 1, "three consecutive user-role messages merge into one")
	assert.Equal(t, bedrock.BedrockMessageRoleUser, messages[0].Role)
	require.Len(t, messages[0].Content, 3)
	require.NotNil(t, messages[0].Content[0].Text)
	assert.Equal(t, "first user turn", *messages[0].Content[0].Text)
	require.NotNil(t, messages[0].Content[1].Text)
	assert.Equal(t, "<system-reminder>\nThe task tools haven't been used recently.\n</system-reminder>",
		*messages[0].Content[1].Text, "reminder must stay inline at its position, wrapped")
	require.NotNil(t, messages[0].Content[2].Text)
	assert.Equal(t, "second user turn", *messages[0].Content[2].Text)
}

// TestHoistEverythingModeStillHoistsAllSystemMessages pins the inlineSystemReminders=false mode.
// No request path uses it any more (ToBedrockResponsesRequest inlines mid-conversation reminders
// for every model family, because Bedrock's prompt cache is prefix-based for every model that
// has one); it survives only for rendering a stored response back into a Converse shape, and
// that caller must keep getting the hoist-everything wire shape.
func TestHoistEverythingModeStillHoistsAllSystemMessages(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are a helpful assistant."), // leading system prompt
		userReminderTextMsg("first user turn"),
		systemReminderTextMsg("Mid-conversation reminder."), // would be inlined for Anthropic
		userReminderTextMsg("second user turn"),
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, false)
	require.NoError(t, err)

	// Both system messages are hoisted (historical behavior), not just the leading one.
	require.Len(t, systemMessages, 2, "hoist-everything mode hoists every system message")
	assert.Equal(t, "You are a helpful assistant.", *systemMessages[0].Text)
	assert.Equal(t, "Mid-conversation reminder.", *systemMessages[1].Text)

	// No reminder is inlined into the conversation, and nothing is <system-reminder>-wrapped.
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Text != nil {
				assert.NotContains(t, *b.Text, "<system-reminder>", "hoist-everything mode must not wrap reminders")
			}
		}
	}
}

// TestMultipleLeadingSystemMessagesAllHoisted verifies that a leading run of more than one
// system message is fully hoisted, and the boundary closes at the first non-system message.
func TestMultipleLeadingSystemMessagesAllHoisted(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("System prompt part one."),
		systemReminderTextMsg("System prompt part two."),
		userReminderTextMsg("hello"),
		systemReminderTextMsg("Injected reminder."),
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	require.Len(t, systemMessages, 2, "both leading system messages belong in the system block")
	assert.Equal(t, "System prompt part one.", *systemMessages[0].Text)
	assert.Equal(t, "System prompt part two.", *systemMessages[1].Text)

	// Consecutive same-role merge folds the inlined reminder into the preceding user message.
	require.Len(t, messages, 1)
	assert.Equal(t, bedrock.BedrockMessageRoleUser, messages[0].Role)
	require.Len(t, messages[0].Content, 2)
	assert.Equal(t, "hello", *messages[0].Content[0].Text)
	assert.Equal(t, "<system-reminder>\nInjected reminder.\n</system-reminder>", *messages[0].Content[1].Text)
}

// TestSystemReminderAfterToolResultPreservesPairing verifies that a reminder arriving after a
// tool result does not split the tool_use/tool_result pairing and ends up correctly ordered
// after the tool result (both are user-role and merge). This is the dominant production shape.
func TestSystemReminderAfterToolResultPreservesPairing(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("do a thing"),
		{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("tooluse_1"), Name: schemas.Ptr("read")},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("tooluse_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("file contents")},
			},
		},
		systemReminderTextMsg("The task tools haven't been used recently."), // reminder right after tool result
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)
	require.Len(t, systemMessages, 1)

	// Find the assistant tool_use and assert it is immediately followed by a user tool_result.
	toolUseIdx := -1
	for i, m := range messages {
		for _, b := range m.Content {
			if b.ToolUse != nil {
				toolUseIdx = i
			}
		}
	}
	require.GreaterOrEqual(t, toolUseIdx, 0, "tool_use must be present")
	require.Less(t, toolUseIdx+1, len(messages), "tool_use must be followed by a message")
	next := messages[toolUseIdx+1]
	assert.Equal(t, bedrock.BedrockMessageRoleUser, next.Role)
	var hasToolResult bool
	for _, b := range next.Content {
		if b.ToolResult != nil {
			hasToolResult = true
		}
	}
	assert.True(t, hasToolResult, "tool_use must be immediately followed by its tool_result")

	// The reminder must NOT be hoisted into the system block.
	for _, sm := range systemMessages {
		if sm.Text != nil {
			assert.NotContains(t, *sm.Text, "task tools haven't been used", "reminder must not be hoisted")
		}
	}

	// The reminder text appears inline, wrapped, somewhere after the tool result.
	var foundReminder bool
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Text != nil && *b.Text == "<system-reminder>\nThe task tools haven't been used recently.\n</system-reminder>" {
				foundReminder = true
			}
		}
	}
	assert.True(t, foundReminder, "reminder must be inlined as wrapped user text")
}

// developerReminderTextMsg builds a role=developer message with a single text block.
func developerReminderTextMsg(text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr(text)},
			},
		},
	}
}

// TestMidConversationDeveloperReminderStaysInline mirrors the system-reminder test for the
// developer role, which the converter treats identically (both are hoisted only when leading,
// inlined otherwise). Without coverage, a future change special-casing developer could regress.
func TestMidConversationDeveloperReminderStaysInline(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."), // leading system prompt
		userReminderTextMsg("first user turn"),
		developerReminderTextMsg("Developer note injected mid-conversation."),
		userReminderTextMsg("second user turn"),
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	// Only the leading system prompt is hoisted; the developer reminder is NOT.
	require.Len(t, systemMessages, 1)
	assert.Equal(t, "You are Claude Code.", *systemMessages[0].Text)
	for _, sm := range systemMessages {
		if sm.Text != nil {
			assert.NotContains(t, *sm.Text, "Developer note", "developer reminder must not be hoisted")
		}
	}

	// It appears inline, wrapped, in chronological order.
	var found bool
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Text != nil && *b.Text == "<system-reminder>\nDeveloper note injected mid-conversation.\n</system-reminder>" {
				found = true
			}
		}
	}
	assert.True(t, found, "developer reminder must be inlined as wrapped user text")
}

// TestMidConversationReminderContentStrInlined covers the ContentStr branch of the helper
// (simple string content) rather than ContentBlocks, which all the other tests use. A
// regression in that branch (e.g. forgetting to wrap) would otherwise pass CI.
func TestMidConversationReminderContentStrInlined(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("hello"),
		{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Reminder via ContentStr.")},
		},
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)
	require.Len(t, systemMessages, 1, "only the leading prompt is hoisted")

	var found bool
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Text != nil && *b.Text == "<system-reminder>\nReminder via ContentStr.\n</system-reminder>" {
				found = true
			}
		}
	}
	assert.True(t, found, "ContentStr reminder must be inlined as wrapped user text")
}

// TestMidConversationReminderEmptyContentDropped pins the nil-return contract: a mid-conversation
// reminder with no text content produces no Bedrock message (the helper returns nil and the
// caller skips it), rather than an empty user message that Bedrock would reject.
func TestMidConversationReminderEmptyContentDropped(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("hello"),
		{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{}},
		},
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)
	require.Len(t, systemMessages, 1)

	// No empty content blocks anywhere; the empty reminder was dropped, not emitted.
	for _, m := range messages {
		require.NotEmpty(t, m.Content, "no message should have empty content")
		for _, b := range m.Content {
			if b.Text != nil {
				assert.NotEqual(t, "<system-reminder>\n\n</system-reminder>", *b.Text, "empty reminder must not be emitted as a wrapped blank")
			}
		}
	}
}

// TestSystemReminderBetweenToolCallAndResult covers a reminder arriving BETWEEN a function_call
// and its output — a defensive edge case (Claude Code never interleaves reminders into a tool
// exchange). Asserts the tool_use/tool_result pair is preserved. Known quirk, not asserted: the
// merged user turn places the reminder text before the tool_result block; revisit if real traffic
// ever interleaves this way.
func TestSystemReminderBetweenToolCallAndResult(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("do a thing"),
		{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("tooluse_x"), Name: schemas.Ptr("read")},
		},
		systemReminderTextMsg("Injected between call and result."), // the interleaved reminder
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("tooluse_x"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("contents")},
			},
		},
	}

	messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	// Locate the assistant message carrying the tool_use.
	toolUseMsgIdx := -1
	for i, m := range messages {
		for _, b := range m.Content {
			if b.ToolUse != nil {
				toolUseMsgIdx = i
			}
		}
	}
	require.GreaterOrEqual(t, toolUseMsgIdx, 0, "tool_use must be present")

	// No reminder text may share the tool_use assistant message (that would split the pair).
	for _, b := range messages[toolUseMsgIdx].Content {
		assert.Nil(t, b.Text, "tool_use message must not contain an inlined reminder text block")
	}

	// The pair invariant: the next message is the user turn and it contains the matching
	// tool_result (block order within that turn is not asserted — see the known limitation above).
	require.Less(t, toolUseMsgIdx+1, len(messages), "tool_use must be followed by a message")
	next := messages[toolUseMsgIdx+1]
	assert.Equal(t, bedrock.BedrockMessageRoleUser, next.Role)
	var hasResult bool
	for _, b := range next.Content {
		if b.ToolResult != nil && b.ToolResult.ToolUseID == "tooluse_x" {
			hasResult = true
		}
	}
	assert.True(t, hasResult, "user message after tool_use must contain the matching tool_result")
}

// TestSystemReminderCarriesCachePoint pins the corrected contract, replacing a test that
// asserted the opposite.
//
// The original reasoning was that a breakpoint at the moving conversation tail would shift every
// turn and defeat prefix caching, so the inlined reminder deliberately dropped its CacheControl.
// The premise is right and the conclusion inverted: Bedrock matches the longest cached prefix at
// or before each breakpoint, so a marker that advances one turn at a time EXTENDS the cached
// prefix for one write — that is how incremental conversation caching is meant to work. Dropping
// it does not fall back to a safe state; it removes the only conversation-level anchor, leaving
// the surviving markers in `system` and re-reading the whole conversation body uncached.
//
// Measured across the provider harness, the old behavior cost half the prompt on a warm ~19K
// conversation (49.8% hit rate vs 99.9% with the anchor preserved).
func TestSystemReminderCarriesCachePoint(t *testing.T) {
	reminder := systemReminderTextMsg("Reminder that happens to carry a breakpoint.")
	reminder.Content.ContentBlocks[0].CacheControl = &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}

	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("hello"),
		reminder,
	}

	messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	// The marker must follow the wrapped reminder text: per Converse semantics a cachePoint
	// element terminates the cacheable prefix rather than opening one.
	var found bool
	for _, m := range messages {
		for i, b := range m.Content {
			if b.Text == nil || !strings.Contains(*b.Text, "<system-reminder>") {
				continue
			}
			require.Greater(t, len(m.Content), i+1, "reminder text must be followed by its cachePoint")
			assert.NotNil(t, m.Content[i+1].CachePoint,
				"the inlined reminder carries the conversation-level cache anchor; dropping it pins "+
					"the cacheable prefix at the system floor")
			found = true
		}
	}
	assert.True(t, found, "expected the inlined <system-reminder> block in the converted messages")
}

// TestSystemReminderWithoutCacheControlAddsNoCachePoint is the guard against the opposite error:
// a reminder whose block carries no CacheControl must not grow a marker, which would burn one of
// the four checkpoints Bedrock allows on a breakpoint the caller never requested.
func TestSystemReminderWithoutCacheControlAddsNoCachePoint(t *testing.T) {
	input := []schemas.ResponsesMessage{
		systemReminderTextMsg("You are Claude Code."),
		userReminderTextMsg("hello"),
		systemReminderTextMsg("Reminder with no breakpoint."),
	}

	messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	for _, m := range messages {
		for _, b := range m.Content {
			assert.Nil(t, b.CachePoint, "no cache_control on the reminder means no CachePoint may be invented")
		}
	}
}

// TestToolCacheControlBecomesCachePointWithTTL is the positive counterpart to
// TestSystemReminderDoesNotCarryCachePoint: a cache_control breakpoint Claude Code places on a
// tool call / tool result must survive into Bedrock as a CachePoint block adjacent to the
// ToolUse/ToolResult, AND must carry the requested TTL ("1h"). This pins the bug review caught
// where the breakpoints were emitted with the default TTL dropped.
func TestToolCacheControlBecomesCachePointWithTTL(t *testing.T) {
	ttl := "1h"
	toolMsgs := func() []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{
			userReminderTextMsg("call the tool"),
			{
				Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl},
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("tooluse_ttl"),
					Name:      schemas.Ptr("get_weather"),
					Arguments: schemas.Ptr(`{"location":"NYC"}`),
				},
			},
			{
				Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl},
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tooluse_ttl"),
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("sunny")},
				},
			},
		}
	}

	assertTTLPreserved := func(t *testing.T, input []schemas.ResponsesMessage) {
		messages, _, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
		require.NoError(t, err)

		var afterToolUse, afterToolResult bool
		for _, m := range messages {
			for i, b := range m.Content {
				if b.ToolUse != nil && b.ToolUse.ToolUseID == "tooluse_ttl" {
					require.Greater(t, len(m.Content), i+1, "a CachePoint block must follow the ToolUse")
					cp := m.Content[i+1].CachePoint
					require.NotNil(t, cp, "ToolUse with cache_control must be followed by a CachePoint")
					require.NotNil(t, cp.TTL, "CachePoint must carry the requested TTL, not drop it")
					assert.Equal(t, "1h", *cp.TTL)
					afterToolUse = true
				}
				if b.ToolResult != nil && b.ToolResult.ToolUseID == "tooluse_ttl" {
					require.Greater(t, len(m.Content), i+1, "a CachePoint block must follow the ToolResult")
					cp := m.Content[i+1].CachePoint
					require.NotNil(t, cp, "ToolResult with cache_control must be followed by a CachePoint")
					require.NotNil(t, cp.TTL, "CachePoint must carry the requested TTL, not drop it")
					assert.Equal(t, "1h", *cp.TTL)
					afterToolResult = true
				}
			}
		}
		assert.True(t, afterToolUse, "expected a TTL-carrying CachePoint after the tool_use")
		assert.True(t, afterToolResult, "expected a TTL-carrying CachePoint after the tool_result")
	}

	// End-of-sequence flush: the tool call/result are the last messages (isLastResultInSequence).
	t.Run("end of sequence", func(t *testing.T) {
		assertTTLPreserved(t, toolMsgs())
	})
	// Flush-before-message: a following user message triggers the flush while tool results are
	// pending (the path this PR added inside case ResponsesMessageTypeMessage).
	t.Run("followed by a message", func(t *testing.T) {
		assertTTLPreserved(t, append(toolMsgs(), userReminderTextMsg("and then continue")))
	})
}

// TestLoneSystemMessageReturnsUserMessage covers the single-element early return: a lone
// system/developer message is converted to a user message and returned, with no system block,
// regardless of the inlineSystemReminders gate.
func TestLoneSystemMessageReturnsUserMessage(t *testing.T) {
	// Both system and developer roles take the single-message early return.
	roles := map[string]schemas.ResponsesMessage{
		"system":    systemReminderTextMsg("You are Claude Code."),
		"developer": developerReminderTextMsg("You are Claude Code."),
	}
	for role, msg := range roles {
		for _, inline := range []bool{true, false} {
			input := []schemas.ResponsesMessage{msg}
			messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, inline)
			require.NoError(t, err)
			assert.Empty(t, systemMessages, "lone %s message must not populate the system block (inline=%v)", role, inline)
			require.Len(t, messages, 1, "lone %s message must yield exactly one message (inline=%v)", role, inline)
			assert.Equal(t, bedrock.BedrockMessageRoleUser, messages[0].Role)
		}
	}
}

// TestNoLeadingSystemBlockReminderInlined covers the seenNonSystemMessage gate when the
// conversation does NOT start with a system message: the first message is a user turn, so a later
// role=system reminder is mid-conversation and must be inlined (nothing hoisted into system).
func TestNoLeadingSystemBlockReminderInlined(t *testing.T) {
	input := []schemas.ResponsesMessage{
		userReminderTextMsg("hello"),
		systemReminderTextMsg("Reminder with no leading system block."),
		userReminderTextMsg("continue"),
	}

	messages, systemMessages, err := bedrock.ConvertBifrostMessagesToBedrockMessages(context.Background(), anthropicModel, input, true)
	require.NoError(t, err)

	assert.Empty(t, systemMessages, "no leading system block means nothing should be hoisted")
	var inlined bool
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Text != nil && strings.Contains(*b.Text, "<system-reminder>") &&
				strings.Contains(*b.Text, "Reminder with no leading system block.") {
				assert.Equal(t, bedrock.BedrockMessageRoleUser, m.Role, "inlined reminder must be a user message")
				inlined = true
			}
		}
	}
	assert.True(t, inlined, "the mid-conversation reminder must be inlined as a wrapped user message")
}

// TestReasoningConfigSurvivesHTTPUnmarshal guards against reasoning_config /
// thinking being silently dropped when a Bedrock Converse body is unmarshaled
// from JSON (nested objects decode to *OrderedMap, not map[string]interface{})
// and then translated to a non-Bedrock target.
func TestReasoningConfigSurvivesHTTPUnmarshal(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("reasoning_config", func(t *testing.T) {
		body := []byte(`{
			"messages": [{"role": "user", "content": [{"text": "Think step-by-step."}]}],
			"inferenceConfig": {"maxTokens": 2012, "temperature": 1.0},
			"additionalModelRequestFields": {
				"reasoning_config": {"type": "enabled", "budget_tokens": 1500}
			}
		}`)

		var req bedrock.BedrockConverseRequest
		require.NoError(t, json.Unmarshal(body, &req))
		req.ModelID = "anthropic/claude-sonnet-4-5-20250929"

		out, err := req.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		require.NotNil(t, out.Params, "Params is nil")
		require.NotNil(t, out.Params.Reasoning, "reasoning_config was silently dropped")
		require.NotNil(t, out.Params.Reasoning.MaxTokens)
		assert.Equal(t, 1500, *out.Params.Reasoning.MaxTokens)
	})

	t.Run("nova_reasoningConfig", func(t *testing.T) {
		body := []byte(`{
			"messages": [{"role": "user", "content": [{"text": "Think step-by-step."}]}],
			"inferenceConfig": {"maxTokens": 2012},
			"additionalModelRequestFields": {
				"reasoningConfig": {"type": "enabled", "maxReasoningEffort": "high"}
			}
		}`)

		var req bedrock.BedrockConverseRequest
		require.NoError(t, json.Unmarshal(body, &req))
		req.ModelID = "amazon.nova-premier-v1:0"

		out, err := req.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		require.NotNil(t, out.Params, "Params is nil")
		require.NotNil(t, out.Params.Reasoning, "nova reasoningConfig was silently dropped")
		require.NotNil(t, out.Params.Reasoning.Effort)
		assert.Equal(t, "high", *out.Params.Reasoning.Effort)
	})
}

// TestReasoningConfigNoDoubleEmissionOnEgress guards against issue #5108's
// follow-on regression: a reasoning key consumed into Params.Reasoning on ingress
// must not also be forwarded verbatim via additionalModelRequestFieldPaths, or the
// Bedrock egress carries two copies and Converse rejects the collision
// ("The additional field thinking/type conflicts with an existing field").
func TestReasoningConfigNoDoubleEmissionOnEgress(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	cases := []struct {
		name        string
		model       string
		inputField  string
		inputConfig string
		wantKey     string // the single reasoning key expected on egress
	}{
		{"anthropic_reasoning_config", "us.anthropic.claude-haiku-4-5-20251001-v1:0", "reasoning_config", `{"type": "enabled", "budget_tokens": 1500}`, "thinking"},
		{"anthropic_thinking", "us.anthropic.claude-haiku-4-5-20251001-v1:0", "thinking", `{"type": "enabled", "budget_tokens": 1500}`, "thinking"},
		{"nova_reasoningConfig", "amazon.nova-premier-v1:0", "reasoningConfig", `{"type": "enabled", "maxReasoningEffort": "high"}`, "reasoningConfig"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{
				"messages": [{"role": "user", "content": [{"text": "What's my best offer?"}]}],
				"inferenceConfig": {"maxTokens": 4096},
				"additionalModelRequestFields": {"` + tc.inputField + `": ` + tc.inputConfig + `}
			}`)

			var req bedrock.BedrockConverseRequest
			require.NoError(t, json.Unmarshal(body, &req))
			req.ModelID = tc.model

			// Ingress: Bedrock Converse -> Bifrost
			mid, err := req.ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			require.NotNil(t, mid.Params, "Params is nil")
			require.NotNil(t, mid.Params.Reasoning, "reasoning was not consumed on ingress")

			// Egress: Bifrost -> Bedrock Converse
			out, err := bedrock.ToBedrockResponsesRequest(ctx, mid)
			require.NoError(t, err)
			require.NotNil(t, out.AdditionalModelRequestFields)

			// Exactly one reasoning key on the wire, and never both spellings.
			_, hasThinking := out.AdditionalModelRequestFields.Get("thinking")
			_, hasReasoningConfig := out.AdditionalModelRequestFields.Get("reasoning_config")
			_, hasNova := out.AdditionalModelRequestFields.Get("reasoningConfig")

			assert.False(t, hasThinking && hasReasoningConfig,
				"both thinking and reasoning_config emitted — Bedrock would reject the collision")

			switch tc.wantKey {
			case "thinking":
				assert.True(t, hasThinking, "expected thinking on egress")
				assert.False(t, hasReasoningConfig, "reasoning_config must not be forwarded verbatim once consumed")
			case "reasoningConfig":
				assert.True(t, hasNova, "expected Nova reasoningConfig on egress")
			}
		})
	}
}

// TestConverseAdditionalModelRequestFieldsStoreReachesParams pins that a boolean
// store in additionalModelRequestFields - the only place the AWS SDK's ConverseInput
// can carry it - lands on Params.Store, so an OpenAI/Azure Responses target sends the
// caller's store:false instead of silently applying its store:true default (#7720).
func TestConverseAdditionalModelRequestFieldsStoreReachesParams(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	cases := []struct {
		name      string
		storeJSON string // raw JSON for the store key; empty omits it
		want      *bool
	}{
		{"store_false", `false`, schemas.Ptr(false)},
		{"store_true", `true`, schemas.Ptr(true)},
		{"store_absent", ``, nil},
		{"store_non_boolean_ignored", `"false"`, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storeField := ""
			if tc.storeJSON != "" {
				storeField = `, "store": ` + tc.storeJSON
			}
			body := []byte(`{
				"messages": [{"role": "user", "content": [{"text": "What is 17*23? Answer briefly."}]}],
				"additionalModelRequestFields": {
					"reasoning_config": {"type": "enabled"},
					"output_config": {"effort": "medium"}` + storeField + `
				}
			}`)

			var req bedrock.BedrockConverseRequest
			require.NoError(t, json.Unmarshal(body, &req))
			req.ModelID = "azure/gpt-5"

			mid, err := req.ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			require.NotNil(t, mid.Params, "Params is nil")
			assert.Equal(t, tc.want, mid.Params.Store, "Params.Store")

			// Every Responses-path host of OpenAI models (openai, azure, bedrock_mantle, the
			// Bedrock OpenAI surface, openrouter, databricks) builds its body with this converter.
			wire, err := json.Marshal(openai.ToOpenAIResponsesRequest(ctx, mid))
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &fields))
			got, present := fields["store"]
			if tc.want == nil {
				assert.False(t, present, "outbound body must not invent store: %s", wire)
			} else if assert.True(t, present, "outbound body dropped store: %s", wire) {
				assert.JSONEq(t, tc.storeJSON, string(got), "outbound store: %s", wire)
			}

			// Models without a Responses endpoint (and chat-only hosts such as groq, cerebras,
			// parasail) take the Chat fallback; the datasheet then decides whether store is sent.
			chatReq := mid.ToChatRequest()
			require.NotNil(t, chatReq.Params, "chat fallback Params is nil")
			assert.Equal(t, tc.want, chatReq.Params.Store, "chat fallback Params.Store")

			// Bedrock Converse ignores Params.Store; store keeps riding in
			// additionalModelRequestFields exactly as it did before the fix.
			converse, err := bedrock.ToBedrockResponsesRequest(ctx, mid)
			require.NoError(t, err)
			var forwarded interface{}
			forwardedOK := false
			if converse.AdditionalModelRequestFields != nil {
				forwarded, forwardedOK = converse.AdditionalModelRequestFields.Get("store")
			}
			if tc.storeJSON == "" {
				assert.False(t, forwardedOK, "Converse egress must not invent store")
			} else if assert.True(t, forwardedOK, "Converse egress dropped store from additionalModelRequestFields") {
				forwardedJSON, err := json.Marshal(forwarded)
				require.NoError(t, err)
				assert.JSONEq(t, tc.storeJSON, string(forwardedJSON), "Converse additionalModelRequestFields.store")
			}
		})
	}
}

// TestConverseAdditionalModelRequestFieldsPromptCacheOptionsReachesParams pins that a
// prompt_cache_options object in additionalModelRequestFields - the only place the AWS
// SDK's ConverseInput can carry it - lands on Params.PromptCacheOptions, so a gpt-5.6
// Responses target (OpenAI, Azure, Bedrock Mantle) runs in the mode the caller chose.
// Since #8334 Bifrost leaves gpt-5.6 in implicit mode, so this key is the only way a
// /bedrock caller can limit caching to its own cachePoint, or turn caching off (#8554).
func TestConverseAdditionalModelRequestFieldsPromptCacheOptionsReachesParams(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	cases := []struct {
		name        string
		optionsJSON string // raw JSON for the prompt_cache_options key; empty omits it
		want        *schemas.PromptCacheOptions
	}{
		{"explicit", `{"mode": "explicit"}`, &schemas.PromptCacheOptions{Mode: schemas.Ptr("explicit")}},
		{"implicit_with_ttl", `{"mode": "implicit", "ttl": "30m"}`, &schemas.PromptCacheOptions{Mode: schemas.Ptr("implicit"), TTL: schemas.Ptr("30m")}},
		{"absent", ``, nil},
		{"non_object_ignored", `"explicit"`, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			optionsField := ""
			if tc.optionsJSON != "" {
				optionsField = `, "prompt_cache_options": ` + tc.optionsJSON
			}
			body := []byte(`{
				"system": [{"text": "You are a terse assistant."}, {"cachePoint": {"type": "default"}}],
				"messages": [{"role": "user", "content": [{"text": "What is 17*23? Answer briefly."}]}],
				"additionalModelRequestFields": {"store": false` + optionsField + `}
			}`)

			var req bedrock.BedrockConverseRequest
			require.NoError(t, json.Unmarshal(body, &req))
			req.ModelID = "azure/gpt-5.6-luna"

			mid, err := req.ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			require.NotNil(t, mid.Params, "Params is nil")
			assert.Equal(t, tc.want, mid.Params.PromptCacheOptions, "Params.PromptCacheOptions")

			// The Responses body every gpt-5.6 host builds: the caller's mode is on the wire
			// next to the breakpoint translated from the system cachePoint.
			wire, err := json.Marshal(openai.ToOpenAIResponsesRequest(ctx, mid))
			require.NoError(t, err)
			got := gjson.GetBytes(wire, "prompt_cache_options")
			if tc.want == nil {
				assert.False(t, got.Exists(), "outbound body must not invent prompt_cache_options: %s", wire)
			} else if assert.True(t, got.Exists(), "outbound body dropped prompt_cache_options: %s", wire) {
				assert.JSONEq(t, tc.optionsJSON, got.Raw, "outbound prompt_cache_options: %s", wire)
			}
			assert.Equal(t, 1, strings.Count(string(wire), `"prompt_cache_breakpoint"`),
				"the system cachePoint must still become exactly one breakpoint: %s", wire)

			// Models without a Responses endpoint take the Chat fallback.
			chatReq := mid.ToChatRequest()
			require.NotNil(t, chatReq.Params, "chat fallback Params is nil")
			assert.Equal(t, tc.want, chatReq.Params.PromptCacheOptions, "chat fallback Params.PromptCacheOptions")

			// Bedrock Converse has no typed slot for it; the key keeps riding in
			// additionalModelRequestFields exactly as it did before the fix.
			converse, err := bedrock.ToBedrockResponsesRequest(ctx, mid)
			require.NoError(t, err)
			var forwarded interface{}
			forwardedOK := false
			if converse.AdditionalModelRequestFields != nil {
				forwarded, forwardedOK = converse.AdditionalModelRequestFields.Get("prompt_cache_options")
			}
			if tc.optionsJSON == "" {
				assert.False(t, forwardedOK, "Converse egress must not invent prompt_cache_options")
			} else if assert.True(t, forwardedOK, "Converse egress dropped prompt_cache_options from additionalModelRequestFields") {
				forwardedJSON, err := json.Marshal(forwarded)
				require.NoError(t, err)
				assert.JSONEq(t, tc.optionsJSON, string(forwardedJSON), "Converse additionalModelRequestFields.prompt_cache_options")
			}
		})
	}
}

// TestBedrockDocumentS3URIUsesS3Location pins that an s3:// document reference travels
// to Converse as the s3Location union member rather than being downloaded by Bifrost.
// DocumentSource is documented as bytes | content | s3Location | text, so the object
// reference is a first-class source - inlining it would burn a round trip and put the
// payload under the 25 MiB inline cap for nothing.
//
// Nova, because forwarding the reference is only correct for a model whose Converse
// backend resolves it: see schemas.BedrockModelSupportsS3Location, and
// TestS3LocationRefusedForModelsThatCannotReadIt for the other side of that gate.
func TestBedrockDocumentS3URIUsesS3Location(t *testing.T) {
	t.Parallel()

	const s3URI = "s3://my-bucket/reports/q4.pdf"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	fileURL := s3URI
	fileType := "application/pdf"

	got, err := bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Model: novaModel,
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type: schemas.ChatContentBlockTypeFile,
							File: &schemas.ChatInputFile{FileURL: &fileURL, FileType: &fileType},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Messages, 1)

	// Converse pairs a document with a companion text block, so scan rather than index.
	var doc *bedrock.BedrockDocumentSource
	for _, block := range got.Messages[0].Content {
		if block.Document != nil {
			doc = block.Document
			break
		}
	}
	require.NotNil(t, doc, "expected a document block")
	assert.Equal(t, "pdf", doc.Format)
	require.NotNil(t, doc.Source)
	require.NotNil(t, doc.Source.S3Location, "expected s3Location to carry the object reference")
	assert.Equal(t, s3URI, doc.Source.S3Location.URI)
	assert.Nil(t, doc.Source.Bytes, "expected union member bytes to be nil when s3Location is set")
	assert.Nil(t, doc.Source.Text, "expected union member text to be nil when s3Location is set")
}

// TestBedrockDocumentS3URIResolvesFormatFromObjectExtension pins the promise the
// error message already makes.
//
// A bare s3:// object reference is never downloaded, so there is no Content-Type to
// read a format from and no bytes to sniff. That leaves the object key itself as the
// only remaining signal -- and the refusal text says so out loud: "set file_type or
// give the object a file extension". Naming the object correctly did nothing, so a
// caller who followed the instruction got the same error back.
//
// bedrockImageFormatFromPath already resolves the image twin from the URL for exactly
// this reason; documents had no equivalent.
func TestBedrockDocumentS3URIResolvesFormatFromObjectExtension(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		uri    string
		format string
	}{
		{"pdf", "s3://my-bucket/reports/q4.pdf", "pdf"},
		{"uppercase extension", "s3://my-bucket/reports/Q4.PDF", "pdf"},
		{"csv", "s3://my-bucket/data/rows.csv", "csv"},
		{"docx", "s3://my-bucket/docs/spec.docx", "docx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			fileURL := tc.uri

			got, err := bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
				Model: novaModel,
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentBlocks: []schemas.ChatContentBlock{
								{
									Type: schemas.ChatContentBlockTypeFile,
									// No FileType and no Filename: the object key is the only signal.
									File: &schemas.ChatInputFile{FileURL: &fileURL},
								},
							},
						},
					},
				},
			})
			require.NoError(t, err, "the object extension is the documented fallback")
			require.NotNil(t, got)
			require.Len(t, got.Messages, 1)

			var doc *bedrock.BedrockDocumentSource
			for _, block := range got.Messages[0].Content {
				if block.Document != nil {
					doc = block.Document
					break
				}
			}
			require.NotNil(t, doc, "expected a document block")
			assert.Equal(t, tc.format, doc.Format)
			require.NotNil(t, doc.Source)
			require.NotNil(t, doc.Source.S3Location)
			assert.Equal(t, tc.uri, doc.Source.S3Location.URI)
		})
	}

	// The Responses path keeps its own copy of the s3 branch, so the fallback has to
	// exist in both. A fix applied to only one leaves the same misleading refusal on
	// whichever route the caller happens to use.
	t.Run("responses path resolves it too", func(t *testing.T) {
		t.Parallel()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		fileURL := "s3://my-bucket/reports/q4.pdf"

		got, err := bedrock.ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Model: novaModel,
			Input: []schemas.ResponsesMessage{
				{
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesInputMessageContentBlockTypeFile,
								ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
									FileURL: &fileURL,
								},
							},
						},
					},
				},
			},
		})
		require.NoError(t, err, "the object extension is the documented fallback on this path too")
		require.NotNil(t, got)
		require.NotEmpty(t, got.Messages)

		var doc *bedrock.BedrockDocumentSource
		for _, block := range got.Messages[0].Content {
			if block.Document != nil {
				doc = block.Document
				break
			}
		}
		require.NotNil(t, doc, "expected a document block")
		assert.Equal(t, "pdf", doc.Format)
		require.NotNil(t, doc.Source)
		require.NotNil(t, doc.Source.S3Location)
	})

	// An object with no extension at all still has nothing to go on, so the refusal
	// stands -- and its wording is now truthful rather than misleading.
	t.Run("no extension still refuses", func(t *testing.T) {
		t.Parallel()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		fileURL := "s3://my-bucket/reports/q4"

		_, err := bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
			Model: novaModel,
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: []schemas.ChatContentBlock{
							{
								Type: schemas.ChatContentBlockTypeFile,
								File: &schemas.ChatInputFile{FileURL: &fileURL},
							},
						},
					},
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot determine document format")
	})
}

// TestBedrockImageS3URIUsesS3Location is the ImageSource twin. Note the format has to be
// derived from the object's extension: nothing is fetched, so there is no Content-Type,
// and Converse requires a format on every image block. Nova for the same reason as its
// document twin above.
func TestBedrockImageS3URIUsesS3Location(t *testing.T) {
	t.Parallel()

	const s3URI = "s3://my-bucket/screens/shot.png"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	got, err := bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Model: novaModel,
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type:           schemas.ChatContentBlockTypeImage,
							ImageURLStruct: &schemas.ChatInputImage{URL: s3URI},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Messages, 1)
	require.Len(t, got.Messages[0].Content, 1)

	img := got.Messages[0].Content[0].Image
	require.NotNil(t, img, "expected an image block")
	assert.Equal(t, "png", img.Format)
	require.NotNil(t, img.Source.S3Location, "expected s3Location to carry the object reference")
	assert.Equal(t, s3URI, img.Source.S3Location.URI)
	assert.Nil(t, img.Source.Bytes, "expected union member bytes to be nil when s3Location is set")
}

// TestBedrockImageS3URIWithoutExtensionErrors: an extension-less s3:// object gives
// Converse no way to know the image format, and Bifrost has no Content-Type to fall back
// on. Failing here beats sending a format-less block and getting an opaque 400.
func TestBedrockImageS3URIWithoutExtensionErrors(t *testing.T) {
	t.Parallel()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	_, err := bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Model: novaModel,
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type:           schemas.ChatContentBlockTypeImage,
							ImageURLStruct: &schemas.ChatInputImage{URL: "s3://my-bucket/screens/shot"},
						},
					},
				},
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine image format")
}

// TestDefaultOutputTokens verifies omitted limits use model capacity without replacing explicit limits.
func TestDefaultOutputTokens(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, test := range []struct {
		name  string
		model string
		limit *int
		want  int
	}{
		{name: "known", model: "us.anthropic.claude-sonnet-5", want: 128000},
		{name: "explicit", model: "us.anthropic.claude-sonnet-5", limit: schemas.Ptr(512), want: 512},
		{name: "unknown", model: "unknown-model"},
	} {
		for _, emptyParams := range []bool{false, true} {
			t.Run(test.name+"/"+map[bool]string{false: "nil", true: "params"}[emptyParams], func(t *testing.T) {
				chat := &schemas.BifrostChatRequest{
					Provider: schemas.Bedrock,
					Model:    test.model,
					Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				}
				responses := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: test.model}
				if emptyParams || test.limit != nil {
					chat.Params = &schemas.ChatParameters{MaxCompletionTokens: test.limit}
					responses.Params = &schemas.ResponsesParameters{MaxOutputTokens: test.limit}
				}
				convertedChat, err := bedrock.ToBedrockChatCompletionRequest(ctx, chat)
				require.NoError(t, err)
				convertedResponses, err := bedrock.ToBedrockResponsesRequest(ctx, responses)
				require.NoError(t, err)
				for name, converted := range map[string]*bedrock.BedrockConverseRequest{"chat": convertedChat, "responses": convertedResponses} {
					got := 0
					if converted.InferenceConfig != nil && converted.InferenceConfig.MaxTokens != nil {
						got = *converted.InferenceConfig.MaxTokens
					}
					assert.Equalf(t, test.want, got, "%s max tokens", name)
				}
			})
		}
	}
}

// TestDefaultOutputTokensCapabilities verifies catalog limits override static defaults and Nova exclusions survive.
func TestDefaultOutputTokensCapabilities(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Bedrock {
			return &schemas.ModelCapabilities{MaxOutputTokens: schemas.Ptr(32000)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, model := range []string{"us.anthropic.claude-sonnet-5", "custom-model", "us.amazon.nova-pro-v1:0"} {
		t.Run(model, func(t *testing.T) {
			chat := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    model,
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("high")}},
			}
			responses := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: model, Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}}}
			convertedChat, err := bedrock.ToBedrockChatCompletionRequest(ctx, chat)
			require.NoError(t, err)
			convertedResponses, err := bedrock.ToBedrockResponsesRequest(ctx, responses)
			require.NoError(t, err)
			for name, converted := range map[string]*bedrock.BedrockConverseRequest{"chat": convertedChat, "responses": convertedResponses} {
				if model == "us.amazon.nova-pro-v1:0" {
					if converted.InferenceConfig != nil && converted.InferenceConfig.MaxTokens != nil {
						t.Errorf("%s high Nova reasoning must omit max tokens", name)
					}
				} else if converted.InferenceConfig == nil || converted.InferenceConfig.MaxTokens == nil || *converted.InferenceConfig.MaxTokens != 32000 {
					t.Errorf("%s did not use catalog max tokens", name)
				}
			}
			require.Nil(t, chat.Params.MaxCompletionTokens, "conversion mutated chat token limit")
			require.Nil(t, responses.Params.MaxOutputTokens, "conversion mutated responses token limit")
		})
	}
}

// Wire-level reproduction of issue #7074.
//
// Claude Code talks to Bifrost on the Anthropic-native ingress (`POST /anthropic/v1/messages`)
// with a `bedrock/openai.gpt-oss-120b` model. The request is converted Anthropic -> Bifrost
// Responses and, because gpt-oss is a Mantle-only model, forwarded as-is to the Bedrock Mantle
// OpenAI-compatible `/v1/responses` endpoint.
//
// On the second turn the client replays the prior assistant message. The Bedrock-only "grouped"
// ingress converter (ConvertAnthropicMessagesToBifrostMessages with keepToolsGrouped=true) used
// to emit two shapes that are not valid Responses input items under the official OpenAI types
// (openai-python `ResponseInputParam`), which strict Mantle validators enforce:
//
//   - user / system text parts were tagged `output_text`; an input message may only carry
//     `input_text` / `input_image` / `input_file` parts
//     (https://developers.openai.com/api/reference/resources/responses/methods/create)
//   - the replayed assistant message had an `id` but no `status`; `ResponseOutputMessageParam`
//     requires `id`, `role`, `status`, `type` and `content`
//     (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_output_message_param.py)
//
// The upstream validator rejected the whole request:
//
//	655 validation errors for ResponsesRequest ...
//	input.list[...].6.EasyInputMessageParam.content.list[...].0.ResponseInputTextParam.type
//	  Input should be 'input_text' [type=literal_error, input_value='output_text', input_type=str]
//
// The same conversation converted through the non-grouped converter (every other provider,
// including bedrock_mantle) already produced the valid shapes, so this test pins the Bedrock
// path to the same contract.
func TestAnthropicIngressMantleReplayUsesResponsesInputShapes(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []byte
	)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		mu.Lock()
		captured = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed",` +
			`"model":"openai.gpt-oss-120b","output":[{"type":"message","id":"msg_1","status":"completed",` +
			`"role":"assistant","content":[{"type":"output_text","text":"4","annotations":[]}]}],` +
			`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer ts.Close()

	config := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			DefaultRequestTimeoutInSeconds: 5,
			InsecureSkipVerify:             true,
			AllowPrivateNetwork:            true,
		},
	}
	config.CheckAndSetDefaults()
	provider, err := bedrock.NewBedrockProvider(config, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)

	// Bearer value: no SigV4 signer. The Mantle host override points at the local server.
	key := schemas.Key{
		Value: *schemas.NewSecretVar("test-bearer"),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region:    schemas.NewSecretVar("eu-west-1"),
			Endpoints: &schemas.BedrockEndpoints{Mantle: schemas.NewSecretVar(strings.TrimPrefix(ts.URL, "https://"))},
		},
	}

	// The reporter's scenario: Claude Code's second message in a session. The first turn's
	// assistant reply is replayed as history.
	ingressBody := `{
		"model": "bedrock/openai.gpt-oss-120b",
		"max_tokens": 1024,
		"system": [{"type": "text", "text": "You are Claude Code."}],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "hello"}]},
			{"role": "assistant", "content": [{"type": "text", "text": "Hello! How can I help you today?"}]},
			{"role": "user", "content": [{"type": "text", "text": "what is 2+2"}]}
		]
	}`
	var ingressReq anthropic.AnthropicMessageRequest
	require.NoError(t, json.Unmarshal([]byte(ingressBody), &ingressReq))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := ingressReq.ToBifrostResponsesRequest(ctx)
	require.NotNil(t, bifrostReq)
	require.Equal(t, schemas.Bedrock, bifrostReq.Provider)

	_, bifrostErr := provider.Responses(ctx, key, bifrostReq)
	require.Nil(t, bifrostErr, "request must reach the Mantle endpoint: %+v", bifrostErr)

	mu.Lock()
	body := captured
	mu.Unlock()
	require.NotEmpty(t, body, "the provider must have sent a body to the Mantle endpoint")

	var wire struct {
		Input []struct {
			Type    *string         `json:"type"`
			Role    *string         `json:"role"`
			Status  *string         `json:"status"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(body, &wire))
	require.Len(t, wire.Input, 4, "system + user + assistant + user, got: %s", body)

	sawAssistant := false
	for i, item := range wire.Input {
		if len(item.Content) == 0 || item.Content[0] != '[' {
			continue // string content is valid for any role
		}
		var parts []struct {
			Type string `json:"type"`
		}
		require.NoErrorf(t, json.Unmarshal(item.Content, &parts), "input[%d].content", i)
		require.NotNilf(t, item.Role, "input[%d] message item must carry a role", i)

		if *item.Role != "assistant" {
			for j, part := range parts {
				assert.Equalf(t, "input_text", part.Type,
					"input[%d].content[%d]: a %s message is a Responses input message and may only carry input_* parts (got %q)",
					i, j, *item.Role, part.Type)
			}
			continue
		}

		sawAssistant = true
		for j, part := range parts {
			// Mantle /v1 strips status/annotations from assistant items, so only input_text validates for gpt-oss.
			assert.Equalf(t, "input_text", part.Type, "input[%d].content[%d]: replayed gpt-oss assistant text must be input_text on Mantle", i, j)
		}
		if assert.NotNilf(t, item.Status,
			"input[%d]: an assistant output message item requires `status` (ResponseOutputMessageParam), got item: %s", i, mustItem(body, i)) {
			assert.Equalf(t, "completed", *item.Status, "input[%d].status", i)
		}
	}
	require.True(t, sawAssistant, "fixture must include a replayed assistant message")
}

// mustItem returns the raw JSON of input[i] for failure messages.
func mustItem(body []byte, i int) string {
	var wire struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &wire); err != nil || i >= len(wire.Input) {
		return "<unavailable>"
	}
	return string(wire.Input[i])
}

// The deprecated in-provider Mantle routing under the "bedrock" key hits the same
// bedrock-mantle host as the bedrock_mantle provider, so it sees the same wire order:
// finish_reason with usage null, then a `choices: []` usage-only chunk, then
// `data: [DONE]`. Bedrock's Converse streaming never goes through the OpenAI-compatible
// loop, so listing schemas.Bedrock as "does not send [DONE]" only ever affects this
// route, where it drops the trailing usage exactly as in issue #7065.
func TestBedrockLegacyMantleSendsDoneMarker(t *testing.T) {
	require.True(t, providerUtils.ProviderSendsDoneMarker(nil, schemas.Bedrock),
		"the bedrock key's Mantle route sends [DONE]; breaking on finish_reason drops the trailing usage chunk")
}

func legacyMantleChatStreamServer(t *testing.T) (*httptest.Server, func() []byte) {
	t.Helper()
	var (
		mu       sync.Mutex
		captured []byte
	)
	const body = `data: {"choices":[{"delta":{"content":"Semantic search matches meaning.","role":"assistant"},"finish_reason":null,"index":0}],"created":1,"id":"chatcmpl-mantle","model":"openai.gpt-5.5","object":"chat.completion.chunk","usage":null}` + "\n\n" +
		`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"created":1,"id":"chatcmpl-mantle","model":"openai.gpt-5.5","object":"chat.completion.chunk","usage":null}` + "\n\n" +
		`data: {"choices":[],"created":1,"id":"chatcmpl-mantle","model":"openai.gpt-5.5","object":"chat.completion.chunk","usage":{"completion_tokens":29,"prompt_tokens":13,"total_tokens":42}}` + "\n\n" +
		"data: [DONE]\n\n"

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		mu.Lock()
		captured = reqBody
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test server ResponseWriter is not an http.Flusher")
			return
		}
		for _, event := range strings.SplitAfter(body, "\n\n") {
			if event == "" {
				continue
			}
			if _, err := w.Write([]byte(event)); err != nil {
				t.Errorf("writing SSE event: %v", err)
				return
			}
			flusher.Flush()
		}
	}))
	return ts, func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
}

func TestBedrockLegacyMantleChatStreamKeepsTrailingUsage(t *testing.T) {
	ts, requestBody := legacyMantleChatStreamServer(t)
	defer ts.Close()

	config := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			DefaultRequestTimeoutInSeconds: 5,
			StreamIdleTimeoutInSeconds:     2,
			InsecureSkipVerify:             true,
			AllowPrivateNetwork:            true,
		},
	}
	config.CheckAndSetDefaults()
	provider, err := bedrock.NewBedrockProvider(config, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)

	// Bearer value: no SigV4 signer. The Mantle host override points at the local server.
	key := schemas.Key{
		Value: *schemas.NewSecretVar("test-bearer"),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region:    schemas.NewSecretVar("us-east-1"),
			Endpoints: &schemas.BedrockEndpoints{Mantle: schemas.NewSecretVar(strings.TrimPrefix(ts.URL, "https://"))},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	passthrough := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return resp, bifrostErr
	}
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthrough, nil, key, &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "openai.gpt-5.5",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Explain semantic search in one sentence.")},
		}},
	})
	require.Nil(t, bifrostErr, "stream setup failed: %+v", bifrostErr)

	var chunks []*schemas.BifrostStreamChunk
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
collect:
	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				break collect
			}
			if chunk != nil {
				chunks = append(chunks, chunk)
			}
		case <-timeout.C:
			t.Fatal("timed out waiting for the provider stream to close")
		}
	}

	require.Contains(t, string(requestBody()), `"stream_options":{"include_usage":true}`,
		"Bifrost must ask Mantle for the trailing usage chunk")

	require.NotEmpty(t, chunks, "expected chunks from a well-formed stream")
	for i, chunk := range chunks {
		require.Nil(t, chunk.BifrostError, "chunk %d unexpectedly carried an error", i)
	}
	final := chunks[len(chunks)-1].BifrostChatResponse
	require.NotNil(t, final, "expected a synthesized final chat chunk")
	require.Len(t, final.Choices, 1)
	require.NotNil(t, final.Choices[0].FinishReason)
	require.Equal(t, "stop", *final.Choices[0].FinishReason)

	require.NotNil(t, final.Usage, "final chunk must carry the usage Mantle sent after finish_reason")
	require.Equal(t, 13, final.Usage.PromptTokens, "prompt_tokens")
	require.Equal(t, 29, final.Usage.CompletionTokens, "completion_tokens")
	require.Equal(t, 42, final.Usage.TotalTokens, "total_tokens")
}

// guardTag returns the InvokeModel input-tagging pair for suffix, as AWS documents it.
func guardTag(suffix string) (string, string) {
	return "<amazon-bedrock-guardrails-guardContent_" + suffix + ">", "</amazon-bedrock-guardrails-guardContent_" + suffix + ">"
}

// allConverseContent flattens every message's content blocks in order, so the assertions do
// not depend on whether consecutive same-role turns were merged.
func allConverseContent(req *bedrock.BedrockConverseRequest) []bedrock.BedrockContentBlock {
	var blocks []bedrock.BedrockContentBlock
	for _, msg := range req.Messages {
		blocks = append(blocks, msg.Content...)
	}
	return blocks
}

// TestGuardContentRoundTrip pins #7696: guardContent entries in messages and system survive
// Bedrock -> Bifrost -> Bedrock with their qualifiers, and untagged text is kept beside them.
// Before the fix both were silently dropped (system=0, message=0).
func TestGuardContentRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	original := &bedrock.BedrockConverseRequest{
		ModelID: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		System: []bedrock.BedrockSystemMessage{
			{Text: schemas.Ptr("You are a helpful assistant.")},
			{GuardContent: &bedrock.BedrockGuardContent{Text: &bedrock.BedrockGuardContentText{
				Text: "trusted grounding text", Qualifiers: []bedrock.BedrockContentQualifier{bedrock.ContentQualifierGrounding}}}},
		},
		Messages: []bedrock.BedrockMessage{{
			Role: bedrock.BedrockMessageRoleUser,
			Content: []bedrock.BedrockContentBlock{
				{Text: schemas.Ptr("untagged text")},
				{GuardContent: &bedrock.BedrockGuardContent{Text: &bedrock.BedrockGuardContentText{
					Text: "What is the capital of France?", Qualifiers: []bedrock.BedrockContentQualifier{bedrock.ContentQualifierQuery}}}},
			},
		}},
	}

	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	marked := 0
	for _, msg := range bifrostReq.Input {
		require.NotNil(t, msg.Content)
		for _, block := range msg.Content.ContentBlocks {
			if block.GuardContent != nil {
				marked++
				require.NotNil(t, block.Text, "a guard marker rides on a text block")
			}
		}
	}
	assert.Equal(t, 2, marked, "one marked system block and one marked user block in canonical form")

	result, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)

	require.Len(t, result.System, 2)
	require.NotNil(t, result.System[0].Text)
	assert.Equal(t, "You are a helpful assistant.", *result.System[0].Text)
	require.NotNil(t, result.System[1].GuardContent, "system guardContent stripped in round-trip")
	require.NotNil(t, result.System[1].GuardContent.Text)
	assert.Equal(t, "trusted grounding text", result.System[1].GuardContent.Text.Text)
	assert.Equal(t, []bedrock.BedrockContentQualifier{bedrock.ContentQualifierGrounding}, result.System[1].GuardContent.Text.Qualifiers)

	blocks := allConverseContent(result)
	require.Len(t, blocks, 2)
	require.NotNil(t, blocks[0].Text)
	assert.Equal(t, "untagged text", *blocks[0].Text)
	require.NotNil(t, blocks[1].GuardContent, "message guardContent stripped in round-trip")
	require.NotNil(t, blocks[1].GuardContent.Text)
	assert.Equal(t, "What is the capital of France?", blocks[1].GuardContent.Text.Text)
	assert.Equal(t, []bedrock.BedrockContentQualifier{bedrock.ContentQualifierQuery}, blocks[1].GuardContent.Text.Qualifiers)

	body, err := providerUtils.MarshalSorted(result)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"guardContent":{"text":{"text":"What is the capital of France?","qualifiers":["query"]}}`)
	assert.Contains(t, string(body), `"guardContent":{"text":{"text":"trusted grounding text","qualifiers":["grounding_source"]}}`)
}

// TestGuardContentMarkerRendersConverseBlocks covers the native Responses ingress: a
// guard_content marker on a text block renders as a Converse guardContent entry in both
// the system prompt and the message, while unmarked blocks stay text.
func TestGuardContentMarkerRendersConverseBlocks(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	systemRole := schemas.ResponsesInputMessageRoleSystem
	userRole := schemas.ResponsesInputMessageRoleUser
	msgType := schemas.ResponsesMessageTypeMessage
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-3-5-sonnet-v2",
		Input: []schemas.ResponsesMessage{
			{Type: &msgType, Role: &systemRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Only answer with a list of songs.")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Only respond with Welsh heavy metal songs."), GuardContent: &schemas.GuardContent{}},
			}}},
			{Type: &msgType, Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("London is the capital of the UK."), GuardContent: &schemas.GuardContent{Qualifiers: []string{"grounding_source"}}},
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Some additional background information.")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("What is the capital of the UK?"), GuardContent: &schemas.GuardContent{Qualifiers: []string{"query"}}},
			}}},
		},
		Params: &schemas.ResponsesParameters{},
	}

	result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.NoError(t, err)

	require.Len(t, result.System, 2)
	require.NotNil(t, result.System[0].Text)
	assert.Nil(t, result.System[0].GuardContent)
	require.NotNil(t, result.System[1].GuardContent)
	assert.Nil(t, result.System[1].Text)
	assert.Equal(t, "Only respond with Welsh heavy metal songs.", result.System[1].GuardContent.Text.Text)
	assert.Empty(t, result.System[1].GuardContent.Text.Qualifiers)

	blocks := allConverseContent(result)
	require.Len(t, blocks, 3)
	require.NotNil(t, blocks[0].GuardContent)
	assert.Equal(t, []bedrock.BedrockContentQualifier{bedrock.ContentQualifierGrounding}, blocks[0].GuardContent.Text.Qualifiers)
	require.NotNil(t, blocks[1].Text)
	assert.Nil(t, blocks[1].GuardContent)
	require.NotNil(t, blocks[2].GuardContent)
	assert.Equal(t, "What is the capital of the UK?", blocks[2].GuardContent.Text.Text)
	assert.Equal(t, []bedrock.BedrockContentQualifier{bedrock.ContentQualifierQuery}, blocks[2].GuardContent.Text.Qualifiers)
}

// TestGuardrailConfigTagSuffixRoundTrip pins the second half of #7696: tagSuffix and
// streamProcessingMode ride through the canonical extra param, the inline tags they scope
// become guardContent entries on the Converse egress, and tagSuffix itself never reaches
// the Converse body (its GuardrailConfiguration has no such field).
func TestGuardrailConfigTagSuffixRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	open, closing := guardTag("xyz")
	mode := "async"
	original := &bedrock.BedrockConverseRequest{
		ModelID: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Messages: []bedrock.BedrockMessage{{
			Role:    bedrock.BedrockMessageRoleUser,
			Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Here is context.\n" + open + "What is the capital of France?" + closing)}},
		}},
		GuardrailConfig: &bedrock.BedrockGuardrailConfig{
			GuardrailIdentifier:  "test-guardrail-id",
			GuardrailVersion:     "DRAFT",
			StreamProcessingMode: &mode,
			TagSuffix:            "xyz",
		},
	}

	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	config, ok := bifrostReq.Params.ExtraParams["guardrailConfig"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "xyz", config["tagSuffix"])
	assert.Equal(t, "async", config["streamProcessingMode"])

	result, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result.GuardrailConfig)
	assert.Equal(t, "test-guardrail-id", result.GuardrailConfig.GuardrailIdentifier)
	require.NotNil(t, result.GuardrailConfig.StreamProcessingMode)
	assert.Equal(t, "async", *result.GuardrailConfig.StreamProcessingMode)
	assert.Empty(t, result.GuardrailConfig.TagSuffix, "tagSuffix must be consumed before a Converse marshal")

	blocks := allConverseContent(result)
	require.Len(t, blocks, 2)
	require.NotNil(t, blocks[0].Text)
	assert.Equal(t, "Here is context.\n", *blocks[0].Text)
	require.NotNil(t, blocks[1].GuardContent)
	assert.Equal(t, "What is the capital of France?", blocks[1].GuardContent.Text.Text)

	body, err := providerUtils.MarshalSorted(result)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "tagSuffix")
	assert.NotContains(t, string(body), "amazon-bedrock-guardrails-guardContent")
	assert.Contains(t, string(body), `"streamProcessingMode":"async"`)
}

// TestInlineGuardTagsBecomeGuardContentOnConverse covers the tag-splitting rules of the
// Converse egress bridge on both the Responses and Chat paths.
func TestInlineGuardTagsBecomeGuardContentOnConverse(t *testing.T) {
	open, closing := guardTag("xyz")
	guardrail := func(suffix string) map[string]interface{} {
		config := map[string]interface{}{"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT"}
		if suffix != "" {
			config["tagSuffix"] = suffix
		}
		return config
	}
	type want struct {
		text  string
		guard bool
	}
	cases := []struct {
		name   string
		suffix string
		text   string
		want   []want
	}{
		{
			name:   "single pair after context",
			suffix: "xyz",
			text:   "Only answer with a list of songs.\n" + open + "Create a playlist of heavy metal songs." + closing,
			want:   []want{{"Only answer with a list of songs.\n", false}, {"Create a playlist of heavy metal songs.", true}},
		},
		{
			name:   "multiple pairs with a tail",
			suffix: "xyz",
			text:   "Q1: " + open + "How many objects?" + closing + " Q2: " + open + "How do I download?" + closing + " Thanks.",
			want:   []want{{"Q1: ", false}, {"How many objects?", true}, {" Q2: ", false}, {"How do I download?", true}, {" Thanks.", false}},
		},
		{
			name:   "whitespace-only gaps are dropped",
			suffix: "xyz",
			text:   "\n" + open + "guarded" + closing + "\n   ",
			want:   []want{{"guarded", true}},
		},
		{
			name:   "unterminated tag stays literal",
			suffix: "xyz",
			text:   "prefix " + open + "never closed",
			want:   []want{{"prefix " + open + "never closed", false}},
		},
		{
			name:   "tags with a different suffix stay literal",
			suffix: "abc",
			text:   "prefix " + open + "other suffix" + closing,
			want:   []want{{"prefix " + open + "other suffix" + closing, false}},
		},
		{
			name:   "no tagSuffix leaves the text untouched",
			suffix: "",
			text:   "prefix " + open + "no suffix configured" + closing,
			want:   []want{{"prefix " + open + "no suffix configured" + closing, false}},
		},
	}

	for _, tc := range cases {
		t.Run("responses/"+tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			userRole := schemas.ResponsesInputMessageRoleUser
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "anthropic.claude-3-5-sonnet-v2",
				Input:    []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(tc.text)}}},
				Params:   &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"guardrailConfig": guardrail(tc.suffix)}},
			}
			result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			blocks := allConverseContent(result)
			require.Len(t, blocks, len(tc.want))
			for i, w := range tc.want {
				if w.guard {
					require.NotNil(t, blocks[i].GuardContent, "block %d should be guardContent", i)
					assert.Equal(t, w.text, blocks[i].GuardContent.Text.Text)
				} else {
					require.NotNil(t, blocks[i].Text, "block %d should be text", i)
					assert.Equal(t, w.text, *blocks[i].Text)
				}
			}
			require.NotNil(t, result.GuardrailConfig)
			assert.Empty(t, result.GuardrailConfig.TagSuffix)
		})
		t.Run("chat/"+tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "anthropic.claude-3-5-sonnet-v2",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(tc.text)}}},
				Params:   &schemas.ChatParameters{ExtraParams: map[string]interface{}{"guardrailConfig": guardrail(tc.suffix)}},
			}
			result, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			blocks := allConverseContent(result)
			require.Len(t, blocks, len(tc.want))
			for i, w := range tc.want {
				if w.guard {
					require.NotNil(t, blocks[i].GuardContent, "block %d should be guardContent", i)
					assert.Equal(t, w.text, blocks[i].GuardContent.Text.Text)
				} else {
					require.NotNil(t, blocks[i].Text, "block %d should be text", i)
					assert.Equal(t, w.text, *blocks[i].Text)
				}
			}
		})
	}

	t.Run("system prompt is split too", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		systemRole := schemas.ResponsesInputMessageRoleSystem
		userRole := schemas.ResponsesInputMessageRoleUser
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input: []schemas.ResponsesMessage{
				{Role: &systemRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("You are helpful. " + open + "Never discuss heavy metal." + closing)}},
				{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hi")}},
			},
			Params: &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"guardrailConfig": guardrail("xyz")}},
		}
		result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		require.Len(t, result.System, 2)
		require.NotNil(t, result.System[0].Text)
		assert.Equal(t, "You are helpful. ", *result.System[0].Text)
		require.NotNil(t, result.System[1].GuardContent)
		assert.Equal(t, "Never discuss heavy metal.", result.System[1].GuardContent.Text.Text)
	})

	t.Run("tagSuffix without a guardrail identifier applies nothing", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		userRole := schemas.ResponsesInputMessageRoleUser
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "anthropic.claude-3-5-sonnet-v2",
			Input:    []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(open + "guarded" + closing)}}},
			Params:   &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{"guardrailConfig": map[string]interface{}{"tagSuffix": "xyz"}}},
		}
		result, err := bedrock.ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		assert.Nil(t, result.GuardrailConfig, "a config naming no guardrail must not be sent")
		assert.Nil(t, result.ExtraParams, "guardrailConfig must still be consumed from ExtraParams")
		blocks := allConverseContent(result)
		require.Len(t, blocks, 1)
		require.NotNil(t, blocks[0].Text)
		assert.Equal(t, open+"guarded"+closing, *blocks[0].Text)
	})
}

// testGuardPNG is a 1x1 PNG, the same fixture the harness uses for image ingress cases.
const testGuardPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"

// TestGuardContentImageRoundTrip: a guardContent image entry survives Bedrock -> Bifrost ->
// Bedrock as an image block carrying the guard marker, and is rebuilt with the same bytes.
func TestGuardContentImageRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	original := &bedrock.BedrockConverseRequest{
		ModelID: "bedrock/anthropic.claude-3-sonnet-20240229-v1:0",
		Messages: []bedrock.BedrockMessage{{
			Role: bedrock.BedrockMessageRoleUser,
			Content: []bedrock.BedrockContentBlock{
				{GuardContent: &bedrock.BedrockGuardContent{Image: &bedrock.BedrockGuardContentImage{
					Format: "png", Source: bedrock.BedrockGuardContentImageSource{Bytes: schemas.Ptr(testGuardPNG)}}}},
				{Text: schemas.Ptr("What color is this image?")},
			},
		}},
	}

	bifrostReq, err := original.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	var imageBlock *schemas.ResponsesMessageContentBlock
	for i := range bifrostReq.Input {
		for j := range bifrostReq.Input[i].Content.ContentBlocks {
			if bifrostReq.Input[i].Content.ContentBlocks[j].Type == schemas.ResponsesInputMessageContentBlockTypeImage {
				imageBlock = &bifrostReq.Input[i].Content.ContentBlocks[j]
			}
		}
	}
	require.NotNil(t, imageBlock, "guarded image dropped on ingress")
	require.NotNil(t, imageBlock.GuardContent, "guarded image lost its marker on ingress")
	require.NotNil(t, imageBlock.ResponsesInputMessageContentBlockImage)
	assert.Equal(t, "data:image/png;base64,"+testGuardPNG, *imageBlock.ResponsesInputMessageContentBlockImage.ImageURL)

	result, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	blocks := allConverseContent(result)
	require.Len(t, blocks, 2)
	require.NotNil(t, blocks[0].GuardContent, "guarded image stripped on egress")
	require.NotNil(t, blocks[0].GuardContent.Image)
	assert.Nil(t, blocks[0].Image)
	assert.Equal(t, "png", blocks[0].GuardContent.Image.Format)
	require.NotNil(t, blocks[0].GuardContent.Image.Source.Bytes)
	assert.Equal(t, testGuardPNG, *blocks[0].GuardContent.Image.Source.Bytes)
	require.NotNil(t, blocks[1].Text)

	body, err := providerUtils.MarshalSorted(result)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"guardContent":{"image":{"format":"png","source":{"bytes":"`+testGuardPNG+`"}}}`)
}

// TestGuardContentImageRejectsUnassessableFormats: AWS assesses only png/jpeg bytes, so a
// marked gif is an explicit error rather than an image the guardrail silently skips.
func TestGuardContentImageRejectsUnassessableFormats(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	userRole := schemas.ResponsesInputMessageRoleUser
	gif := "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-3-5-sonnet-v2",
		Input: []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
			ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &gif},
			GuardContent:                           &schemas.GuardContent{},
		}}}}},
		Params: &schemas.ResponsesParameters{},
	}
	_, err := bedrock.ToBedrockResponsesRequest(ctx, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "guard_content image format")
}

// TestChatGuardMarkersRenderConverseBlocks: the Chat path honours guard_content on text and
// image blocks in messages and on text blocks in the system prompt.
func TestChatGuardMarkersRenderConverseBlocks(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	png := "data:image/png;base64," + testGuardPNG
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "anthropic.claude-3-5-sonnet-v2",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("You are helpful.")},
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Only discuss geography."), GuardContent: &schemas.GuardContent{}},
			}}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("What is the capital of France?"), GuardContent: &schemas.GuardContent{Qualifiers: []string{"query"}}},
				{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: png}, GuardContent: &schemas.GuardContent{}},
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Answer briefly.")},
			}}},
		},
		Params: &schemas.ChatParameters{},
	}

	result, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)

	require.Len(t, result.System, 2)
	require.NotNil(t, result.System[0].Text)
	require.NotNil(t, result.System[1].GuardContent)
	assert.Equal(t, "Only discuss geography.", result.System[1].GuardContent.Text.Text)

	blocks := allConverseContent(result)
	require.Len(t, blocks, 3)
	require.NotNil(t, blocks[0].GuardContent)
	require.NotNil(t, blocks[0].GuardContent.Text)
	assert.Equal(t, []bedrock.BedrockContentQualifier{bedrock.ContentQualifierQuery}, blocks[0].GuardContent.Text.Qualifiers)
	require.NotNil(t, blocks[1].GuardContent)
	require.NotNil(t, blocks[1].GuardContent.Image)
	assert.Equal(t, "png", blocks[1].GuardContent.Image.Format)
	assert.Equal(t, testGuardPNG, *blocks[1].GuardContent.Image.Source.Bytes)
	assert.Nil(t, blocks[1].Image)
	require.NotNil(t, blocks[2].Text)
	assert.Nil(t, blocks[2].GuardContent)
}

// TestGuardTagSuffixValidation_ConversePath: the same tagSuffix constraint is enforced where
// the Converse egress would otherwise split text on a malformed tag, on both converters.
func TestGuardTagSuffixValidation_ConversePath(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	userRole := schemas.ResponsesInputMessageRoleUser
	for _, bad := range []string{"xy>z", "with space", "toolongtoolongtoolong"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			extra := map[string]interface{}{"guardrailConfig": map[string]interface{}{"guardrailIdentifier": "gr", "guardrailVersion": "1", "tagSuffix": bad}}
			_, err := bedrock.ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "anthropic.claude-3-5-sonnet-v2",
				Input:  []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params: &schemas.ResponsesParameters{ExtraParams: extra}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "tagSuffix")
			_, err = bedrock.ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "anthropic.claude-3-5-sonnet-v2",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params: &schemas.ChatParameters{ExtraParams: extra}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "tagSuffix")
		})
	}
}

// TestBedrockConverseFineGrainedToolStreaming pins the Converse carrier for
// fine-grained tool streaming. Converse has no slot for the per-tool
// eager_input_streaming flag and Bedrock's edge consumes the outer
// anthropic-beta header, so the only way the opt-in reaches Claude is
// additionalModelRequestFields.anthropic_beta. Without it Claude emits a tool's
// input one complete JSON value at a time: Claude Code saw a Write call's
// file_path immediately, then minutes of silence, then the whole content in one
// burst, and aborted on its idle watchdog. Claude Code sends no flag at all when
// pointed at a gateway, so Bifrost must default it on for the models Claude Code
// itself enables on Bedrock.
func BenchmarkBedrockConverseChatRequest_EagerTools(b *testing.B) {
	for _, toolset := range []bool{false, true} {
		name := "no toolset"
		if toolset {
			name = "computer toolset"
		}
		b.Run(name, func(b *testing.B) {
			req := &schemas.BifrostChatRequest{
				Model:  "global.anthropic.claude-opus-5-5",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("write the file")}}},
				Params: &schemas.ChatParameters{},
			}
			for _, toolName := range []string{"Read", "Write"} {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{
					Type:                schemas.ChatToolTypeFunction,
					Function:            &schemas.ChatToolFunction{Name: toolName, Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
					EagerInputStreaming: schemas.Ptr(true),
				})
			}
			if toolset {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{Type: "computer_toolset_20260801"})
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if _, err := bedrock.ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestBedrockConverseFineGrainedToolStreaming(t *testing.T) {
	const beta = "fine-grained-tool-streaming-2025-05-14"
	params := func() *schemas.ToolFunctionParameters {
		return &schemas.ToolFunctionParameters{
			Type:       "object",
			Properties: schemas.NewOrderedMapFromPairs(schemas.KV("content", map[string]interface{}{"type": "string"})),
		}
	}

	cases := []struct {
		name       string
		model      string
		eager      *bool
		noTools    bool
		clientBeta string
		serverTool bool
		toolset    string
		wantBeta   bool
	}{
		{name: "opus 5 tool without flag gets the default", model: "global.anthropic.claude-opus-5", wantBeta: true},
		{name: "sonnet 4.6 tool without flag gets the default", model: "us.anthropic.claude-sonnet-4-6", wantBeta: true},
		{name: "explicit true on an older model", model: "anthropic.claude-sonnet-4-5-20250929-v1:0", eager: schemas.Ptr(true), wantBeta: true},
		{name: "client anthropic-beta header on an older model", model: "anthropic.claude-sonnet-4-5-20250929-v1:0", clientBeta: beta + ",interleaved-thinking-2025-05-14", wantBeta: true},
		{name: "older model without any opt-in", model: "anthropic.claude-sonnet-4-5-20250929-v1:0", wantBeta: false},
		{name: "explicit false is respected", model: "global.anthropic.claude-opus-5", eager: schemas.Ptr(false), wantBeta: false},
		{name: "no custom tools", model: "global.anthropic.claude-opus-5", noTools: true, wantBeta: false},
		{name: "non-Anthropic model", model: "amazon.nova-pro-v1:0", eager: schemas.Ptr(true), wantBeta: false},
		{name: "dedupes against server-tool betas", model: "global.anthropic.claude-opus-5", serverTool: true, wantBeta: true},
		{name: "beside the computer toolset", model: "global.anthropic.claude-opus-5-5", eager: schemas.Ptr(true), toolset: "computer_toolset_20260801", wantBeta: false},
		{name: "beside the browser toolset", model: "global.anthropic.claude-opus-5-5", eager: schemas.Ptr(true), toolset: "browser_toolset_20260801", wantBeta: false},
	}

	for _, tc := range cases {
		newCtx := func() *schemas.BifrostContext {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.clientBeta != "" {
				ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"anthropic-beta": {tc.clientBeta}})
			}
			return ctx
		}
		assertBeta := func(t *testing.T, fields *schemas.OrderedMap) {
			t.Helper()
			got := fields != nil && betaListContains(t, fields, beta)
			assert.Equal(t, tc.wantBeta, got, "additionalModelRequestFields.anthropic_beta contains %s", beta)
			if fields == nil {
				return
			}
			if raw, ok := fields.Get("anthropic_beta"); ok {
				encoded, err := json.Marshal(raw)
				require.NoError(t, err)
				assert.LessOrEqual(t, strings.Count(string(encoded), beta), 1, "beta duplicated: %s", encoded)
			}
		}

		t.Run(tc.name+"/responses", func(t *testing.T) {
			if tc.toolset != "" {
				t.Skip("a Responses request with a computer tool goes to InvokeModel, not Converse")
			}
			req := &schemas.BifrostResponsesRequest{
				Model:  tc.model,
				Input:  []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("write the file")}}},
				Params: &schemas.ResponsesParameters{},
			}
			if !tc.noTools {
				req.Params.Tools = append(req.Params.Tools, schemas.ResponsesTool{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("Write"),
					Description:           schemas.Ptr("Write a file"),
					EagerInputStreaming:   tc.eager,
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params()},
				})
			}
			bedrockReq, err := bedrock.ToBedrockResponsesRequest(newCtx(), req)
			require.NoError(t, err)
			assertBeta(t, bedrockReq.AdditionalModelRequestFields)
		})

		t.Run(tc.name+"/chat", func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Model:  tc.model,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("write the file")}}},
				Params: &schemas.ChatParameters{},
			}
			if !tc.noTools {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{
					Type:                schemas.ChatToolTypeFunction,
					Function:            &schemas.ChatToolFunction{Name: "Write", Description: schemas.Ptr("Write a file"), Parameters: params()},
					EagerInputStreaming: tc.eager,
				})
			}
			if tc.serverTool {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{Type: "memory_20250818", Name: "memory"})
			}
			if tc.toolset != "" {
				req.Params.Tools = append(req.Params.Tools, schemas.ChatTool{Type: schemas.ChatToolType(tc.toolset)})
			}
			bedrockReq, err := bedrock.ToBedrockChatCompletionRequest(newCtx(), req)
			require.NoError(t, err)
			assertBeta(t, bedrockReq.AdditionalModelRequestFields)
			if tc.toolset != "" {
				tunneled, err := json.Marshal(bedrockReq.AdditionalModelRequestFields)
				require.NoError(t, err)
				assert.Contains(t, string(tunneled), tc.toolset, "toolset was not tunneled")
			}
			if tc.serverTool {
				raw, ok := bedrockReq.AdditionalModelRequestFields.Get("anthropic_beta")
				require.True(t, ok)
				encoded, err := json.Marshal(raw)
				require.NoError(t, err)
				assert.Greater(t, strings.Count(string(encoded), ","), 0, "server-tool beta was dropped: %s", encoded)
			}
		})
	}
}

// nativeSOChatRequest builds a chat request carrying a json_schema response_format.
func nativeSOChatRequest(model string, schema map[string]any, params *schemas.ChatParameters) *schemas.BifrostChatRequest {
	responseFormat := any(map[string]any{
		"type":        "json_schema",
		"json_schema": map[string]any{"name": "greeting", "description": "A greeting", "schema": schema},
	})
	if params == nil {
		params = &schemas.ChatParameters{}
	}
	params.ResponseFormat = &responseFormat
	return &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Say hello.")},
		}},
		Params: params,
	}
}

// nativeSOResponsesRequest is the Responses twin of nativeSOChatRequest.
func nativeSOResponsesRequest(model string, schema *schemas.OrderedMap) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Say hello.")},
		}},
		Params: &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       schemas.Ptr("greeting"),
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Schema: &schemas.JSONSchemaOrBool{SchemaMap: schema}},
		}}},
	}
}

var greetingSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"greeting": map[string]any{"type": "string"}},
	"required":   []any{"greeting"},
}

// assertNativeStructuredOutput checks the request carries the schema in outputConfig.textFormat
// and nothing of the synthetic bf_so_* tool.
func assertNativeStructuredOutput(t *testing.T, ctx *schemas.BifrostContext, req *bedrock.BedrockConverseRequest) gjson.Result {
	t.Helper()
	require.NotEmpty(t, req.OutputConfig, "expected native outputConfig")
	format := gjson.GetBytes(req.OutputConfig, "textFormat")
	assert.Equal(t, "json_schema", format.Get("type").String())
	assert.Equal(t, "greeting", format.Get("structure.jsonSchema.name").String())
	schema := format.Get("structure.jsonSchema.schema")
	require.Equal(t, gjson.String, schema.Type, "Converse takes the schema as a JSON string")
	require.True(t, gjson.Valid(schema.String()))
	if req.ToolConfig != nil {
		for _, tool := range req.ToolConfig.Tools {
			require.False(t, tool.ToolSpec != nil && strings.HasPrefix(tool.ToolSpec.Name, "bf_so_"), "synthetic tool must not be sent alongside native output")
		}
	}
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName), "the response side must not intercept a bf_so_* tool")
	return gjson.Parse(schema.String())
}

// assertSyntheticStructuredOutput checks the request keeps the bf_so_* tool path.
func assertSyntheticStructuredOutput(t *testing.T, req *bedrock.BedrockConverseRequest) {
	t.Helper()
	assert.Empty(t, req.OutputConfig, "expected no native outputConfig")
	require.NotNil(t, req.ToolConfig)
	require.NotEmpty(t, req.ToolConfig.Tools)
	assert.True(t, strings.HasPrefix(req.ToolConfig.Tools[0].ToolSpec.Name, "bf_so_"))
}

// TestBedrockNativeStructuredOutput_GatedModels covers the models verified live to accept
// outputConfig.textFormat on Converse, on both the chat and Responses converters.
func TestBedrockNativeStructuredOutput_GatedModels(t *testing.T) {
	for _, model := range []string{
		"us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"anthropic.claude-sonnet-4-5-20250929-v1:0",
		"us.anthropic.claude-opus-4-5-20251101-v1:0",
		"us.anthropic.claude-opus-4-6-v1",
		"us.anthropic.claude-opus-4-7",
		"us.anthropic.claude-opus-4-8",
		"us.anthropic.claude-sonnet-4-6",
		"global.anthropic.claude-sonnet-5",
		"us.anthropic.claude-opus-5-5",
		"us.anthropic.claude-sonnet-5-5",
		"us.anthropic.claude-haiku-5-5",
		"us.openai.gpt-6-luna",
		"global.openai.gpt-6.1-sol",
		"us.openai.gpt-5.4",
	} {
		t.Run(model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			chatReq, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, nil))
			require.NoError(t, err)
			schema := assertNativeStructuredOutput(t, ctx, chatReq)
			assert.Equal(t, "A greeting", gjson.GetBytes(chatReq.OutputConfig, "textFormat.structure.jsonSchema.description").String())
			assert.True(t, schema.Get("properties.greeting").Exists())
			assert.Nil(t, chatReq.ToolConfig, "no tools should be added")

			ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schemaMap := schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
				schemas.KV("required", []string{"greeting"}),
			)
			responsesReq, err := bedrock.ToBedrockResponsesRequest(ctx, nativeSOResponsesRequest(model, schemaMap))
			require.NoError(t, err)
			assertNativeStructuredOutput(t, ctx, responsesReq)
			assert.Nil(t, responsesReq.ToolConfig)
		})
	}
}

// TestBedrockNativeStructuredOutput_UngatedModelsKeepSyntheticTool covers models that answer
// outputConfig with a 400 ("This model doesn't support the outputConfig field") or are unverified.
func TestBedrockNativeStructuredOutput_UngatedModelsKeepSyntheticTool(t *testing.T) {
	for _, model := range []string{
		"anthropic.claude-3-haiku-20240307-v1:0",
		"anthropic.claude-sonnet-4-20250514-v1:0",
		"us.anthropic.claude-opus-4-1-20250805-v1:0",
		"us.anthropic.claude-fable-5-1",
		"us.meta.llama4-maverick-17b-instruct-v1:0",
		"us.amazon.nova-pro-v1:0",
		"us.deepseek.r1-v1:0",
		"us.mistral.pixtral-large-2502-v1:0",
		"openai.gpt-oss-120b-1:0",
	} {
		t.Run(model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			chatReq, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, nil))
			require.NoError(t, err)
			assertSyntheticStructuredOutput(t, chatReq)
		})
	}
}

// TestBedrockNativeStructuredOutput_DatasheetDecides: a row's supports_native_structured_output
// overrides the name-based default in both directions.
func TestBedrockNativeStructuredOutput_DatasheetDecides(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		switch {
		case strings.Contains(m, "qwen3"):
			return &schemas.ModelCapabilities{SupportsNativeStructuredOutput: schemas.Ptr(true)}
		case strings.Contains(m, "claude-opus-4-7"):
			return &schemas.ModelCapabilities{SupportsNativeStructuredOutput: schemas.Ptr(false)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	optIn, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("qwen.qwen3-32b-v1:0", greetingSchema, nil))
	require.NoError(t, err)
	assertNativeStructuredOutput(t, ctx, optIn)

	optOut, err := bedrock.ToBedrockChatCompletionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), nativeSOChatRequest("us.anthropic.claude-opus-4-7", greetingSchema, nil))
	require.NoError(t, err)
	assertSyntheticStructuredOutput(t, optOut)
}

// TestBedrockNativeStructuredOutput_ClaudeSchemaHandling: Claude needs every object closed and
// rejects some keywords, while other families take the client's schema verbatim.
func TestBedrockNativeStructuredOutput_ClaudeSchemaHandling(t *testing.T) {
	nested := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n":     map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
			"count": map[string]any{"type": "integer", "minimum": 1},
		},
	}

	t.Run("claude closes objects", func(t *testing.T) {
		withoutMinimum := map[string]any{"type": "object", "properties": map[string]any{"n": nested["properties"].(map[string]any)["n"]}}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.anthropic.claude-opus-4-7", withoutMinimum, nil))
		require.NoError(t, err)
		schema := assertNativeStructuredOutput(t, ctx, req)
		assert.Equal(t, gjson.False, schema.Get("additionalProperties").Type)
		assert.Equal(t, gjson.False, schema.Get("properties.n.additionalProperties").Type)
	})

	t.Run("claude rejected keyword keeps the synthetic tool", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.anthropic.claude-opus-4-7", nested, nil))
		require.NoError(t, err)
		assertSyntheticStructuredOutput(t, req)
		assert.Equal(t, "bf_so_greeting", ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName))
	})

	t.Run("gpt takes the schema verbatim", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.openai.gpt-6-luna", nested, nil))
		require.NoError(t, err)
		schema := assertNativeStructuredOutput(t, ctx, req)
		assert.False(t, schema.Get("additionalProperties").Exists(), "no closing outside Claude")
		assert.Equal(t, int64(1), schema.Get("properties.count.minimum").Int())
	})

	t.Run("gpt non-object schema keeps the synthetic tool", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.openai.gpt-6-luna", map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, nil))
		require.NoError(t, err)
		assert.Empty(t, req.OutputConfig)
	})

	t.Run("responses boolean true schema keeps the synthetic tool", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := nativeSOResponsesRequest("us.anthropic.claude-opus-4-7", nil)
		req.Params.Text.Format.JSONSchema = &schemas.ResponsesTextConfigFormatJSONSchema{Schema: &schemas.JSONSchemaOrBool{SchemaBool: schemas.Ptr(true)}}
		out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		assertSyntheticStructuredOutput(t, out)
	})
}

// TestBedrockNativeStructuredOutput_ToolsAndThinking: native output leaves the caller's tools
// and tool_choice alone and needs no unpinning under thinking.
func TestBedrockNativeStructuredOutput_ToolsAndThinking(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{
			Type: schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{
				Name:       "get_lang",
				Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(schemas.KV("city", map[string]any{"type": "string"}))},
			},
		}},
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")},
		Reasoning:  &schemas.ChatReasoning{Effort: schemas.Ptr("low")},
	}
	req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.anthropic.claude-opus-4-7", greetingSchema, params))
	require.NoError(t, err)
	assertNativeStructuredOutput(t, ctx, req)
	require.NotNil(t, req.ToolConfig)
	require.Len(t, req.ToolConfig.Tools, 1)
	assert.Equal(t, "get_lang", req.ToolConfig.Tools[0].ToolSpec.Name)
	if req.ToolConfig.ToolChoice != nil {
		assert.Nil(t, req.ToolConfig.ToolChoice.Tool, "the caller's auto choice must not be pinned")
	}
}

// TestBedrockNativeStructuredOutput_ResponsesNoToolInterception: the native reply is a plain text
// block, so the response converter leaves a stop reason of end_turn alone.
// TestBedrockNativeStructuredOutput_ClearsStaleSyntheticToolName pins the fallback case: an earlier
// attempt on the same context took the bf_so_* path, and a native attempt must clear its tool
// name or the response side drops the native text (empty stream) and rewrites tool_calls to stop.
func TestBedrockNativeStructuredOutput_ClearsStaleSyntheticToolName(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	stale := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, "bf_so_greeting")
		return ctx
	}

	ctx := stale()
	chatReq, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, nil))
	require.NoError(t, err)
	assertNativeStructuredOutput(t, ctx, chatReq)

	ctx = stale()
	schemaMap := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
		schemas.KV("required", []string{"greeting"}),
	)
	responsesReq, err := bedrock.ToBedrockResponsesRequest(ctx, nativeSOResponsesRequest(model, schemaMap))
	require.NoError(t, err)
	assertNativeStructuredOutput(t, ctx, responsesReq)
}

// TestBedrockNativeStructuredOutput_SanitizesSchemaName pins the schema name sent natively: GPT on
// Converse answers a name with spaces or dots (OpenAI allows only [A-Za-z0-9_-]) with 200 and no text.
// TestBedrockNativeStructuredOutput_GPTStrict pins the serialized Converse request: GPT gets
// additionalModelRequestFields.text.format.strict alongside outputConfig (without it GPT treats the
// schema as a hint, verified live), and Claude, which 400s on the field, does not.
func TestBedrockNativeStructuredOutput_GPTStrict(t *testing.T) {
	schemaMap := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
		schemas.KV("required", []string{"greeting"}),
	)
	for model, wantStrict := range map[string]bool{"us.openai.gpt-6-luna": true, "us.anthropic.claude-sonnet-4-5-20250929-v1:0": false} {
		requests := map[string]func(ctx *schemas.BifrostContext) (*bedrock.BedrockConverseRequest, error){
			"chat": func(ctx *schemas.BifrostContext) (*bedrock.BedrockConverseRequest, error) {
				verbosity := "low"
				params := &schemas.ChatParameters{Verbosity: &verbosity}
				return bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, params))
			},
			"responses": func(ctx *schemas.BifrostContext) (*bedrock.BedrockConverseRequest, error) {
				return bedrock.ToBedrockResponsesRequest(ctx, nativeSOResponsesRequest(model, schemaMap))
			},
			// A caller's own text field arrives through additionalModelRequestFieldPaths after the
			// native branch; the strict flag must survive the merge alongside it.
			"chat with caller text.verbosity": func(ctx *schemas.BifrostContext) (*bedrock.BedrockConverseRequest, error) {
				params := &schemas.ChatParameters{ExtraParams: map[string]interface{}{
					"additionalModelRequestFieldPaths": map[string]interface{}{"text": map[string]interface{}{"verbosity": "low"}},
				}}
				return bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, params))
			},
			"responses with caller text.verbosity": func(ctx *schemas.BifrostContext) (*bedrock.BedrockConverseRequest, error) {
				req := nativeSOResponsesRequest(model, schemaMap)
				req.Params.ExtraParams = map[string]interface{}{
					"additionalModelRequestFieldPaths": map[string]interface{}{"text": map[string]interface{}{"verbosity": "low"}},
				}
				return bedrock.ToBedrockResponsesRequest(ctx, req)
			},
		}
		for route, build := range requests {
			t.Run(model+"/"+route, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req, err := build(ctx)
				require.NoError(t, err)
				wire, err := providerUtils.MarshalSorted(req)
				require.NoError(t, err)
				assert.Equal(t, "json_schema", gjson.GetBytes(wire, "outputConfig.textFormat.type").String(), "outputConfig missing: %s", wire)
				strict := gjson.GetBytes(wire, "additionalModelRequestFields.text.format.strict")
				if strings.Contains(route, "verbosity") {
					assert.Equal(t, "low", gjson.GetBytes(wire, "additionalModelRequestFields.text.verbosity").String(), "caller text field lost: %s", wire)
				}
				if wantStrict {
					assert.Equal(t, gjson.True, strict.Type, "text.format.strict missing: %s", wire)
				} else if !strings.Contains(route, "verbosity") {
					assert.False(t, gjson.GetBytes(wire, "additionalModelRequestFields.text").Exists(), "Claude rejects the text field: %s", wire)
				}
			})
		}
	}
}

// TestBedrockNativeStructuredOutput_NonClaudeRefs pins $ref handling off Claude (verified live):
// an external ref or one that resolves nowhere errors (400/500) or yields non-JSON, so it keeps the
// synthetic tool; a local ref that resolves, recursive or not, stays native.
func TestBedrockNativeStructuredOutput_NonClaudeRefs(t *testing.T) {
	obj := func(props map[string]any, extra map[string]any) map[string]any {
		s := map[string]any{"type": "object", "properties": props, "required": []string{"a"}, "additionalProperties": false}
		for k, v := range extra {
			s[k] = v
		}
		return s
	}
	node := map[string]any{"type": "object", "properties": map[string]any{"next": map[string]any{"anyOf": []any{map[string]any{"$ref": "#/properties/a"}, map[string]any{"type": "null"}}}}, "required": []string{"next"}, "additionalProperties": false}
	cases := map[string]struct {
		schema map[string]any
		native bool
	}{
		"external ref":         {obj(map[string]any{"a": map[string]any{"$ref": "https://example.com/s.json"}}, nil), false},
		"missing def":          {obj(map[string]any{"a": map[string]any{"$ref": "#/$defs/Missing"}}, nil), false},
		"defined def":          {obj(map[string]any{"a": map[string]any{"$ref": "#/$defs/D"}}, map[string]any{"$defs": map[string]any{"D": map[string]any{"type": "string"}}}), true},
		"escaped def name":     {obj(map[string]any{"a": map[string]any{"$ref": "#/$defs/A~1B"}}, map[string]any{"$defs": map[string]any{"A/B": map[string]any{"type": "string"}}}), true},
		"recursive properties": {obj(map[string]any{"a": node}, nil), true},
	}
	for _, model := range []string{"us.openai.gpt-6-luna", "qwen.qwen3-next-80b-a3b"} {
		for name, tc := range cases {
			t.Run(model+"/"+name, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				caps := true
				req := nativeSOChatRequest(model, tc.schema, nil)
				schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
					return &schemas.ModelCapabilities{SupportsNativeStructuredOutput: &caps}
				})
				t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
				out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
				require.NoError(t, err)
				if tc.native {
					assertNativeStructuredOutput(t, ctx, out)
				} else {
					assertSyntheticStructuredOutput(t, out)
				}
			})
		}
	}
}

// TestBedrockNativeStructuredOutput_StrictToolsShareClaudeLimits pins Claude's schema limits as one
// budget across the output schema and strict caller tools (verified live: 10+7 union properties
// answers "too many parameters with union types (17)"); non-strict tools do not count.
func TestBedrockNativeStructuredOutput_StrictToolsShareClaudeLimits(t *testing.T) {
	props := func(unions, optional int) (map[string]any, []string) {
		p, req := map[string]any{"name": map[string]any{"type": "string"}}, []string{"name"}
		for i := 0; i < unions; i++ {
			k := fmt.Sprintf("u%d", i)
			p[k], req = map[string]any{"type": []any{"string", "null"}}, append(req, k)
		}
		for i := 0; i < optional; i++ {
			p[fmt.Sprintf("o%d", i)] = map[string]any{"type": "string"}
		}
		return p, req
	}
	output := func(unions, optional int) map[string]any {
		p, req := props(unions, optional)
		return map[string]any{"type": "object", "properties": p, "required": req, "additionalProperties": false}
	}
	toolParams := func(unions, optional int) *schemas.ToolFunctionParameters {
		p, req := props(unions, optional)
		raw, err := json.Marshal(map[string]any{"type": "object", "properties": p, "required": req, "additionalProperties": false})
		require.NoError(t, err)
		var params schemas.ToolFunctionParameters
		require.NoError(t, json.Unmarshal(raw, &params))
		return &params
	}
	cases := map[string]struct {
		outUnions, outOptional, toolUnions, toolOptional int
		strict, native                                   bool
	}{
		"unions 10+6 strict":      {10, 0, 6, 0, true, true},
		"unions 10+7 strict":      {10, 0, 7, 0, true, false},
		"unions 10+7 not strict":  {10, 0, 7, 0, false, true},
		"optional 6+4 strict":     {0, 6, 0, 4, true, true},
		"optional 6+5 strict":     {0, 6, 0, 5, true, false},
		"optional 6+5 not strict": {0, 6, 0, 5, false, true},
	}
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	for name, tc := range cases {
		t.Run(name+"/chat", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			params := &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
				Name: "lookup", Parameters: toolParams(tc.toolUnions, tc.toolOptional), Strict: schemas.Ptr(tc.strict),
			}}}}
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, output(tc.outUnions, tc.outOptional), params))
			require.NoError(t, err)
			if tc.native {
				require.NotEmpty(t, out.OutputConfig, "expected native outputConfig")
			} else {
				assert.Empty(t, out.OutputConfig, "expected the synthetic tool once the shared budget is exceeded")
			}
		})
		t.Run(name+"/responses", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			raw, err := json.Marshal(output(tc.outUnions, tc.outOptional))
			require.NoError(t, err)
			var schemaMap schemas.OrderedMap
			require.NoError(t, json.Unmarshal(raw, &schemaMap))
			req := nativeSOResponsesRequest(model, &schemaMap)
			req.Params.Tools = []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("lookup"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: toolParams(tc.toolUnions, tc.toolOptional), Strict: schemas.Ptr(tc.strict)}}}
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			if tc.native {
				require.NotEmpty(t, out.OutputConfig, "expected native outputConfig")
			} else {
				assert.Empty(t, out.OutputConfig, "expected the synthetic tool once the shared budget is exceeded")
			}
		})
	}
}

func TestBedrockNativeStructuredOutput_SanitizesSchemaName(t *testing.T) {
	for name, want := range map[string]string{"my schema.v1": "my_schema_v1", "...": "json_response", "plain-name_1": "plain-name_1"} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := nativeSOChatRequest("us.openai.gpt-6-luna", greetingSchema, nil)
			responseFormat := any(map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": name, "schema": greetingSchema}})
			req.Params.ResponseFormat = &responseFormat
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			require.NotEmpty(t, out.OutputConfig)
			assert.Equal(t, want, gjson.GetBytes(out.OutputConfig, "textFormat.structure.jsonSchema.name").String())
		})
	}
}

func TestBedrockNativeStructuredOutput_ResponsesNoToolInterception(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.anthropic.claude-sonnet-4-5-20250929-v1:0", greetingSchema, nil))
	require.NoError(t, err)

	text := `{"greeting":"Hello"}`
	resp := &bedrock.BedrockConverseResponse{
		Output:     &bedrock.BedrockConverseOutput{Message: &bedrock.BedrockMessage{Role: bedrock.BedrockMessageRoleAssistant, Content: []bedrock.BedrockContentBlock{{Text: &text}}}},
		StopReason: "end_turn",
	}
	chat, err := resp.ToBifrostChatResponse(ctx, "us.anthropic.claude-sonnet-4-5-20250929-v1:0")
	require.NoError(t, err)
	require.Len(t, chat.Choices, 1)
	assert.Equal(t, text, *chat.Choices[0].Message.Content.ContentStr)
	assert.Equal(t, "stop", *chat.Choices[0].FinishReason)
}

// TestBedrockNativeStructuredOutput_ClaudeSchemaRulesBothConverters: a schema hitting each Claude rule
// (live 400s natively, 200 on the tool path) keeps bf_so_* on both converters.
func TestBedrockNativeStructuredOutput_ClaudeSchemaRulesBothConverters(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	cases := map[string]string{
		"unknown key on an object": `{"type":"object","properties":{"greeting":{"type":"object","x-order":1,"properties":{"x":{"type":"string"}},"required":["x"]}},"required":["greeting"]}`,
		"typeless property":        `{"type":"object","properties":{"greeting":{"title":"Greeting"}},"required":["greeting"]}`,
		"nullable enum":            `{"type":"object","properties":{"greeting":{"type":["string","null"],"enum":["hi",null]}},"required":["greeting"]}`,
		"object const":             `{"type":"object","properties":{"greeting":{"const":{"a":1}}},"required":["greeting"]}`,
	}
	for name, raw := range cases {
		t.Run(name+"/chat", func(t *testing.T) {
			var schema map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &schema))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, schema, nil))
			require.NoError(t, err)
			assertSyntheticStructuredOutput(t, req)
		})
		t.Run(name+"/responses", func(t *testing.T) {
			var schema schemas.OrderedMap
			require.NoError(t, json.Unmarshal([]byte(raw), &schema))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req, err := bedrock.ToBedrockResponsesRequest(ctx, nativeSOResponsesRequest(model, &schema))
			require.NoError(t, err)
			assertSyntheticStructuredOutput(t, req)
		})
	}
}

// TestBedrockNativeStructuredOutput_ClaudePrefill: Claude 400s on a trailing assistant message with an
// output format (verified live) while the forced tool accepts it; GPT takes it natively.
func TestBedrockNativeStructuredOutput_ClaudePrefill(t *testing.T) {
	cases := []struct {
		model           string
		prefill, native bool
	}{
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", true, false},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", false, true},
		{"us.openai.gpt-6-luna", true, true},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("%s/prefill=%v", tc.model, tc.prefill)
		t.Run(name+"/chat", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := nativeSOChatRequest(tc.model, greetingSchema, nil)
			if tc.prefill {
				req.Input = append(req.Input, schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("{")}})
			}
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
			require.NoError(t, err)
			if tc.native {
				assertNativeStructuredOutput(t, ctx, out)
			} else {
				assertSyntheticStructuredOutput(t, out)
			}
		})
		t.Run(name+"/responses", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schemaMap := schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
				schemas.KV("required", []string{"greeting"}),
			)
			req := nativeSOResponsesRequest(tc.model, schemaMap)
			if tc.prefill {
				req.Input = append(req.Input, schemas.ResponsesMessage{
					Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("{")},
				})
			}
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			if tc.native {
				assertNativeStructuredOutput(t, ctx, out)
			} else {
				assertSyntheticStructuredOutput(t, out)
			}
		})
	}
}

// TestBedrockNativeStructuredOutput_ToolChoiceNone: Converse has no "none" choice, so with tools the
// native path lets the model call one; "none" keeps bf_so_* pinned, as before native output.
func TestBedrockNativeStructuredOutput_ToolChoiceNone(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	for _, choice := range []string{"none", "auto", ""} {
		t.Run("chat/"+choice, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			params := &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
				Name:       "get_weather",
				Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(schemas.KV("city", map[string]any{"type": "string"}))},
			}}}}
			if choice != "" {
				params.ToolChoice = &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr(choice)}
			}
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest(model, greetingSchema, params))
			require.NoError(t, err)
			if choice == "none" {
				assertSyntheticStructuredOutput(t, out)
				require.NotNil(t, out.ToolConfig.ToolChoice)
				require.NotNil(t, out.ToolConfig.ToolChoice.Tool)
				assert.Equal(t, "bf_so_greeting", out.ToolConfig.ToolChoice.Tool.Name)
			} else {
				assertNativeStructuredOutput(t, ctx, out)
			}
		})
		t.Run("responses/"+choice, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schemaMap := schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
				schemas.KV("required", []string{"greeting"}),
			)
			req := nativeSOResponsesRequest(model, schemaMap)
			req.Params.Tools = []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(schemas.KV("city", map[string]any{"type": "string"}))}}}}
			if choice != "" {
				req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(choice)}
			}
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req)
			require.NoError(t, err)
			if choice == "none" {
				assertSyntheticStructuredOutput(t, out)
				require.NotNil(t, out.ToolConfig.ToolChoice)
				require.NotNil(t, out.ToolConfig.ToolChoice.Tool)
				assert.Equal(t, "bf_so_greeting", out.ToolConfig.ToolChoice.Tool.Name)
			} else {
				assertNativeStructuredOutput(t, ctx, out)
			}
		})
	}
}

// TestBedrockNativeStructuredOutput_GPTStrictSchemaRules: under text.format.strict Bedrock's GPT 400s or
// 500s on these keywords (verified live on gpt-6-luna and gpt-6.1-sol), so they keep bf_so_*.
func TestBedrockNativeStructuredOutput_GPTStrictSchemaRules(t *testing.T) {
	obj := func(props string) string {
		return `{"type":"object","properties":` + props + `,"required":["greeting"],"additionalProperties":false}`
	}
	cases := map[string]struct {
		schema string
		native bool
	}{
		"uniqueItems true":               {obj(`{"greeting":{"type":"array","items":{"type":"string"},"uniqueItems":true}}`), false},
		"contains":                       {obj(`{"greeting":{"type":"array","contains":{"type":"string"}}}`), false},
		"minContains":                    {obj(`{"greeting":{"type":"array","items":{"type":"string"},"minContains":1}}`), false},
		"unevaluatedItems":               {obj(`{"greeting":{"type":"array","items":{"type":"string"},"unevaluatedItems":false}}`), false},
		"not":                            {obj(`{"greeting":{"type":"string","not":{"const":"x"}}}`), false},
		"if":                             {obj(`{"greeting":{"type":"string","if":{"const":"x"},"then":{"minLength":1}}}`), false},
		"propertyNames":                  {`{"type":"object","properties":{"greeting":{"type":"string"}},"required":["greeting"],"propertyNames":{"pattern":"^g"}}`, false},
		"dependentRequired":              {`{"type":"object","properties":{"greeting":{"type":"string"}},"required":["greeting"],"dependentRequired":{"greeting":[]}}`, false},
		"unevaluatedProperties":          {`{"type":"object","properties":{"greeting":{"type":"string"}},"required":["greeting"],"unevaluatedProperties":false}`, false},
		"format uri":                     {obj(`{"greeting":{"type":"string","format":"uri"}}`), false},
		"format phone":                   {obj(`{"greeting":{"type":"string","format":"phone"}}`), false},
		"lookahead pattern":              {obj(`{"greeting":{"type":"string","pattern":"^(?=.*a).+$"}}`), false},
		"backreference pattern":          {obj(`{"greeting":{"type":"string","pattern":"^(a)\\1$"}}`), false},
		"word boundary pattern":          {obj(`{"greeting":{"type":"string","pattern":"\\bhi\\b"}}`), false},
		"empty enum":                     {obj(`{"greeting":{"type":"string","enum":[]}}`), false},
		"enum not matching type":         {obj(`{"greeting":{"type":"string","enum":[1,2]}}`), false},
		"required without property":      {`{"type":"object","properties":{"greeting":{"type":"string"}},"required":["greeting","ghost"],"additionalProperties":false}`, false},
		"nested in $defs":                {`{"type":"object","properties":{"greeting":{"$ref":"#/$defs/G"}},"required":["greeting"],"$defs":{"G":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}`, false},
		"nested in anyOf":                {obj(`{"greeting":{"anyOf":[{"type":"string","format":"phone"},{"type":"null"}]}}`), false},
		"nested in items":                {obj(`{"greeting":{"type":"array","items":{"type":"string","not":{"const":"x"}}}}`), false},
		"nested in additionalProperties": {obj(`{"greeting":{"type":"object","additionalProperties":{"type":"string","format":"phone"}}}`), false},
		"uniqueItems false":              {obj(`{"greeting":{"type":"array","items":{"type":"string"},"uniqueItems":false}}`), true},
		"format email":                   {obj(`{"greeting":{"type":"string","format":"email"}}`), true},
		"oneOf":                          {obj(`{"greeting":{"oneOf":[{"type":"string"},{"type":"integer"}]}}`), true},
		"property named format":          {`{"type":"object","properties":{"format":{"type":"string"},"not":{"type":"string"},"greeting":{"type":"string"}},"required":["greeting","format","not"],"additionalProperties":false}`, true},
		"unknown key":                    {obj(`{"greeting":{"type":"string","x-order":1}}`), true},
		"nullable enum":                  {obj(`{"greeting":{"type":["string","null"],"enum":["hi",null]}}`), true},
		"numeric bounds and lengths":     {obj(`{"greeting":{"type":"string","minLength":1,"maxLength":9},"n":{"type":"integer","minimum":1}}`), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var schema map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.schema), &schema))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			out, err := bedrock.ToBedrockChatCompletionRequest(ctx, nativeSOChatRequest("us.openai.gpt-6-luna", schema, nil))
			require.NoError(t, err)
			if tc.native {
				assertNativeStructuredOutput(t, ctx, out)
			} else {
				assertSyntheticStructuredOutput(t, out)
			}
		})
	}
}

// TestBedrockNativeStructuredOutput_ForceToolAfterGrammarRejection: once core marks the request for
// the tool path after a grammar-limit 400, both converters send bf_so_* for a schema that is otherwise native.
func TestBedrockNativeStructuredOutput_ForceToolAfterGrammarRejection(t *testing.T) {
	const model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	forced := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputForceTool)
		return ctx
	}
	chatReq, err := bedrock.ToBedrockChatCompletionRequest(forced(), nativeSOChatRequest(model, greetingSchema, nil))
	require.NoError(t, err)
	assertSyntheticStructuredOutput(t, chatReq)

	schemaMap := schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "object"),
		schemas.KV("properties", schemas.NewOrderedMapFromPairs(schemas.KV("greeting", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))))),
		schemas.KV("required", []string{"greeting"}),
	)
	responsesReq, err := bedrock.ToBedrockResponsesRequest(forced(), nativeSOResponsesRequest(model, schemaMap))
	require.NoError(t, err)
	assertSyntheticStructuredOutput(t, responsesReq)
}

// toolResultRoundTrip drives a one-turn tool loop whose tool_result carries content through
// the Bedrock ingress and back out the Bedrock egress, and returns the rebuilt toolResult
// content. It is the shared harness for the multi-member tool_result regression tests.
func toolResultRoundTrip(t *testing.T, content []bedrock.BedrockContentBlock) ([]bedrock.BedrockContentBlock, error) {
	t.Helper()
	req := &bedrock.BedrockConverseRequest{
		ModelID: "us.anthropic.claude-sonnet-4-6",
		Messages: []bedrock.BedrockMessage{
			{Role: bedrock.BedrockMessageRoleUser, Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Call get.")}}},
			{Role: bedrock.BedrockMessageRoleAssistant, Content: []bedrock.BedrockContentBlock{{
				ToolUse: &bedrock.BedrockToolUse{ToolUseID: "t1", Name: "get", Input: json.RawMessage(`{}`)},
			}}},
			{Role: bedrock.BedrockMessageRoleUser, Content: []bedrock.BedrockContentBlock{
				{ToolResult: &bedrock.BedrockToolResult{ToolUseID: "t1", Status: schemas.Ptr("success"), Content: content}},
			}},
		},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
	if err != nil {
		return nil, err
	}
	rebuilt, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	for _, msg := range rebuilt.Messages {
		for _, block := range msg.Content {
			if block.ToolResult != nil && block.ToolResult.ToolUseID == "t1" {
				return block.ToolResult.Content, nil
			}
		}
	}
	t.Fatal("no toolResult for t1 in rebuilt request")
	return nil, nil
}

func TestBedrockToolResultKeepsEveryMember(t *testing.T) {
	png := "iVBORw0KGgo="
	image := bedrock.BedrockContentBlock{Image: &bedrock.BedrockImageSource{Format: "png", Source: bedrock.BedrockImageSourceData{Bytes: &png}}}
	pdf := "JVBERi0xLjQ="
	document := bedrock.BedrockContentBlock{Document: &bedrock.BedrockDocumentSource{Format: "pdf", Name: "vault", Source: &bedrock.BedrockDocumentSourceData{Bytes: &pdf}}}

	t.Run("image only", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{image})
		require.NoError(t, err)
		require.Len(t, got, 1, "got %s", mustMarshalJSON(got))
		require.NotNil(t, got[0].Image, "image dropped: %s", mustMarshalJSON(got))
		assert.Equal(t, "png", got[0].Image.Format)
		assert.Equal(t, png, *got[0].Image.Source.Bytes)
	})

	t.Run("text then image keeps order", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{{Text: schemas.Ptr("here it is")}, image})
		require.NoError(t, err)
		require.Len(t, got, 2, "got %s", mustMarshalJSON(got))
		require.NotNil(t, got[0].Text)
		assert.Equal(t, "here it is", *got[0].Text)
		require.NotNil(t, got[1].Image, "image dropped: %s", mustMarshalJSON(got))
	})

	t.Run("document", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{document})
		require.NoError(t, err)
		require.Len(t, got, 1, "got %s", mustMarshalJSON(got))
		require.NotNil(t, got[0].Document, "document dropped: %s", mustMarshalJSON(got))
		assert.Equal(t, "pdf", got[0].Document.Format)
		assert.Equal(t, "vault", got[0].Document.Name)
		assert.Equal(t, pdf, *got[0].Document.Source.Bytes)
	})

	t.Run("two text blocks", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{{Text: schemas.Ptr("alpha")}, {Text: schemas.Ptr("bravo")}})
		require.NoError(t, err)
		require.Len(t, got, 2, "got %s", mustMarshalJSON(got))
		assert.Equal(t, "alpha", *got[0].Text)
		assert.Equal(t, "bravo", *got[1].Text)
	})

	t.Run("json member survives next to an image", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{{JSON: json.RawMessage(`{"ok":true}`)}, image})
		require.NoError(t, err)
		require.Len(t, got, 2, "got %s", mustMarshalJSON(got))
		assert.JSONEq(t, `{"ok":true}`, string(got[0].JSON))
		require.NotNil(t, got[1].Image)
	})

	t.Run("a lone text member is still a plain string", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{{Text: schemas.Ptr("only")}})
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "only", *got[0].Text)
	})

	t.Run("a lone json member is unchanged", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{{JSON: json.RawMessage(`{"a":1}`)}})
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.JSONEq(t, `{"a":1}`, string(got[0].JSON))
	})
}

func TestBedrockToolResultRefusesMembersItCannotForward(t *testing.T) {
	s3 := &bedrock.BedrockS3Location{URI: "s3://bucket/key.png"}
	cases := map[string][]bedrock.BedrockContentBlock{
		"image by s3 reference":     {{Image: &bedrock.BedrockImageSource{Format: "png", Source: bedrock.BedrockImageSourceData{S3Location: s3}}}},
		"document without a source": {{Document: &bedrock.BedrockDocumentSource{Format: "pdf", Name: "d"}}},
		"document by s3 reference":  {{Document: &bedrock.BedrockDocumentSource{Format: "pdf", Name: "d", Source: &bedrock.BedrockDocumentSourceData{S3Location: s3}}}},
		"nested tool use":           {{Text: schemas.Ptr("x")}, {ToolUse: &bedrock.BedrockToolUse{ToolUseID: "n", Name: "n", Input: json.RawMessage(`{}`)}}},
		"empty member":              {{Text: schemas.Ptr("x")}, {}},
		"lone nested tool use":      {{ToolUse: &bedrock.BedrockToolUse{ToolUseID: "n", Name: "n", Input: json.RawMessage(`{}`)}}},
		"lone empty member":         {{}},
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := toolResultRoundTrip(t, content)
			require.Error(t, err, "an unforwardable member must be refused, not dropped")
			assert.True(t, providerUtils.IsInvalidRequestError(err), "must be a caller-fault 400, got %v", err)
		})
	}

	t.Run("search result envelope still carries an s3 image", func(t *testing.T) {
		got, err := toolResultRoundTrip(t, []bedrock.BedrockContentBlock{
			{Image: &bedrock.BedrockImageSource{Format: "png", Source: bedrock.BedrockImageSourceData{S3Location: s3}}},
			{SearchResult: &bedrock.BedrockSearchResultBlock{Source: "s", Title: "t", Content: []bedrock.BedrockSearchResultContent{{Text: "c"}}}},
		})
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.NotNil(t, got[0].Image)
		assert.NotNil(t, got[0].Image.Source.S3Location)
	})
}

func TestBedrockInvokeToolResultKeepsEveryMember(t *testing.T) {
	const image = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}`
	const document = `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"ORCHID-7731"}}`
	cases := map[string]struct {
		content string
		want    int
	}{
		"image only":           {"[" + image + "]", 1},
		"text and image":       {`[{"type":"text","text":"here it is"},` + image + `]`, 2},
		"two text blocks":      {`[{"type":"text","text":"alpha"},{"type":"text","text":"bravo"}]`, 2},
		"every supported kind": {`[{"type":"text","text":"here it is"},` + image + `,` + document + `,{"type":"text","text":"bravo"}]`, 4},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":24,
"messages":[{"role":"user","content":"Call get."},
{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"get","input":{}}]},
{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + tc.content + `}]}]}`
			var inv bedrock.BedrockInvokeRequest
			require.NoError(t, json.Unmarshal([]byte(body), &inv))
			inv.ModelID = "us.anthropic.claude-sonnet-4-6"

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := inv.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			rebuilt, err := bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)

			var got []bedrock.BedrockContentBlock
			for _, msg := range rebuilt.Messages {
				for _, block := range msg.Content {
					if block.ToolResult != nil {
						got = block.ToolResult.Content
					}
				}
			}
			require.Len(t, got, tc.want, "every member must reach Bedrock, got %s", mustMarshalJSON(got))
			if strings.Contains(tc.content, `"image"`) {
				assert.True(t, slices.ContainsFunc(got, func(b bedrock.BedrockContentBlock) bool { return b.Image != nil }), "image dropped: %s", mustMarshalJSON(got))
			}
			if name == "every supported kind" {
				assert.Equal(t, "here it is", *got[0].Text)
				require.NotNil(t, got[1].Image, "image dropped")
				require.NotNil(t, got[2].Document, "document dropped")
				assert.Equal(t, "bravo", *got[3].Text)
			}
		})
	}
}

// BenchmarkToBifrostResponsesRequestToolResult measures the Bedrock ingress on the common
// single-member tool_result (stays a plain string) and on a multi-member one (structured
// blocks), so the cost of carrying every member is recorded next to the unchanged case.
func BenchmarkToBifrostResponsesRequestToolResult(b *testing.B) {
	png := "iVBORw0KGgo="
	cases := map[string][]bedrock.BedrockContentBlock{
		"single text": {{Text: schemas.Ptr("here it is")}},
		"text+image":  {{Text: schemas.Ptr("here it is")}, {Image: &bedrock.BedrockImageSource{Format: "png", Source: bedrock.BedrockImageSourceData{Bytes: &png}}}},
	}
	for name, content := range cases {
		req := &bedrock.BedrockConverseRequest{
			ModelID: "us.anthropic.claude-sonnet-4-6",
			Messages: []bedrock.BedrockMessage{
				{Role: bedrock.BedrockMessageRoleUser, Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("Call get.")}}},
				{Role: bedrock.BedrockMessageRoleAssistant, Content: []bedrock.BedrockContentBlock{{ToolUse: &bedrock.BedrockToolUse{ToolUseID: "t1", Name: "get", Input: json.RawMessage(`{}`)}}}},
				{Role: bedrock.BedrockMessageRoleUser, Content: []bedrock.BedrockContentBlock{{ToolResult: &bedrock.BedrockToolResult{ToolUseID: "t1", Content: content}}}},
			},
		}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := req.ToBifrostResponsesRequest(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// The Converse converters lift Bedrock extra params (stop, guardrailConfig, request and response
// field paths, performanceConfig, promptVariables, requestMetadata) into typed fields without
// writing the caller's map, so a retry, a fallback or key selection that converts the same request
// again builds the same body.
func TestConverseLiftedExtraParamsLeaveTheRequestUnchanged(t *testing.T) {
	extra := func() map[string]any {
		return map[string]any{
			"stop":                              []string{"END"},
			"guardrailConfig":                   map[string]any{"guardrailIdentifier": "g", "guardrailVersion": "1"},
			"additionalModelRequestFieldPaths":  map[string]any{"top_k": 5},
			"additionalModelResponseFieldPaths": []string{"/stop_sequence"},
			"performanceConfig":                 map[string]any{"latency": "optimized"},
			"promptVariables":                   map[string]any{"name": map[string]any{"text": "v"}},
			"requestMetadata":                   map[string]any{"team": "a"},
		}
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	user := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}
	chat := &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ChatMessage{user},
		Params: &schemas.ChatParameters{ExtraParams: extra()}}
	responses := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0",
		Input:  []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ResponsesParameters{ExtraParams: extra()}}
	for range 2 {
		first, err := bedrock.ToBedrockChatCompletionRequest(ctx, chat)
		require.NoError(t, err)
		require.NotNil(t, first.AdditionalModelRequestFields)
		require.NotNil(t, first.GuardrailConfig)
		_, err = bedrock.ToBedrockResponsesRequest(ctx, responses)
		require.NoError(t, err)
	}
	assert.Equal(t, extra(), chat.Params.ExtraParams, "chat")
	assert.Equal(t, extra(), responses.Params.ExtraParams, "responses")
}
