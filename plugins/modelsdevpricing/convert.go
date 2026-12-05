package modelsdevpricing

import (
	"encoding/json"
	"slices"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
)

// models.dev quotes cost per one million tokens (e.g. "input": 2.5 means
// $2.50 / 1M). Bifrost's datasheet and pricing engine use cost per single
// token (0.0000025) and multiply it by the token count, so every rate must be
// divided by this constant exactly once before it enters a patch.
const tokensPerMillion = 1_000_000

// perToken converts models.dev's per-million-token rate into Bifrost's
// per-token rate. It only ever touches cost fields; limits pass through as
// integers.
func perToken(rate *float64) *float64 {
	if rate == nil {
		return nil
	}
	v := *rate / tokensPerMillion
	return &v
}

// pricingPatch converts a models.dev model into a datasheet pricing merge
// patch. It is a pure transformation: no I/O, no logging, no shared state.
func pricingPatch(m modelsDevModel) map[string]any {
	patch := make(map[string]any, 8)
	if v := perToken(m.Cost.Input); v != nil {
		patch["input_cost_per_token"] = *v
	}
	if v := perToken(m.Cost.Output); v != nil {
		patch["output_cost_per_token"] = *v
	}
	if v := perToken(m.Cost.CacheRead); v != nil {
		patch["cache_read_input_token_cost"] = *v
	}
	if v := perToken(m.Cost.CacheWrite); v != nil {
		patch["cache_creation_input_token_cost"] = *v
	}
	if rates := m.Cost.ContextOver200k; rates != nil {
		if v := perToken(rates.Input); v != nil {
			patch["input_cost_per_token_above_200k_tokens"] = *v
		}
		if v := perToken(rates.Output); v != nil {
			patch["output_cost_per_token_above_200k_tokens"] = *v
		}
		if v := perToken(rates.CacheRead); v != nil {
			patch["cache_read_input_token_cost_above_200k_tokens"] = *v
		}
	}
	if m.Limit.Context > 0 && m.Limit.Context <= int64(^uint(0)>>1) {
		patch["context_length"] = int(m.Limit.Context)
	}
	if m.Limit.Output > 0 && m.Limit.Output <= int64(^uint(0)>>1) {
		patch["max_output_tokens"] = int(m.Limit.Output)
	}
	if strings.EqualFold(m.Status, "deprecated") {
		patch["is_deprecated"] = true
	}
	return patch
}

// marshalPatch encodes a patch with sorted keys. Byte-stable output keeps
// change detection reliable across syncs.
func marshalPatch(patch map[string]any) (json.RawMessage, error) {
	b, err := providerUtils.MarshalSorted(patch)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// isTextModel filters out image/audio/video-only models, which cannot be
// priced with a chat completion rate. An empty modality list is treated as
// text so partial upstream records are not silently dropped.
func isTextModel(m modelsDevModel) bool {
	if len(m.Modalities.Output) == 0 {
		return true
	}
	return slices.ContainsFunc(m.Modalities.Output, func(v string) bool {
		return strings.EqualFold(v, "text")
	})
}
