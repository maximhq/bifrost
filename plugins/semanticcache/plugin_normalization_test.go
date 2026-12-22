package semanticcache

import (
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestTextNormalizationDirectCache tests that text normalization works correctly
// for direct cache (hash-based) matching across all input types
func TestTextNormalizationDirectCache(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	t.Run("ChatCompletion", func(t *testing.T) {
		testChatCompletionNormalization(t, setup)
	})

	t.Run("Speech", func(t *testing.T) {
		testSpeechNormalization(t, setup)
	})
}

func testChatCompletionNormalization(t *testing.T, setup *TestSetup) {
	ctx := CreateContextWithCacheKey(t, "test-chat-normalization")

	// Test cases with different case and whitespace variations
	testCases := []struct {
		name      string
		userMsg   string
		systemMsg string
	}{
		{
			name:      "Original",
			userMsg:   "Explain quantum physics",
			systemMsg: "You are a helpful science teacher",
		},
		{
			name:      "Lowercase",
			userMsg:   "explain quantum physics",
			systemMsg: "you are a helpful science teacher",
		},
		{
			name:      "Uppercase",
			userMsg:   "EXPLAIN QUANTUM PHYSICS",
			systemMsg: "YOU ARE A HELPFUL SCIENCE TEACHER",
		},
		{
			name:      "Mixed Case",
			userMsg:   "ExPlAiN QuAnTuM PhYsIcS",
			systemMsg: "YoU aRe A hElPfUl ScIeNcE tEaChEr",
		},
		{
			name:      "With Whitespace",
			userMsg:   "  Explain quantum physics  ",
			systemMsg: "  You are a helpful science teacher  ",
		},
		{
			name:      "Extra Whitespace",
			userMsg:   "    Explain quantum physics    ",
			systemMsg: "    You are a helpful science teacher    ",
		},
	}

	// Create chat completion requests for all test cases
	requests := make([]*schemas.BifrostChatRequest, len(testCases))
	for i, tc := range testCases {
		requests[i] = &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleSystem,
					Content: &schemas.ChatMessageContent{
						ContentStr: &tc.systemMsg,
					},
				},
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: &tc.userMsg,
					},
				},
			},
			Params: &schemas.ChatParameters{
				Temperature:         PtrFloat64(0.5),
				MaxCompletionTokens: PtrInt(50),
			},
		}
	}

	// Make first request (should miss cache and be stored)
	t.Logf("Making first request with user: '%s', system: '%s'", testCases[0].userMsg, testCases[0].systemMsg)
	response1, err1 := setup.Client.ChatCompletionRequest(ctx, requests[0])
	if err1 != nil {
		if isTransientUpstreamError(err1) {
			t.Skipf("transient upstream error, skipping test: %v", err1)
		}
		t.Fatalf("upstream request failed: %v", err1)
	}

	if response1 == nil || len(response1.Choices) == 0 {
		t.Fatal("First response is invalid")
	}

	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})
	WaitForCache(setup.Plugin)

	// Test all other variations should hit cache due to normalization
	for i := 1; i < len(testCases); i++ {
		tc := testCases[i]
		t.Logf("Testing variation '%s' with user: '%s', system: '%s'", tc.name, tc.userMsg, tc.systemMsg)

		response, err := setup.Client.ChatCompletionRequest(ctx, requests[i])
		if err != nil {
			t.Fatalf("Request for case '%s' failed: %v", tc.name, err)
		}

		if response == nil || len(response.Choices) == 0 {
			t.Fatalf("Response for case '%s' is invalid", tc.name)
		}

		// Should be cache hit due to normalization
		AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response}, "direct")
		t.Logf("✓ Cache hit for '%s' variation", tc.name)
	}
}

func testSpeechNormalization(t *testing.T, setup *TestSetup) {
	ctx := CreateContextWithCacheKey(t, "test-speech-normalization")

	// Test cases with different case and whitespace variations for speech input
	testCases := []struct {
		name  string
		input string
	}{
		{"Original", "Hello, this is a test speech synthesis"},
		{"Lowercase", "hello, this is a test speech synthesis"},
		{"Uppercase", "HELLO, THIS IS A TEST SPEECH SYNTHESIS"},
		{"Mixed Case", "HeLLo, ThIs Is A tEsT sPeEcH sYnThEsIs"},
		{"Leading Whitespace", "  Hello, this is a test speech synthesis"},
		{"Trailing Whitespace", "Hello, this is a test speech synthesis  "},
		{"Both Whitespace", "  Hello, this is a test speech synthesis  "},
		{"Extra Spaces", "   Hello, this is a test speech synthesis   "},
	}

	// Create speech requests for all test cases
	requests := make([]*schemas.BifrostSpeechRequest, len(testCases))
	for i, tc := range testCases {
		requests[i] = CreateSpeechRequest(tc.input, "alloy")
	}

	// Make first request (should miss cache and be stored)
	t.Logf("Making first speech request with: '%s'", testCases[0].input)
	response1, err1 := setup.Client.SpeechRequest(ctx, requests[0])
	if err1 != nil {
		if isTransientUpstreamError(err1) {
			t.Skipf("transient upstream error, skipping test: %v", err1)
		}
		t.Fatalf("upstream request failed: %v", err1)
	}

	if response1 == nil {
		t.Fatal("First response is invalid")
	}

	AssertNoCacheHit(t, &schemas.BifrostResponse{SpeechResponse: response1})
	WaitForCache(setup.Plugin)

	// Test all other variations should hit cache due to normalization
	for i := 1; i < len(testCases); i++ {
		tc := testCases[i]
		t.Logf("Testing variation '%s' with input: '%s'", tc.name, tc.input)

		response, err := setup.Client.SpeechRequest(ctx, requests[i])
		if err != nil {
			t.Fatalf("Request for case '%s' failed: %v", tc.name, err)
		}

		if response == nil {
			t.Fatalf("Response for case '%s' is invalid", tc.name)
		}

		// Should be cache hit due to normalization
		AssertCacheHit(t, &schemas.BifrostResponse{SpeechResponse: response}, "direct")
		t.Logf("✓ Cache hit for '%s' variation", tc.name)
	}
}

// TestChatCompletionContentBlocksNormalization tests normalization for content blocks
func TestChatCompletionContentBlocksNormalization(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	ctx := CreateContextWithCacheKey(t, "test-content-blocks-normalization")

	// Test cases with content blocks having different text normalization
	testCases := []struct {
		name       string
		textBlocks []string
	}{
		{
			name:       "Original",
			textBlocks: []string{"Hello World", "How are you today?"},
		},
		{
			name:       "Lowercase",
			textBlocks: []string{"hello world", "how are you today?"},
		},
		{
			name:       "With Whitespace",
			textBlocks: []string{"  Hello World  ", "  How are you today?  "},
		},
		{
			name:       "Mixed Case",
			textBlocks: []string{"HeLLo WoRLd", "HoW aRe YoU tOdAy?"},
		},
	}

	// Create chat completion requests with content blocks
	requests := make([]*schemas.BifrostChatRequest, len(testCases))
	for i, tc := range testCases {
		// Create content blocks
		contentBlocks := make([]schemas.ChatContentBlock, len(tc.textBlocks))
		for j, text := range tc.textBlocks {
			contentBlocks[j] = schemas.ChatContentBlock{
				Type: schemas.ChatContentBlockTypeText,
				Text: &text,
			}
		}

		requests[i] = &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentBlocks: contentBlocks,
					},
				},
			},
			Params: &schemas.ChatParameters{
				Temperature:         PtrFloat64(0.5),
				MaxCompletionTokens: PtrInt(50),
			},
		}
	}

	// Make first request (should miss cache and be stored)
	t.Logf("Making first request with content blocks: %v", testCases[0].textBlocks)
	response1, err1 := setup.Client.ChatCompletionRequest(ctx, requests[0])
	if err1 != nil {
		if isTransientUpstreamError(err1) {
			t.Skipf("transient upstream error, skipping test: %v", err1)
		}
		t.Fatalf("upstream request failed: %v", err1)
	}

	if response1 == nil || len(response1.Choices) == 0 {
		t.Fatal("First response is invalid")
	}

	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})
	WaitForCache(setup.Plugin)

	// Test all other variations should hit cache due to normalization
	for i := 1; i < len(testCases); i++ {
		tc := testCases[i]
		t.Logf("Testing variation '%s' with content blocks: %v", tc.name, tc.textBlocks)

		response, err := setup.Client.ChatCompletionRequest(ctx, requests[i])
		if err != nil {
			t.Fatalf("Request for case '%s' failed: %v", tc.name, err)
		}

		if response == nil || len(response.Choices) == 0 {
			t.Fatalf("Response for case '%s' is invalid", tc.name)
		}

		// Should be cache hit due to normalization
		AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response}, "direct")
		t.Logf("✓ Cache hit for '%s' variation", tc.name)
	}
}

// TestNormalizationWithSemanticCache tests that normalization works with semantic cache as well
func TestNormalizationWithSemanticCache(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	ctx := CreateContextWithCacheKey(t, "test-normalization-semantic")

	// Make first request with original text
	originalRequest := CreateBasicChatRequest("What is Machine Learning?", 0.5, 50)
	t.Log("Making first request with original text...")
	response1, err1 := setup.Client.ChatCompletionRequest(ctx, originalRequest)
	if err1 != nil {
		if isTransientUpstreamError(err1) {
			t.Skipf("transient upstream error, skipping test: %v", err1)
		}
		t.Fatalf("upstream request failed: %v", err1)
	}

	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})
	WaitForCache(setup.Plugin)

	// Test semantic match with different case (should hit semantic cache after normalization)
	normalizedRequest := CreateBasicChatRequest("what is machine learning?", 0.5, 50)
	t.Log("Making semantic request with normalized case...")
	response2, err2 := setup.Client.ChatCompletionRequest(ctx, normalizedRequest)
	if err2 != nil {
		if err2.Error != nil {
			t.Fatalf("Second request failed: %v", err2.Error.Message)
		} else {
			t.Fatalf("Second request failed: %v", err2)
		}
	}

	// This should be a direct cache hit since the normalized text is identical
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, "direct")
	t.Log("✓ Direct cache hit with normalized text")

	// Test with semantically similar but different text
	semanticRequest := CreateBasicChatRequest("can you explain machine learning concepts?", 0.5, 50)
	t.Log("Making semantically similar request...")
	response3, err3 := setup.Client.ChatCompletionRequest(ctx, semanticRequest)
	if err3 != nil {
		t.Fatalf("Third request failed: %v", err3)
	}

	// This should be a semantic cache hit
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response3}, "semantic")
	t.Log("✓ Semantic cache hit with similar content")
}

// Helper functions for pointer creation
func PtrFloat64(f float64) *float64 {
	return &f
}

func PtrInt(i int) *int {
	return &i
}

// responsesInputHash returns the direct-cache request hash of a Responses request with the given input.
func responsesInputHash(t *testing.T, input ...schemas.ResponsesMessage) string {
	t.Helper()
	plugin := &Plugin{config: &Config{}}
	hash, err := plugin.generateRequestHash(&schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input:    input,
		},
	}, nil)
	if err != nil {
		t.Fatalf("generateRequestHash: %v", err)
	}
	return hash
}

// TestResponsesRequestHashIgnoresItemIDs verifies that the item IDs inbound converters
// mint per request for assistant history do not change the request hash, while a
// different call_id or content still does.
func TestResponsesRequestHashIgnoresItemIDs(t *testing.T) {
	t.Parallel()

	history := func(msgID, fcID, callID, text string) []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{
			{Role: bifrost.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: bifrost.Ptr("go")}},
			{
				ID:   bifrost.Ptr(msgID),
				Type: bifrost.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: bifrost.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: bifrost.Ptr(text)},
				}},
			},
			{
				ID:   bifrost.Ptr(fcID),
				Type: bifrost.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    bifrost.Ptr(callID),
					Name:      bifrost.Ptr("run_query"),
					Arguments: bifrost.Ptr(`{"q":"x"}`),
				},
			},
		}
	}

	base := responsesInputHash(t, history("msg_1", "fc_1", "toolu_1", "hi")...)
	if got := responsesInputHash(t, history("msg_2", "fc_2", "toolu_1", "hi")...); got != base {
		t.Errorf("hash changed with only item IDs differing: %s vs %s", base, got)
	}
	if got := responsesInputHash(t, history("msg_1", "fc_1", "toolu_2", "hi")...); got == base {
		t.Error("hash must change when call_id differs")
	}
	if got := responsesInputHash(t, history("msg_1", "fc_1", "toolu_1", "bye")...); got == base {
		t.Error("hash must change when content differs")
	}
}

// TestResponsesRequestHashItemIdentity verifies, per item shape, that the ID is hashed
// only when the item carries nothing else to tell it apart.
func TestResponsesRequestHashItemIdentity(t *testing.T) {
	t.Parallel()

	byID := func(id string, itemType *schemas.ResponsesMessageType) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: bifrost.Ptr(id), Type: itemType}
	}
	text := func(id, content string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: bifrost.Ptr(id), Content: &schemas.ResponsesMessageContent{ContentStr: bifrost.Ptr(content)}}
	}
	reasoning := func(id string, encrypted *string, summary ...schemas.ResponsesReasoningSummary) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:                 bifrost.Ptr(id),
			Type:               bifrost.Ptr(schemas.ResponsesMessageTypeReasoning),
			Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{}},
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary, EncryptedContent: encrypted},
		}
	}
	summary := func(content string) schemas.ResponsesReasoningSummary {
		return schemas.ResponsesReasoningSummary{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: content}
	}
	code := func(id, source string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:   bifrost.Ptr(id),
			Type: bifrost.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{Code: bifrost.Ptr(source)},
			},
		}
	}
	recovered := func(id string) schemas.ResponsesMessage {
		msg := text(id, "x")
		msg.RecoveredID = true
		return msg
	}
	reference := bifrost.Ptr(schemas.ResponsesMessageTypeItemReference)
	image := bifrost.Ptr(schemas.ResponsesMessageTypeImageGenerationCall)

	tests := []struct {
		name     string
		a, b     schemas.ResponsesMessage
		wantSame bool
	}{
		{"item_reference with another ID", byID("id_1", reference), byID("id_2", reference), false},
		{"untyped reference with another ID", byID("id_1", nil), byID("id_2", nil), false},
		{"image_generation_call with another ID", byID("id_1", image), byID("id_2", image), false},
		{"empty reasoning with another ID", reasoning("id_1", nil), reasoning("id_2", nil), false},
		{"text with another ID", text("id_1", "x"), text("id_2", "x"), true},
		{"text with other content", text("id_1", "x"), text("id_1", "y"), false},
		{"recovered ID with the same content", recovered("id_1"), recovered("id_2"), false},
		{"encrypted reasoning with another ID", reasoning("id_1", bifrost.Ptr("x")), reasoning("id_2", bifrost.Ptr("x")), true},
		{"encrypted reasoning with other content", reasoning("id_1", bifrost.Ptr("x")), reasoning("id_1", bifrost.Ptr("y")), false},
		{"reasoning summary with another ID", reasoning("id_1", nil, summary("x")), reasoning("id_2", nil, summary("x")), false},
		{"reasoning summary with other content", reasoning("id_1", nil, summary("x")), reasoning("id_1", nil, summary("y")), false},
		{"code_interpreter_call with another ID", code("id_1", "x"), code("id_2", "x"), true},
		{"code_interpreter_call with other code", code("id_1", "x"), code("id_1", "y"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if same := responsesInputHash(t, tc.a) == responsesInputHash(t, tc.b); same != tc.wantSame {
				t.Errorf("same hash = %v, want %v", same, tc.wantSame)
			}
		})
	}
}
