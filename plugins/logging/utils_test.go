package logging

import (
	"context"
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractInputHistoryDecisionInput pins how a decision input is logged:
// text and structured input as one user message, as a state always was, a null
// input as "null", and messages like a chat request, with their text and image
// parts and an unmodelled part kept as its type name. The payloads are
// synthetic.
func TestExtractInputHistoryDecisionInput(t *testing.T) {
	p := &LoggerPlugin{}
	history := func(input schemas.DecisionInput) []schemas.ChatMessage {
		t.Helper()
		messages, _ := p.extractInputHistory(&schemas.BifrostRequest{DecisionRequest: &schemas.BifrostDecisionRequest{Input: input}})
		return messages
	}

	text := history(schemas.DecisionInput{Text: schemas.Ptr("I was charged twice.")})
	require.Len(t, text, 1)
	assert.Equal(t, schemas.ChatMessageRoleUser, text[0].Role)
	assert.Equal(t, "I was charged twice.", *text[0].Content.ContentStr)

	structured := history(schemas.DecisionInput{Structured: map[string]any{"ticket": "refund"}})
	require.Len(t, structured, 1)
	assert.JSONEq(t, `{"ticket":"refund"}`, *structured[0].Content.ContentStr)

	null := history(schemas.DecisionInput{})
	require.Len(t, null, 1)
	assert.Equal(t, "null", *null[0].Content.ContentStr)

	var unknownPart schemas.DecisionInputPart
	require.NoError(t, schemas.Unmarshal([]byte(`{"type":"input_audio","audio":{"data":"AAAA"}}`), &unknownPart))
	messages := history(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
		{Role: "user", Content: schemas.DecisionInputContent{Text: schemas.Ptr("first")}},
		{Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("look")},
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,AAAA")},
			unknownPart,
			{Type: schemas.DecisionInputPartTypeText, Text: &schemas.DecisionText{Structured: map[string]any{"camera": "r-cam"}}},
			{Type: schemas.DecisionInputPartTypeImage, ID: schemas.Ptr("r-cam"), Data: schemas.DecisionData{File: []byte("\x89PNG\r\n\x1a\nCAM")}},
		}}},
	}})
	require.Len(t, messages, 2)
	assert.Equal(t, "first", *messages[0].Content.ContentStr)
	assert.Equal(t, schemas.ChatMessageRoleUser, messages[1].Role, "a message without a role is logged as the user's")
	blocks := messages[1].Content.ContentBlocks
	require.Len(t, blocks, 5)
	assert.Equal(t, "look", *blocks[0].Text)
	assert.Equal(t, "data:image/png;base64,AAAA", blocks[1].ImageURLStruct.URL)
	assert.Equal(t, "[input_audio]", *blocks[2].Text)
	assert.Equal(t, `{"camera":"r-cam"}`, *blocks[3].Text, "a structured text part is logged as JSON")
	assert.Equal(t, "data:image/png;base64,iVBORw0KGgpDQU0=", blocks[4].ImageURLStruct.URL, "an image sent by reference is logged as an image")

	files := history(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
		{Type: schemas.DecisionInputPartTypeFile, MimeType: schemas.Ptr("video/mp4"), Name: schemas.Ptr("clip"), Data: schemas.DecisionData{File: []byte("MP4-BYTES")}},
		{Type: schemas.DecisionInputPartTypeFile, MimeType: schemas.Ptr("audio/mpeg"), URL: schemas.Ptr("https://example.com/call.mp3")},
		{Type: schemas.DecisionInputPartTypeFile, MimeType: schemas.Ptr("application/pdf"), Data: schemas.DecisionData{File: []byte("%PDF")}},
	}}}}})
	require.Len(t, files, 1)
	fileBlocks := files[0].Content.ContentBlocks
	require.Len(t, fileBlocks, 3)
	for _, block := range fileBlocks {
		assert.Equal(t, schemas.ChatContentBlockTypeFile, block.Type, "a file is logged as a chat file block")
		require.NotNil(t, block.File)
	}
	assert.Equal(t, schemas.ChatInputFile{FileData: schemas.Ptr("TVA0LUJZVEVT"), Filename: schemas.Ptr("clip"), FileType: schemas.Ptr("video/mp4")}, *fileBlocks[0].File, "a multipart file keeps its bytes and part name")
	assert.Equal(t, schemas.ChatInputFile{FileURL: schemas.Ptr("https://example.com/call.mp3"), FileType: schemas.Ptr("audio/mpeg")}, *fileBlocks[1].File, "a file by URL is logged as its URL")
	assert.Equal(t, schemas.ChatInputFile{FileData: schemas.Ptr("JVBERg=="), FileType: schemas.Ptr("application/pdf")}, *fileBlocks[2].File)
}

// TestRequestToolsAreLoggedOnceInParams pins where a request's tool definitions are stored: in the
// row's params, as the client sent them, and not a second time in the tools column. It drives a
// typed Responses request and a realtime turn through both hooks and reads the stored row.
func TestRequestToolsAreLoggedOnceInParams(t *testing.T) {
	tools := []schemas.ResponsesTool{{
		Type:        schemas.ResponsesToolTypeFunction,
		Name:        schemas.Ptr("get_weather"),
		Description: schemas.Ptr("Look up the weather for a city"),
	}}
	for _, requestType := range []schemas.RequestType{schemas.ResponsesRequest, schemas.RealtimeRequest} {
		t.Run(string(requestType), func(t *testing.T) {
			store := newTestStore(t)
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			require.NoError(t, err)

			requestID := fmt.Sprintf("req-tools-once-%s", requestType)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
			if requestType == schemas.RealtimeRequest {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}
			_, _, err = plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
				RequestType: requestType,
				ResponsesRequest: &schemas.BifrostResponsesRequest{
					Provider: schemas.OpenAI,
					Model:    "gpt-4o",
					Params:   &schemas.ResponsesParameters{Tools: tools},
				},
			})
			require.NoError(t, err)
			_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{
				ResponsesResponse: &schemas.BifrostResponsesResponse{
					ExtraFields: schemas.BifrostResponseExtraFields{RequestType: requestType, Provider: schemas.OpenAI},
				},
			}, nil)
			require.NoError(t, err)
			require.NoError(t, plugin.Cleanup())

			row, err := store.FindByID(context.Background(), requestID)
			require.NoError(t, err)
			require.Empty(t, row.Tools)
			require.Empty(t, row.ToolsParsed)
			params, ok := row.ParamsParsed.(map[string]interface{})
			require.True(t, ok, "params should deserialize to a map, got %T", row.ParamsParsed)
			paramTools, ok := params["tools"].([]interface{})
			require.True(t, ok, "params should carry the request's tools, got %T", params["tools"])
			require.Len(t, paramTools, 1)
			tool, ok := paramTools[0].(map[string]interface{})
			require.True(t, ok)
			require.Equal(t, "get_weather", tool["name"])
		})
	}
}

// BenchmarkCaptureRequestTools measures the synchronous request-capture work, excluding
// async serialization and storage. Synthetic fixtures cover the common tool-free case
// and a 12-tool agent request, on all three paths that previously copied the tools.
func BenchmarkCaptureRequestTools(b *testing.B) {
	for _, count := range []int{0, 12} {
		tools := make([]schemas.ResponsesTool, count)
		for i := range tools {
			tools[i] = schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction,
				Name: schemas.Ptr(fmt.Sprintf("tool_%d", i)), Description: schemas.Ptr("Look up a synthetic value")}
		}
		response := &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Tools: tools}}
		chat := response.ToChatRequest()
		for _, kind := range []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ResponsesRequest, schemas.RealtimeRequest} {
			b.Run(fmt.Sprintf("%s/%d_tools", kind, count), func(b *testing.B) {
				request := &schemas.BifrostRequest{RequestType: kind}
				if kind == schemas.ChatCompletionRequest {
					request.ChatRequest = chat
				} else {
					request.ResponsesRequest = response
				}
				plugin := &LoggerPlugin{}
				initial := &InitialLogData{}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					plugin.captureRequestInput(nil, request, initial)
				}
			})
		}
	}
}
