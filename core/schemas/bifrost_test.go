package schemas

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"unsafe"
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

// The attempt's processing region reaches usage billed on a failed request, which
// is priced from the usage alone, unless the provider reported a region itself.
func TestPopulateRoutingInfoStampsBilledUsageInferenceGeo(t *testing.T) {
	err := &BifrostError{ExtraFields: BifrostErrorExtraFields{BilledUsage: &BifrostLLMUsage{PromptTokens: 1}}}
	err.PopulateRoutingInfo(RoutingInfo{ProcessingRegion: ProcessingRegionUS})
	if err.ExtraFields.RoutingInfo.ProcessingRegion != ProcessingRegionUS {
		t.Fatalf("routing info region = %d, want us", err.ExtraFields.RoutingInfo.ProcessingRegion)
	}
	if geo := err.ExtraFields.BilledUsage.InferenceGeo; geo == nil || *geo != InferenceGeoUS {
		t.Fatalf("billed usage region = %v, want us", geo)
	}

	reported := "global"
	kept := &BifrostError{ExtraFields: BifrostErrorExtraFields{BilledUsage: &BifrostLLMUsage{InferenceGeo: &reported}}}
	kept.PopulateRoutingInfo(RoutingInfo{ProcessingRegion: ProcessingRegionUS})
	if geo := kept.ExtraFields.BilledUsage.InferenceGeo; geo == nil || *geo != "global" {
		t.Fatalf("billed usage region = %v, want the provider's global", geo)
	}

	none := &BifrostError{ExtraFields: BifrostErrorExtraFields{BilledUsage: &BifrostLLMUsage{}}}
	none.PopulateRoutingInfo(RoutingInfo{})
	if none.ExtraFields.BilledUsage.InferenceGeo != nil {
		t.Fatalf("billed usage region = %v, want none", *none.ExtraFields.BilledUsage.InferenceGeo)
	}
}

// ApplyProcessingRegion fills an unset region on responses and errors settled
// outside core's per-attempt routing info, and never replaces one already set.
func TestApplyProcessingRegion(t *testing.T) {
	resp := &BifrostResponse{ResponsesResponse: &BifrostResponsesResponse{}}
	resp.ApplyProcessingRegion(ProcessingRegionEU)
	if got := resp.ResponsesResponse.ExtraFields.RoutingInfo.ProcessingRegion; got != ProcessingRegionEU {
		t.Fatalf("response region = %d, want eu", got)
	}
	resp.ApplyProcessingRegion(ProcessingRegionUS)
	if got := resp.ResponsesResponse.ExtraFields.RoutingInfo.ProcessingRegion; got != ProcessingRegionEU {
		t.Fatalf("response region = %d, want eu kept", got)
	}

	err := &BifrostError{ExtraFields: BifrostErrorExtraFields{BilledUsage: &BifrostLLMUsage{}}}
	err.ApplyProcessingRegion(ProcessingRegionUS)
	if err.ExtraFields.RoutingInfo.ProcessingRegion != ProcessingRegionUS {
		t.Fatalf("error region = %d, want us", err.ExtraFields.RoutingInfo.ProcessingRegion)
	}
	if geo := err.ExtraFields.BilledUsage.InferenceGeo; geo == nil || *geo != InferenceGeoUS {
		t.Fatalf("billed usage region = %v, want us", geo)
	}

	var nilResp *BifrostResponse
	nilResp.ApplyProcessingRegion(ProcessingRegionUS)
	var nilErr *BifrostError
	nilErr.ApplyProcessingRegion(ProcessingRegionUS)
}

func TestProcessingRegionInferenceGeo(t *testing.T) {
	for region, want := range map[ProcessingRegion]string{
		ProcessingRegionNone: "",
		ProcessingRegionUS:   InferenceGeoUS,
		ProcessingRegionEU:   InferenceGeoEU,
	} {
		if got := region.InferenceGeo(); got != want {
			t.Fatalf("ProcessingRegion(%d).InferenceGeo() = %q, want %q", region, got, want)
		}
	}
}

// The region is internal: it never appears in a serialized response.
func TestRoutingInfoProcessingRegionIsNotSerialized(t *testing.T) {
	data, err := json.Marshal(RoutingInfo{Provider: OpenAI, ProcessingRegion: ProcessingRegionUS})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"provider":"openai"}` {
		t.Fatalf("routing info serialized its region: %s", data)
	}
}

// Core copies RoutingInfo into every attempt's closures; above 128 bytes Go moves
// those copies to the heap, adding an allocation to every request.
func TestRoutingInfoFitsClosureCapture(t *testing.T) {
	if size := unsafe.Sizeof(RoutingInfo{}); size > 128 {
		t.Fatalf("RoutingInfo is %d bytes, over the 128 a closure captures by value", size)
	}
}

// The connection's processing region is the transport's to record: a plugin cannot change it.
func TestProcessingRegionContextKeyIsReserved(t *testing.T) {
	ctx := NewBifrostContext(context.Background(), NoDeadline)
	ctx.SetValue(BifrostContextKeyProcessingRegion, ProcessingRegionUS)
	ctx.BlockRestrictedWrites()
	ctx.SetValue(BifrostContextKeyProcessingRegion, ProcessingRegionNone)
	ctx.UnblockRestrictedWrites()
	if region, ok := ProcessingRegionFromContext(ctx); !ok || region != ProcessingRegionUS {
		t.Fatalf("region = %d (recorded %v), want us kept", region, ok)
	}
	if _, ok := ProcessingRegionFromContext(NewBifrostContext(context.Background(), NoDeadline)); ok {
		t.Fatal("a context with nothing recorded reports a region")
	}
}
