package utils

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestChatVideoURLSupported(t *testing.T) {
	for _, provider := range []schemas.ModelProvider{schemas.OpenRouter, schemas.VLLM, schemas.SGL} {
		if !ChatVideoURLSupported(provider) {
			t.Errorf("%s accepts video_url and must keep it", provider)
		}
	}
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure, schemas.Anthropic, schemas.Bedrock, schemas.Gemini, schemas.Groq} {
		if ChatVideoURLSupported(provider) {
			t.Errorf("%s does not accept video_url", provider)
		}
	}
}

func TestReplaceChatVideoURLs(t *testing.T) {
	text := "what happens in this clip?"
	marker := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	input := []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("be brief")}},
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: &text},
			{Type: schemas.ChatContentBlockTypeVideo, VideoURLStruct: &schemas.ChatInputVideo{URL: "data:video/mp4;base64,AAAA"}, CacheControl: marker},
		}}},
	}

	if !ChatHasVideoURL(input) || ChatHasVideoURL(input[:1]) {
		t.Fatal("ChatHasVideoURL must find the video part and only it")
	}

	out, replaced := ReplaceChatVideoURLs(input)
	if !replaced {
		t.Fatal("a video_url part must be replaced")
	}
	got := out[1].Content.ContentBlocks[1]
	if got.Type != schemas.ChatContentBlockTypeText || got.Text == nil || *got.Text != schemas.UnsupportedVideoPlaceholder {
		t.Fatalf("want the placeholder text block, got %+v", got)
	}
	if got.VideoURLStruct != nil {
		t.Fatal("the video payload must not survive the replacement")
	}
	if got.CacheControl != marker {
		t.Fatal("a cache marker on the video must stay on its placeholder")
	}
	if out[0].Content != input[0].Content {
		t.Fatal("a message without video must not be copied")
	}
	if input[1].Content.ContentBlocks[1].Type != schemas.ChatContentBlockTypeVideo {
		t.Fatal("the caller's input must not be mutated")
	}

	same, replaced := ReplaceChatVideoURLs(out)
	if replaced || &same[0] != &out[0] {
		t.Fatal("input without video must be returned as is")
	}
}
