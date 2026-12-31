package anthropic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestToAnthropicChatRequest_PreservesPropertyOrder(t *testing.T) {
	params := &schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("chain_of_thought", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
				schemas.KV("description", "Reasoning steps"),
			)),
			schemas.KV("answer", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "string"),
				schemas.KV("description", "The answer"),
			)),
			schemas.KV("citations", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "array"),
			)),
			schemas.KV("is_unanswered", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "boolean"),
			)),
		),
		Required: []string{"answer", "is_unanswered"},
	}

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-20250514",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "AnswerResponseModel",
					Description: schemas.Ptr("Extract answer"),
					Parameters:  params,
				},
			}},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Tools) == 0 {
		t.Fatal("expected at least one tool")
	}

	inputSchema := result.Tools[0].InputSchema
	if inputSchema == nil {
		t.Fatal("expected InputSchema to be non-nil")
	}

	// CoT: property order preserved
	keys := inputSchema.Properties.Keys()
	expected := []string{"chain_of_thought", "answer", "citations", "is_unanswered"}
	if len(keys) != len(expected) {
		t.Fatalf("expected %d properties, got %d: %v", len(expected), len(keys), keys)
	}
	for i, k := range expected {
		if keys[i] != k {
			t.Errorf("property %d: expected %q, got %q (full order: %v)", i, k, keys[i], keys)
		}
	}
}

func TestToAnthropicChatRequest_OpenAICompatibleFileIDUsesFileSource(t *testing.T) {
	body := `{
		"model": "anthropic/claude-sonnet-4-5-20250929",
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "Read the attached PDF."},
				{
					"type": "file",
					"file": {
						"file_id": "file_abc123",
						"filename": "tiny.pdf",
						"format": "application/pdf"
					}
				}
			]
		}]
	}`

	var openAIReq openai.OpenAIChatRequest
	if err := sonic.Unmarshal([]byte(body), &openAIReq); err != nil {
		t.Fatalf("unmarshal OpenAI-compatible request: %v", err)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	bifrostReq := openAIReq.ToBifrostChatRequest(ctx)
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	if len(result.Messages) != 1 {
		t.Fatalf("expected one message, got %d", len(result.Messages))
	}
	blocks := result.Messages[0].Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected two content blocks, got %d", len(blocks))
	}

	documentBlock := blocks[1]
	if documentBlock.Type != AnthropicContentBlockTypeDocument {
		t.Fatalf("expected document block, got %q", documentBlock.Type)
	}
	if documentBlock.Title == nil || *documentBlock.Title != "tiny.pdf" {
		t.Fatalf("expected document title tiny.pdf, got %v", documentBlock.Title)
	}
	if documentBlock.Source == nil || documentBlock.Source.SourceObj == nil {
		t.Fatalf("expected document source object, got %#v", documentBlock.Source)
	}
	source := documentBlock.Source.SourceObj
	if source.Type != "file" {
		t.Fatalf("expected source type file, got %q", source.Type)
	}
	if source.FileID == nil || *source.FileID != "file_abc123" {
		t.Fatalf("expected source file_id file_abc123, got %v", source.FileID)
	}
}

func TestToAnthropicChatRequest_DocumentOnlyMessageGetsPlaceholderTextBlock(t *testing.T) {
	body := `{
		"model": "anthropic/claude-sonnet-4-5-20250929",
		"messages": [{
			"role": "user",
			"content": [
				{
					"type": "file",
					"file": {
						"file_id": "file_abc123",
						"filename": "tiny.pdf",
						"format": "application/pdf"
					}
				}
			]
		}]
	}`

	var openAIReq openai.OpenAIChatRequest
	if err := sonic.Unmarshal([]byte(body), &openAIReq); err != nil {
		t.Fatalf("unmarshal OpenAI-compatible request: %v", err)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	bifrostReq := openAIReq.ToBifrostChatRequest(ctx)
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	blocks := result.Messages[0].Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected placeholder text block plus document block, got %d blocks", len(blocks))
	}
	if blocks[0].Type != AnthropicContentBlockTypeText {
		t.Fatalf("expected leading placeholder text block, got %q", blocks[0].Type)
	}
	if blocks[0].Text == nil || strings.TrimSpace(*blocks[0].Text) == "" {
		t.Fatalf("expected non-empty placeholder text, got %v", blocks[0].Text)
	}
	if blocks[1].Type != AnthropicContentBlockTypeDocument {
		t.Fatalf("expected document block after placeholder, got %q", blocks[1].Type)
	}
}

func TestToAnthropicChatRequest_DocumentWithTextDoesNotGetPlaceholder(t *testing.T) {
	body := `{
		"model": "anthropic/claude-sonnet-4-5-20250929",
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "Read the attached PDF."},
				{
					"type": "file",
					"file": {
						"file_id": "file_abc123",
						"filename": "tiny.pdf",
						"format": "application/pdf"
					}
				}
			]
		}]
	}`

	var openAIReq openai.OpenAIChatRequest
	if err := sonic.Unmarshal([]byte(body), &openAIReq); err != nil {
		t.Fatalf("unmarshal OpenAI-compatible request: %v", err)
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	bifrostReq := openAIReq.ToBifrostChatRequest(ctx)
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	blocks := result.Messages[0].Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected exactly two content blocks (no placeholder inserted), got %d", len(blocks))
	}
	if blocks[0].Type != AnthropicContentBlockTypeText || blocks[0].Text == nil || *blocks[0].Text != "Read the attached PDF." {
		t.Fatalf("expected original text block preserved unchanged, got %+v", blocks[0])
	}
	if blocks[1].Type != AnthropicContentBlockTypeDocument {
		t.Fatalf("expected document block, got %q", blocks[1].Type)
	}
}

func TestToAnthropicChatRequest_UserDocumentWithWhitespaceTextGetsPlaceholder(t *testing.T) {
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-5-20250929",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
					{
						Type: schemas.ChatContentBlockTypeText,
						Text: new("   "),
					},
					{
						Type: schemas.ChatContentBlockTypeFile,
						File: &schemas.ChatInputFile{
							FileID:   new("file_abc123"),
							Filename: new("tiny.pdf"),
							FileType: new("application/pdf"),
						},
					},
				}},
			},
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: new("Understood.")},
			},
		},
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	blocks := result.Messages[0].Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected placeholder text and document blocks, got %+v", blocks)
	}
	if blocks[0].Type != AnthropicContentBlockTypeText || blocks[0].Text == nil || *blocks[0].Text != documentPlaceholderText {
		t.Fatalf("expected leading document placeholder, got %+v", blocks[0])
	}
	if blocks[1].Type != AnthropicContentBlockTypeDocument {
		t.Fatalf("expected document block, got %q", blocks[1].Type)
	}
}

// documentPrefillRequest builds a request whose final message is an assistant
// prefill carrying a document block, optionally preceded by the given text.
func documentPrefillRequest(prefillText *string) *schemas.BifrostChatRequest {
	assistantBlocks := []schemas.ChatContentBlock{}
	if prefillText != nil {
		assistantBlocks = append(assistantBlocks, schemas.ChatContentBlock{
			Type: schemas.ChatContentBlockTypeText,
			Text: prefillText,
		})
	}
	assistantBlocks = append(assistantBlocks, schemas.ChatContentBlock{
		Type: schemas.ChatContentBlockTypeFile,
		File: &schemas.ChatInputFile{
			FileID:   new("file_abc123"),
			Filename: new("tiny.pdf"),
			FileType: new("application/pdf"),
		},
	})

	return &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-5-20250929",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: new("Summarize this.")},
			},
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentBlocks: assistantBlocks},
			},
		},
	}
}

// lastMessageTextBlock returns the text of the last text block in the final
// message of the converted request.
func lastMessageTextBlock(t *testing.T, result *AnthropicMessageRequest) string {
	t.Helper()
	if len(result.Messages) == 0 {
		t.Fatalf("expected at least one message")
	}
	blocks := result.Messages[len(result.Messages)-1].Content.ContentBlocks
	for j := len(blocks) - 1; j >= 0; j-- {
		if blocks[j].Type == AnthropicContentBlockTypeText {
			if blocks[j].Text == nil {
				t.Fatalf("expected non-nil text on text block %d", j)
			}
			return *blocks[j].Text
		}
	}
	t.Fatalf("expected a text block in the final message, got %+v", blocks)
	return ""
}

// A document-only assistant prefill must keep a usable text block: the
// trailing-whitespace trim applied to the final assistant message previously
// erased the injected placeholder, leaving an empty text block that Anthropic
// rejects ("text content blocks must contain non-whitespace text").
func TestToAnthropicChatRequest_AssistantPrefillDocumentOnlyKeepsPlaceholder(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	result, err := ToAnthropicChatRequest(ctx, documentPrefillRequest(nil))
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	text := lastMessageTextBlock(t, result)
	if strings.TrimSpace(text) == "" {
		t.Fatalf("expected non-whitespace placeholder text to survive trimming, got %q", text)
	}
	if text != strings.TrimRight(text, " \n\r\t") {
		t.Fatalf("final assistant text must not end with trailing whitespace, got %q", text)
	}
}

// A caller-supplied whitespace-only prefill text block alongside a document is
// removed during normalization, so the document placeholder must replace it.
func TestToAnthropicChatRequest_AssistantPrefillWhitespaceTextWithDocumentRestoresPlaceholder(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	result, err := ToAnthropicChatRequest(ctx, documentPrefillRequest(new("   ")))
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	text := lastMessageTextBlock(t, result)
	if strings.TrimSpace(text) == "" {
		t.Fatalf("expected placeholder to replace the whitespace-only text block, got %q", text)
	}
}

// Anthropic requires a thinking-enabled assistant turn to begin with its
// thinking/redacted_thinking blocks, so the document placeholder must be
// inserted after them rather than prepended at index 0.
func TestToAnthropicChatRequest_AssistantPrefillDocumentKeepsReasoningBlocksFirst(t *testing.T) {
	req := documentPrefillRequest(nil)
	req.Input[len(req.Input)-1].ChatAssistantMessage = &schemas.ChatAssistantMessage{
		ReasoningDetails: []schemas.ChatReasoningDetails{
			{
				Index:     0,
				Type:      schemas.BifrostReasoningDetailsTypeText,
				Text:      new("Let me read the document."),
				Signature: new("sig_abc123"),
			},
			{
				Index: 1,
				Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
				Data:  new("redacted_payload"),
			},
		},
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	blocks := result.Messages[len(result.Messages)-1].Content.ContentBlocks
	want := []AnthropicContentBlockType{
		AnthropicContentBlockTypeThinking,
		AnthropicContentBlockTypeRedactedThinking,
		AnthropicContentBlockTypeText,
		AnthropicContentBlockTypeDocument,
	}
	if len(blocks) != len(want) {
		t.Fatalf("expected %d blocks, got %+v", len(want), blocks)
	}
	for i, wantType := range want {
		if blocks[i].Type != wantType {
			t.Fatalf("block %d: expected %q, got %q (blocks: %+v)", i, wantType, blocks[i].Type, blocks)
		}
	}
	if blocks[2].Text == nil || *blocks[2].Text != documentPlaceholderText {
		t.Fatalf("expected the document placeholder after the reasoning blocks, got %+v", blocks[2])
	}
}

func TestToAnthropicChatRequest_AssistantPrefillDropsTrailingWhitespaceWhenUsableTextExists(t *testing.T) {
	req := documentPrefillRequest(nil)
	req.Input[len(req.Input)-1].Content.ContentBlocks = []schemas.ChatContentBlock{
		{
			Type: schemas.ChatContentBlockTypeText,
			Text: new("Read this"),
		},
		{
			Type: schemas.ChatContentBlockTypeFile,
			File: &schemas.ChatInputFile{
				FileID:   new("file_abc123"),
				Filename: new("tiny.pdf"),
				FileType: new("application/pdf"),
			},
		},
		{
			Type: schemas.ChatContentBlockTypeText,
			Text: new("   "),
		},
	}

	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("convert to Anthropic request: %v", err)
	}

	blocks := result.Messages[len(result.Messages)-1].Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected usable text and document blocks, got %+v", blocks)
	}
	if blocks[0].Type != AnthropicContentBlockTypeText || blocks[0].Text == nil || *blocks[0].Text != "Read this" {
		t.Fatalf("expected usable text preserved unchanged, got %+v", blocks[0])
	}
	if blocks[1].Type != AnthropicContentBlockTypeDocument {
		t.Fatalf("expected document block, got %q", blocks[1].Type)
	}
}

func TestToAnthropicChatRequest_CachingDeterminism(t *testing.T) {
	makeReq := func(props *schemas.OrderedMap) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-sonnet-4-20250514",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: new("test")},
			}},
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name: "test",
						Parameters: &schemas.ToolFunctionParameters{
							Type:       "object",
							Properties: props,
						},
					},
				}},
			},
		}
	}

	// Version A: type before description
	propsA := schemas.NewOrderedMapFromPairs(
		schemas.KV("reasoning", schemas.NewOrderedMapFromPairs(
			schemas.KV("type", "string"),
			schemas.KV("description", "Step by step"),
		)),
		schemas.KV("answer", schemas.NewOrderedMapFromPairs(
			schemas.KV("type", "string"),
			schemas.KV("description", "Final answer"),
		)),
	)

	// Version B: description before type
	propsB := schemas.NewOrderedMapFromPairs(
		schemas.KV("reasoning", schemas.NewOrderedMapFromPairs(
			schemas.KV("description", "Step by step"),
			schemas.KV("type", "string"),
		)),
		schemas.KV("answer", schemas.NewOrderedMapFromPairs(
			schemas.KV("description", "Final answer"),
			schemas.KV("type", "string"),
		)),
	)

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	resultA, err := ToAnthropicChatRequest(ctx, makeReq(propsA))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resultB, err := ToAnthropicChatRequest(ctx, makeReq(propsB))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	jsonA, err := schemas.Marshal(resultA.Tools[0].InputSchema)
	if err != nil {
		t.Fatalf("failed to marshal params A: %v", err)
	}
	jsonB, err := schemas.Marshal(resultB.Tools[0].InputSchema)
	if err != nil {
		t.Fatalf("failed to marshal params B: %v", err)
	}

	if string(jsonA) != string(jsonB) {
		t.Errorf("caching broken: same schema produced different JSON\nA: %s\nB: %s", jsonA, jsonB)
	}
}

// TestToAnthropicChatRequest_ToolResultCacheControlHoistedToBlock is the regression test for a
// live harness failure: Anthropic's real API rejects cache_control nested inside
// tool_result.content ("cache_control may not be specified within `tool_result.content`.
// Instead, place it directly on `tool_result`"), but the ChatMessageRoleTool conversion branch
// (chat.go:759-808) only ever copied a content block's CacheControl onto the nested block itself
// (line 784), never onto the outer tool_result block, so every cached tool result built via the
// unified chat-completions dialect was wire-invalid for Anthropic-family providers. The fix
// hoists the last CacheControl found among a tool message's content blocks onto the tool_result
// block itself and strips it from the nested block, mirroring the same hoist-to-outer-level
// pattern already used for Bedrock's nested cachePoint (core/providers/bedrock/responses.go).
func TestToAnthropicChatRequest_ToolResultCacheControlHoistedToBlock(t *testing.T) {
	toolCallID := "toolu_1"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("what is the weather in nyc")},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(toolCallID)},
				Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
					{
						Type:         schemas.ChatContentBlockTypeText,
						Text:         schemas.Ptr("68F, partly cloudy."),
						CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
					},
				}},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var toolResultBlock *AnthropicContentBlock
	for i := range result.Messages {
		msg := result.Messages[i]
		if msg.Role != "user" || msg.Content.ContentBlocks == nil {
			continue
		}
		for j := range msg.Content.ContentBlocks {
			if msg.Content.ContentBlocks[j].Type == AnthropicContentBlockTypeToolResult {
				toolResultBlock = &msg.Content.ContentBlocks[j]
			}
		}
	}
	if toolResultBlock == nil {
		t.Fatal("expected a tool_result content block in the converted request")
	}

	if toolResultBlock.CacheControl == nil {
		t.Fatal("expected cache_control to be hoisted onto the tool_result block itself")
	}
	if toolResultBlock.CacheControl.Type != schemas.CacheControlTypeEphemeral {
		t.Errorf("tool_result cache_control type = %q, want %q", toolResultBlock.CacheControl.Type, schemas.CacheControlTypeEphemeral)
	}

	if toolResultBlock.Content == nil || toolResultBlock.Content.ContentBlocks == nil || len(toolResultBlock.Content.ContentBlocks) != 1 {
		t.Fatalf("expected exactly 1 nested content block, got %+v", toolResultBlock.Content)
	}
	if toolResultBlock.Content.ContentBlocks[0].CacheControl != nil {
		t.Error("nested content block must not carry cache_control -- Anthropic's real API rejects it there")
	}
}

func TestToAnthropicChatRequest_ToolCallCacheControlCarriedToToolUse(t *testing.T) {
	toolCallID := "toolu_1"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("what is the weather in nyc")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							ID:   schemas.Ptr(toolCallID),
							Type: schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("get_weather"),
								Arguments: `{"city":"nyc"}`,
							},
							CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
						},
						{
							ID:   schemas.Ptr("toolu_2"),
							Type: schemas.Ptr(string(schemas.ChatToolTypeFunction)),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("get_weather"),
								Arguments: `{"city":"sf"}`,
							},
						},
					},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(toolCallID)},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("68F, partly cloudy.")},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var toolUseBlocks []AnthropicContentBlock
	for i := range result.Messages {
		msg := result.Messages[i]
		if msg.Role != "assistant" || msg.Content.ContentBlocks == nil {
			continue
		}
		for j := range msg.Content.ContentBlocks {
			if msg.Content.ContentBlocks[j].Type == AnthropicContentBlockTypeToolUse {
				toolUseBlocks = append(toolUseBlocks, msg.Content.ContentBlocks[j])
			}
		}
	}
	if len(toolUseBlocks) != 2 {
		t.Fatalf("expected 2 tool_use blocks in the converted request, got %d", len(toolUseBlocks))
	}

	if toolUseBlocks[0].CacheControl == nil {
		t.Fatal("expected cache_control on the tool_calls entry to be carried onto its tool_use block")
	}
	if toolUseBlocks[0].CacheControl.Type != schemas.CacheControlTypeEphemeral {
		t.Errorf("tool_use cache_control type = %q, want %q", toolUseBlocks[0].CacheControl.Type, schemas.CacheControlTypeEphemeral)
	}
	if toolUseBlocks[1].CacheControl != nil {
		t.Error("tool_use block without a marker on its tool_calls entry must not gain cache_control")
	}
}

func TestToAnthropicChatRequest_NestedProperties_Preserved(t *testing.T) {
	params := &schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("output", schemas.NewOrderedMapFromPairs(
				schemas.KV("type", "object"),
				schemas.KV("properties", schemas.NewOrderedMapFromPairs(
					schemas.KV("verdict", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
					schemas.KV("score", schemas.NewOrderedMapFromPairs(schemas.KV("type", "number"))),
					schemas.KV("explanation", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
				)),
			)),
			schemas.KV("reasoning", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
		),
	}

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-20250514",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:       "nested_tool",
					Parameters: params,
				},
			}},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Tools) == 0 {
		t.Fatal("expected at least one tool")
	}
	inputSchema := result.Tools[0].InputSchema

	// CoT: top-level property order preserved
	keys := inputSchema.Properties.Keys()
	if len(keys) != 2 || keys[0] != "output" || keys[1] != "reasoning" {
		t.Errorf("expected top-level property order [output, reasoning], got %v", keys)
	}

	// CoT: nested property order preserved
	output, ok := inputSchema.Properties.Get("output")
	if !ok {
		t.Fatal("expected output property")
	}
	outputOM, ok := output.(*schemas.OrderedMap)
	if !ok {
		t.Fatalf("expected output to be *schemas.OrderedMap, got %T", output)
	}
	nestedProps, ok := outputOM.Get("properties")
	if !ok {
		t.Fatal("expected nested properties in output")
	}
	nestedPropsOM, ok := nestedProps.(*schemas.OrderedMap)
	if !ok {
		t.Fatalf("expected nested properties to be *schemas.OrderedMap, got %T", nestedProps)
	}
	nestedKeys := nestedPropsOM.Keys()
	if len(nestedKeys) != 3 || nestedKeys[0] != "verdict" || nestedKeys[1] != "score" || nestedKeys[2] != "explanation" {
		t.Errorf("expected nested property order [verdict, score, explanation], got %v", nestedKeys)
	}
}

// TestToAnthropicChatRequest_ToolInputKeyOrderPreservation verifies that tool_use input
// arguments preserve the client's original key ordering after conversion to Anthropic format.
// This is critical for prompt caching, which relies on exact byte-for-byte prefix matching.
// The test uses multiple parallel tool calls in a single assistant message — each with
// a different key ordering — matching real-world Claude Code usage patterns.
func TestToAnthropicChatRequest_ToolInputKeyOrderPreservation(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-20250514",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
			},
			{
				// Multiple parallel tool calls with different key orderings per block
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							Index: 0,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_vrtx_013t7gabfKz98BKpdwrnS6LP"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"description":"Find references to auth_injector quickly","timeout":30000,"command":"grep -r \"auth_injector\" . --include=\"Makefile\" -l 2>/dev/null"}`,
							},
						},
						{
							Index: 1,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_vrtx_01K2kr3wi7M4RriLgE7Kq3vJ"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"git diff main...HEAD --stat","description":"Show diff of commits in branch"}`,
							},
						},
						{
							Index: 2,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_vrtx_01D1mMkcvpfqGrEhkcxUQpGc"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"git log main..HEAD --format=\"%H %s\" | head -20","description":"Show detailed commits in branch"}`,
							},
						},
					},
				},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Collect all tool_use content blocks
	var toolUseBlocks []AnthropicContentBlock
	for _, msg := range result.Messages {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == AnthropicContentBlockTypeToolUse {
				toolUseBlocks = append(toolUseBlocks, block)
			}
		}
	}

	if len(toolUseBlocks) != 3 {
		t.Fatalf("expected 3 tool_use blocks, got %d", len(toolUseBlocks))
	}

	// Block 0: keys should be description, timeout, command (NOT alphabetical)
	json0, _ := json.Marshal(toolUseBlocks[0].Input)
	s0 := string(json0)
	descIdx0 := strings.Index(s0, `"description"`)
	timeIdx0 := strings.Index(s0, `"timeout"`)
	cmdIdx0 := strings.Index(s0, `"command"`)
	if descIdx0 < 0 || timeIdx0 < 0 || cmdIdx0 < 0 {
		t.Fatalf("block 0: missing expected key(s) in: %s", s0)
	}
	if !(descIdx0 < timeIdx0 && timeIdx0 < cmdIdx0) {
		t.Errorf("block 0: key order not preserved, expected description < timeout < command in: %s", s0)
	}

	// Block 1: keys should be command, description (NOT alphabetical)
	json1, _ := json.Marshal(toolUseBlocks[1].Input)
	s1 := string(json1)
	cmdIdx1 := strings.Index(s1, `"command"`)
	descIdx1 := strings.Index(s1, `"description"`)
	if cmdIdx1 < 0 || descIdx1 < 0 {
		t.Fatalf("block 1: missing expected key(s) in: %s", s1)
	}
	if !(cmdIdx1 < descIdx1) {
		t.Errorf("block 1: key order not preserved, expected command < description in: %s", s1)
	}

	// Block 2: keys should be command, description (same as block 1)
	json2, _ := json.Marshal(toolUseBlocks[2].Input)
	s2 := string(json2)
	cmdIdx2 := strings.Index(s2, `"command"`)
	descIdx2 := strings.Index(s2, `"description"`)
	if cmdIdx2 < 0 || descIdx2 < 0 {
		t.Fatalf("block 2: missing expected key(s) in: %s", s2)
	}
	if !(cmdIdx2 < descIdx2) {
		t.Errorf("block 2: key order not preserved, expected command < description in: %s", s2)
	}
}

func TestToBifrostChatResponse_MultipleTextBlocksWithThinking(t *testing.T) {
	thinkingText := "Let me reason step by step about this problem."
	textBlock1 := "The answer is 42."
	textBlock2 := "Here is why that is the case."
	signature := "sig_abc123"

	response := &AnthropicMessageResponse{
		ID:    "msg_test123",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-opus-4-6-20250514",
		Content: []AnthropicContentBlock{
			{
				Type:      AnthropicContentBlockTypeThinking,
				Thinking:  &thinkingText,
				Signature: &signature,
			},
			{
				Type: AnthropicContentBlockTypeText,
				Text: &textBlock1,
			},
			{
				Type: AnthropicContentBlockTypeText,
				Text: &textBlock2,
			},
		},
		StopReason: "end_turn",
		Usage: &AnthropicUsage{
			InputTokens:  100,
			OutputTokens: 50,
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result := response.ToBifrostChatResponse(ctx)

	if result == nil {
		t.Fatal("expected non-nil result")
	}

	// Sibling text blocks fold into one ContentStr: choices[].message.content is
	// typed string|null on the chat completions surface, so an array would break
	// clients generated from that spec. Thinking is not part of that fold - it
	// flows through ReasoningDetails below, checked separately.
	choice := result.Choices[0]
	msg := choice.ChatNonStreamResponseChoice.Message
	if msg.Content.ContentStr == nil {
		t.Fatalf("expected text blocks to collapse into ContentStr, got blocks %+v", msg.Content.ContentBlocks)
	}
	if len(msg.Content.ContentBlocks) != 0 {
		t.Errorf("expected no leftover content blocks, got %d", len(msg.Content.ContentBlocks))
	}
	if want := textBlock1 + textBlock2; *msg.Content.ContentStr != want {
		t.Errorf("collapsed content = %q, want %q", *msg.Content.ContentStr, want)
	}
	// The thinking text must not leak into the content string - that was the
	// design reverted in #2287, and ReasoningDetails is where it belongs.
	if strings.Contains(*msg.Content.ContentStr, thinkingText) {
		t.Errorf("thinking text leaked into content: %q", *msg.Content.ContentStr)
	}

	// Thinking is surfaced via ReasoningDetails with the signature preserved
	// (see chat.go:798-807).
	if msg.ChatAssistantMessage == nil {
		t.Fatal("expected ChatAssistantMessage to be non-nil")
	}
	rd := msg.ChatAssistantMessage.ReasoningDetails
	if len(rd) != 1 {
		t.Fatalf("expected 1 reasoning details entry (the thinking block), got %d", len(rd))
	}
	if rd[0].Type != schemas.BifrostReasoningDetailsTypeText {
		t.Errorf("expected reasoning detail type %s, got %s", schemas.BifrostReasoningDetailsTypeText, rd[0].Type)
	}
	if rd[0].Signature == nil || *rd[0].Signature != signature {
		t.Error("expected thinking signature to be preserved on reasoning detail")
	}
	if rd[0].Text == nil || *rd[0].Text != thinkingText {
		t.Errorf("expected reasoning text to match thinking text")
	}
}

func TestToBifrostChatResponse_SingleTextBlockNoThinking(t *testing.T) {
	// Verify existing behavior: single text block without thinking collapses to string
	text := "Simple response"
	response := &AnthropicMessageResponse{
		ID:    "msg_simple",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-sonnet-4-6-20250514",
		Content: []AnthropicContentBlock{
			{Type: AnthropicContentBlockTypeText, Text: &text},
		},
		StopReason: "end_turn",
		Usage:      &AnthropicUsage{InputTokens: 10, OutputTokens: 5},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result := response.ToBifrostChatResponse(ctx)

	msg := result.Choices[0].ChatNonStreamResponseChoice.Message
	if msg.Content.ContentStr == nil || *msg.Content.ContentStr != text {
		t.Error("expected ContentStr to be the text")
	}
	if msg.Content.ContentBlocks != nil {
		t.Error("expected ContentBlocks to be nil")
	}
	// No reasoning details for plain text
	if msg.ChatAssistantMessage != nil && len(msg.ChatAssistantMessage.ReasoningDetails) > 0 {
		t.Error("expected no reasoning details for single text block without thinking")
	}
}

func TestToAnthropicChatRequest_BoundaryMismatchFallback(t *testing.T) {
	// If content was modified by the client, boundaries won't match — fall back to single text block
	signature := "sig_fallback"
	modifiedContent := "The user edited this content"

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6-20250514",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi")},
			},
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: &modifiedContent},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ReasoningDetails: []schemas.ChatReasoningDetails{
						{Index: 0, Type: schemas.BifrostReasoningDetailsTypeText, Text: &modifiedContent, Signature: &signature},
					},
				},
			},
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Continue")},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var assistantMsg *AnthropicMessage
	for i := range result.Messages {
		if result.Messages[i].Role == "assistant" {
			assistantMsg = &result.Messages[i]
			break
		}
	}
	if assistantMsg == nil {
		t.Fatal("expected assistant message")
	}

	// Should have thinking block (from reasoning_details with signature) + single text fallback
	blocks := assistantMsg.Content.ContentBlocks
	// First block: thinking (from reasoning_details, text is nil since it was cleared)
	// Plus: fallback single text block with the full modified content
	foundText := false
	for _, block := range blocks {
		if block.Type == AnthropicContentBlockTypeText {
			if block.Text != nil && *block.Text == modifiedContent {
				foundText = true
			}
		}
	}
	if !foundText {
		t.Error("expected fallback to single text block with full content")
	}
}

func TestToAnthropicChatRequest_NormalFlowUnchanged(t *testing.T) {
	// Verify that the normal multi-turn flow (reasoning_details with text + signature,
	// no bifrost.content_blocks) produces the same output as before.
	thinkingText := "I need to think about this carefully"
	signature := "sig_normal"
	responseText := "Here is my answer"

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6-20250514",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is 2+2?")},
			},
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: &responseText},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ReasoningDetails: []schemas.ChatReasoningDetails{
						{
							Index:     0,
							Type:      schemas.BifrostReasoningDetailsTypeText,
							Text:      &thinkingText,
							Signature: &signature,
						},
					},
				},
			},
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Are you sure?")},
			},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var assistantMsg *AnthropicMessage
	for i := range result.Messages {
		if result.Messages[i].Role == "assistant" {
			assistantMsg = &result.Messages[i]
			break
		}
	}
	if assistantMsg == nil {
		t.Fatal("expected assistant message")
	}

	blocks := assistantMsg.Content.ContentBlocks
	if len(blocks) != 2 {
		t.Fatalf("expected 2 content blocks (thinking + text), got %d", len(blocks))
	}

	// Block 0: thinking with original text and signature
	if blocks[0].Type != AnthropicContentBlockTypeThinking {
		t.Errorf("block 0: expected thinking, got %s", blocks[0].Type)
	}
	if blocks[0].Thinking == nil || *blocks[0].Thinking != thinkingText {
		t.Errorf("block 0: expected thinking text %q, got %v", thinkingText, blocks[0].Thinking)
	}
	if blocks[0].Signature == nil || *blocks[0].Signature != signature {
		t.Errorf("block 0: expected signature %q, got %v", signature, blocks[0].Signature)
	}

	// Block 1: text with response
	if blocks[1].Type != AnthropicContentBlockTypeText {
		t.Errorf("block 1: expected text, got %s", blocks[1].Type)
	}
	if blocks[1].Text == nil || *blocks[1].Text != responseText {
		t.Errorf("block 1: expected text %q, got %v", responseText, blocks[1].Text)
	}
}

func TestToAnthropicChatRequest_Opus47_StripsTemperatureTopPTopK(t *testing.T) {
	temp := 0.7
	topP := 0.9

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7-20260401",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Params: &schemas.ChatParameters{
			Temperature: &temp,
			TopP:        &topP,
			ExtraParams: map[string]interface{}{"top_k": 40},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Temperature != nil {
		t.Errorf("expected Temperature to be nil for Opus 4.7, got %v", result.Temperature)
	}
	if result.TopP != nil {
		t.Errorf("expected TopP to be nil for Opus 4.7, got %v", result.TopP)
	}
	if result.TopK != nil {
		t.Errorf("expected TopK to be nil for Opus 4.7, got %v", result.TopK)
	}
}

func TestToAnthropicChatRequest_NonOpus47_PreservesTemperature(t *testing.T) {
	temp := 0.7

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6-20250514",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}},
		},
		Params: &schemas.ChatParameters{
			Temperature: &temp,
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Temperature == nil || *result.Temperature != temp {
		t.Errorf("expected Temperature %v, got %v", temp, result.Temperature)
	}
}

func TestToAnthropicChatRequest_Opus47_ReasoningMaxTokens_AdaptiveOnly(t *testing.T) {
	maxTok := 2048

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7-20260401",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{MaxTokens: &maxTok},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Type != "adaptive" {
		t.Errorf("expected thinking type 'adaptive' for Opus 4.7, got %q", result.Thinking.Type)
	}
	if result.Thinking.BudgetTokens != nil {
		t.Errorf("expected BudgetTokens to be nil for Opus 4.7, got %v", result.Thinking.BudgetTokens)
	}
	if result.Thinking.Display == nil || *result.Thinking.Display != "summarized" {
		t.Errorf("expected Display to default to 'summarized' for Opus 4.7, got %v", result.Thinking.Display)
	}
}

func TestToAnthropicChatRequest_NonOpus47_ReasoningMaxTokens_EnabledWithBudget(t *testing.T) {
	maxTok := 2048

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6-20250514",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{MaxTokens: &maxTok},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Type != "enabled" {
		t.Errorf("expected thinking type 'enabled' for Opus 4.6, got %q", result.Thinking.Type)
	}
	if result.Thinking.BudgetTokens == nil || *result.Thinking.BudgetTokens != maxTok {
		t.Errorf("expected BudgetTokens %d, got %v", maxTok, result.Thinking.BudgetTokens)
	}
}

// TestToAnthropicChatRequest_ForceFixedBudgetThinkingOverride verifies the
// per-alias ForceFixedBudgetThinking override on the direct Anthropic chat path.
// The wire model id is opaque, so capModel is resolved from the alias ModelName.
func TestToAnthropicChatRequest_ForceFixedBudgetThinkingOverride(t *testing.T) {
	const wireModelID = "a1b2c3d4e5f6" // opaque resource id used as the alias model_id

	tests := []struct {
		name         string
		modelName    string
		force        *bool
		expectedType string
		expectBudget bool
		expectEffort bool
	}{
		{
			name:         "Sonnet4.6_NoOverride_UsesAdaptive_Regression",
			modelName:    "claude-sonnet-4-6",
			force:        nil,
			expectedType: "adaptive",
			expectBudget: false,
			expectEffort: true,
		},
		{
			name:         "Sonnet4.6_OverrideTrue_UsesBudgetTokens_NewBehavior",
			modelName:    "claude-sonnet-4-6",
			force:        schemas.Ptr(true),
			expectedType: "enabled",
			expectBudget: true,
			expectEffort: false,
		},
		{
			name:         "Sonnet5_AdaptiveOnly_OverrideTrue_IgnoredStaysAdaptive",
			modelName:    "claude-sonnet-5",
			force:        schemas.Ptr(true),
			expectedType: "adaptive",
			expectBudget: false,
			expectEffort: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: schemas.Anthropic,
				Model:    wireModelID,
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("think")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: schemas.Ptr(8192),
					Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr("high")},
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
				Key: "best-claude",
				Config: &schemas.AliasConfig{
					ModelID:                  wireModelID,
					ModelName:                schemas.Ptr(tt.modelName),
					ForceFixedBudgetThinking: tt.force,
				},
			})

			result, err := ToAnthropicChatRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Thinking == nil {
				t.Fatal("expected Thinking to be set")
			}
			if result.Thinking.Type != tt.expectedType {
				t.Errorf("thinking.type: got %q, want %q", result.Thinking.Type, tt.expectedType)
			}
			if tt.expectBudget && result.Thinking.BudgetTokens == nil {
				t.Error("expected BudgetTokens to be set for budget_tokens wire shape")
			}
			if !tt.expectBudget && result.Thinking.BudgetTokens != nil {
				t.Errorf("expected no BudgetTokens for adaptive wire shape, got %v", *result.Thinking.BudgetTokens)
			}
			hasEffort := result.OutputConfig != nil && result.OutputConfig.Effort != nil
			if hasEffort != tt.expectEffort {
				t.Errorf("output_config.effort presence: got %v, want %v", hasEffort, tt.expectEffort)
			}
		})
	}
}

func TestToAnthropicChatRequest_Opus47_ReasoningEffort_AdaptiveWithEffort(t *testing.T) {
	effort := "high"

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7-20260401",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{Effort: &effort},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Type != "adaptive" {
		t.Errorf("expected thinking type 'adaptive' for Opus 4.7 effort-based, got %q", result.Thinking.Type)
	}
	if result.OutputConfig == nil || result.OutputConfig.Effort == nil {
		t.Error("expected OutputConfig.Effort to be set for Opus 4.7 effort-based reasoning")
	}
}

func TestToAnthropicChatRequest_Opus47_DefaultsDisplayToSummarized(t *testing.T) {
	effort := "high"

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7-20260401",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{Effort: &effort},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Display == nil || *result.Thinking.Display != "summarized" {
		t.Errorf("expected Display to default to 'summarized' for Opus 4.7, got %v", result.Thinking.Display)
	}
}

func TestToAnthropicChatRequest_Opus47_RespectsExplicitDisplayOmitted(t *testing.T) {
	effort := "high"
	display := "omitted"

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7-20260401",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{Effort: &effort, Display: &display},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Display == nil || *result.Thinking.Display != "omitted" {
		t.Errorf("expected Display to be 'omitted' when explicitly set, got %v", result.Thinking.Display)
	}
}

func TestToAnthropicChatRequest_NonOpus47_NoDefaultDisplay(t *testing.T) {
	maxTok := 2048

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6-20250514",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: new(8192),
			Reasoning:           &schemas.ChatReasoning{MaxTokens: &maxTok},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Thinking == nil {
		t.Fatal("expected Thinking to be set")
	}
	if result.Thinking.Display != nil {
		t.Errorf("expected Display to be nil for non-Opus 4.7, got %q", *result.Thinking.Display)
	}
}

// Haiku 5.5 takes the Sonnet 5+ request surface: reasoning.effort becomes
// adaptive thinking plus output_config.effort, and temperature/top_p/top_k are
// dropped, since any non-default value is a 400 on this model. Unrecognised, the
// effort fell through to the budget_tokens branch and the sampling knobs were
// forwarded. Haiku 4.5 keeps its extended-thinking surface.
func TestToAnthropicChatRequest_Haiku55_ReasoningEffort_AdaptiveWithEffort(t *testing.T) {
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		t.Run(effort, func(t *testing.T) {
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-haiku-5-5",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: new(8192),
					Reasoning:           &schemas.ChatReasoning{Effort: &effort},
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToAnthropicChatRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.Thinking == nil || result.Thinking.Type != "adaptive" {
				t.Fatalf("expected adaptive thinking for Haiku 5.5, got %+v", result.Thinking)
			}
			if result.Thinking.BudgetTokens != nil {
				t.Errorf("expected no budget_tokens for Haiku 5.5, got %v", *result.Thinking.BudgetTokens)
			}
			if result.Thinking.Display == nil || *result.Thinking.Display != "summarized" {
				t.Errorf("expected Display to default to 'summarized' for Haiku 5.5, got %v", result.Thinking.Display)
			}
			if result.OutputConfig == nil || result.OutputConfig.Effort == nil || *result.OutputConfig.Effort != effort {
				t.Errorf("expected output_config.effort %q, got %+v", effort, result.OutputConfig)
			}
		})
	}

	t.Run("haiku 4.5 keeps budget_tokens", func(t *testing.T) {
		effort := "low"
		bifrostReq := &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-haiku-4-5-20251001",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("think")}},
			},
			Params: &schemas.ChatParameters{
				MaxCompletionTokens: new(8192),
				Reasoning:           &schemas.ChatReasoning{Effort: &effort},
			},
		}

		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		result, err := ToAnthropicChatRequest(ctx, bifrostReq)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result.Thinking == nil || result.Thinking.Type != "enabled" || result.Thinking.BudgetTokens == nil {
			t.Errorf("expected enabled thinking with a budget for Haiku 4.5, got %+v", result.Thinking)
		}
		if result.OutputConfig != nil && result.OutputConfig.Effort != nil {
			t.Errorf("expected no output_config.effort for Haiku 4.5, got %q", *result.OutputConfig.Effort)
		}
	})
}

func TestToAnthropicChatRequest_Haiku55_StripsTemperatureTopPTopK(t *testing.T) {
	temp := 0.0
	topP := 0.9

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-haiku-5-5",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}},
		},
		Params: &schemas.ChatParameters{
			Temperature: &temp,
			TopP:        &topP,
			ExtraParams: map[string]interface{}{"top_k": 40},
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Temperature != nil {
		t.Errorf("expected Temperature to be nil for Haiku 5.5, got %v", *result.Temperature)
	}
	if result.TopP != nil {
		t.Errorf("expected TopP to be nil for Haiku 5.5, got %v", *result.TopP)
	}
	if result.TopK != nil {
		t.Errorf("expected TopK to be nil for Haiku 5.5, got %v", *result.TopK)
	}
}

// A custom provider's own key matches no datasheet row; the worker stamps the
// built-in provider it wraps on the context, and the converter resolves through it.
// Without that, a model only the datasheet knows falls back to the name checks:
// budget thinking without effort, and the sampling params forwarded.
func TestToAnthropicChatRequest_CustomProviderUsesBaseProviderRow(t *testing.T) {
	const model = "claude-datasheet-only-test"
	yes, no := true, false
	setOverride(t, model, schemas.ModelCapabilities{SupportsAdaptiveThinking: &yes, SupportsNativeEffort: &yes, SupportsSamplingParams: &no})

	for _, tc := range []struct {
		name        string
		stampedBase bool
	}{
		{"base provider on the context", true},
		{"no base provider on the context", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			temp := 0.0
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			if tc.stampedBase {
				ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.Anthropic)
			}
			result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.ModelProvider("my-claude"),
				Model:    model,
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: new(8192),
					Temperature:         &temp,
					Reasoning:           &schemas.ChatReasoning{Effort: new("low")},
				},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			rowApplied := result.Thinking != nil && result.Thinking.Type == "adaptive" &&
				result.OutputConfig != nil && result.OutputConfig.Effort != nil && *result.OutputConfig.Effort == "low" &&
				result.Temperature == nil
			if rowApplied != tc.stampedBase {
				t.Errorf("datasheet row applied = %v, want %v (thinking=%+v output_config=%+v temperature=%v)",
					rowApplied, tc.stampedBase, result.Thinking, result.OutputConfig, result.Temperature)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Structured output (response_format: json_schema) round-trip tests
// ---------------------------------------------------------------------------

// makeSOResponseFormat returns a response_format interface value in the
// OpenAI wire format expected by convertChatResponseFormatToTool.
func makeSOResponseFormat(schemaName string) interface{} {
	return map[string]interface{}{
		"type": "json_schema",
		"json_schema": map[string]interface{}{
			"name": schemaName,
			"schema": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"color":  map[string]interface{}{"type": "string"},
					"animal": map[string]interface{}{"type": "string"},
				},
				"required": []interface{}{"color", "animal"},
			},
		},
	}
}

// toolConversionProviders are the providers whose Anthropic-Messages-compatible
// endpoints reject native `output_config.format` and must instead receive
// structured output as a synthetic bf_so_* tool call. Any provider added here
// in the future must also be added to the branch under test in chat.go/responses.go.
var toolConversionProviders = []schemas.ModelProvider{schemas.Vertex, schemas.BedrockMantle, schemas.Azure}

// TestToAnthropicChatRequest_StructuredOutput_ToolConversion_NoThinking verifies that when
// response_format=json_schema is sent to a provider whose native Anthropic endpoint rejects
// output_config.format, Bifrost adds a synthetic bf_so_* tool AND forces tool_choice to it.
func TestToAnthropicChatRequest_StructuredOutput_ToolConversion_NoThinking(t *testing.T) {
	for _, provider := range toolConversionProviders {
		t.Run(string(provider), func(t *testing.T) {
			rf := makeSOResponseFormat("my_schema")
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    "claude-opus-4-6",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
				},
				Params: &schemas.ChatParameters{
					ResponseFormat: &rf,
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToAnthropicChatRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.OutputConfig != nil {
				t.Errorf("expected OutputConfig to stay unset for %s (native field unsupported), got %+v", provider, result.OutputConfig)
			}

			// A synthetic tool with the bf_so_ prefix must be present.
			var soTool *AnthropicTool
			for i := range result.Tools {
				if len(result.Tools[i].Name) > 6 && result.Tools[i].Name[:6] == "bf_so_" {
					soTool = &result.Tools[i]
					break
				}
			}
			if soTool == nil {
				t.Fatalf("expected a synthetic bf_so_* tool to be added for %s structured output", provider)
			}

			// ToolChoice must be set and must point at the SO tool.
			if result.ToolChoice == nil {
				t.Fatal("expected ToolChoice to be set when thinking is disabled")
			}
			if result.ToolChoice.Type != "tool" {
				t.Errorf("expected ToolChoice.Type=tool, got %q", result.ToolChoice.Type)
			}
			if result.ToolChoice.Name != soTool.Name {
				t.Errorf("expected ToolChoice.Name=%q, got %q", soTool.Name, result.ToolChoice.Name)
			}
		})
	}
}

// TestToAnthropicChatRequest_StructuredOutput_Fable51_NoForcedToolChoice mirrors the
// thinking-enabled case for Fable 5.1 / Mythos 5.1: the synthetic tool is still
// added, but the pin is not, because those models reject tool_choice "tool" and
// "any" with a 400. With only the bf_so_* tool bound the model reaches it under
// the default "auto".
func TestToAnthropicChatRequest_StructuredOutput_Fable51_NoForcedToolChoice(t *testing.T) {
	for _, provider := range toolConversionProviders {
		for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1"} {
			t.Run(string(provider)+"/"+model, func(t *testing.T) {
				rf := makeSOResponseFormat("my_schema")
				bifrostReq := &schemas.BifrostChatRequest{
					Provider: provider,
					Model:    model,
					Input: []schemas.ChatMessage{
						{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
					},
					Params: &schemas.ChatParameters{ResponseFormat: &rf},
				}

				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				defer cancel()
				result, err := ToAnthropicChatRequest(ctx, bifrostReq)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				var soTool *AnthropicTool
				for i := range result.Tools {
					if strings.HasPrefix(result.Tools[i].Name, "bf_so_") {
						soTool = &result.Tools[i]
						break
					}
				}
				if soTool == nil {
					t.Fatalf("expected the synthetic bf_so_* tool to still be added for %s/%s", provider, model)
				}
				if result.ToolChoice != nil {
					t.Errorf("expected no forced ToolChoice for %s/%s, got %+v", provider, model, result.ToolChoice)
				}
			})
		}
	}
}

// TestToAnthropicChatRequest_StructuredOutput_ToolConversion_ThinkingEffort verifies that when
// response_format=json_schema + reasoning_effort='medium' is sent to a tool-conversion provider,
// Bifrost still adds the synthetic tool but does NOT set tool_choice (to avoid Anthropic's
// "Thinking may not be enabled when tool_choice forces tool use" 400 error).
func TestToAnthropicChatRequest_StructuredOutput_ToolConversion_ThinkingEffort(t *testing.T) {
	for _, provider := range toolConversionProviders {
		t.Run(string(provider), func(t *testing.T) {
			rf := makeSOResponseFormat("my_schema")
			effort := "medium"
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    "claude-opus-4-6",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: new(16000),
					ResponseFormat:      &rf,
					Reasoning:           &schemas.ChatReasoning{Effort: &effort},
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToAnthropicChatRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Synthetic tool must still be present so the model knows the schema.
			found := false
			for _, tool := range result.Tools {
				if len(tool.Name) > 6 && tool.Name[:6] == "bf_so_" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected synthetic bf_so_* tool to be present for %s even with thinking enabled", provider)
			}

			// ToolChoice must NOT be set — forcing it would trigger a 400 from Anthropic.
			if result.ToolChoice != nil {
				t.Errorf("expected ToolChoice to be nil when thinking is enabled (effort=%q) for %s, got %+v", effort, provider, result.ToolChoice)
			}
		})
	}
}

// TestToAnthropicChatRequest_StructuredOutput_ToolConversion_ThinkingMaxTokens is the same as
// the effort variant but uses explicit budget_tokens reasoning instead.
func TestToAnthropicChatRequest_StructuredOutput_ToolConversion_ThinkingMaxTokens(t *testing.T) {
	for _, provider := range toolConversionProviders {
		t.Run(string(provider), func(t *testing.T) {
			rf := makeSOResponseFormat("my_schema")
			maxTok := 4000
			bifrostReq := &schemas.BifrostChatRequest{
				Provider: provider,
				Model:    "claude-opus-4-6",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
				},
				Params: &schemas.ChatParameters{
					MaxCompletionTokens: new(16000),
					ResponseFormat:      &rf,
					Reasoning:           &schemas.ChatReasoning{MaxTokens: &maxTok},
				},
			}

			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			result, err := ToAnthropicChatRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.ToolChoice != nil {
				t.Errorf("expected ToolChoice to be nil when thinking (MaxTokens) is enabled for %s, got %+v", provider, result.ToolChoice)
			}
		})
	}
}

// TestToAnthropicChatRequest_StructuredOutput_NativeOutputConfig_Anthropic verifies the
// negative case: a provider whose native Anthropic endpoint DOES support output_config.format
// (i.e. Anthropic itself) gets the native field set and no synthetic tool is added. This is
// the control that the regression (Azure missing from toolConversionProviders) would have
// broken in reverse — Azure incorrectly took this branch instead of the tool-conversion one.
func TestToAnthropicChatRequest_StructuredOutput_NativeOutputConfig_Anthropic(t *testing.T) {
	rf := makeSOResponseFormat("my_schema")
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
		},
		Params: &schemas.ChatParameters{
			ResponseFormat: &rf,
		},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.OutputConfig == nil || result.OutputConfig.Format == nil {
		t.Fatal("expected OutputConfig.Format to be set natively for Anthropic")
	}

	for _, tool := range result.Tools {
		if len(tool.Name) > 6 && tool.Name[:6] == "bf_so_" {
			t.Errorf("did not expect a synthetic bf_so_* tool for Anthropic, got %q", tool.Name)
		}
	}
}

// requireStructuredOutputShape checks how body carries the schema: "native" as output_config.format,
// "tool" as the named synthetic tool, "none" as neither.
func requireStructuredOutputShape(t *testing.T, body []byte, toolName, want string) {
	t.Helper()
	var got struct {
		OutputConfig *struct {
			Format json.RawMessage `json:"format"`
		} `json:"output_config"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	require.NoError(t, json.Unmarshal(body, &got), string(body))
	hasFormat := got.OutputConfig != nil && len(got.OutputConfig.Format) > 0
	hasTool := false
	for _, tool := range got.Tools {
		hasTool = hasTool || tool.Name == toolName
	}
	switch want {
	case "native":
		assert.True(t, hasFormat && !hasTool && len(got.ToolChoice) == 0, "want output_config.format only; body %s", body)
	case "tool":
		assert.True(t, hasTool && !hasFormat, "want the %s tool only; body %s", toolName, body)
	default:
		assert.True(t, !hasTool && !hasFormat, "want no structured output; body %s", body)
	}
}

// TestBuildAnthropicChatRequestBody_VertexNativeStructuredOutput pins the Vertex key opt-in on the chat
// path: Claude 4.5 and later get output_config.format, older models and keys without it keep the tool,
// and the datasheet's supports_native_structured_output outranks the name fallback. A body that ends with
// an assistant prefill or enables citations, and core's re-send after a schema rejection, also keep the
// tool, since Claude rejects those natively. An opted-in request that keeps the tool is built exactly as
// it is without the opt-in.
func TestBuildAnthropicChatRequestBody_VertexNativeStructuredOutput(t *testing.T) {
	citedFile := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeText, Text: new("Summarise the budget.")},
		{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{FileData: new("Budget: $4.2M."), Filename: new("budget.txt"), FileType: new("text/plain")}, Citations: &schemas.Citations{Enabled: new(true)}},
	}}}
	for _, tc := range []struct {
		name          string
		model         string
		optIn         bool
		override      *bool
		lastAssistant bool
		tail          []schemas.ChatMessage
		noPrefill     bool
		forceTool     bool
		effort        string
		want          string
	}{
		{name: "sonnet 5.5", model: "claude-sonnet-5-5", optIn: true, want: "native"},
		{name: "native keeps the reasoning effort", model: "claude-opus-4-7", optIn: true, effort: "high", want: "native"},
		{name: "dated sonnet 4.5", model: "claude-sonnet-4-5@20250929", optIn: true, want: "native"},
		{name: "haiku 4.5", model: "claude-haiku-4-5", optIn: true, want: "native"},
		{name: "opus 4.7", model: "claude-opus-4-7", optIn: true, want: "native"},
		{name: "fable 5.2", model: "claude-fable-5-2", optIn: true, want: "native"},
		{name: "opus 4.1 keeps the tool", model: "claude-opus-4-1", optIn: true, want: "tool"},
		{name: "sonnet 4 keeps the tool", model: "claude-sonnet-4@20250514", optIn: true, want: "tool"},
		{name: "haiku 3.5 keeps the tool", model: "claude-3-5-haiku@20241022", optIn: true, want: "tool"},
		{name: "datasheet false outranks the name", model: "claude-sonnet-5-5", optIn: true, override: new(false), want: "tool"},
		{name: "datasheet true outranks the name", model: "claude-opus-4-1", optIn: true, override: new(true), want: "native"},
		{name: "key without the opt-in", model: "claude-sonnet-5-5", want: "tool"},
		{name: "assistant prefill keeps the tool", model: "claude-sonnet-4-5", optIn: true, lastAssistant: true, want: "tool"},
		{name: "prefill the model trims goes native", model: "claude-sonnet-5-5", optIn: true, lastAssistant: true, noPrefill: true, want: "native"},
		{name: "re-send after a schema rejection keeps the tool", model: "claude-sonnet-5-5", optIn: true, forceTool: true, want: "tool"},
		{name: "a file with citations keeps the tool", model: "claude-sonnet-5-5", optIn: true, tail: []schemas.ChatMessage{citedFile}, want: "tool"},
		{name: "a file without the opt-in keeps the tool", model: "claude-sonnet-5-5", tail: []schemas.ChatMessage{citedFile}, want: "tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.override != nil {
				setProviderOverride(t, schemas.Vertex, tc.model, schemas.ModelCapabilities{SupportsNativeStructuredOutput: tc.override})
			}
			build := func(optIn bool) []byte {
				rf := makeSOResponseFormat("my_schema")
				req := &schemas.BifrostChatRequest{
					Provider: schemas.Vertex,
					Model:    tc.model,
					Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Hello")}}},
					Params:   &schemas.ChatParameters{ResponseFormat: &rf},
				}
				if tc.lastAssistant {
					req.Input = append(req.Input, schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("{")}})
				}
				req.Input = append(req.Input, tc.tail...)
				if tc.effort != "" {
					req.Params.Reasoning = &schemas.ChatReasoning{Effort: new(tc.effort)}
				}
				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				defer cancel()
				if tc.noPrefill {
					ctx.SetValue(schemas.BifrostContextKeySupportsAssistantPrefill, false)
				}
				if tc.forceTool {
					ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputForceTool)
				}
				body, bifrostErr := BuildAnthropicChatRequestBody(ctx, req, AnthropicRequestBuildConfig{
					Provider: schemas.Vertex, Model: tc.model, NativeStructuredOutput: optIn,
				})
				require.Nil(t, bifrostErr)
				return body
			}
			body := build(tc.optIn)
			requireStructuredOutputShape(t, body, "bf_so_my_schema", tc.want)
			if tc.optIn && tc.want == "tool" {
				assert.Equal(t, string(build(false)), string(body), "an opted-in request that keeps the tool must be built as it is without the opt-in")
			}
			if tc.effort != "" {
				var got struct {
					OutputConfig struct {
						Effort string `json:"effort"`
					} `json:"output_config"`
				}
				require.NoError(t, json.Unmarshal(body, &got))
				assert.Equal(t, tc.effort, got.OutputConfig.Effort, "output_config.effort lost beside the format; body %s", body)
			}
		})
	}
}

// TestToBifrostChatResponse_StructuredOutput_FinishReasonStop verifies that when
// the model responds with only the synthetic SO tool (no real tool calls), the
// finish_reason is mapped to "stop", not "tool_calls".
func TestToBifrostChatResponse_StructuredOutput_FinishReasonStop(t *testing.T) {
	soToolName := "bf_so_my_schema"
	jsonInput, err := json.Marshal(map[string]interface{}{"color": "blue", "animal": "fox"})
	if err != nil {
		t.Fatalf("failed to marshal structured output input: %v", err)
	}

	response := &AnthropicMessageResponse{
		ID:    "msg_so_test",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-opus-4-6",
		Content: []AnthropicContentBlock{
			{
				Type:  AnthropicContentBlockTypeToolUse,
				ID:    schemas.Ptr("toolu_001"),
				Name:  schemas.Ptr(soToolName),
				Input: json.RawMessage(jsonInput),
			},
		},
		StopReason: AnthropicStopReasonToolUse,
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result := response.ToBifrostChatResponse(ctx)
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	choice := result.Choices[0]

	// Content must be the JSON from the SO tool, not nil.
	msg := choice.ChatNonStreamResponseChoice.Message
	if msg.Content.ContentStr == nil {
		t.Fatal("expected ContentStr to be set from the structured output tool input")
	}

	// No real tool calls should be surfaced.
	if msg.ChatAssistantMessage != nil && len(msg.ChatAssistantMessage.ToolCalls) > 0 {
		t.Errorf("expected no tool calls in output, got %d", len(msg.ChatAssistantMessage.ToolCalls))
	}

	// Finish reason must be "stop", not "tool_calls".
	if choice.FinishReason == nil {
		t.Fatal("expected FinishReason to be set")
	}
	if *choice.FinishReason != string(schemas.BifrostFinishReasonStop) {
		t.Errorf("expected FinishReason=%q, got %q", schemas.BifrostFinishReasonStop, *choice.FinishReason)
	}
}

// TestToBifrostChatResponse_StructuredOutput_MixedWithRealTools verifies that when
// both the SO tool and a real tool call appear in the response, finish_reason remains
// "tool_calls" so the caller knows to handle the real tool.
func TestToBifrostChatResponse_StructuredOutput_MixedWithRealTools(t *testing.T) {
	soToolName := "bf_so_my_schema"
	soInput, err := json.Marshal(map[string]interface{}{"color": "blue", "animal": "fox"})
	if err != nil {
		t.Fatalf("failed to marshal SO input: %v", err)
	}
	realInput, err := json.Marshal(map[string]interface{}{"location": "NYC"})
	if err != nil {
		t.Fatalf("failed to marshal real tool input: %v", err)
	}

	response := &AnthropicMessageResponse{
		ID:    "msg_so_mixed",
		Type:  "message",
		Role:  "assistant",
		Model: "claude-opus-4-6",
		Content: []AnthropicContentBlock{
			{
				Type:  AnthropicContentBlockTypeToolUse,
				ID:    schemas.Ptr("toolu_001"),
				Name:  schemas.Ptr(soToolName),
				Input: json.RawMessage(soInput),
			},
			{
				Type:  AnthropicContentBlockTypeToolUse,
				ID:    schemas.Ptr("toolu_real_001"),
				Name:  schemas.Ptr("get_weather"),
				Input: json.RawMessage(realInput),
			},
		},
		StopReason: AnthropicStopReasonToolUse,
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, soToolName)

	result := response.ToBifrostChatResponse(ctx)
	if result == nil {
		t.Fatal("expected non-nil result")
	}

	choice := result.Choices[0]

	// The real tool call must be surfaced.
	msg := choice.ChatNonStreamResponseChoice.Message
	if msg.ChatAssistantMessage == nil || len(msg.ChatAssistantMessage.ToolCalls) == 0 {
		t.Fatal("expected real tool calls to be present")
	}

	// Finish reason must remain "tool_calls".
	if choice.FinishReason == nil {
		t.Fatal("expected FinishReason to be set")
	}
	if *choice.FinishReason != string(schemas.BifrostFinishReasonToolCalls) {
		t.Errorf("expected FinishReason=%q, got %q", schemas.BifrostFinishReasonToolCalls, *choice.FinishReason)
	}
}

// TestToAnthropicChatRequest_MidConversationSystem_Opus48 verifies that a
// role:"system" message in a valid placement (followed by an assistant turn)
// is emitted as role:"system" in the Anthropic messages array when the
// provider is Anthropic and the model is Opus 4.8+.
// Valid placement per Anthropic: system must immediately follow a user turn
// and must precede an assistant turn or end the array.
func TestToAnthropicChatRequest_MidConversationSystem_Opus48(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-8",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("You are a helpful assistant.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("From now on, respond only in French.")}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi there!")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("How are you?")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Top-level system field must hold only the initial system message.
	if result.System == nil {
		t.Fatal("expected top-level System to be set")
	}
	if result.System.ContentStr == nil || *result.System.ContentStr != "You are a helpful assistant." {
		t.Errorf("unexpected top-level System content: %v", result.System)
	}

	// Messages array: user, system(mid), assistant, user — 4 entries.
	if len(result.Messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(result.Messages))
	}
	if result.Messages[0].Role != AnthropicMessageRoleUser {
		t.Errorf("msg[0] role = %q, want user", result.Messages[0].Role)
	}
	if result.Messages[1].Role != AnthropicMessageRoleSystem {
		t.Errorf("msg[1] role = %q, want system (mid-conversation)", result.Messages[1].Role)
	}
	if result.Messages[2].Role != AnthropicMessageRoleAssistant {
		t.Errorf("msg[2] role = %q, want assistant", result.Messages[2].Role)
	}
	if result.Messages[3].Role != AnthropicMessageRoleUser {
		t.Errorf("msg[3] role = %q, want user", result.Messages[3].Role)
	}
}

// assertInlinedReminder asserts that `text` reached the messages array as a mid-conversation
// reminder inlined into a user turn (the <system-reminder> envelope), and that it did NOT end up
// in the top-level system block. Hoisting into `system` preserves the text but renders it ahead
// of every message, invalidating the cached prefix behind it — measured at roughly half the
// prompt on a warm conversation. See inlineMidConversationSystem.
func assertInlinedReminder(t *testing.T, result *AnthropicMessageRequest, text string) {
	t.Helper()
	want := "<system-reminder>\n" + text + "\n</system-reminder>"

	var found bool
	for _, msg := range result.Messages {
		if msg.Role != AnthropicMessageRoleUser {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.Text != nil && *block.Text == want {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("expected %q inlined as a <system-reminder> user turn, roles were %v", text, chatRoleSeq(result.Messages))
	}

	if result.System != nil {
		if result.System.ContentStr != nil && strings.Contains(*result.System.ContentStr, text) {
			t.Errorf("mid-conversation content %q was hoisted into top-level system; that collapses the cached prefix", text)
		}
		for _, block := range result.System.ContentBlocks {
			if block.Text != nil && strings.Contains(*block.Text, text) {
				t.Errorf("mid-conversation content %q was hoisted into top-level system; that collapses the cached prefix", text)
			}
		}
	}

	for i, msg := range result.Messages {
		if msg.Role == AnthropicMessageRoleSystem {
			t.Errorf("msg[%d] has role:system — the inline fallback must not emit one", i)
		}
	}
}

func chatRoleSeq(msgs []AnthropicMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role))
	}
	return out
}

// TestToAnthropicChatRequest_MidConversationSystem_InvalidPlacement verifies that a mid-conv
// system message Anthropic would reject on placement grounds is inlined rather than forwarded.
//
// Anthropic enforces two clauses: the turn must FOLLOW a user message and must be last or
// followed by an assistant turn. This input violates both (it follows an assistant and is
// followed by a user), so forwarding it returns 400. The converter previously fell back to
// hoisting into top-level system, which avoided the 400 but collapsed the cached prefix; it now
// inlines, which avoids the 400 AND keeps the cache anchor inside `messages`.
func TestToAnthropicChatRequest_MidConversationSystem_InvalidPlacement(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-8",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Initial.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi!")}},
			// Follows an assistant AND is followed by a user — violates both clauses.
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Bad placement.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Continue")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The leading system prompt still hoists — only mid-conversation content inlines.
	if result.System == nil {
		t.Fatal("expected the leading system prompt to remain in top-level System")
	}
	if got := textBlocks(result.System); len(got) != 1 || got[0] != "Initial." {
		t.Errorf("top-level System = %v, want exactly [\"Initial.\"]", got)
	}
	assertInlinedReminder(t, result, "Bad placement.")
}

// TestToAnthropicChatRequest_MidConversationSystem_FallbackInlines verifies the fallback for a
// provider that cannot carry role:"system" at all. Bedrock, Vertex, and Foundry do not expose
// mid-conversation system messages regardless of model, so every such message takes the fallback
// path — which inlines rather than hoisting.
func TestToAnthropicChatRequest_MidConversationSystem_FallbackInlines(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-opus-4-8",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Initial system.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi!")}},
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Mid-conv instruction.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Continue")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.System == nil {
		t.Fatal("expected the leading system prompt to remain in top-level System")
	}
	if got := textBlocks(result.System); len(got) != 1 || got[0] != "Initial system." {
		t.Errorf("top-level System = %v, want exactly [\"Initial system.\"]", got)
	}
	assertInlinedReminder(t, result, "Mid-conv instruction.")
}

// TestToAnthropicChatRequest_MidConversationSystem_NotOnOpus47 verifies that a model predating
// the feature (Opus 4.7; it is Opus 4.8+) takes the inline fallback rather than emitting a
// role:"system" the API would reject.
func TestToAnthropicChatRequest_MidConversationSystem_NotOnOpus47(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-7",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi!")}},
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("New instruction.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Continue")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertInlinedReminder(t, result, "New instruction.")
}

// TestToBifrostChatCompletionStream_NoArgToolFlushesEmptyObject covers the
// "no-arg tool" case (e.g. tools whose Go input type is `struct{}` and whose
// JSON schema is `{}`). Anthropic emits content_block_start followed
// immediately by content_block_stop with no input_json_delta in between. The
// converter must flush a synthetic `arguments: "{}"` on stop so OpenAI clients
// can unmarshal the accumulated arguments as valid JSON.
func TestToBifrostChatCompletionStream_NoArgToolFlushesEmptyObject(t *testing.T) {
	state := NewAnthropicStreamState()

	idx := 0
	toolID := "toolu_no_args"
	toolName := "response_start"

	start := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStart,
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type: AnthropicContentBlockTypeToolUse,
			ID:   &toolID,
			Name: &toolName,
		},
	}
	startResp, bErr, isLast := start.ToBifrostChatCompletionStream(nil, "", state)
	if bErr != nil {
		t.Fatalf("unexpected error on start: %v", bErr)
	}
	if isLast {
		t.Fatal("expected non-terminal chunk on start")
	}
	if startResp == nil || len(startResp.Choices) != 1 {
		t.Fatalf("expected one choice on start, got %#v", startResp)
	}
	startDelta := startResp.Choices[0].ChatStreamResponseChoice.Delta
	if startDelta == nil || len(startDelta.ToolCalls) != 1 {
		t.Fatalf("expected one tool call on start, got %#v", startDelta)
	}
	startTC := startDelta.ToolCalls[0]
	if startTC.Type == nil || *startTC.Type != string(schemas.ChatToolTypeFunction) {
		t.Fatalf("expected type=function on start, got %#v", startTC.Type)
	}
	if startTC.ID == nil || *startTC.ID != toolID {
		t.Fatalf("expected id %q on start, got %#v", toolID, startTC.ID)
	}
	if startTC.Function.Name == nil || *startTC.Function.Name != toolName {
		t.Fatalf("expected name %q on start, got %#v", toolName, startTC.Function.Name)
	}
	if startTC.Function.Arguments != "" {
		t.Fatalf("expected empty initial arguments, got %q", startTC.Function.Arguments)
	}

	stop := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStop,
		Index: &idx,
	}
	stopResp, bErr, isLast := stop.ToBifrostChatCompletionStream(nil, "", state)
	if bErr != nil {
		t.Fatalf("unexpected error on stop: %v", bErr)
	}
	if isLast {
		t.Fatal("expected non-terminal chunk on stop")
	}
	if stopResp == nil || len(stopResp.Choices) != 1 {
		t.Fatalf("expected one choice on stop flush, got %#v", stopResp)
	}
	stopDelta := stopResp.Choices[0].ChatStreamResponseChoice.Delta
	if stopDelta == nil || len(stopDelta.ToolCalls) != 1 {
		t.Fatalf("expected one tool call on stop flush, got %#v", stopDelta)
	}
	stopTC := stopDelta.ToolCalls[0]
	if stopTC.Type != nil {
		t.Errorf("expected type to be nil on stop-flush continuation, got %q", *stopTC.Type)
	}
	if stopTC.Function.Arguments != "{}" {
		t.Fatalf("expected flushed arguments \"{}\", got %q", stopTC.Function.Arguments)
	}

	accumulated := startTC.Function.Arguments + stopTC.Function.Arguments
	var parsed map[string]any
	if err := json.Unmarshal([]byte(accumulated), &parsed); err != nil {
		t.Fatalf("accumulated arguments %q did not parse as JSON: %v", accumulated, err)
	}
	if len(parsed) != 0 {
		t.Errorf("expected empty JSON object, got %#v", parsed)
	}

	// A defensive duplicate stop event must not re-emit a flush chunk.
	dupResp, _, _ := stop.ToBifrostChatCompletionStream(nil, "", state)
	if dupResp != nil {
		t.Errorf("duplicate stop should not re-flush, got %#v", dupResp)
	}
}

// TestToBifrostChatCompletionStream_EmptyPartialJSONSuppressedBeforeArgs
// guards two things at once: (1) the spurious empty partial_json marker that
// Anthropic emits right after content_block_start is suppressed (returns
// nil response); (2) once real non-empty input_json_delta chunks arrive, the
// subsequent content_block_stop must NOT emit a synthetic "{}" flush —
// otherwise concatenation would yield malformed JSON like `{"x":1}{}`.
func TestToBifrostChatCompletionStream_EmptyPartialJSONSuppressedBeforeArgs(t *testing.T) {
	state := NewAnthropicStreamState()

	idx := 0
	toolID := "toolu_real_args"
	toolName := "get_thing"
	empty := ""
	frag1 := `{"x":`
	frag2 := `1}`

	start := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStart,
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type: AnthropicContentBlockTypeToolUse,
			ID:   &toolID,
			Name: &toolName,
		},
	}
	startResp, _, _ := start.ToBifrostChatCompletionStream(nil, "", state)
	if startResp == nil {
		t.Fatal("expected a response on start")
	}
	accumulated := startResp.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls[0].Function.Arguments

	emptyDelta := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockDelta,
		Index: &idx,
		Delta: &AnthropicStreamDelta{
			Type:        AnthropicStreamDeltaTypeInputJSON,
			PartialJSON: &empty,
		},
	}
	resp, bErr, isLast := emptyDelta.ToBifrostChatCompletionStream(nil, "", state)
	if bErr != nil {
		t.Fatalf("unexpected error on empty delta: %v", bErr)
	}
	if isLast {
		t.Fatal("expected non-terminal chunk on empty delta")
	}
	if resp != nil {
		t.Fatalf("expected empty partial_json to be suppressed, got %#v", resp)
	}

	for _, frag := range []*string{&frag1, &frag2} {
		ev := &AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: &idx,
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: frag,
			},
		}
		r, _, _ := ev.ToBifrostChatCompletionStream(nil, "", state)
		if r == nil {
			t.Fatalf("expected response for fragment %q", *frag)
		}
		tc := r.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls[0]
		if tc.Type != nil {
			t.Errorf("expected type to be nil on continuation chunk for fragment %q, got %q", *frag, *tc.Type)
		}
		accumulated += tc.Function.Arguments
	}

	stop := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStop,
		Index: &idx,
	}
	stopResp, _, _ := stop.ToBifrostChatCompletionStream(nil, "", state)
	if stopResp != nil {
		t.Fatalf("expected no flush on stop when args were streamed, got %#v", stopResp)
	}

	var parsed struct {
		X int `json:"x"`
	}
	if err := json.Unmarshal([]byte(accumulated), &parsed); err != nil {
		t.Fatalf("accumulated arguments %q did not parse as JSON: %v", accumulated, err)
	}
	if parsed.X != 1 {
		t.Errorf("expected {\"x\":1}, got %#v", parsed)
	}
}

// TestToBifrostChatCompletionStream_ContinuationOmitsTypeField is the
// regression guard for issue #3443: only the initial tool_call setup chunk
// should carry `function.type`; continuation chunks must not re-declare it,
// because strict OpenAI Chat Completions stream parsers treat a repeated
// `type` field on a continuation as a fresh tool-call declaration.
func TestToBifrostChatCompletionStream_ContinuationOmitsTypeField(t *testing.T) {
	state := NewAnthropicStreamState()

	idx := 0
	toolID := "toolu_type_check"
	toolName := "noop"
	frag := `{"a":1}`

	start := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStart,
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type: AnthropicContentBlockTypeToolUse,
			ID:   &toolID,
			Name: &toolName,
		},
	}
	startResp, _, _ := start.ToBifrostChatCompletionStream(nil, "", state)
	if startResp == nil {
		t.Fatal("expected response on start")
	}
	startTC := startResp.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls[0]
	if startTC.Type == nil || *startTC.Type != string(schemas.ChatToolTypeFunction) {
		t.Fatalf("expected start chunk to carry type=function, got %#v", startTC.Type)
	}

	delta := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockDelta,
		Index: &idx,
		Delta: &AnthropicStreamDelta{
			Type:        AnthropicStreamDeltaTypeInputJSON,
			PartialJSON: &frag,
		},
	}
	deltaResp, _, _ := delta.ToBifrostChatCompletionStream(nil, "", state)
	if deltaResp == nil {
		t.Fatal("expected response on continuation delta")
	}
	contTC := deltaResp.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls[0]
	if contTC.Type != nil {
		t.Errorf("expected continuation chunk to omit type, got %q", *contTC.Type)
	}
}

// TestToBifrostChatCompletionStream_MixedToolBlocks interleaves a no-arg tool
// and a real-args tool across two content_block indices. Ensures the
// per-content-block sawArgsDelta tracking flushes "{}" for the no-arg block
// and not for the real-args block.
func TestToBifrostChatCompletionStream_MixedToolBlocks(t *testing.T) {
	state := NewAnthropicStreamState()

	noArgIdx := 0
	argIdx := 1
	noArgID := "toolu_no_args"
	argID := "toolu_args"
	noArgName := "response_start"
	argName := "get_thing"
	frag := `{"y":2}`

	events := []*AnthropicStreamEvent{
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: &noArgIdx,
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   &noArgID,
				Name: &noArgName,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: &argIdx,
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   &argID,
				Name: &argName,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: &argIdx,
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: &frag,
			},
		},
	}

	args := map[int]string{noArgIdx: "", argIdx: ""}
	for _, ev := range events {
		r, _, _ := ev.ToBifrostChatCompletionStream(nil, "", state)
		if r == nil {
			continue
		}
		tcs := r.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls
		if len(tcs) != 1 {
			continue
		}
		// Each tool call carries its own assistant-message index; map back via
		// the state we already populated by content-block index.
		for cbIdx, callIdx := range state.contentBlockToToolCallIdx {
			if uint16(callIdx) == tcs[0].Index {
				args[cbIdx] += tcs[0].Function.Arguments
				break
			}
		}
	}

	// Stop the no-arg block first; expect a "{}" flush.
	stopNoArg := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStop,
		Index: &noArgIdx,
	}
	r, _, _ := stopNoArg.ToBifrostChatCompletionStream(nil, "", state)
	if r == nil {
		t.Fatal("expected flush on stop for no-arg block")
	}
	args[noArgIdx] += r.Choices[0].ChatStreamResponseChoice.Delta.ToolCalls[0].Function.Arguments

	// Stop the args block; expect no flush.
	stopArg := &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStop,
		Index: &argIdx,
	}
	r, _, _ = stopArg.ToBifrostChatCompletionStream(nil, "", state)
	if r != nil {
		t.Fatalf("expected no flush on stop for args block, got %#v", r)
	}

	if args[noArgIdx] != "{}" {
		t.Errorf("no-arg accumulated arguments = %q, want \"{}\"", args[noArgIdx])
	}
	if args[argIdx] != `{"y":2}` {
		t.Errorf("args accumulated arguments = %q, want %q", args[argIdx], `{"y":2}`)
	}
}

// TestToAnthropicChatRequest_PromotesThinkingFromExtraParams pins that Anthropic's
// native top-level "thinking" object survives the unified /v1/chat/completions
// route. The unified request schema has no "thinking" field, so it decodes into
// ChatParameters.ExtraParams — and ExtraParams only reach the wire when the
// BifrostContextKeyPassthroughExtraParams flag is set (see
// providerUtils.CheckContextAndGetRequestBody), which the plain unified route does
// not set. Without an explicit promotion the parameter is silently dropped: the
// model never thinks, and the response carries no reasoning_details.
//
// Promotion routes through the same model-aware mapping as Params.Reasoning rather
// than copying the caller's object verbatim, because budget_tokens was removed on
// Opus 4.7+ — a verbatim copy would turn a valid request into an upstream 400.
//
// Promotion is deliberately skipped when the ExtraParams passthrough flag is set:
// there the key already reaches the wire untouched, so rewriting it would silently
// change bytes that existing passthrough callers depend on. See
// TestToAnthropicChatRequest_ThinkingPassthroughUnchanged.
func TestToAnthropicChatRequest_PromotesThinkingFromExtraParams(t *testing.T) {
	baseRequest := func(model string, extra map[string]interface{}, reasoning *schemas.ChatReasoning) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    model,
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Solve 41*37 and explain your steps.")},
			}},
			Params: &schemas.ChatParameters{
				MaxCompletionTokens: schemas.Ptr(4096),
				Reasoning:           reasoning,
				ExtraParams:         extra,
			},
		}
	}

	enabled2048 := map[string]interface{}{
		"thinking": map[string]interface{}{"type": "enabled", "budget_tokens": float64(2048)},
	}

	tests := []struct {
		name             string
		model            string
		extraParams      map[string]interface{}
		reasoning        *schemas.ChatReasoning
		wantType         string
		wantBudgetTokens *int
		wantDisplay      *string
	}{
		{
			// budget_tokens is still the supported spelling on Sonnet 4.6, so it
			// maps straight through to thinking.enabled.
			name:             "enabled with budget_tokens on a budget-tokens model",
			model:            "claude-sonnet-4-6",
			extraParams:      enabled2048,
			wantType:         "enabled",
			wantBudgetTokens: schemas.Ptr(2048),
		},
		{
			// Opus 4.7+ dropped budget_tokens; adaptive is the only thinking-on
			// mode, and display defaults to summarized so the text stays visible.
			name:        "enabled with budget_tokens on an adaptive-only model",
			model:       "claude-opus-4-7",
			extraParams: enabled2048,
			wantType:    "adaptive",
			wantDisplay: schemas.Ptr("summarized"),
		},
		{
			name:        "explicitly disabled",
			model:       "claude-sonnet-4-6",
			extraParams: map[string]interface{}{"thinking": map[string]interface{}{"type": "disabled"}},
			wantType:    "disabled",
		},
		{
			name:  "adaptive passes through",
			model: "claude-sonnet-4-6",
			extraParams: map[string]interface{}{
				"thinking": map[string]interface{}{"type": "adaptive", "display": "omitted"},
			},
			wantType:    "adaptive",
			wantDisplay: schemas.Ptr("omitted"),
		},
		{
			// An explicit neutral reasoning object is the documented spelling for
			// this route, so it must win over the Anthropic-native alias.
			name:             "explicit reasoning wins over thinking",
			model:            "claude-sonnet-4-6",
			extraParams:      enabled2048,
			reasoning:        &schemas.ChatReasoning{MaxTokens: schemas.Ptr(4096)},
			wantType:         "enabled",
			wantBudgetTokens: schemas.Ptr(4096),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()

			result, err := ToAnthropicChatRequest(ctx, baseRequest(tt.model, tt.extraParams, tt.reasoning))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Thinking == nil {
				t.Fatalf("thinking was dropped: got nil, want type %q", tt.wantType)
			}
			if result.Thinking.Type != tt.wantType {
				t.Errorf("thinking.type = %q, want %q", result.Thinking.Type, tt.wantType)
			}
			switch {
			case tt.wantBudgetTokens == nil && result.Thinking.BudgetTokens != nil:
				t.Errorf("thinking.budget_tokens = %d, want unset", *result.Thinking.BudgetTokens)
			case tt.wantBudgetTokens != nil && result.Thinking.BudgetTokens == nil:
				t.Errorf("thinking.budget_tokens unset, want %d", *tt.wantBudgetTokens)
			case tt.wantBudgetTokens != nil && *result.Thinking.BudgetTokens != *tt.wantBudgetTokens:
				t.Errorf("thinking.budget_tokens = %d, want %d", *result.Thinking.BudgetTokens, *tt.wantBudgetTokens)
			}
			switch {
			case tt.wantDisplay == nil && result.Thinking.Display != nil:
				t.Errorf("thinking.display = %q, want unset", *result.Thinking.Display)
			case tt.wantDisplay != nil && result.Thinking.Display == nil:
				t.Errorf("thinking.display unset, want %q", *tt.wantDisplay)
			case tt.wantDisplay != nil && *result.Thinking.Display != *tt.wantDisplay:
				t.Errorf("thinking.display = %q, want %q", *result.Thinking.Display, *tt.wantDisplay)
			}
			// ExtraParams must be left intact. anthropicReq.ExtraParams aliases the
			// caller's map (chat.go assigns, it does not copy), so deleting the key
			// here would strip it from the original request — and a cross-provider
			// fallback re-converts that same request for the next provider.
			if _, still := tt.extraParams["thinking"]; !still {
				t.Error("promotion mutated the caller's ExtraParams; a fallback retry would lose the thinking directive")
			}
		})
	}
}

// TestToAnthropicChatRequest_ThinkingPassthroughUnchanged pins the backward-compatible
// half of the promotion above. With BifrostContextKeyPassthroughExtraParams set,
// ExtraParams are merged onto the wire verbatim by
// providerUtils.CheckContextAndGetRequestBody, so "thinking" already works and
// already reaches Anthropic exactly as the caller wrote it. Promotion must not run
// there: normalising budget_tokens to adaptive would rewrite bytes that existing
// passthrough callers are relying on today.
func TestToAnthropicChatRequest_ThinkingPassthroughUnchanged(t *testing.T) {
	extraParams := map[string]interface{}{
		"thinking": map[string]interface{}{"type": "enabled", "budget_tokens": float64(2048)},
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		// An adaptive-only model: promotion would rewrite budget_tokens here, so
		// this is where a regression would be visible.
		Model: "claude-opus-4-7",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: schemas.Ptr(4096),
			ExtraParams:         extraParams,
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Thinking != nil {
		t.Errorf("thinking was promoted under passthrough (type=%q); the raw ExtraParams merge would then send a second, conflicting thinking object", result.Thinking.Type)
	}
	raw, ok := result.ExtraParams["thinking"].(map[string]interface{})
	if !ok {
		t.Fatalf("thinking missing from ExtraParams under passthrough: %#v", result.ExtraParams["thinking"])
	}
	if raw["type"] != "enabled" || raw["budget_tokens"] != float64(2048) {
		t.Errorf("passthrough thinking was rewritten: got %#v, want type=enabled budget_tokens=2048", raw)
	}
}

// TestToAnthropicChatRequest_MidConversationSystem_InlinesForNonAnthropicFamily removes the
// Anthropic-family gate from the inline fallback. DeepSeek, Fireworks and SGL serve the Anthropic
// wire shape too, and DeepSeek's context cache is automatic and prefix-based ("a subsequent
// request must fully match a cached prefix unit", api-docs.deepseek.com/guides/kv_cache), so
// hoisting a mid-conversation reminder into top-level `system` collapses their cache exactly as
// it did for Claude. The reminder must inline as a user turn for every family.
func TestToAnthropicChatRequest_MidConversationSystem_InlinesForNonAnthropicFamily(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-chat",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Initial system.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}},
			{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hi!")}},
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Mid-conv instruction.")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Continue")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
	}

	result, err := ToAnthropicChatRequest(&schemas.BifrostContext{}, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.System == nil {
		t.Fatal("expected the leading system prompt to remain in top-level System")
	}
	if got := textBlocks(result.System); len(got) != 1 || got[0] != "Initial system." {
		t.Errorf("top-level System = %v, want exactly [\"Initial system.\"] (mid-conversation content must not be hoisted for non-Anthropic families either)", got)
	}
	assertInlinedReminder(t, result, "Mid-conv instruction.")
}

// TestToAnthropicResponsesRequest_MidConversationSystem_InlinesForNonAnthropicFamily is the
// Responses-path twin of the test above; ConvertBifrostMessagesToAnthropicMessages carries its own
// copy of the family gate.
func TestToAnthropicResponsesRequest_MidConversationSystem_InlinesForNonAnthropicFamily(t *testing.T) {
	msg := func(role schemas.ResponsesMessageRoleType, text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(role),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)},
		}
	}
	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-chat",
		Input: []schemas.ResponsesMessage{
			msg(schemas.ResponsesInputMessageRoleSystem, "Initial system."),
			msg(schemas.ResponsesInputMessageRoleUser, "Hello"),
			msg(schemas.ResponsesInputMessageRoleAssistant, "Hi!"),
			msg(schemas.ResponsesInputMessageRoleSystem, "Mid-conv instruction."),
			msg(schemas.ResponsesInputMessageRoleUser, "Continue"),
		},
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(1024)},
	}

	result, err := ToAnthropicResponsesRequest(&schemas.BifrostContext{}, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.System == nil {
		t.Fatal("expected the leading system prompt to remain in top-level System")
	}
	if got := textBlocks(result.System); len(got) != 1 || got[0] != "Initial system." {
		t.Errorf("top-level System = %v, want exactly [\"Initial system.\"] (mid-conversation content must not be hoisted for non-Anthropic families either)", got)
	}
	assertInlinedReminder(t, result, "Mid-conv instruction.")
}

// restrictionRequest builds a two-tool chat request so that a restriction has
// something to remove. The model is a current one so that no capability
// override drops the tool choice before these paths run.
func restrictionRequest(tc *schemas.ChatToolChoice, parallel *bool) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-5",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is the weather in Tokyo?")},
		}},
		Params: &schemas.ChatParameters{
			ToolChoice:        tc,
			ParallelToolCalls: parallel,
			Tools: []schemas.ChatTool{
				{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "tool_a"}},
				{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "tool_b"}},
			},
		},
	}
}

func allowedTools(mode string, names ...string) *schemas.ChatToolChoice {
	tools := make([]schemas.ChatToolChoiceAllowedToolsTool, 0, len(names))
	for _, n := range names {
		tools = append(tools, schemas.ChatToolChoiceAllowedToolsTool{
			Type:     "function",
			Function: schemas.ChatToolChoiceFunction{Name: n},
		})
	}
	return &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
		Type:         schemas.ChatToolChoiceTypeAllowedTools,
		AllowedTools: &schemas.ChatToolChoiceAllowedTools{Mode: mode, Tools: tools},
	}}
}

func toolNames(req *AnthropicMessageRequest) []string {
	names := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	return names
}

// A caller that allows only tool_a must not have tool_b forwarded. Anthropic
// has no subset form on tool_choice, so the restriction has to be carried by
// the declaration list; mapping to "any" and forwarding both tools told the
// upstream it could call either one.
func TestToAnthropicChatRequest_AllowedToolsRestrictsDeclarations(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	req, err := ToAnthropicChatRequest(ctx, restrictionRequest(allowedTools("required", "tool_a"), nil))
	require.NoError(t, err)

	assert.Equal(t, []string{"tool_a"}, toolNames(req), "tool_b was not allowed and must not be forwarded")
	require.NotNil(t, req.ToolChoice)
	assert.Equal(t, "any", req.ToolChoice.Type, `mode "required" means a tool must be called`)
}

// mode "auto" means the model may call one of the allowed tools or none at all.
// Forcing "any" changed an optional call into a mandatory one.
func TestToAnthropicChatRequest_AllowedToolsAutoModeDoesNotForceACall(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	req, err := ToAnthropicChatRequest(ctx, restrictionRequest(allowedTools("auto", "tool_a"), nil))
	require.NoError(t, err)

	require.NotNil(t, req.ToolChoice)
	assert.Equal(t, "auto", req.ToolChoice.Type, `mode "auto" must not force a tool call`)
	assert.Equal(t, []string{"tool_a"}, toolNames(req))
}

// An allowed list naming only tools this request does not declare permits
// nothing. Forwarding the declarations anyway would hand the model every tool
// the caller just excluded - the same failure this conversion exists to stop,
// arrived at from the other direction.
func TestToAnthropicChatRequest_AllowedToolsUnknownNamesPermitNothing(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	req, err := ToAnthropicChatRequest(ctx, restrictionRequest(allowedTools("required", "not_declared"), nil))
	require.NoError(t, err)

	assert.Empty(t, toolNames(req), "no declared tool was allowed, so none may be forwarded")
	require.NotNil(t, req.ToolChoice)
	assert.Equal(t, "none", req.ToolChoice.Type,
		`"any" with an empty tool list is a request Anthropic rejects`)
}

// parallel_tool_calls: false has a direct Anthropic equivalent that was never
// populated, so the instruction was dropped and calls stayed parallel.
func TestToAnthropicChatRequest_ParallelToolCallsFalseDisablesParallelUse(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	t.Run("with an explicit tool choice", func(t *testing.T) {
		req, err := ToAnthropicChatRequest(ctx, restrictionRequest(
			&schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")}, schemas.Ptr(false)))
		require.NoError(t, err)
		require.NotNil(t, req.ToolChoice)
		require.NotNil(t, req.ToolChoice.DisableParallelToolUse)
		assert.True(t, *req.ToolChoice.DisableParallelToolUse)
	})

	t.Run("with no tool choice of its own", func(t *testing.T) {
		req, err := ToAnthropicChatRequest(ctx, restrictionRequest(nil, schemas.Ptr(false)))
		require.NoError(t, err)
		require.NotNil(t, req.ToolChoice, "the flag has nowhere to live without a tool_choice")
		assert.Equal(t, "auto", req.ToolChoice.Type, "auto is Anthropic's default, so this adds no restriction")
		require.NotNil(t, req.ToolChoice.DisableParallelToolUse)
		assert.True(t, *req.ToolChoice.DisableParallelToolUse)
	})
}

// parallel_tool_calls: true is Anthropic's default, so nothing should be sent.
func TestToAnthropicChatRequest_ParallelToolCallsTrueSendsNothing(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	req, err := ToAnthropicChatRequest(ctx, restrictionRequest(nil, schemas.Ptr(true)))
	require.NoError(t, err)
	if req.ToolChoice != nil {
		assert.Nil(t, req.ToolChoice.DisableParallelToolUse)
	}
}

// A server tool - MCP toolset, web search, computer use - cannot be named in
// an OpenAI allowed_tools list, which describes function tools only. Filtering
// it on a name it cannot have would switch off a capability the caller enabled
// elsewhere in the same request.
func TestToAnthropicChatRequest_AllowedToolsLeavesServerToolsAlone(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	req := restrictionRequest(allowedTools("required", "tool_a"), nil)
	// Stand in for a converted server tool: it carries a Type, which a
	// converted function tool never does.
	converted, err := ToAnthropicChatRequest(ctx, req)
	require.NoError(t, err)

	// Two server-tool shapes, because they are filtered by different fields:
	// web search sets Type, while an MCP toolset leaves Type nil and carries
	// everything in MCPToolset with an empty Name.
	webSearch := AnthropicToolType("web_search")
	withServer := append([]AnthropicTool{
		{Name: "web-search", Type: &webSearch},
		{MCPToolset: &AnthropicMCPToolsetTool{Type: "mcp_toolset", MCPServerName: "docs"}},
	}, converted.Tools...)
	filtered := filterToolsByAllowed(withServer, []schemas.ChatToolChoiceAllowedToolsTool{
		{Type: "function", Function: schemas.ChatToolChoiceFunction{Name: "tool_a"}},
	})

	names := make([]string, 0, len(filtered))
	for _, tl := range filtered {
		names = append(names, tl.Name)
	}
	assert.Contains(t, names, "web-search", "a Type-carrying server tool must survive")
	assert.Contains(t, names, "tool_a")
	assert.NotContains(t, names, "tool_b")

	mcpKept := false
	for _, tl := range filtered {
		if tl.MCPToolset != nil {
			mcpKept = true
		}
	}
	assert.True(t, mcpKept, "an MCP toolset has Type nil and an empty Name; it must not be matched against the allowlist")
}

// With every nameable tool excluded, the choice must still be "none" even
// though server tools remain in the list.
func TestToAnthropicChatRequest_AllowedToolsNoneNameableStillMeansNone(t *testing.T) {
	webSearch := AnthropicToolType("web_search")
	tools := []AnthropicTool{
		{Name: "web-search", Type: &webSearch},
		{MCPToolset: &AnthropicMCPToolsetTool{Type: "mcp_toolset", MCPServerName: "docs"}},
		{Name: "tool_a"},
	}
	assert.Equal(t, 1, countFunctionTools(tools), "only tool_a is nameable; neither server shape counts")

	filtered := filterToolsByAllowed(tools, []schemas.ChatToolChoiceAllowedToolsTool{
		{Type: "function", Function: schemas.ChatToolChoiceFunction{Name: "not_declared"}},
	})
	assert.Equal(t, 0, countFunctionTools(filtered), "no function tool was allowed, so the choice must be none")
	assert.Len(t, filtered, 2, "both server tools are still there")
}

// TestStopSequence_ChatResponseEgress verifies that a chat choice's matched sequence becomes
// stop_reason "stop_sequence", preferring StopSequence over the deprecated StopString.
func TestStopSequence_ChatResponseEgress(t *testing.T) {
	t.Parallel()

	refusal := &schemas.ResponsesStopDetails{Type: "refusal", Category: schemas.Ptr("cyber")}
	tests := []struct {
		name         string
		stopSequence *string
		stopString   *string
		stopDetails  *schemas.ResponsesStopDetails
		wantReason   AnthropicStopReason
		wantSeq      *string
	}{
		{"matched sequence", schemas.Ptr("###"), nil, nil, AnthropicStopReasonStopSequence, schemas.Ptr("###")},
		{"deprecated stop string fallback", nil, schemas.Ptr("###"), nil, AnthropicStopReasonStopSequence, schemas.Ptr("###")},
		{"stop sequence wins over stop string", schemas.Ptr("5"), schemas.Ptr("###"), nil, AnthropicStopReasonStopSequence, schemas.Ptr("5")},
		{"plain stop", nil, nil, nil, AnthropicStopReasonEndTurn, nil},
		{"stop details carried", nil, nil, refusal, AnthropicStopReasonEndTurn, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := ToAnthropicChatResponse(&schemas.BifrostChatResponse{
				Model: "claude-sonnet-4-5",
				Choices: []schemas.BifrostResponseChoice{{
					FinishReason: schemas.Ptr(string(schemas.BifrostFinishReasonStop)),
					StopSequence: tt.stopSequence,
					StopDetails:  tt.stopDetails,
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role:    schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("1 2 3")},
						},
						StopString: tt.stopString,
					},
				}},
			})
			assertStopFields(t, result.StopReason, result.StopSequence, tt.wantReason, tt.wantSeq)
			if tt.stopDetails == nil {
				assert.Nil(t, result.StopDetails)
			} else {
				require.NotNil(t, result.StopDetails)
				assert.Equal(t, "refusal", result.StopDetails.Type)
				assert.Equal(t, "cyber", *result.StopDetails.Category)
			}
		})
	}
}

// Anthropic's stop_sequence and stop_details must land on the chat choice, with the
// deprecated "stop" key mirroring the sequence for one release.
func TestStopSequence_ChatResponseIngress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		stopReason  AnthropicStopReason
		stopSeq     *string
		stopDetails *AnthropicStopDetails
		wantSeq     *string
		wantDetails bool
	}{
		{"matched sequence", AnthropicStopReasonStopSequence, schemas.Ptr("5"), nil, schemas.Ptr("5"), false},
		{"natural end ignores a stray sequence", AnthropicStopReasonEndTurn, schemas.Ptr("5"), nil, nil, false},
		{"refusal carries stop details", AnthropicStopReasonRefusal, nil, &AnthropicStopDetails{Type: "refusal", Category: schemas.Ptr("cyber"), Explanation: schemas.Ptr("declined")}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp := (&AnthropicMessageResponse{
				ID:           "msg_1",
				Model:        "claude-haiku-4-5",
				Role:         "assistant",
				Content:      []AnthropicContentBlock{{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("1 2 3 4 ")}},
				StopReason:   tt.stopReason,
				StopSequence: tt.stopSeq,
				StopDetails:  tt.stopDetails,
			}).ToBifrostChatResponse(ctx)
			require.Len(t, resp.Choices, 1)
			choice := resp.Choices[0]
			assert.Equal(t, tt.wantSeq, choice.StopSequence)
			require.NotNil(t, choice.ChatNonStreamResponseChoice)
			assert.Equal(t, tt.wantSeq, choice.StopString, "deprecated stop mirrors stop_sequence")
			if tt.wantDetails {
				require.NotNil(t, choice.StopDetails)
				assert.Equal(t, "refusal", choice.StopDetails.Type)
				assert.Equal(t, "cyber", *choice.StopDetails.Category)
				assert.Equal(t, "declined", *choice.StopDetails.Explanation)
			} else {
				assert.Nil(t, choice.StopDetails)
			}
		})
	}
}

// The streamed terminal chunk must carry the matched sequence and refusal detail from
// message_delta, the same way the non-stream choice does.
func TestStopSequence_ChatStreamIngress(t *testing.T) {
	tests := []struct {
		name        string
		delta       string
		wantSeq     *string
		wantDetails bool
	}{
		{"matched sequence", `{"stop_reason":"stop_sequence","stop_sequence":"5"}`, schemas.Ptr("5"), false},
		{"refusal", `{"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber"}}`, nil, true},
		{"natural end", `{"stop_reason":"end_turn","stop_sequence":null}`, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stop := "event: content_block_stop\n" +
				`data: {"type":"content_block_stop","index":0}` + "\n\n" +
				"event: message_delta\n" +
				`data: {"type":"message_delta","delta":` + tt.delta + `,"usage":{"output_tokens":3}}` + "\n\n" +
				"event: message_stop\n" +
				`data: {"type":"message_stop"}` + "\n\n"
			server := anthropicSSEServer(t, anthropicMessageStart+anthropicTextDelta+stop, false)
			defer server.Close()

			provider := newTruncationTestProvider(server.URL)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			stream, bifrostErr := provider.ChatCompletionStream(ctx, truncationPassthroughPostHook, nil,
				schemas.Key{Value: *schemas.NewSecretVar("test-key")}, truncationChatRequest())
			require.Nil(t, bifrostErr)

			chunks := collectTruncationChunks(t, stream)
			require.NotEmpty(t, chunks)
			final := chunks[len(chunks)-1].BifrostChatResponse
			require.NotNil(t, final)
			require.Len(t, final.Choices, 1)
			choice := final.Choices[0]
			assert.Equal(t, tt.wantSeq, choice.StopSequence)
			if tt.wantDetails {
				require.NotNil(t, choice.StopDetails)
				assert.Equal(t, "cyber", *choice.StopDetails.Category)
			} else {
				assert.Nil(t, choice.StopDetails)
			}
		})
	}
}

// A chat terminal chunk rendered as an Anthropic message_delta must report stop_sequence and
// stop_details instead of a bare end_turn.
func TestStopSequence_ChatStreamEgress(t *testing.T) {
	t.Parallel()

	out := ToAnthropicChatStreamResponse(&schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{
			FinishReason:             schemas.Ptr(string(schemas.BifrostFinishReasonStop)),
			StopSequence:             schemas.Ptr("5"),
			StopDetails:              &schemas.ResponsesStopDetails{Type: "refusal", Category: schemas.Ptr("cyber")},
			ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{}},
		}},
	})
	data := out[strings.Index(out, "{"):]
	assert.Equal(t, "message_delta", gjson.Get(data, "type").String(), out)
	assert.Equal(t, "stop_sequence", gjson.Get(data, "delta.stop_reason").String(), out)
	assert.Equal(t, "5", gjson.Get(data, "delta.stop_sequence").String(), out)
	assert.Equal(t, "cyber", gjson.Get(data, "delta.stop_details.category").String(), out)
}

// Anthropic takes images in a tool_result; audio a tool returned becomes a placeholder beside them.
func TestToAnthropicChatRequest_ToolResultKeepsImagesNamesOtherMedia(t *testing.T) {
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("plot it")}},
			{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_1")}, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("chart below")},
		{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,iVBORw0KGgo="}},
		{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "SUQz", Format: schemas.Ptr("mp3")}},
	}}},
		},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var nested []AnthropicContentBlock
	for _, msg := range result.Messages {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == AnthropicContentBlockTypeToolResult && block.Content != nil {
				nested = block.Content.ContentBlocks
			}
		}
	}
	if len(nested) != 3 || nested[1].Type != AnthropicContentBlockTypeImage || nested[2].Text == nil || !strings.Contains(*nested[2].Text, "[audio/mp3") {
		t.Fatalf("expected text, image, audio placeholder; got %+v", nested)
	}
}

// A cache marker on a tool result that also carried media Anthropic cannot take still reaches the tool_result.
func TestToAnthropicChatRequest_ToolResultCacheControlSurvivesMediaPlaceholder(t *testing.T) {
	marker := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("play it")}},
			{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_1")}, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("clip below"), CacheControl: marker},
				{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "SUQz", Format: schemas.Ptr("mp3")}},
			}}},
		},
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var toolResult *AnthropicContentBlock
	for _, msg := range result.Messages {
		for i, block := range msg.Content.ContentBlocks {
			if block.Type == AnthropicContentBlockTypeToolResult {
				toolResult = &msg.Content.ContentBlocks[i]
			}
		}
	}
	if toolResult == nil || toolResult.CacheControl == nil {
		t.Fatalf("expected cache_control on the tool_result; got %+v", toolResult)
	}
}

// TestToAnthropicChatRequest_PromptCacheBreakpointBecomesCacheControl is the Chat
// Completions twin of the Responses breakpoint translation test.
func TestToAnthropicChatRequest_PromptCacheBreakpointBecomesCacheControl(t *testing.T) {
	body := `[
		{"role":"user","content":[{"type":"text","text":"stable prefix","prompt_cache_breakpoint":{"mode":"explicit"}}]},
		{"role":"assistant","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"text","text":"18C","prompt_cache_breakpoint":{"mode":"explicit"}}]}
	]`
	var input []schemas.ChatMessage
	require.NoError(t, sonic.Unmarshal([]byte(body), &input))

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input:    input,
	})
	require.NoError(t, err)

	require.NotEmpty(t, result.Messages)
	first := result.Messages[0].Content.ContentBlocks
	require.Len(t, first, 1)
	require.NotNil(t, first[0].CacheControl, "user breakpoint must become cache_control")
	assert.Equal(t, schemas.CacheControlTypeEphemeral, first[0].CacheControl.Type)

	var toolResult *AnthropicContentBlock
	for i := range result.Messages {
		for j := range result.Messages[i].Content.ContentBlocks {
			if result.Messages[i].Content.ContentBlocks[j].Type == AnthropicContentBlockTypeToolResult {
				toolResult = &result.Messages[i].Content.ContentBlocks[j]
			}
		}
	}
	require.NotNil(t, toolResult)
	require.NotNil(t, toolResult.CacheControl, "tool message breakpoint must become tool_result.cache_control")
	require.NotNil(t, toolResult.Content)
	for _, nested := range toolResult.Content.ContentBlocks {
		assert.Nil(t, nested.CacheControl, "Anthropic rejects cache_control inside tool_result.content")
	}

	assert.Nil(t, input[0].Content.ContentBlocks[0].CacheControl, "the caller's input was mutated")
}

// openAICompatibleMessageLevelCacheControl is a turn as the AI SDK openai-compatible
// provider sends it: cache_control on the message objects, string content, and
// content "" on the tool-call-only assistant turn.
const openAICompatibleMessageLevelCacheControl = `[
  {"role":"system","content":"You are a coding agent.","cache_control":{"type":"ephemeral"}},
  {"role":"user","content":"Create notes.txt"},
  {"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"write","arguments":"{\"path\":\"notes.txt\"}"}}],"cache_control":{"type":"ephemeral"}},
  {"role":"tool","tool_call_id":"call_1","content":"Wrote notes.txt","cache_control":{"type":"ephemeral"}}
]`

func TestToAnthropicChatRequest_MessageLevelCacheControl(t *testing.T) {
	var input []schemas.ChatMessage
	require.NoError(t, schemas.Unmarshal([]byte(openAICompatibleMessageLevelCacheControl), &input))

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "my-anthropic-model",
		Input:    input,
	})
	require.NoError(t, err)

	require.NotNil(t, result.System)
	require.NotEmpty(t, result.System.ContentBlocks)
	assert.NotNil(t, result.System.ContentBlocks[len(result.System.ContentBlocks)-1].CacheControl,
		"system breakpoint must reach Anthropic")

	body, err := sonic.Marshal(result)
	require.NoError(t, err)
	assert.Equal(t, 3, strings.Count(string(body), `"cache_control"`),
		"system, tool_use and tool result breakpoints must all reach Anthropic: %s", body)

	var toolUse *AnthropicContentBlock
	for i := range result.Messages {
		for j := range result.Messages[i].Content.ContentBlocks {
			if result.Messages[i].Content.ContentBlocks[j].Type == AnthropicContentBlockTypeToolUse {
				toolUse = &result.Messages[i].Content.ContentBlocks[j]
			}
		}
	}
	require.NotNil(t, toolUse)
	assert.NotNil(t, toolUse.CacheControl, "the assistant's content \"\" must not swallow its marker")
}

// A tool result carries one breakpoint on Anthropic, hoisted onto the tool_result
// block, which ends where the last nested block ends. When nested blocks carry more
// than one marker, the last one is the one that describes that position, including a
// message-level marker that decoding placed on the last block.
func TestToAnthropicChatRequest_ToolResultHoistsLastCacheControl(t *testing.T) {
	var input []schemas.ChatMessage
	require.NoError(t, schemas.Unmarshal([]byte(`[
	  {"role":"user","content":"Create notes.txt"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b"}],"cache_control":{"type":"ephemeral","ttl":"1h"}}
	]`), &input))

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "my-anthropic-model",
		Input:    input,
	})
	require.NoError(t, err)

	var toolResult *AnthropicContentBlock
	for i := range result.Messages {
		for j := range result.Messages[i].Content.ContentBlocks {
			if result.Messages[i].Content.ContentBlocks[j].Type == AnthropicContentBlockTypeToolResult {
				toolResult = &result.Messages[i].Content.ContentBlocks[j]
			}
		}
	}
	require.NotNil(t, toolResult)
	require.NotNil(t, toolResult.CacheControl)
	require.NotNil(t, toolResult.CacheControl.TTL, "the last marker, with its 1h ttl, must be the one hoisted")
	assert.Equal(t, "1h", *toolResult.CacheControl.TTL)
	for _, nested := range toolResult.Content.ContentBlocks {
		assert.Nil(t, nested.CacheControl, "Anthropic rejects cache_control inside tool_result.content")
	}
}

// invalidToolArgumentCases are function.arguments strings a client can replay
// in an OpenAI-shaped history. OpenAI documents that the model "does not always
// generate valid JSON", and a max_tokens cutoff leaves arguments truncated, so
// these show up in real traffic. Anthropic needs tool_use.input to be an object.
var invalidToolArgumentCases = map[string]string{
	"concatenated objects": `{"query": "morning brief"}{"pattern": "brief|morning"}`,
	"truncated at cutoff":  `{"query": "mor`,
	"plain text":           `not json`,
}

// toolUseInputsFromBody returns the raw input of every tool_use block in an
// Anthropic request body, in order.
func toolUseInputsFromBody(t *testing.T, body []byte) []string {
	t.Helper()
	var parsed struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &parsed))
	var inputs []string
	for _, msg := range parsed.Messages {
		var blocks []struct {
			Type  string          `json:"type"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue // string content
		}
		for _, block := range blocks {
			if block.Type == string(AnthropicContentBlockTypeToolUse) {
				inputs = append(inputs, string(block.Input))
			}
		}
	}
	return inputs
}

// Invalid function.arguments in a replayed assistant turn used to reach the
// request marshal as raw bytes and fail it with a 500 ("failed to marshal request
// body to JSON") before any provider call. They replay as {} instead: Anthropic
// does not check history tool_use inputs against the tool schema, so the turn
// succeeds and the model re-calls the tool after the error tool_result.
func TestBuildAnthropicChatRequestBody_InvalidToolArgumentsReplayAsEmptyObject(t *testing.T) {
	cases := map[string]struct{ arguments, wantInput string }{
		"empty":            {``, `{}`},
		"valid keeps keys": {`{"z": 1, "a": {"b": true}}`, `{"z":1,"a":{"b":true}}`},
	}
	for name, arguments := range invalidToolArgumentCases {
		cases[name] = struct{ arguments, wantInput string }{arguments, `{}`}
	}

	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Bedrock} {
		for name, tc := range cases {
			t.Run(string(provider)+"/"+name, func(t *testing.T) {
				req := &schemas.BifrostChatRequest{
					Provider: provider,
					Model:    "claude-sonnet-4-6",
					Input: []schemas.ChatMessage{
						{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("find my notes")}},
						{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{{
								ID:   schemas.Ptr("toolu_test_1"),
								Type: schemas.Ptr(string(schemas.ChatToolTypeFunction)),
								Function: schemas.ChatAssistantMessageToolCallFunction{
									Name:      schemas.Ptr("memory_search"),
									Arguments: tc.arguments,
								},
							}},
						}},
						{
							Role:            schemas.ChatMessageRoleTool,
							ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("toolu_test_1")},
							Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Error: arguments were not valid JSON, tool not called.")},
						},
					},
					Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(1024)},
				}
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				body, bifrostErr := BuildAnthropicChatRequestBody(ctx, req, AnthropicRequestBuildConfig{Provider: provider, Model: req.Model})
				require.Nil(t, bifrostErr, "build failed: %+v", bifrostErr)
				assert.Equal(t, []string{tc.wantInput}, toolUseInputsFromBody(t, body))
			})
		}
	}
}

// TestToAnthropicChatRequest_PreservesExplicitEmptyRequired checks that an explicit
// required: [] survives the chat route, which deep-copies the tool schema before
// normalizing it.
func TestToAnthropicChatRequest_PreservesExplicitEmptyRequired(t *testing.T) {
	var params schemas.ToolFunctionParameters
	require.NoError(t, schemas.Unmarshal([]byte(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`), &params))

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-20250514",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Take a screenshot.")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "take_screenshot", Parameters: &params, Strict: schemas.Ptr(true)},
			}},
		},
	})
	require.NoError(t, err)
	require.Len(t, result.Tools, 1)

	out, err := schemas.MarshalSorted(result.Tools[0].InputSchema)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"required":[]`)
}

// TestBuildAnthropicChatRequestBody_ForceFixedBudgetThinkingOverride_VertexAzure
// covers the Vertex and Azure paths for the per-alias ForceFixedBudgetThinking
// override. Both build their Anthropic body through BuildAnthropicChatRequestBody,
// so the override must survive that builder for each provider.
func TestBuildAnthropicChatRequestBody_ForceFixedBudgetThinkingOverride_VertexAzure(t *testing.T) {
	const wireModelID = "a1b2c3d4e5f6"

	for _, provider := range []schemas.ModelProvider{schemas.Vertex, schemas.Azure} {
		for _, force := range []*bool{nil, schemas.Ptr(true)} {
			name := string(provider) + "_NoOverride"
			if force != nil {
				name = string(provider) + "_OverrideTrue"
			}
			t.Run(name, func(t *testing.T) {
				bifrostReq := &schemas.BifrostChatRequest{
					Provider: provider,
					Model:    wireModelID,
					Input: []schemas.ChatMessage{
						{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("think")}},
					},
					Params: &schemas.ChatParameters{
						MaxCompletionTokens: schemas.Ptr(8192),
						Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr("high")},
					},
				}

				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				defer cancel()
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
					Key: "best-claude",
					Config: &schemas.AliasConfig{
						ModelID:                  wireModelID,
						ModelName:                schemas.Ptr("claude-sonnet-4-6"),
						ForceFixedBudgetThinking: force,
					},
				})

				body, bifrostErr := BuildAnthropicChatRequestBody(ctx, bifrostReq, AnthropicRequestBuildConfig{
					Provider: provider,
					Model:    wireModelID,
				})
				require.Nil(t, bifrostErr)

				var parsed struct {
					Thinking struct {
						Type         string `json:"type"`
						BudgetTokens *int   `json:"budget_tokens"`
					} `json:"thinking"`
				}
				require.NoError(t, json.Unmarshal(body, &parsed))
				if force != nil && *force {
					assert.Equal(t, "enabled", parsed.Thinking.Type)
					assert.NotNil(t, parsed.Thinking.BudgetTokens, "expected budget_tokens with the override on")
				} else {
					assert.Equal(t, "adaptive", parsed.Thinking.Type)
					assert.Nil(t, parsed.Thinking.BudgetTokens)
				}
			})
		}
	}
}
