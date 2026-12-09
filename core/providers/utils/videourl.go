package utils

import (
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
)

// ChatVideoURLSupported reports whether this attempt's chat wire accepts video_url
// content parts. video_url is not in OpenAI's Chat Completions spec; it is the
// extension vLLM, SGLang and OpenRouter accept, so only those carry it.
func ChatVideoURLSupported(provider schemas.ModelProvider) bool {
	switch provider {
	case schemas.OpenRouter, schemas.VLLM, schemas.SGL:
		return true
	}
	return false
}

// ReplaceChatVideoURLs returns input with every video_url part swapped for a text
// placeholder, copying only the messages that carry one. A video earlier in the
// history then no longer fails a request routed to a provider without video input.
func ReplaceChatVideoURLs(input []schemas.ChatMessage) ([]schemas.ChatMessage, bool) {
	var out []schemas.ChatMessage
	for i := range input {
		content := input[i].Content
		if content == nil || !slices.ContainsFunc(content.ContentBlocks, isChatVideoBlock) {
			continue
		}
		if out == nil {
			out = slices.Clone(input)
		}
		blocks := make([]schemas.ChatContentBlock, len(content.ContentBlocks))
		for j, block := range content.ContentBlocks {
			blocks[j] = schemas.VideoBlockAsText(block)
		}
		contentCopy := *content
		contentCopy.ContentBlocks = blocks
		out[i].Content = &contentCopy
	}
	if out == nil {
		return input, false
	}
	return out, true
}

// ChatHasVideoURL reports whether any message in input carries a video_url part.
func ChatHasVideoURL(input []schemas.ChatMessage) bool {
	for i := range input {
		if content := input[i].Content; content != nil && slices.ContainsFunc(content.ContentBlocks, isChatVideoBlock) {
			return true
		}
	}
	return false
}

func isChatVideoBlock(block schemas.ChatContentBlock) bool {
	return block.Type == schemas.ChatContentBlockTypeVideo
}
