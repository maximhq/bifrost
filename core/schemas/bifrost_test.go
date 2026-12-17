package schemas

import (
	"context"
	"sync"
	"testing"
)

// Core repopulates the extra fields after RunPostLLMHooks while plugins (governance billing,
// logging, telemetry) still read the response from goroutines their post-hooks started. With
// the values unchanged, that second pass must not write, or -race reports it.
func TestPopulateExtraFieldsLeavesUnchangedFieldsUnwritten(t *testing.T) {
	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	resp.PopulateExtraFields(ChatCompletionRequest, OpenAI, "gpt-6", "gpt-6")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			ef := resp.ChatResponse.ExtraFields
			_ = ef.RequestType
			_ = ef.Provider
			_ = ef.OriginalModelRequested
			_ = ef.ResolvedModelUsed
		}
	}()
	for range 100 {
		resp.PopulateExtraFields(ChatCompletionRequest, OpenAI, "gpt-6", "gpt-6")
	}
	wg.Wait()
}

func TestPopulateExtraFieldsOverwritesChangedFields(t *testing.T) {
	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	resp.ChatResponse.ExtraFields.RequestType = TextCompletionRequest
	resp.ChatResponse.ExtraFields.Provider = Anthropic
	resp.ChatResponse.ExtraFields.OriginalModelRequested = "stale"
	resp.ChatResponse.ExtraFields.ResolvedModelUsed = "stale-resolved"

	resp.PopulateExtraFields(ChatCompletionRequest, OpenAI, "gpt-6", "")

	ef := resp.ChatResponse.ExtraFields
	if ef.RequestType != ChatCompletionRequest || ef.Provider != OpenAI || ef.OriginalModelRequested != "gpt-6" || ef.ResolvedModelUsed != "gpt-6" {
		t.Fatalf("changed fields not written: %+v", ef)
	}
}

// BenchmarkPopulateExtraFieldsUnchanged measures the post-hook repopulation, where the values
// already match the pre-hook pass.
func BenchmarkPopulateExtraFieldsUnchanged(b *testing.B) {
	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	resp.PopulateExtraFields(ChatCompletionRequest, OpenAI, "gpt-6", "gpt-6")
	b.ReportAllocs()
	for b.Loop() {
		resp.PopulateExtraFields(ChatCompletionRequest, OpenAI, "gpt-6", "gpt-6")
	}
}

// TestPopulateDroppedUnsupportedTools pins that the drop a request builder recorded on
// ctx reaches the response's extra_fields, and that a provider's own list wins (#11447).
func TestPopulateDroppedUnsupportedTools(t *testing.T) {
	t.Run("copies the context list onto an empty field", func(t *testing.T) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		ctx.SetValue(BifrostContextKeyDroppedUnsupportedTools, []string{"web_fetch_20250910"})
		resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
		resp.PopulateDroppedUnsupportedTools(ctx)
		if got := resp.ChatResponse.ExtraFields.DroppedUnsupportedTools; len(got) != 1 || got[0] != "web_fetch_20250910" {
			t.Fatalf("dropped_unsupported_tools = %v, want [web_fetch_20250910]", got)
		}
	})
	t.Run("keeps a list the provider already set", func(t *testing.T) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		ctx.SetValue(BifrostContextKeyDroppedUnsupportedTools, []string{"from-ctx"})
		resp := &BifrostResponse{ResponsesResponse: &BifrostResponsesResponse{}}
		resp.ResponsesResponse.ExtraFields.DroppedUnsupportedTools = []string{"from-provider"}
		resp.PopulateDroppedUnsupportedTools(ctx)
		if got := resp.ResponsesResponse.ExtraFields.DroppedUnsupportedTools; len(got) != 1 || got[0] != "from-provider" {
			t.Fatalf("dropped_unsupported_tools = %v, want [from-provider]", got)
		}
	})
	t.Run("no list, nil response and nil ctx are no-ops", func(t *testing.T) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
		resp.PopulateDroppedUnsupportedTools(ctx)
		if got := resp.ChatResponse.ExtraFields.DroppedUnsupportedTools; got != nil {
			t.Fatalf("dropped_unsupported_tools = %v, want nil", got)
		}
		var nilResp *BifrostResponse
		nilResp.PopulateDroppedUnsupportedTools(ctx)
		resp.PopulateDroppedUnsupportedTools(nil)
	})
}
