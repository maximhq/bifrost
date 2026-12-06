package schemas

import (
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

func TestPopulateRoutingInfoLeavesUnchangedFieldsUnwritten(t *testing.T) {
	primaryProvider := OpenAI
	primaryModel := "gpt-6"
	aliasName := "GPT 6"
	aliasFamily := ModelFamilyAnthropic
	serverFallback := "gpt-6-mini"

	makeRoutingInfo := func(includeServerFallback bool) RoutingInfo {
		ri := RoutingInfo{
			Provider:          Anthropic,
			Model:             "fallback-alias",
			Key:               "key-1",
			IsFallback:        true,
			PrimaryProvider:   &primaryProvider,
			PrimaryModel:      &primaryModel,
			RequestedProvider: OpenAI,
			RequestedModel:    "gpt-6",
			ResolvedKeyAlias: &ResolvedKeyAlias{
				ModelID:     "claude-sonnet-4",
				ModelName:   Ptr(aliasName),
				ModelFamily: Ptr(aliasFamily),
			},
		}
		if includeServerFallback {
			ri.ServerSideFallbackModel = Ptr(serverFallback)
		}
		return ri
	}

	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	resp.PopulateRoutingInfo(makeRoutingInfo(true))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			ef := resp.ChatResponse.ExtraFields
			_ = ef.RoutingInfo
			_ = ef.Provider
			_ = ef.OriginalModelRequested
			_ = ef.ResolvedModelUsed
		}
	}()
	for range 100 {
		// Pass structurally equal pointers and nil ServerSideFallbackModel to mirror
		// core's post-hook repopulation of a per-attempt snapshot.
		resp.PopulateRoutingInfo(makeRoutingInfo(false))
	}
	wg.Wait()
}

func fallbackAliasRoutingFixture() RoutingInfo {
	primaryProvider := OpenAI
	primaryModel := "gpt-6"
	return RoutingInfo{
		Provider:        Anthropic,
		Model:           "fallback-alias",
		IsFallback:      true,
		PrimaryProvider: &primaryProvider,
		PrimaryModel:    &primaryModel,
		ResolvedKeyAlias: &ResolvedKeyAlias{
			ModelID: "claude-sonnet-4",
		},
	}
}

func TestPopulateExtraFieldsWithRoutingLeavesUnchangedFieldsUnwritten(t *testing.T) {
	info := fallbackAliasRoutingFixture()

	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	resp.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)

	bifrostErr := &BifrostError{}
	bifrostErr.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			ef := resp.ChatResponse.ExtraFields
			_ = ef.RequestType
			_ = ef.RoutingInfo
			_ = ef.Provider
			_ = ef.OriginalModelRequested
			_ = ef.ResolvedModelUsed
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			ef := bifrostErr.ExtraFields
			_ = ef.RequestType
			_ = ef.RoutingInfo
			_ = ef.Provider
			_ = ef.OriginalModelRequested
			_ = ef.ResolvedModelUsed
		}
	}()
	for range 100 {
		resp.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
		bifrostErr.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
	}
	wg.Wait()
}

func TestPopulateRoutingInfoOverwritesChangedFields(t *testing.T) {
	resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
	serverFallback := "haiku"
	resp.ChatResponse.ExtraFields.RoutingInfo = RoutingInfo{
		Provider:                OpenAI,
		Model:                   "stale",
		ServerSideFallbackModel: &serverFallback,
	}

	info := RoutingInfo{
		Provider: Anthropic,
		Model:    "sonnet",
		ResolvedKeyAlias: &ResolvedKeyAlias{
			ModelID: "claude-sonnet-4",
		},
	}
	resp.PopulateRoutingInfo(info)

	ef := resp.ChatResponse.ExtraFields
	if ef.RoutingInfo.Provider != Anthropic || ef.RoutingInfo.Model != "sonnet" {
		t.Fatalf("changed RoutingInfo not written: %+v", ef.RoutingInfo)
	}
	if ef.RoutingInfo.ServerSideFallbackModel == nil || *ef.RoutingInfo.ServerSideFallbackModel != serverFallback {
		t.Fatalf("provider-owned ServerSideFallbackModel lost: %+v", ef.RoutingInfo.ServerSideFallbackModel)
	}
	if ef.Provider != Anthropic || ef.OriginalModelRequested != "sonnet" || ef.ResolvedModelUsed != "claude-sonnet-4" {
		t.Fatalf("deprecated fields not synced: %+v", ef)
	}
}

// BenchmarkPopulateExtraFieldsWithRoutingUnchanged measures the post-hook repopulation
// path when ExtraFields and RoutingInfo already match the pre-hook pass.
func BenchmarkPopulateExtraFieldsWithRoutingUnchanged(b *testing.B) {
	info := fallbackAliasRoutingFixture()

	b.Run("Response", func(b *testing.B) {
		resp := &BifrostResponse{ChatResponse: &BifrostChatResponse{}}
		resp.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
		b.ReportAllocs()
		for b.Loop() {
			resp.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
		}
	})

	b.Run("Error", func(b *testing.B) {
		bifrostErr := &BifrostError{}
		bifrostErr.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
		b.ReportAllocs()
		for b.Loop() {
			bifrostErr.PopulateExtraFieldsWithRouting(ChatCompletionRequest, Anthropic, "fallback-alias", "fallback-alias", info)
		}
	})
}
