package datasheet

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCalculateCost_RealtimeTranscriptionPricingOverride(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model:                  "gpt-4o-transcribe",
		Provider:               "openai",
		Mode:                   "audio_transcription",
		InputCostPerToken:      bifrost.Ptr(0.0000025),
		OutputCostPerToken:     bifrost.Ptr(0.00001),
		InputCostPerAudioToken: bifrost.Ptr(0.0000025),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  29,
				OutputTokens: 14,
				TotalTokens:  43,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					AudioTokens: 28,
					TextTokens:  1,
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:        schemas.RealtimeRequest,
				PricingRequestType: schemas.TranscriptionRequest,
				RoutingInfo:        routingInfoFor(schemas.OpenAI, "gpt-4o-transcribe"),
			},
		},
	}

	breakdown := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.0002125, breakdown.TotalCost, 1e-12)
	assert.InDelta(t, 0.00007, breakdown.InputCostDetails.AudioCost, 1e-12)
	assert.InDelta(t, 0.0000025, breakdown.InputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 0.00014, breakdown.OutputCostDetails.TextCost, 1e-12)
}

func TestCalculateCost_RealtimeTranscriptionDurationPricing(t *testing.T) {
	seconds := 3.4
	pricing := configstoreTables.TableModelPricing{
		Model:                      "whisper-1",
		Provider:                   "openai",
		Mode:                       "audio_transcription",
		InputCostPerAudioPerSecond: bifrost.Ptr(0.0001),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{AudioSeconds: &seconds},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:        schemas.RealtimeRequest,
				PricingRequestType: schemas.TranscriptionRequest,
				RoutingInfo:        routingInfoFor(schemas.OpenAI, "whisper-1"),
			},
		},
	}

	breakdown := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.00034, breakdown.TotalCost, 1e-12)
	assert.InDelta(t, 0.00034, breakdown.InputCost, 1e-12)
}

func TestCalculateCost_RealtimeTranscriptionStreamDurationPricing(t *testing.T) {
	seconds := 3.4
	pricing := configstoreTables.TableModelPricing{
		Model:                      "whisper-1",
		Provider:                   "openai",
		Mode:                       "audio_transcription",
		InputCostPerAudioPerSecond: bifrost.Ptr(0.0001),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{
		ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Response: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{AudioSeconds: &seconds},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:        schemas.RealtimeRequest,
				PricingRequestType: schemas.TranscriptionRequest,
				RoutingInfo:        routingInfoFor(schemas.OpenAI, "whisper-1"),
			},
		},
	}

	breakdown := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.00034, breakdown.TotalCost, 1e-12)
	assert.InDelta(t, 0.00034, breakdown.InputCost, 1e-12)
}

func TestCalculateCost_RealtimeTranscriptionStreamSplitTokenPricing(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model:                  "gpt-4o-transcribe",
		Provider:               "openai",
		Mode:                   "audio_transcription",
		InputCostPerToken:      bifrost.Ptr(0.0000025),
		OutputCostPerToken:     bifrost.Ptr(0.00001),
		InputCostPerAudioToken: bifrost.Ptr(0.0000025),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{
		ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Response: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{
					InputTokens:  29,
					OutputTokens: 14,
					TotalTokens:  43,
					InputTokensDetails: &schemas.ResponsesResponseInputTokens{
						AudioTokens: 28,
						TextTokens:  1,
					},
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:        schemas.RealtimeRequest,
				PricingRequestType: schemas.TranscriptionRequest,
				RoutingInfo:        routingInfoFor(schemas.OpenAI, "gpt-4o-transcribe"),
			},
		},
	}

	breakdown := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.0002125, breakdown.TotalCost, 1e-12)
	assert.InDelta(t, 0.00007, breakdown.InputCostDetails.AudioCost, 1e-12)
	assert.InDelta(t, 0.0000025, breakdown.InputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 0.00014, breakdown.OutputCostDetails.TextCost, 1e-12)
}

func TestCalculateCost_NormalRealtimeDoesNotUseTranscriptionPricing(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model:              "gpt-realtime",
		Provider:           "openai",
		Mode:               "responses",
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.00002),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 29, OutputTokens: 14, TotalTokens: 43},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.RealtimeRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-realtime"),
			},
		},
	}

	assert.InDelta(t, 0.000425, s.CalculateCost(resp, nil), 1e-12)
}

func TestCalculateCost_RealtimeTranscriptionMissingPricingIsNonFatal(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 29, OutputTokens: 14, TotalTokens: 43},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:        schemas.RealtimeRequest,
				PricingRequestType: schemas.TranscriptionRequest,
				RoutingInfo:        routingInfoFor(schemas.OpenAI, "unknown-transcription-model"),
			},
		},
	}

	assert.Nil(t, s.CalculateCostBreakdown(resp, nil))
}

// liveVoiceWindow is the synthetic response the Live handler bills per voice window.
func liveVoiceWindow(model string, seconds float64) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{AudioSeconds: &seconds},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.LiveRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, model),
			},
		},
	}
}

func TestCalculateCost_LiveVoiceDuration(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model:              "gpt-live-1",
		Provider:           "openai",
		Mode:               "live",
		InputCostPerSecond: new(0.05 / 60),
		CostPerRequest:     new(0.01),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})

	// 37s is the final usage of a recorded live session: 37 × $0.05/min.
	breakdown := s.CalculateCostBreakdown(liveVoiceWindow("gpt-live-1", 37), nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.0308333333, breakdown.TotalCost, 1e-9)
	require.NotNil(t, breakdown.InputCostDetails)
	assert.InDelta(t, breakdown.TotalCost, breakdown.InputCostDetails.AudioCost, 1e-12)
	// A billing window is not a request, so the flat per-request fee is not added.
	assert.Zero(t, breakdown.InputCostDetails.RequestCost)
	assert.Zero(t, breakdown.OutputCost)
}

func TestCalculateCost_LiveFallsBackToRealtimeModeRow(t *testing.T) {
	// The datasheet feed files GPT Live models under mode "realtime", the same mode as the
	// Realtime API models, so a live window must find its per-second rate there.
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-live-1", "openai", "realtime"): {
			Model: "gpt-live-1", Provider: "openai", Mode: "realtime",
			InputCostPerSecond: new(0.05 / 60),
		},
	})

	breakdown := s.CalculateCostBreakdown(liveVoiceWindow("gpt-live-1", 116), nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.0966666667, breakdown.TotalCost, 1e-9)
}

func TestCalculateCost_LiveDoesNotFallBackToTokenPricing(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-live-1", "openai", "responses"): {
			Model: "gpt-live-1", Provider: "openai", Mode: "responses",
			InputCostPerToken:  new(0.000005),
			InputCostPerSecond: new(1.0),
		},
	})

	assert.Nil(t, s.CalculateCostBreakdown(liveVoiceWindow("gpt-live-1", 30), nil))
}

func TestCalculateCost_LiveMissingPricingIsZero(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	assert.Nil(t, s.CalculateCostBreakdown(liveVoiceWindow("gpt-live-1", 30), nil))

	noRate := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-live-1", "openai", "live"): {Model: "gpt-live-1", Provider: "openai", Mode: "live"},
	})
	assert.Nil(t, noRate.CalculateCostBreakdown(liveVoiceWindow("gpt-live-1", 30), nil))
}

func TestCalculateCost_LiveOverrideOnlyPricing(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "live-override",
			ScopeKind:        string(ScopeKindGlobal),
			MatchType:        string(MatchTypeExact),
			Pattern:          "gpt-live-1",
			RequestTypes:     []schemas.RequestType{schemas.LiveRequest},
			PricingPatchJSON: `{"input_cost_per_second":0.001}`,
		},
	}))

	assert.InDelta(t, 0.03, s.CalculateCost(liveVoiceWindow("gpt-live-1", 30), nil), 1e-12)
}

// advisorCostFixture prices an executor (haiku-class rates) and an advisor model (opus-class rates)
// and builds the response a route returns for 1000/500 executor tokens plus one advisor pass of
// 2000/1000 tokens. The advisor pass appears only in usage.iterations[], as the provider sends it.
func advisorCostFixture(t testing.TB, route string, iterations string) (*Store, *schemas.BifrostResponse) {
	t.Helper()
	executor := chatPricing(0.000001, 0.000005)
	executor.Provider, executor.Model = "anthropic", "claude-haiku-4-5"
	advisor := chatPricing(0.000005, 0.000025)
	advisor.Provider, advisor.Model = "anthropic", "claude-opus-4-8"
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(executor.Model, executor.Provider, executor.Mode): executor,
		makeKeyNormalized(advisor.Model, advisor.Provider, advisor.Mode):    advisor,
	})
	usageJSON := `{"input_tokens":1000,"output_tokens":500` + iterations + `}`
	extra := schemas.BifrostResponseExtraFields{RequestType: schemas.ResponsesRequest, RoutingInfo: routingInfoFor(schemas.Anthropic, executor.Model)}
	switch route {
	case "passthrough":
		extra.RequestType = schemas.PassthroughRequest
		extra.PassthroughPath = "/v1/messages"
		usage := anthropic.ExtractAnthropicPassthroughUsage("/v1/messages", nil, []byte(`{"usage":`+usageJSON+`}`))
		require.NotNil(t, usage)
		return store, &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{PassthroughUsage: usage, ExtraFields: extra}}
	case "passthrough_stream":
		// The stream accumulator sees the cumulative iterations list on message_delta (twice here, as a
		// replayed delta would) and must still report it once at message_stop.
		extra.RequestType = schemas.PassthroughStreamRequest
		extra.PassthroughPath = "/v1/messages"
		acc := &anthropic.AnthropicPassthroughStreamUsage{}
		acc.ObserveEvent([]byte(`{"type":"message_start","message":{"usage":{"input_tokens":1000,"output_tokens":1}}}`))
		delta := []byte(`{"type":"message_delta","usage":` + usageJSON + `}`)
		acc.ObserveEvent(delta)
		acc.ObserveEvent(delta)
		usage := acc.ObserveEvent([]byte(`{"type":"message_stop"}`))
		require.NotNil(t, usage)
		return store, &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{PassthroughUsage: usage, ExtraFields: extra}}
	}
	var native anthropic.AnthropicUsage
	require.NoError(t, json.Unmarshal([]byte(usageJSON), &native))
	usage := anthropic.ConvertAnthropicUsageToBifrostUsage(&native)
	if route == "responses_stream" {
		extra.RequestType = schemas.ResponsesStreamRequest
		return store, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Response: &schemas.BifrostResponsesResponse{Usage: usage}, ExtraFields: extra}}
	}
	return store, &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Usage: usage, ExtraFields: extra}}
}

// An advisor pass is billed by the provider at the advisor model's rate and reported only in
// usage.iterations[]; the top-level usage mirrors the executor passes. The request's cost is the
// executor tokens at the executor rate plus each advisor pass at its own model's rate, on every route
// that carries the breakdown, and an iterations list naming only executor passes adds nothing.
func TestCalculateCost_AnthropicAdvisorIterations(t *testing.T) {
	const executorCost = 1000*0.000001 + 500*0.000005 // 0.0035
	const advisorPass = `,"iterations":[{"type":"message","input_tokens":1000,"output_tokens":500},{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`
	for _, route := range []string{"responses", "responses_stream", "passthrough", "passthrough_stream"} {
		t.Run(route+": advisor pass priced at the advisor rate", func(t *testing.T) {
			store, result := advisorCostFixture(t, route, advisorPass)
			assert.InDelta(t, executorCost+2000*0.000005+1000*0.000025, store.CalculateCost(result, nil), 1e-12)
		})
		t.Run(route+": executor-only iterations are not counted twice", func(t *testing.T) {
			store, result := advisorCostFixture(t, route, `,"iterations":[{"type":"message","input_tokens":1000,"output_tokens":500}]`)
			assert.InDelta(t, executorCost, store.CalculateCost(result, nil), 1e-12)
		})
		t.Run(route+": no iterations", func(t *testing.T) {
			store, result := advisorCostFixture(t, route, "")
			assert.InDelta(t, executorCost, store.CalculateCost(result, nil), 1e-12)
		})
		t.Run(route+": an advisor model without pricing is priced at the executor rate, not as free", func(t *testing.T) {
			store, result := advisorCostFixture(t, route, `,"iterations":[{"type":"advisor_message","model":"claude-unpriced-9","input_tokens":2000,"output_tokens":1000}]`)
			assert.InDelta(t, executorCost+2000*0.000001+1000*0.000005, store.CalculateCost(result, nil), 1e-12)
		})
	}
}

// Priority Tier is a per-model commitment that does not extend from the executor to its advisor, and
// iterations report no tier, so an advisor pass is billed at standard rates while the executor keeps its own.
func TestCalculateCost_AnthropicAdvisorPassIgnoresExecutorPriorityTier(t *testing.T) {
	store, result := advisorCostFixture(t, "responses", `,"iterations":[{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`)
	for key, rates := range map[string][2]float64{
		makeKeyNormalized("claude-haiku-4-5", "anthropic", "chat"): {0.000002, 0.00001},
		makeKeyNormalized("claude-opus-4-8", "anthropic", "chat"):  {0.00001, 0.00005},
	} {
		row := lookup(store.pricingData, key)
		row.InputCostPerTokenPriority, row.OutputCostPerTokenPriority = bifrost.Ptr(rates[0]), bifrost.Ptr(rates[1])
		store.pricingData.Put(key, row)
	}
	result.ResponsesResponse.ServiceTier = schemas.Ptr(schemas.BifrostServiceTierPriority)

	const executorAtPriority = 1000*0.000002 + 500*0.00001
	const advisorAtStandard = 2000*0.000005 + 1000*0.000025
	assert.InDelta(t, executorAtPriority+advisorAtStandard, store.CalculateCost(result, nil), 1e-12)
}

// The flat per-request fee is charged once, for the request's own model. An advisor pass is part of
// the same upstream request, so neither its model's fee nor the executor's is added again per pass.
func TestCalculateCost_AnthropicAdvisorPassChargesNoRequestFee(t *testing.T) {
	const executorFee, advisorFee = 0.01, 0.02
	for _, route := range []string{"responses", "passthrough"} {
		t.Run(route, func(t *testing.T) {
			store, result := advisorCostFixture(t, route, `,"iterations":[{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000},{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`)
			for key, fee := range map[string]float64{
				makeKeyNormalized("claude-haiku-4-5", "anthropic", "chat"): executorFee,
				makeKeyNormalized("claude-opus-4-8", "anthropic", "chat"):  advisorFee,
			} {
				row, _ := store.pricingData.Get(key)
				row.CostPerRequest = bifrost.Ptr(fee)
				store.pricingData.Put(key, row)
			}
			const executorCost = 1000*0.000001 + 500*0.000005
			const advisorPasses = 2 * (2000*0.000005 + 1000*0.000025)
			assert.InDelta(t, executorCost+executorFee+advisorPasses, store.CalculateCost(result, nil), 1e-12)
		})
	}
}

// Fast mode and US data residency are properties of how the whole request was served, unlike a
// Priority Tier commitment, so the advisor pass is priced at its model's fast rates and US multiplier.
func TestCalculateCost_AnthropicAdvisorPassKeepsFastModeAndUSGeo(t *testing.T) {
	store, result := advisorCostFixture(t, "passthrough", `,"speed":"fast","inference_geo":"us","iterations":[{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`)
	for key, rates := range map[string][2]float64{
		makeKeyNormalized("claude-haiku-4-5", "anthropic", "chat"): {0.000006, 0.00003},
		makeKeyNormalized("claude-opus-4-8", "anthropic", "chat"):  {0.00003, 0.00015},
	} {
		row, _ := store.pricingData.Get(key)
		row.InputCostPerTokenFast, row.OutputCostPerTokenFast = bifrost.Ptr(rates[0]), bifrost.Ptr(rates[1])
		row.InferenceGeoUSMultiplier = bifrost.Ptr(1.1)
		store.pricingData.Put(key, row)
	}
	const executorFastUS = (1000*0.000006 + 500*0.00003) * 1.1
	const advisorFastUS = (2000*0.00003 + 1000*0.00015) * 1.1
	assert.InDelta(t, executorFastUS+advisorFastUS, store.CalculateCost(result, nil), 1e-12)
}

// A semantic-cache hit replays the original payload, iterations included, without calling the
// provider. Neither the executor nor the replayed advisor passes are billed for it.
func TestCalculateCost_AnthropicAdvisorPassNotBilledOnCacheHit(t *testing.T) {
	for _, hitType := range []string{"direct", "semantic"} {
		t.Run(hitType, func(t *testing.T) {
			store, result := advisorCostFixture(t, "responses", `,"iterations":[{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`)
			result.ResponsesResponse.ExtraFields.CacheDebug = &schemas.BifrostCacheMetadata{CacheHit: true, HitType: schemas.Ptr(hitType)}
			assert.Zero(t, store.CalculateCost(result, nil))
		})
	}
}

// A Responses stream cut after message_delta is billed from a bare usage (BifrostError BilledUsage),
// which must price the advisor passes that delta reported, like the response path does.
func TestCalculateCostForUsage_AnthropicAdvisorIterations(t *testing.T) {
	const executorCost = 1000*0.000001 + 500*0.000005
	store, _ := advisorCostFixture(t, "responses", "")
	advisorPass := schemas.ResponsesResponseUsage{Type: schemas.Ptr("advisor_message"), Model: schemas.Ptr("claude-opus-4-8"), InputTokens: 2000, OutputTokens: 1000}
	executorPass := schemas.ResponsesResponseUsage{Type: schemas.Ptr("message"), InputTokens: 1000, OutputTokens: 500}
	usage := func(iterations ...schemas.ResponsesResponseUsage) *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500, Iterations: iterations}
	}
	for _, requestType := range []schemas.RequestType{schemas.ResponsesStreamRequest, schemas.ResponsesRequest} {
		t.Run(string(requestType)+": advisor pass priced at the advisor rate", func(t *testing.T) {
			got := store.CalculateCostForUsage(usage(executorPass, advisorPass), schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-haiku-4-5"}, requestType, nil)
			assert.InDelta(t, executorCost+2000*0.000005+1000*0.000025, got, 1e-12)
		})
		t.Run(string(requestType)+": executor-only iterations are not counted twice", func(t *testing.T) {
			got := store.CalculateCostForUsage(usage(executorPass), schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-haiku-4-5"}, requestType, nil)
			assert.InDelta(t, executorCost, got, 1e-12)
		})
	}
}

func BenchmarkCalculateCostAdvisorIterations(b *testing.B) {

	cases := []struct{ name, iterations string }{
		{"no_iterations", ""},
		{"advisor_pass", `,"iterations":[{"type":"message","input_tokens":1000,"output_tokens":500},{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":2000,"output_tokens":1000}]`},
	}
	for _, tc := range cases {
		store, result := advisorCostFixture(b, "responses", tc.iterations)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = store.CalculateCost(result, nil)
			}
		})
		// The cancelled-stream path prices the same usage from BilledUsage.
		billed := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500, Iterations: result.ResponsesResponse.Usage.Iterations}
		b.Run("bare_usage_"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = store.CalculateCostForUsage(billed, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-haiku-4-5"}, schemas.ResponsesStreamRequest, nil)
			}
		})
	}
}

// chatPricing returns a TableModelPricing with the given per-token rates.
func chatPricing(input, output float64) configstoreTables.TableModelPricing {
	return configstoreTables.TableModelPricing{
		Model:              "test-model",
		Provider:           "test-provider",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(input),
		OutputCostPerToken: bifrost.Ptr(output),
	}
}

// testStoreWithPricing creates a catalog pre-loaded with the given pricing entries.
func testStoreWithPricing(t testing.TB, entries map[string]configstoreTables.TableModelPricing) *Store {
	t.Helper()
	s := newTestStore(t)

	for k, v := range entries {
		s.pricingData.Put(k, v)
	}
	return s
}

// routingInfoFor builds a minimal RoutingInfo populated by core.bifrost for a
// non-aliased request — the form pricing reads from.
func routingInfoFor(provider schemas.ModelProvider, model string) schemas.RoutingInfo {
	return schemas.RoutingInfo{Provider: provider, Model: model}
}

// makeChatResponse builds a minimal BifrostResponse for a chat completion.
func makeChatResponse(provider schemas.ModelProvider, model string, usage *schemas.BifrostLLMUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

// makeEmbeddingResponse builds a minimal BifrostResponse for an embedding request.
func makeEmbeddingResponse(provider schemas.ModelProvider, model string, usage *schemas.BifrostLLMUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		EmbeddingResponse: &schemas.BifrostEmbeddingResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.EmbeddingRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

// makeRerankResponse builds a minimal BifrostResponse for a rerank request.
func makeRerankResponse(provider schemas.ModelProvider, model string, usage *schemas.BifrostLLMUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		RerankResponse: &schemas.BifrostRerankResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.RerankRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

// makeDecisionResponse builds a minimal BifrostResponse for a decision request.
func makeDecisionResponse(provider schemas.ModelProvider, model string, usage *schemas.BifrostLLMUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		DecisionResponse: &schemas.BifrostDecisionResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.DecisionRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

// makeImageResponse builds a minimal BifrostResponse for an image generation request.
func makeImageResponse(provider schemas.ModelProvider, model string, usage *schemas.ImageUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ImageGenerationRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

func derefF(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

// The compute* functions return a per-category cost breakdown
// (*schemas.BifrostCost). These *Total wrappers return just the aggregate cost
// for the many unit tests that assert on the total; tests that care about the
// input/output/cache split assert on the breakdown object directly.
func bcTotal(bd *schemas.BifrostCost) float64 {
	if bd == nil {
		return 0
	}
	return bd.TotalCost
}

func computeTextCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) float64 {
	return bcTotal(computeTextCost(pricing, usage, tier))
}

func computeEmbeddingCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) float64 {
	return bcTotal(computeEmbeddingCost(pricing, usage, tier))
}

func computeRerankCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) float64 {
	return bcTotal(computeRerankCost(pricing, usage, tier))
}

func computeDecisionCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, tier serviceTier) float64 {
	return bcTotal(computeDecisionCost(pricing, usage, tier))
}

func computeSpeechCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, audioTextInputChars int, tier serviceTier) float64 {
	return bcTotal(computeSpeechCost(pricing, usage, audioSeconds, audioTextInputChars, tier))
}

func computeTranscriptionCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, audioSeconds *float64, audioTokenDetails *schemas.TranscriptionUsageInputTokenDetails, tier serviceTier) float64 {
	return bcTotal(computeTranscriptionCost(pricing, usage, audioSeconds, audioTokenDetails, tier))
}

func computeImageCostTotal(pricing *configstoreTables.TableModelPricing, imageUsage *schemas.ImageUsage, imageSize string, imageQuality string, tier serviceTier) float64 {
	return bcTotal(computeImageCost(pricing, imageUsage, imageSize, imageQuality, tier))
}

func computeVideoCostTotal(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, videoSeconds *int, tier serviceTier) float64 {
	return bcTotal(computeVideoCost(pricing, usage, videoSeconds, "", 0, tier))
}

func computeVideoCostTotalSized(pricing *configstoreTables.TableModelPricing, usage *schemas.BifrostLLMUsage, videoSeconds *int, videoSize string, videoCount int, tier serviceTier) float64 {
	return bcTotal(computeVideoCost(pricing, usage, videoSeconds, videoSize, videoCount, tier))
}

func computeContainerCreationCostTotal(pricing *configstoreTables.TableModelPricing) float64 {
	return bcTotal(computeContainerCreationCost(pricing))
}

// =========================================================================
// 1. computeTextCost — unit tests (pure function, no catalog)
// =========================================================================

func TestComputeTextCost_BasicInputOutput(t *testing.T) {
	// GPT-4o: $5/M input, $15/M output
	p := chatPricing(0.000005, 0.000015)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{})
	// 1000 * 0.000005 + 500 * 0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestComputeTextCost_NilUsage(t *testing.T) {
	p := chatPricing(0.000005, 0.000015)
	assert.Equal(t, 0.0, computeTextCostTotal(&p, nil, serviceTier{}))
}

func TestComputeTextCost_ZeroTokens(t *testing.T) {
	p := chatPricing(0.000005, 0.000015)
	usage := &schemas.BifrostLLMUsage{}
	assert.Equal(t, 0.0, computeTextCostTotal(&p, usage, serviceTier{}))
}

func TestComputeTextCost_WithCachedPromptTokens(t *testing.T) {
	// Claude 3.5 Sonnet (Bedrock): input=$3/M, output=$15/M, cache_read=$0.3/M, cache_creation=$3.75/M
	p := chatPricing(0.000003, 0.000015)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000003)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  1500, // 1500 read from cache
			CachedWriteTokens: 200,  // 200 cache creation tokens
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Both cached read and write tokens are input-side deductions from promptTokens.
	// Input: (2000-1500-200)*0.000003 + 1500*0.0000003 + 200*0.00000375 = 0.0009 + 0.00045 + 0.00075 = 0.0021
	// Output: 500*0.000015 = 0.0075
	// Total: 0.0021 + 0.0075 = 0.0096
	assert.InDelta(t, 0.0096, cost, 1e-12)
}

// gpt56SolPricing returns the full tiered pricing for gpt-5.6-sol (per the OpenAI
// pricing page), including flex/priority and the 272k context tier used to
// exercise the cache-write (cache-creation) tiering added with gpt-5.6.
func gpt56SolPricing() configstoreTables.TableModelPricing {
	p := chatPricing(0.000005, 0.00003) // standard input $5/M, output $30/M
	p.InputCostPerTokenAbove272kTokens = bifrost.Ptr(0.00001)
	p.InputCostPerTokenFlex = bifrost.Ptr(0.0000025)
	p.InputCostPerTokenFlexAbove272kTokens = bifrost.Ptr(0.000005)
	p.InputCostPerTokenPriority = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenAbove272kTokens = bifrost.Ptr(0.000045)
	p.OutputCostPerTokenFlex = bifrost.Ptr(0.000015)
	p.OutputCostPerTokenFlexAbove272kTokens = bifrost.Ptr(0.0000225)
	p.OutputCostPerTokenPriority = bifrost.Ptr(0.00006)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000005)
	p.CacheReadInputTokenCostAbove272kTokens = bifrost.Ptr(0.000001)
	p.CacheReadInputTokenCostFlex = bifrost.Ptr(0.00000025)
	p.CacheReadInputTokenCostFlexAbove272kTokens = bifrost.Ptr(0.0000005)
	p.CacheReadInputTokenCostPriority = bifrost.Ptr(0.000001)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000625)
	p.CacheCreationInputTokenCostAbove272kTokens = bifrost.Ptr(0.0000125)
	p.CacheCreationInputTokenCostFlex = bifrost.Ptr(0.000003125)
	p.CacheCreationInputTokenCostFlexAbove272kTokens = bifrost.Ptr(0.00000625)
	p.CacheCreationInputTokenCostPriority = bifrost.Ptr(0.0000125)
	return p
}

// The reported bug scenario: a fresh-cache gpt-5.6-sol turn now returns and bills
// cache-write tokens at the base cache-creation rate.
func TestComputeTextCost_GPT56_StandardCacheWrite(t *testing.T) {
	p := gpt56SolPricing()
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     28006,
		CompletionTokens: 443,
		TotalTokens:      28449,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  0,
			CachedWriteTokens: 28003,
		},
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{})
	// input: (28006-28003)*0.000005 = 0.000015
	// write: 28003*0.00000625 = 0.17501875
	// output: 443*0.00003 = 0.01329
	assert.InDelta(t, 0.000015+0.17501875+0.01329, cost, 1e-9)
}

func TestComputeTextCost_GPT56_StandardCacheWriteAbove272k(t *testing.T) {
	p := gpt56SolPricing()
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:        300000,
		CompletionTokens:    1000,
		TotalTokens:         301000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedWriteTokens: 100000},
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{})
	// input: 200000*0.00001 = 2.0; write: 100000*0.0000125 = 1.25; output: 1000*0.000045 = 0.045
	assert.InDelta(t, 2.0+1.25+0.045, cost, 1e-9)
}

func TestComputeTextCost_GPT56_FlexTier(t *testing.T) {
	p := gpt56SolPricing()
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     10000,
		CompletionTokens: 1000,
		TotalTokens:      11000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  4000,
			CachedWriteTokens: 2000,
		},
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})
	// input: 4000*0.0000025 = 0.01; read: 4000*0.00000025 = 0.001
	// write: 2000*0.000003125 = 0.00625; output: 1000*0.000015 = 0.015
	assert.InDelta(t, 0.01+0.001+0.00625+0.015, cost, 1e-12)
}

func TestComputeTextCost_GPT56_FlexTierAbove272k(t *testing.T) {
	p := gpt56SolPricing()
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     300000,
		CompletionTokens: 1000,
		TotalTokens:      301000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  100000,
			CachedWriteTokens: 50000,
		},
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})
	// input: 150000*0.000005 = 0.75; read: 100000*0.0000005 = 0.05
	// write: 50000*0.00000625 = 0.3125; output: 1000*0.0000225 = 0.0225
	assert.InDelta(t, 0.75+0.05+0.3125+0.0225, cost, 1e-9)
}

func TestComputeTextCost_GPT56_PriorityTier(t *testing.T) {
	p := gpt56SolPricing()
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     10000,
		CompletionTokens: 1000,
		TotalTokens:      11000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  4000,
			CachedWriteTokens: 2000,
		},
	}
	cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})
	// input: 4000*0.00001 = 0.04; read: 4000*0.000001 = 0.004
	// write: 2000*0.0000125 = 0.025; output: 1000*0.00006 = 0.06
	assert.InDelta(t, 0.04+0.004+0.025+0.06, cost, 1e-12)
}

// Regression: a flex model without a flex-272k column keeps the flat flex rate
// above 272k (no new tiering leaks into existing flex models).
func TestComputeTextCost_FlexFlatAbove272kWhenNoFlexTierColumn(t *testing.T) {
	p := chatPricing(0.000005, 0.00003)
	p.InputCostPerTokenFlex = bifrost.Ptr(0.0000025)
	usage := &schemas.BifrostLLMUsage{PromptTokens: 300000, TotalTokens: 300000}
	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})
	assert.InDelta(t, 300000*0.0000025, cost, 1e-9)
}

// TestComputeTextCost_Breakdown asserts the per-category split (input / output /
// cache) that computeTextCost now returns, with cache reads as a subset of input.
func TestComputeTextCost_Breakdown(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000003)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  1500,
			CachedWriteTokens: 200,
		},
	}

	bd := computeTextCost(&p, usage, serviceTier{})
	require.NotNil(t, bd)

	// Input: (2000-1500-200)*3e-6 + 1500*3e-7 + 200*3.75e-6 = 0.0009 + 0.00045 + 0.00075 = 0.0021
	assert.InDelta(t, 0.0021, bd.InputCost, 1e-12)
	// Output: 500*1.5e-5 = 0.0075
	assert.InDelta(t, 0.0075, bd.OutputCost, 1e-12)
	// Cache read/write are input sub-categories surfaced in the details.
	require.NotNil(t, bd.InputCostDetails)
	assert.InDelta(t, 0.00045, bd.InputCostDetails.CachedReadCost, 1e-12)  // 1500*3e-7
	assert.InDelta(t, 0.00075, bd.InputCostDetails.CachedWriteCost, 1e-12) // 200*3.75e-6
	// Detail components sum back to the input total.
	assert.InDelta(t, bd.InputCost,
		bd.InputCostDetails.TextCost+bd.InputCostDetails.CachedReadCost+bd.InputCostDetails.CachedWriteCost+bd.InputCostDetails.AudioCost, 1e-12)
	// Total is input + output.
	assert.InDelta(t, 0.0096, bd.TotalCost, 1e-12)
	assert.InDelta(t, bd.InputCost+bd.OutputCost, bd.TotalCost, 1e-12)
}

// TestComputeTextCost_AudioBreakdown asserts audio tokens are charged in full at
// the audio rate under AudioCost (never a negative rate delta), TextCost keeps
// only non-audio tokens, and the side totals are unchanged whether the audio
// rate is above or below the text rate.
func TestComputeTextCost_AudioBreakdown(t *testing.T) {
	const inputRate, outputRate = 0.000003, 0.000015
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            2000,
		CompletionTokens:        400,
		TotalTokens:             2400,
		PromptTokensDetails:     &schemas.ChatPromptTokensDetails{AudioTokens: 500},
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{AudioTokens: 100},
	}

	t.Run("audio rate above text rate", func(t *testing.T) {
		p := chatPricing(inputRate, outputRate)
		p.InputCostPerAudioToken = bifrost.Ptr(0.00001)
		p.OutputCostPerAudioToken = bifrost.Ptr(0.00002)

		bd := computeTextCost(&p, usage, serviceTier{})
		require.NotNil(t, bd)
		require.NotNil(t, bd.InputCostDetails)
		require.NotNil(t, bd.OutputCostDetails)

		// Input: 1500 text @ 3e-6 + 500 audio @ 1e-5.
		assert.InDelta(t, 0.0045, bd.InputCostDetails.TextCost, 1e-12)
		assert.InDelta(t, 0.005, bd.InputCostDetails.AudioCost, 1e-12)
		assert.InDelta(t, 0.0095, bd.InputCost, 1e-12)
		// Output: 300 text @ 1.5e-5 + 100 audio @ 2e-5.
		assert.InDelta(t, 0.0045, bd.OutputCostDetails.TextCost, 1e-12)
		assert.InDelta(t, 0.002, bd.OutputCostDetails.AudioCost, 1e-12)
		assert.InDelta(t, 0.0065, bd.OutputCost, 1e-12)
		// Details reconcile with the side totals.
		assert.InDelta(t, bd.InputCost, bd.InputCostDetails.TextCost+bd.InputCostDetails.AudioCost, 1e-12)
		assert.InDelta(t, bd.OutputCost, bd.OutputCostDetails.TextCost+bd.OutputCostDetails.AudioCost, 1e-12)
	})

	t.Run("audio rate below text rate stays non-negative", func(t *testing.T) {
		p := chatPricing(inputRate, outputRate)
		p.InputCostPerAudioToken = bifrost.Ptr(0.000001)  // below input text rate
		p.OutputCostPerAudioToken = bifrost.Ptr(0.000005) // below output text rate

		bd := computeTextCost(&p, usage, serviceTier{})
		require.NotNil(t, bd)
		require.NotNil(t, bd.InputCostDetails)
		require.NotNil(t, bd.OutputCostDetails)

		// AudioCost is the full audio-token charge, never a negative delta.
		assert.InDelta(t, 0.0005, bd.InputCostDetails.AudioCost, 1e-12) // 500 * 1e-6
		assert.InDelta(t, 0.0045, bd.InputCostDetails.TextCost, 1e-12)  // 1500 * 3e-6
		assert.GreaterOrEqual(t, bd.InputCostDetails.AudioCost, 0.0)
		assert.GreaterOrEqual(t, bd.OutputCostDetails.AudioCost, 0.0)
		// Side totals match the delta-based aggregate they replaced.
		assert.InDelta(t, 0.005, bd.InputCost, 1e-12) // 2000*3e-6 + 500*(1e-6 - 3e-6)
		assert.InDelta(t, bd.InputCost, bd.InputCostDetails.TextCost+bd.InputCostDetails.AudioCost, 1e-12)
		assert.InDelta(t, bd.OutputCost, bd.OutputCostDetails.TextCost+bd.OutputCostDetails.AudioCost, 1e-12)
	})

	t.Run("audio overlapping cached tokens keeps TextCost non-negative", func(t *testing.T) {
		// Audio (500) exceeds the non-cached prompt (1000-700=300). Without the
		// clamp, textInputCost would subtract 500 tokens it never held and go
		// negative, understating InputCost/TotalCost.
		u := &schemas.BifrostLLMUsage{
			PromptTokens: 1000,
			TotalTokens:  1000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedReadTokens: 700,
				AudioTokens:      500,
			},
		}
		p := chatPricing(inputRate, outputRate)
		p.InputCostPerAudioToken = bifrost.Ptr(0.00001)
		p.CacheReadInputTokenCost = bifrost.Ptr(0.000001)

		bd := computeTextCost(&p, u, serviceTier{})
		require.NotNil(t, bd)
		require.NotNil(t, bd.InputCostDetails)

		// Audio clamps to the 300 non-cached tokens, so text drops to 0 (float
		// subtraction leaves only rounding noise, never the -6e-4 the bug produced).
		assert.GreaterOrEqual(t, bd.InputCostDetails.TextCost, -1e-12)
		assert.InDelta(t, 0.0, bd.InputCostDetails.TextCost, 1e-12)          // 300*3e-6 - 300*3e-6
		assert.InDelta(t, 0.003, bd.InputCostDetails.AudioCost, 1e-12)       // 300 * 1e-5
		assert.InDelta(t, 0.0007, bd.InputCostDetails.CachedReadCost, 1e-12) // 700 * 1e-6
		assert.InDelta(t, 0.0037, bd.InputCost, 1e-12)
		assert.InDelta(t, bd.InputCost,
			bd.InputCostDetails.TextCost+bd.InputCostDetails.AudioCost+bd.InputCostDetails.CachedReadCost, 1e-12)
	})
}

func TestComputeTextCost_FastMode(t *testing.T) {
	// Opus 4.8: standard $5/$25, fast $10/$50 per MTok.
	p := chatPricing(0.000005, 0.000025)
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00005)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	// Standard speed → standard rates.
	standard := computeTextCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, 1000*0.000005+500*0.000025, standard, 1e-12)

	// Fast speed → fast rates.
	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	assert.InDelta(t, 1000*0.00001+500*0.00005, fast, 1e-12)
}

func TestComputeTextCost_FastMode_FlatAcrossContextWindow(t *testing.T) {
	// Fast mode is flat across the full window — it must ignore the 200k tier rate.
	p := chatPricing(0.000005, 0.000025)
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00005)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.0000075)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.0000375)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     250000,
		CompletionTokens: 1000,
		TotalTokens:      251000, // above the 200k tier
	}

	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	// Flat fast rate, not the above-200k rate.
	assert.InDelta(t, 250000*0.00001+1000*0.00005, fast, 1e-9)
}

func TestComputeTextCost_FastMode_FallsBackWhenUnconfigured(t *testing.T) {
	// Model without fast columns (e.g. non-Opus) → fast flag is a no-op, standard rates apply.
	p := chatPricing(0.000005, 0.000025)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}
	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	assert.InDelta(t, 1000*0.000005+500*0.000025, fast, 1e-12)
}

func TestComputeTextCost_FastMode_UsesFastCacheRates(t *testing.T) {
	// Fast mode has dedicated cache columns; when set, cache tokens bill at the
	// _fast rate, not the standard rate.
	p := chatPricing(0.000005, 0.000025)
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00005)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000005)         // standard read (ignored in fast)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000625)    // standard 5m write (ignored in fast)
	p.CacheReadInputTokenCostFast = bifrost.Ptr(0.000001)      // fast read
	p.CacheCreationInputTokenCostFast = bifrost.Ptr(0.0000125) // fast 5m write

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  1500,
			CachedWriteTokens: 200,
		},
	}

	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	// non-cached 300*fast + read 1500*fastRead + write 200*fastWrite + output 500*fast
	expected := 300*0.00001 + 1500*0.000001 + 200*0.0000125 + 500*0.00005
	assert.InDelta(t, expected, fast, 1e-12)
}

func TestComputeTextCost_FastMode_CacheFallsBackToStandardWhenFastUnset(t *testing.T) {
	// When the _fast cache columns are absent, cache tokens fall back to standard
	// cache rates (mirrors the input/output fast fallback) — the flag is a no-op.
	p := chatPricing(0.000005, 0.000025)
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00005)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000005)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000625)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  1500,
			CachedWriteTokens: 200,
		},
	}

	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	// input/output use fast; cache uses standard.
	expected := 300*0.00001 + 1500*0.0000005 + 200*0.00000625 + 500*0.00005
	assert.InDelta(t, expected, fast, 1e-12)
}

// TestComputeTextCost_FastMode_Opus48CacheRegression pins the reported real-world
// miscalculation: fast mode + cache_control billed cache creation at the standard
// rate. Opus 4.8: fast $10/$50, fast 5m cache write $12.50 per MTok.
func TestComputeTextCost_FastMode_Opus48CacheRegression(t *testing.T) {
	p := chatPricing(0.000005, 0.000025)
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00005)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000625)    // standard 5m write (ignored in fast)
	p.CacheCreationInputTokenCostFast = bifrost.Ptr(0.0000125) // fast 5m write

	// input_tokens=2, cache_creation=44667 (all 5m), output=135. PromptTokens
	// carries the cache-creation tokens (Anthropic responses usage mapping).
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     44669,
		CompletionTokens: 135,
		TotalTokens:      44804,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 44667,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 44667,
			},
		},
	}

	fast := computeTextCostTotal(&p, usage, serviceTier{isFast: true})
	// 2*$10/M + 44667*$12.50/M (fast 5m cache) + 135*$50/M = $0.565108
	expected := 2*0.00001 + 44667*0.0000125 + 135*0.00005
	assert.InDelta(t, expected, fast, 1e-9)
}

// TestComputeTextCost_InferenceGeoUS_AppliesMultiplier verifies the Anthropic
// data-residency multiplier (inference_geo:"us") scales every token/cache cost by
// 1.1x while leaving the flat per-search fee untouched.
func TestComputeTextCost_InferenceGeoUS_AppliesMultiplier(t *testing.T) {
	p := chatPricing(0.00001, 0.00005)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.000001)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.0000125)
	p.WebSearchCostPerRequest = bifrost.Ptr(0.01)
	p.InferenceGeoUSMultiplier = bifrost.Ptr(1.1)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000, // 500 non-cached + 200 read + 300 write
		CompletionTokens: 100,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  200,
			CachedWriteTokens: 300,
		},
		ToolUsage: &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 2}},
	}

	tokenCost := 500*0.00001 + 200*0.000001 + 300*0.0000125 + 100*0.00005
	searchCost := 2 * 0.01

	got := computeTextCostTotal(&p, usage, serviceTier{inferenceGeo: schemas.InferenceGeoUS})
	assert.InDelta(t, tokenCost*1.1+searchCost, got, 1e-9)

	// Without US residency the multiplier is a no-op; the search fee is identical.
	base := computeTextCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, tokenCost+searchCost, base, 1e-9)
}

// TestComputeTextCost_InferenceGeoUS_NoMultiplierColumn verifies US residency is a
// safe no-op until the datasheet populates the multiplier column upstream.
func TestComputeTextCost_InferenceGeoUS_NoMultiplierColumn(t *testing.T) {
	p := chatPricing(0.00001, 0.00005)
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100}
	withUS := computeTextCostTotal(&p, usage, serviceTier{inferenceGeo: schemas.InferenceGeoUS})
	without := computeTextCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, without, withUS, 1e-9)
}

func TestTierFromResponse_Speed(t *testing.T) {
	assert.False(t, tierFromResponse(nil, nil, nil).isFast)
	assert.False(t, tierFromResponse(nil, bifrost.Ptr("standard"), nil).isFast)
	assert.True(t, tierFromResponse(nil, bifrost.Ptr("fast"), nil).isFast)
}

func TestTierFromResponse_InferenceGeo(t *testing.T) {
	assert.Empty(t, tierFromResponse(nil, nil, nil).inferenceGeo)
	assert.Equal(t, "global", tierFromResponse(nil, nil, bifrost.Ptr("global")).inferenceGeo)
	assert.Equal(t, schemas.InferenceGeoUS, tierFromResponse(nil, nil, bifrost.Ptr("us")).inferenceGeo)
	assert.Equal(t, schemas.InferenceGeoUS, tierFromResponse(nil, nil, bifrost.Ptr(" US ")).inferenceGeo)
	assert.Equal(t, schemas.InferenceGeoEU, tierFromResponse(nil, nil, bifrost.Ptr("eu")).inferenceGeo)
}

// TestComputeTextCost_RegionalProcessingUplift verifies the regional processing
// uplift scales every token/cache cost for the region that served the request,
// leaves the flat per-search fee alone, and applies nothing for a region the
// row has no uplift for.
func TestComputeTextCost_RegionalProcessingUplift(t *testing.T) {
	p := chatPricing(0.00001, 0.00005)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.000001)
	p.WebSearchCostPerRequest = bifrost.Ptr(0.01)
	p.RegionalProcessingUpliftMultiplierUS = bifrost.Ptr(1.1)
	p.RegionalProcessingUpliftMultiplierEU = bifrost.Ptr(1.2)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:        1000, // 800 non-cached + 200 read
		CompletionTokens:    100,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 200},
		ToolUsage:           &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 1}},
	}
	tokenCost := 800*0.00001 + 200*0.000001 + 100*0.00005
	searchCost := 0.01

	cases := []struct {
		name string
		geo  string
		want float64
	}{
		{"us", schemas.InferenceGeoUS, tokenCost*1.1 + searchCost},
		{"eu", schemas.InferenceGeoEU, tokenCost*1.2 + searchCost},
		{"global endpoint", "", tokenCost + searchCost},
		{"region with no uplift", "jp", tokenCost + searchCost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeTextCostTotal(&p, usage, serviceTier{inferenceGeo: tc.geo})
			assert.InDelta(t, tc.want, got, 1e-12)
		})
	}

	// A row with only the US uplift bills EU traffic at list price.
	usOnly := chatPricing(0.00001, 0.00005)
	usOnly.RegionalProcessingUpliftMultiplierUS = bifrost.Ptr(1.1)
	plain := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100}
	assert.InDelta(t, 1000*0.00001+100*0.00005, computeTextCostTotal(&usOnly, plain, serviceTier{inferenceGeo: schemas.InferenceGeoEU}), 1e-12)
}

// TestRegionalMultiplier_USPrecedence verifies a US region reads the regional
// processing uplift first and falls back to the Anthropic inference geo column.
func TestRegionalMultiplier_USPrecedence(t *testing.T) {
	both := configstoreTables.TableModelPricing{
		RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.15),
		InferenceGeoUSMultiplier:             bifrost.Ptr(1.1),
	}
	assert.InDelta(t, 1.15, *regionalMultiplier(&both, schemas.InferenceGeoUS), 1e-12)

	anthropicOnly := configstoreTables.TableModelPricing{InferenceGeoUSMultiplier: bifrost.Ptr(1.1)}
	assert.InDelta(t, 1.1, *regionalMultiplier(&anthropicOnly, schemas.InferenceGeoUS), 1e-12)
	assert.Nil(t, regionalMultiplier(&anthropicOnly, schemas.InferenceGeoEU))
	assert.Nil(t, regionalMultiplier(&anthropicOnly, ""))
}

// regionalUpliftStore holds one OpenAI chat row with a US and an EU regional uplift.
func regionalUpliftStore(t *testing.T) *Store {
	t.Helper()
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-regional", "openai", "chat"): {
			Model:                                "gpt-regional",
			Provider:                             "openai",
			Mode:                                 "chat",
			InputCostPerToken:                    bifrost.Ptr(0.000002),
			OutputCostPerToken:                   bifrost.Ptr(0.000008),
			InputCostPerTokenBatches:             bifrost.Ptr(0.000001),
			OutputCostPerTokenBatches:            bifrost.Ptr(0.000004),
			RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.1),
			RegionalProcessingUpliftMultiplierEU: bifrost.Ptr(1.2),
		},
		makeKeyNormalized("embedding-regional", "openai", "embedding"): {
			Model:                                "embedding-regional",
			Provider:                             "openai",
			Mode:                                 "embedding",
			InputCostPerToken:                    bifrost.Ptr(0.0000001),
			RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.1),
			RegionalProcessingUpliftMultiplierEU: bifrost.Ptr(1.2),
		},
	})
}

// TestCalculateCost_RegionalProcessingFromResponse verifies a full response priced
// through CalculateCost bills the regional uplift of the region it reports, and the
// default price when it reports none.
func TestCalculateCost_RegionalProcessingFromResponse(t *testing.T) {
	s := regionalUpliftStore(t)
	chatResult := func(geo *string) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Model:        "gpt-regional",
			InferenceGeo: geo,
			Usage:        &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional"},
			},
		}}
	}

	// 1000 input tokens at $0.000002 plus 100 output tokens at $0.000008 is $0.0028.
	assert.InDelta(t, 0.0028, s.CalculateCost(chatResult(nil), nil), 1e-12)
	assert.InDelta(t, 0.00308, s.CalculateCost(chatResult(bifrost.Ptr("us")), nil), 1e-12)
	assert.InDelta(t, 0.00336, s.CalculateCost(chatResult(bifrost.Ptr("eu")), nil), 1e-12)
}

// TestCalculateCost_RegionalProcessingFromRoutingInfo verifies a response priced
// through CalculateCost bills the uplift of the region its attempt's provider
// configuration sent it to, and that a region the response reports itself wins.
func TestCalculateCost_RegionalProcessingFromRoutingInfo(t *testing.T) {
	s := regionalUpliftStore(t)
	const base = 1000*0.000002 + 100*0.000008
	chatResult := func(routingRegion schemas.ProcessingRegion, responseGeo *string) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Model:        "gpt-regional",
			InferenceGeo: responseGeo,
			Usage:        &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional", ProcessingRegion: routingRegion},
			},
		}}
	}
	responsesResult := func(routingRegion schemas.ProcessingRegion) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
			Model: "gpt-regional",
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ResponsesRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional", ProcessingRegion: routingRegion},
			},
		}}
	}

	assert.InDelta(t, base*1.1, s.CalculateCost(chatResult(schemas.ProcessingRegionUS, nil), nil), 1e-12)
	assert.InDelta(t, base*1.2, s.CalculateCost(chatResult(schemas.ProcessingRegionEU, nil), nil), 1e-12)
	assert.InDelta(t, base, s.CalculateCost(chatResult(schemas.ProcessingRegionNone, nil), nil), 1e-12)
	assert.InDelta(t, base*1.1, s.CalculateCost(responsesResult(schemas.ProcessingRegionUS), nil), 1e-12)
	// The provider's own report of where it served the request wins.
	assert.InDelta(t, base*1.2, s.CalculateCost(chatResult(schemas.ProcessingRegionUS, bifrost.Ptr("eu")), nil), 1e-12)
}

// TestCalculateCostForUsage_RegionalProcessing verifies usage priced on its own
// (billed usage on a failed request, batch results) applies the uplift of the
// region it carries.
func TestCalculateCostForUsage_RegionalProcessing(t *testing.T) {
	s := regionalUpliftStore(t)
	usage := func(geo *string) *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100, InferenceGeo: geo}
	}
	const base = 1000*0.000002 + 100*0.000008
	const batch = 1000*0.000001 + 100*0.000004

	assert.InDelta(t, base*1.1, s.CalculateCostForUsage(usage(bifrost.Ptr("us")), schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional"}, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	assert.InDelta(t, base, s.CalculateCostForUsage(usage(nil), schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional"}, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	assert.InDelta(t, batch*1.2, s.CalculateCostForUsage(usage(bifrost.Ptr("eu")), schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional"}, schemas.BatchResultsRequest, nil), 1e-12)

	details := s.CalculateBatchCostDetailsForUsage(usage(bifrost.Ptr("us")), schemas.OpenAI, "gpt-regional", schemas.ChatCompletionRequest, nil)
	assert.True(t, details.Priced)
	assert.InDelta(t, batch*1.1, details.Cost, 1e-12)

	const embedding = 1000 * 0.0000001
	assert.InDelta(t, embedding*1.2, s.CalculateCostForUsage(usage(bifrost.Ptr("eu")), schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "embedding-regional"}, schemas.EmbeddingRequest, nil), 1e-12)
	assert.InDelta(t, embedding, s.CalculateCostForUsage(usage(nil), schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "embedding-regional"}, schemas.EmbeddingRequest, nil), 1e-12)
}

// TestRegionalUpliftReachesEveryUsagePricedModality pins that every modality priced from usage
// scales by the regional processing uplift of the region it was served from, the way text does.
// Its request types are read from the dispatch switch in computeCostFromInput, so a modality added
// there fails here until it has a row: a compute call to check, or a reason it takes no uplift.
func TestRegionalUpliftReachesEveryUsagePricedModality(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		InputCostPerToken:                    bifrost.Ptr(0.000001),
		OutputCostPerToken:                   bifrost.Ptr(0.000002),
		InputCostPerTokenBatches:             bifrost.Ptr(0.0000005),
		OutputCostPerTokenBatches:            bifrost.Ptr(0.000001),
		InputCostPerAudioToken:               bifrost.Ptr(0.00001),
		OutputCostPerAudioToken:              bifrost.Ptr(0.00005),
		OutputCostPerImage:                   bifrost.Ptr(0.04),
		OutputCostPerVideoPerSecond:          bifrost.Ptr(0.001),
		RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.1),
	}
	usage := func() *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{PromptTokens: 2000, CompletionTokens: 500, TotalTokens: 2500}
	}
	text := func(tier serviceTier) *schemas.BifrostCost { return computeTextCost(&pricing, usage(), tier) }
	image := func(tier serviceTier) *schemas.BifrostCost {
		return computeImageCost(&pricing, &schemas.ImageUsage{OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2}}, "", "", tier)
	}
	video := func(tier serviceTier) *schemas.BifrostCost {
		seconds := 30
		return computeVideoCost(&pricing, usage(), &seconds, "", 1, tier)
	}
	uplifted := map[string]func(serviceTier) *schemas.BifrostCost{
		"ChatCompletionRequest": text,
		"TextCompletionRequest": text,
		"ResponsesRequest":      text,
		"RealtimeRequest":       text,
		"CompactionRequest":     text,
		"BatchResultsRequest": func(tier serviceTier) *schemas.BifrostCost {
			return computeBatchTextCost(&pricing, usage(), tier)
		},
		"EmbeddingRequest": func(tier serviceTier) *schemas.BifrostCost { return computeEmbeddingCost(&pricing, usage(), tier) },
		"RerankRequest":    func(tier serviceTier) *schemas.BifrostCost { return computeRerankCost(&pricing, usage(), tier) },
		"DecisionRequest":  func(tier serviceTier) *schemas.BifrostCost { return computeDecisionCost(&pricing, usage(), tier) },
		"SpeechRequest":    func(tier serviceTier) *schemas.BifrostCost { return computeSpeechCost(&pricing, usage(), nil, 0, tier) },
		"TranscriptionRequest": func(tier serviceTier) *schemas.BifrostCost {
			return computeTranscriptionCost(&pricing, usage(), nil, &schemas.TranscriptionUsageInputTokenDetails{AudioTokens: 1500, TextTokens: 500}, tier)
		},
		"ImageGenerationRequest": image,
		"ImageEditRequest":       image,
		"ImageVariationRequest":  image,
		"VideoGenerationRequest": video,
		"VideoRemixRequest":      video,
		"VideoEditRequest":       video,
	}
	notUplifted := map[string]string{
		"OCRRequest":             "a per-page fee, not model usage",
		"ContainerCreateRequest": "a per-session container fee, not model usage",
		"LiveRequest":            "a per-second billing window with no served tier; no live provider reports a processing region",
	}

	for _, requestType := range dispatchedRequestTypes(t) {
		if reason, ok := notUplifted[requestType]; ok {
			t.Logf("%s takes no regional uplift: %s", requestType, reason)
			continue
		}
		compute, ok := uplifted[requestType]
		if !ok {
			t.Errorf("%s is priced by computeCostFromInput but has no row here: check it applies the regional uplift, or list why it takes none", requestType)
			continue
		}
		base := compute(serviceTier{})
		regional := compute(serviceTier{inferenceGeo: schemas.InferenceGeoUS})
		if base == nil || base.TotalCost == 0 {
			t.Errorf("%s: the fixture prices nothing, so the uplift is not checked", requestType)
			continue
		}
		if regional == nil || math.Abs(regional.TotalCost-base.TotalCost*1.1) > 1e-12 {
			t.Errorf("%s: regional cost %v, want %v (1.1 x %v)", requestType, regional, base.TotalCost*1.1, base.TotalCost)
		}
	}
}

// dispatchedRequestTypes returns the request types named by the cases of computeCostFromInput's
// switch on requestType, read from cost.go.
func dispatchedRequestTypes(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "cost.go", nil, 0)
	require.NoError(t, err)
	var types []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "computeCostFromInput" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			if tag, ok := sw.Tag.(*ast.Ident); !ok || tag.Name != "requestType" {
				return true
			}
			for _, stmt := range sw.Body.List {
				for _, expr := range stmt.(*ast.CaseClause).List {
					if sel, ok := expr.(*ast.SelectorExpr); ok {
						types = append(types, sel.Sel.Name)
					}
				}
			}
			return false
		})
	}
	require.NotEmpty(t, types, "no requestType switch found in computeCostFromInput")
	return types
}

func TestComputeTextCost_With1hrCacheCreationTokens(t *testing.T) {
	// claude-3-5-sonnet-20241022-v2:0 on Bedrock:
	// input=$3/M, output=$15/M, cache_creation=$3.75/M, cache_creation_1hr=$7.50/M, cache_read=$0.3/M
	p := chatPricing(0.000003, 0.000015)
	p.CacheReadInputTokenCost = bifrost.Ptr(3e-7)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.0000075)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 1000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 600, // 600 at 1hr rate, 400 at standard rate
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Input (non-cached): (2000-1000)*0.000003 = 0.003
	// Cache creation (1hr): 600*0.0000075 = 0.0045
	// Cache creation (standard): 400*0.00000375 = 0.0015
	// Output: 500*0.000015 = 0.0075
	// Total: 0.003 + 0.0045 + 0.0015 + 0.0075 = 0.0165
	assert.InDelta(t, 0.0165, cost, 1e-12)
}

// OpenAI gpt-5.6+ 12h cache writes bill at cache_creation_input_token_cost_above_12hr (2.5x input);
// 30m writes at the standard write rate (1.25x).
func TestComputeTextCost_OpenAI12hCacheWriteTokens(t *testing.T) {
	p := chatPricing(0.000004, 0.00002)
	p.CacheReadInputTokenCost = bifrost.Ptr(4e-7)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.000005)
	p.CacheCreationInputTokenCostAbove12hr = bifrost.Ptr(0.00001)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     12000,
		CompletionTokens: 100,
		TotalTokens:      12100,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  4000,
			CachedWriteTokens: 7000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens30m: 3000,
				CachedWriteTokens12h: 4000,
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Ordinary: 1000*4e-6 = 0.004; read: 4000*4e-7 = 0.0016
	// 30m write: 3000*5e-6 = 0.015; 12h write: 4000*1e-5 = 0.04; output: 100*2e-5 = 0.002
	assert.InDelta(t, 0.0626, cost, 1e-12)
}

// Anthropic 1h and OpenAI 12h writes each bill at their own rate, never the other's.
func TestComputeTextCost_1hrAnd12hrCacheWritesUseSeparateRates(t *testing.T) {
	p := chatPricing(0.000004, 0.00002)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.000005)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.000008)
	p.CacheCreationInputTokenCostAbove12hr = bifrost.Ptr(0.00001)

	usage := func(oneHour, twelveHour int) *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{
			PromptTokens: 10000,
			TotalTokens:  10000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedWriteTokens: 4000,
				CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
					CachedWriteTokens1h:  oneHour,
					CachedWriteTokens12h: twelveHour,
				},
			},
		}
	}

	// Text: 6000*4e-6 = 0.024. 12h: 4000*1e-5 = 0.04.
	assert.InDelta(t, 0.064, computeTextCostTotal(&p, usage(0, 4000), serviceTier{}), 1e-12)
	// 1h: 4000*8e-6 = 0.032.
	assert.InDelta(t, 0.056, computeTextCostTotal(&p, usage(4000, 0), serviceTier{}), 1e-12)

	// Without an above_12hr rate, 12h writes fall back to the 30m write rate, not above_1hr.
	p.CacheCreationInputTokenCostAbove12hr = nil
	// 12h: 4000*5e-6 = 0.02.
	assert.InDelta(t, 0.044, computeTextCostTotal(&p, usage(0, 4000), serviceTier{}), 1e-12)
}

// gpt-5.6-sol 12h write rates from the OpenAI pricing page, by tier and 272k context.
func TestComputeTextCost_OpenAI12hCacheWriteTierRates(t *testing.T) {
	p := chatPricing(0.000004, 0.00002)
	p.InputCostPerTokenAbove272kTokens = bifrost.Ptr(0.000008)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.000005)
	p.CacheCreationInputTokenCostAbove12hr = bifrost.Ptr(0.00001)
	p.CacheCreationInputTokenCostAbove12hrAbove272kTokens = bifrost.Ptr(0.00002)
	p.CacheCreationInputTokenCostAbove12hrPriority = bifrost.Ptr(0.00002)
	p.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority = bifrost.Ptr(0.00004)
	p.CacheCreationInputTokenCostAbove12hrFlex = bifrost.Ptr(0.000005)
	p.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex = bifrost.Ptr(0.00001)

	cases := []struct {
		name   string
		tier   serviceTier
		prompt int
		want   float64
	}{
		{"standard/short", serviceTier{}, 10000, 0.00001},
		{"standard/long", serviceTier{}, 300000, 0.00002},
		{"priority/short", serviceTier{isPriority: true}, 10000, 0.00002},
		{"priority/long", serviceTier{isPriority: true}, 300000, 0.00004},
		{"flex/short", serviceTier{isFlex: true}, 10000, 0.000005},
		{"flex/long", serviceTier{isFlex: true}, 300000, 0.00001},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.want, tieredCacheCreationInputAbove12hrTokenRate(&p, tc.prompt, tc.tier), 1e-15)
		})
	}

	// gpt-6-astra ultrafast: 12h write $150/M short, $300/M above 272k.
	u := chatPricing(0.00001, 0.00005)
	u.CacheCreationInputTokenCostAbove12hr = bifrost.Ptr(0.000025)
	u.CacheCreationInputTokenCostUltrafast = bifrost.Ptr(0.000075)
	u.CacheCreationInputTokenCostAbove12hrUltrafast = bifrost.Ptr(0.00015)
	u.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast = bifrost.Ptr(0.0003)
	assert.InDelta(t, 0.00015, tieredCacheCreationInputAbove12hrTokenRate(&u, 10000, serviceTier{isUltrafast: true}), 1e-15)
	assert.InDelta(t, 0.0003, tieredCacheCreationInputAbove12hrTokenRate(&u, 300000, serviceTier{isUltrafast: true}), 1e-15)

	// Batch scales the long-context 12h rate by the batch/input ratio (0.5).
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 300000,
		TotalTokens:  300000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens:       1000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens12h: 1000},
		},
	}
	p.InputCostPerTokenBatches = bifrost.Ptr(0.000002)
	cost := computeBatchTextCost(&p, usage, serviceTier{})
	require.NotNil(t, cost)
	// Text: 299000*8e-6*0.5 = 1.196; 12h write: 1000*2e-5*0.5 = 0.01
	assert.InDelta(t, 1.206, cost.InputCost, 1e-9)
}

func TestComputeTextCost_StandardCacheCreationPricingLesserThan1hr(t *testing.T) {
	// Standard (5-min TTL) cache creation is cheaper than 1hr TTL cache creation.
	// 1hr rate ($7.50/M) is 2x the standard rate ($3.75/M).
	p := chatPricing(0.000003, 0.000015)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.0000075)

	base := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
	}

	usageStandard := *base
	usageStandard.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
		CachedWriteTokens: 1000,
	}

	usage1hr := *base
	usage1hr.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
		CachedWriteTokens: 1000,
		CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
			CachedWriteTokens1h: 1000, // all 1000 tokens at 1hr rate
		},
	}

	costStandard := computeTextCostTotal(&p, &usageStandard, serviceTier{})
	cost1hr := computeTextCostTotal(&p, &usage1hr, serviceTier{})

	assert.Less(t, costStandard, cost1hr, "standard cache creation should cost less than 1hr cache creation")
}

func TestComputeTextCost_1hrCacheCreationFallsBackToStandardWhenAbove1hrRateAbsent(t *testing.T) {
	// claude-3-5-haiku on Bedrock has no cache_creation_input_token_cost_above_1hr entry.
	// Tokens marked as 1hr cache writes must fall back to the standard cache creation rate.
	p := chatPricing(8e-7, 0.000004)
	p.CacheReadInputTokenCost = bifrost.Ptr(8e-8)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.000001)
	// CacheCreationInputTokenCostAbove1hr intentionally left nil

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 1000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 1000, // all 1hr tokens, but no above_1hr rate configured
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Input (non-cached): (2000-1000)*8e-7 = 0.0008
	// Cache creation (1hr fallback → standard 0.000001): 1000*0.000001 = 0.001
	// Output: 500*0.000004 = 0.002
	// Total: 0.0008 + 0.001 + 0.002 = 0.0038
	assert.InDelta(t, 0.0038, cost, 1e-12)
}

func TestComputeTextCost_CacheWriteTokenDetailsNil_FallsBackToStandardCreationRate(t *testing.T) {
	// CachedWriteTokens is set but CachedWriteTokenDetails is nil.
	// All write tokens must use the standard cache creation rate even though above_1hr is configured.
	p := chatPricing(0.000003, 0.000015)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.0000075) // present but must not be used

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens:       1000,
			CachedWriteTokenDetails: nil,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Input (non-cached): (2000-1000)*0.000003 = 0.003
	// Cache creation (standard, no 1hr details): 1000*0.00000375 = 0.00375
	// Output: 500*0.000015 = 0.0075
	// Total: 0.003 + 0.00375 + 0.0075 = 0.01425
	assert.InDelta(t, 0.01425, cost, 1e-12)
}

func TestComputeTextCost_CacheWriteTokenDetails1hZero_FallsBackToStandardCreationRate(t *testing.T) {
	// CachedWriteTokenDetails is present but CachedWriteTokens1h is 0 (e.g. all tokens
	// used 5-min TTL). All write tokens must use the standard cache creation rate.
	p := chatPricing(0.000003, 0.000015)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.0000075) // present but must not be used

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 1000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 0,
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Input (non-cached): (2000-1000)*0.000003 = 0.003
	// Cache creation (standard, 1h count is 0): 1000*0.00000375 = 0.00375
	// Output: 500*0.000015 = 0.0075
	// Total: 0.003 + 0.00375 + 0.0075 = 0.01425
	assert.InDelta(t, 0.01425, cost, 1e-12)
}

func TestComputeTextCost_1hrCacheCreationAbove200k_UsesAbove1hrAbove200kRate(t *testing.T) {
	// claude-3-5-sonnet-20241022-v2:0 on Bedrock has all four cache creation tiers.
	// When totalTokens > 200k and CachedWriteTokens1h > 0, the above_1hr_above_200k rate
	// ($15/M) must be used — the most specific tier wins.
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove200kTokens = bifrost.Ptr(0.0000075)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.0000075)
	p.CacheCreationInputTokenCostAbove1hrAbove200kTokens = bifrost.Ptr(0.000015)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     210000,
		CompletionTokens: 25000,
		TotalTokens:      235000, // input is above 200k threshold
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 10000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 10000,
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Input rate (>200k): 0.000006; output rate (>200k): 0.00003
	// Input (non-cached): (210000-10000)*0.000006 = 200000*0.000006 = 1.20
	// Cache creation 1hr above 200k: 10000*0.000015 = 0.15
	// Output: 25000*0.00003 = 0.75
	// Total: 1.20 + 0.15 + 0.75 = 2.10
	assert.InDelta(t, 2.10, cost, 1e-9)
}

func TestComputeTextCost_1hrCacheCreationAbove200k_FallsBackToAbove1hrWhenAbove200kRateAbsent(t *testing.T) {
	// When CacheCreationInputTokenCostAbove1hrAbove200kTokens is absent but
	// CacheCreationInputTokenCostAbove1hr is present, the 1hr rate must be used
	// even for >200k requests.
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.00000375)
	p.CacheCreationInputTokenCostAbove200kTokens = bifrost.Ptr(0.0000075)
	p.CacheCreationInputTokenCostAbove1hr = bifrost.Ptr(0.000009) // distinct from above_200k to make fallback unambiguous
	// CacheCreationInputTokenCostAbove1hrAbove200kTokens intentionally left nil

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     210000,
		CompletionTokens: 25000,
		TotalTokens:      235000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 10000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 10000,
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Cache creation 1hr (no above_200k_1hr rate, uses above_1hr): 10000*0.000009 = 0.09
	// Input (non-cached): 200000*0.000006 = 1.20
	// Output: 25000*0.00003 = 0.75
	// Total: 1.20 + 0.09 + 0.75 = 2.04
	assert.InDelta(t, 2.04, cost, 1e-9)
}

func TestComputeTextCost_1hrCacheCreationAbove200k_FallsBackToStandardAbove200kWhenNo1hrRates(t *testing.T) {
	// When neither above_1hr field is present, 1hr tokens on a >200k request fall back
	// to the standard above_200k cache creation rate.
	p := chatPricing(8e-7, 0.000004)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.0000016)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000008)
	p.CacheCreationInputTokenCost = bifrost.Ptr(0.000001)
	p.CacheCreationInputTokenCostAbove200kTokens = bifrost.Ptr(0.000002)
	// Neither CacheCreationInputTokenCostAbove1hr nor Above1hrAbove200k is set

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     210000,
		CompletionTokens: 25000,
		TotalTokens:      235000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokens: 10000,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens1h: 10000,
			},
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Cache creation (1hr → no 1hr rates → standard above_200k): 10000*0.000002 = 0.02
	// Input (non-cached): 200000*0.0000016 = 0.32
	// Output: 25000*0.000008 = 0.2
	// Total: 0.32 + 0.02 + 0.2 = 0.54
	assert.InDelta(t, 0.54, cost, 1e-9)
}

func TestComputeTextCost_Tiered200k(t *testing.T) {
	// Claude 3.5 Sonnet Bedrock 200k tier: input=$6/M, output=$30/M
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     210000,
		CompletionTokens: 30000,
		TotalTokens:      240000, // input is above 200k threshold
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses tiered rate since input > 200k
	// 210000 * 0.000006 + 30000 * 0.00003 = 1.26 + 0.90 = 2.16
	assert.InDelta(t, 2.16, cost, 1e-9)
}

func TestComputeTextCost_Below200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500, // Below 200k
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses base rate since input < 200k
	// 1000 * 0.000003 + 500 * 0.000015 = 0.003 + 0.0075 = 0.0105
	assert.InDelta(t, 0.0105, cost, 1e-12)
}

func TestComputeTextCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     180000,
		CompletionTokens: 30000,
		TotalTokens:      210000, // total is above 200k, input is not
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses base rates because long-context tiers are selected by input tokens.
	// 180000 * 0.000003 + 30000 * 0.000015 = 0.54 + 0.45 = 0.99
	assert.InDelta(t, 0.99, cost, 1e-9)
}

func TestComputeTextCost_Tiered272k(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = new(0.000006)
	p.OutputCostPerTokenAbove200kTokens = new(0.00003)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000, // input is above 272k threshold
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses 272k tiered rate since input > 272k
	// 280000 * 0.000009 + 30000 * 0.000045 = 2.52 + 1.35 = 3.87
	assert.InDelta(t, 3.87, cost, 1e-9)
}

func TestComputeTextCost_Between200kAnd272kUses200kRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = new(0.000006)
	p.OutputCostPerTokenAbove200kTokens = new(0.00003)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     230000,
		CompletionTokens: 30000,
		TotalTokens:      260000, // input is between 200k and 272k
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses 200k tiered rate since input > 200k but <= 272k
	// 230000 * 0.000006 + 30000 * 0.00003 = 1.38 + 0.90 = 2.28
	assert.InDelta(t, 2.28, cost, 1e-9)
}

func TestComputeTextCost_272kTierWithCacheRead(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)
	p.CacheReadInputTokenCost = new(0.0000003)
	p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000, // input is above 272k
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 50000,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Non-cached input: (280000-50000) * 0.000009 = 230000 * 0.000009 = 2.07
	// Cached read: 50000 * 0.0000009 = 0.045
	// Output: 30000 * 0.000045 = 1.35
	// Total: 2.07 + 0.045 + 1.35 = 3.465
	assert.InDelta(t, 3.465, cost, 1e-9)
}

// Claude Haiku 5.5 bills every token category at the higher rate once the
// prompt exceeds 100k tokens. The row is the datasheet entry as published.
func TestComputeTextCost_Haiku55Tiered100k(t *testing.T) {
	var entry Entry
	require.NoError(t, json.Unmarshal([]byte(`{
		"provider": "anthropic",
		"mode": "chat",
		"input_cost_per_token": 1e-07,
		"output_cost_per_token": 5e-07,
		"cache_creation_input_token_cost": 1.25e-07,
		"cache_creation_input_token_cost_above_1hr": 2e-07,
		"cache_read_input_token_cost": 1e-08,
		"input_cost_per_token_batches": 5e-08,
		"output_cost_per_token_batches": 2.5e-07,
		"input_cost_per_token_above_100k_tokens": 5e-07,
		"output_cost_per_token_above_100k_tokens": 2.5e-06,
		"cache_creation_input_token_cost_above_100k_tokens": 6.25e-07,
		"cache_creation_input_token_cost_above_1hr_above_100k_tokens": 1e-06,
		"cache_read_input_token_cost_above_100k_tokens": 5e-08,
		"input_cost_per_token_batches_above_100k_tokens": 2.5e-07,
		"output_cost_per_token_batches_above_100k_tokens": 1.25e-06,
		"inference_geo_us_multiplier": 1.1
	}`), &entry))
	pricing := convertEntryToTablePricing("claude-haiku-5-5", entry)

	// 40k cache read, 20k 5m write, 10k 1h write, 2k output; the rest is uncached input.
	usageFor := func(promptTokens int) *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{
			PromptTokens:     promptTokens,
			CompletionTokens: 2_000,
			TotalTokens:      promptTokens + 2_000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedReadTokens:  40_000,
				CachedWriteTokens: 30_000,
				CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
					CachedWriteTokens5m: 20_000,
					CachedWriteTokens1h: 10_000,
				},
			},
		}
	}

	tests := []struct {
		name         string
		promptTokens int
		want         float64
	}{
		// 30_000*1e-7 + 40_000*1e-8 + 20_000*1.25e-7 + 10_000*2e-7 + 2_000*5e-7
		{name: "exactly 100k uses base rates", promptTokens: 100_000, want: 0.0089},
		// 30_001*5e-7 + 40_000*5e-8 + 20_000*6.25e-7 + 10_000*1e-6 + 2_000*2.5e-6
		{name: "one token over 100k uses above-100k rates", promptTokens: 100_001, want: 0.0445005},
		// 80_000*5e-7 + 40_000*5e-8 + 20_000*6.25e-7 + 10_000*1e-6 + 2_000*2.5e-6
		{name: "150k uses above-100k rates", promptTokens: 150_000, want: 0.0695},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, computeTextCostTotal(&pricing, usageFor(tt.promptTokens), serviceTier{}), 1e-12)
		})
	}

	t.Run("breakdown above 100k", func(t *testing.T) {
		cost := computeTextCost(&pricing, usageFor(150_000), serviceTier{})
		require.NotNil(t, cost)
		require.NotNil(t, cost.InputCostDetails)
		assert.InDelta(t, 0.04, cost.InputCostDetails.TextCost, 1e-12)
		assert.InDelta(t, 0.002, cost.InputCostDetails.CachedReadCost, 1e-12)
		assert.InDelta(t, 0.0225, cost.InputCostDetails.CachedWriteCost, 1e-12)
		assert.InDelta(t, 0.005, cost.OutputCost, 1e-12)
	})

	t.Run("inference_geo us stacks on above-100k rates", func(t *testing.T) {
		got := computeTextCostTotal(&pricing, usageFor(150_000), serviceTier{inferenceGeo: schemas.InferenceGeoUS})
		assert.InDelta(t, 0.0695*1.1, got, 1e-12)
	})

	t.Run("batch stacks with above-100k rates", func(t *testing.T) {
		s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
			makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
		})
		below := s.CalculateBatchCostDetailsForUsage(usageFor(100_000), schemas.Anthropic, "claude-haiku-5-5", schemas.ChatCompletionRequest, nil)
		require.True(t, below.Priced)
		assert.InDelta(t, 0.0089*0.5, below.Cost, 1e-12)

		// Batch ratio 0.5: 80_000*2.5e-7 + 40_000*2.5e-8 + 20_000*3.125e-7 + 10_000*5e-7 + 2_000*1.25e-6
		above := s.CalculateBatchCostDetailsForUsage(usageFor(150_000), schemas.Anthropic, "claude-haiku-5-5", schemas.ChatCompletionRequest, nil)
		require.True(t, above.Priced)
		assert.InDelta(t, 0.03475, above.Cost, 1e-12)
	})
}

func TestComputeTextCost_SearchQueryCost(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.WebSearchCostPerRequest = bifrost.Ptr(0.01) // $0.01 per web search request

	numQueries := 3
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		ToolUsage:        &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: numQueries}},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// 1000*0.000003 + 500*0.000015 + 3*0.01 = 0.003 + 0.0075 + 0.03 = 0.0405
	assert.InDelta(t, 0.0405, cost, 1e-12)
}

func TestComputeTextCost_LegacySearchContextRateNotPriced(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.SearchContextCostPerQuery = bifrost.Ptr(0.01)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		ToolUsage:        &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: 3}},
	}

	// Only web_search_cost_per_request prices web search; the legacy rate is folded in at unmarshal.
	assert.InDelta(t, 0.0105, computeTextCostTotal(&p, usage, serviceTier{}), 1e-12)
}

func TestEntryUnmarshal_WebSearchCostPerRequestFallsBackToSearchContext(t *testing.T) {
	var legacy Entry
	require.NoError(t, json.Unmarshal([]byte(`{"search_context_cost_per_query":{"search_context_size_low":0.01,"search_context_size_medium":0.01,"search_context_size_high":0.01}}`), &legacy))
	require.NotNil(t, legacy.WebSearchCostPerRequest)
	assert.InDelta(t, 0.01, *legacy.WebSearchCostPerRequest, 1e-12)

	var explicit Entry
	require.NoError(t, json.Unmarshal([]byte(`{"web_search_cost_per_request":0.02,"search_context_cost_per_query":{"search_context_size_medium":0.01}}`), &explicit))
	require.NotNil(t, explicit.WebSearchCostPerRequest)
	assert.InDelta(t, 0.02, *explicit.WebSearchCostPerRequest, 1e-12)

	var none Entry
	require.NoError(t, json.Unmarshal([]byte(`{"input_cost_per_token":0.001}`), &none))
	assert.Nil(t, none.WebSearchCostPerRequest)
}

// The datasheet's regional processing uplift keys parse onto the entry and carry
// into the stored pricing row and back.
func TestEntryUnmarshal_RegionalProcessingUplift(t *testing.T) {
	var entry Entry
	require.NoError(t, json.Unmarshal([]byte(`{"input_cost_per_token":0.000002,"regional_processing_uplift_multiplier_us":1.1,"regional_processing_uplift_multiplier_eu":1.2}`), &entry))
	require.NotNil(t, entry.RegionalProcessingUpliftMultiplierUS)
	assert.InDelta(t, 1.1, *entry.RegionalProcessingUpliftMultiplierUS, 1e-12)
	require.NotNil(t, entry.RegionalProcessingUpliftMultiplierEU)
	assert.InDelta(t, 1.2, *entry.RegionalProcessingUpliftMultiplierEU, 1e-12)

	row := convertEntryToTablePricing("gpt-5.4", entry)
	require.NotNil(t, row.RegionalProcessingUpliftMultiplierUS)
	assert.InDelta(t, 1.1, *row.RegionalProcessingUpliftMultiplierUS, 1e-12)
	require.NotNil(t, row.RegionalProcessingUpliftMultiplierEU)
	assert.InDelta(t, 1.2, *row.RegionalProcessingUpliftMultiplierEU, 1e-12)

	back := convertTablePricingToEntry(&row)
	require.NotNil(t, back.RegionalProcessingUpliftMultiplierUS)
	assert.InDelta(t, 1.1, *back.RegionalProcessingUpliftMultiplierUS, 1e-12)
	require.NotNil(t, back.RegionalProcessingUpliftMultiplierEU)
	assert.InDelta(t, 1.2, *back.RegionalProcessingUpliftMultiplierEU, 1e-12)
}

func TestComputeTextCost_DeprecatedNumSearchQueriesNotPriced(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.WebSearchCostPerRequest = bifrost.Ptr(0.01)

	numQueries := 3
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
			NumSearchQueries: &numQueries,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Only tokens: 0.003 + 0.0075; search is billed from ToolUsage alone.
	assert.InDelta(t, 0.0105, cost, 1e-12)
}

func TestComputeTextCost_NoCacheRateFallsBackToBaseInputRate(t *testing.T) {
	// If cache rate fields are nil, tieredCacheReadInputTokenRate falls back to base InputCostPerToken
	p := chatPricing(0.000005, 0.000015)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 400,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Non-cached prompt: (1000-400)*0.000005 = 600*0.000005 = 0.003
	// Cached prompt: 400 tokens at base input rate (no cache rate set) = 400*0.000005 = 0.002
	// Output: 500*0.000015 = 0.0075
	// Total: 0.003 + 0.002 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

// =========================================================================
// 2. computeEmbeddingCost — unit tests
// =========================================================================

func TestComputeEmbeddingCost_Basic(t *testing.T) {
	// Titan Embed Text v1: $0.1/M input
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.0000001),
		OutputCostPerToken: bifrost.Ptr(0.0),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 5000,
		TotalTokens:  5000,
	}
	cost := computeEmbeddingCostTotal(&p, usage, serviceTier{})
	// 5000 * 0.0000001 = 0.0005
	assert.InDelta(t, 0.0005, cost, 1e-12)
}

func TestComputeEmbeddingCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                bifrost.Ptr(0.000003),
		InputCostPerTokenAbove200kTokens: bifrost.Ptr(0.000006),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 180000,
		TotalTokens:  210000,
	}

	cost := computeEmbeddingCostTotal(&p, usage, serviceTier{})

	assert.InDelta(t, 180000*0.000003, cost, 1e-9)
}

func TestComputeEmbeddingCost_NilUsage(t *testing.T) {
	p := configstoreTables.TableModelPricing{InputCostPerToken: new(0.0000001)}
	assert.Equal(t, 0.0, computeEmbeddingCostTotal(&p, nil, serviceTier{}))
}

// =========================================================================
// 3. computeRerankCost — unit tests
// =========================================================================

func TestComputeRerankCost_Basic(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000001),
		OutputCostPerToken: bifrost.Ptr(0.000002),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 100,
		TotalTokens:      2100,
	}
	cost := computeRerankCostTotal(&p, usage, serviceTier{})
	// 2000*0.000001 + 100*0.000002 = 0.002 + 0.0002 = 0.0022
	assert.InDelta(t, 0.0022, cost, 1e-12)
}

func TestComputeRerankCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     180000,
		CompletionTokens: 30000,
		TotalTokens:      210000,
	}

	cost := computeRerankCostTotal(&p, usage, serviceTier{})

	assert.InDelta(t, 180000*0.000003+30000*0.000015, cost, 1e-9)
}

func TestComputeRerankCost_WithSearchCost(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:       bifrost.Ptr(0.0),
		OutputCostPerToken:      bifrost.Ptr(0.0),
		WebSearchCostPerRequest: bifrost.Ptr(0.001),
	}
	numQueries := 5
	usage := &schemas.BifrostLLMUsage{
		ToolUsage: &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: numQueries}},
	}
	cost := computeRerankCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, 0.005, cost, 1e-12)
}

// TestComputeRerankCost_BreakdownDetails asserts rerank surfaces the output-side
// SearchQueriesCost (billed on output, matching computeTextCost) rather than
// folding it into a bare OutputCost total.
func TestComputeRerankCost_BreakdownDetails(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:       bifrost.Ptr(0.001),
		OutputCostPerToken:      bifrost.Ptr(0.002),
		WebSearchCostPerRequest: bifrost.Ptr(0.001),
	}
	numQueries := 3
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     10,
		CompletionTokens: 5,
		ToolUsage:        &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: numQueries}},
	}
	cost := computeRerankCost(&p, usage, serviceTier{})
	require.NotNil(t, cost)
	require.NotNil(t, cost.InputCostDetails)
	require.NotNil(t, cost.OutputCostDetails)
	assert.InDelta(t, 0.01, cost.InputCost, 1e-12)   // 10 * 0.001
	assert.InDelta(t, 0.013, cost.OutputCost, 1e-12) // 5*0.002 + 3*0.001
	assert.InDelta(t, 0.023, cost.TotalCost, 1e-12)  // input + output
	assert.InDelta(t, 0.01, cost.InputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 0.01, cost.OutputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 0.003, cost.OutputCostDetails.SearchQueriesCost, 1e-12)
}

// TestComputeSpeechCost_BreakdownDetails asserts TTS splits text input / audio output.
func TestComputeSpeechCost_BreakdownDetails(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:       bifrost.Ptr(0.000001),
		OutputCostPerAudioToken: bifrost.Ptr(0.00005),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     200,
		CompletionTokens: 100,
		TotalTokens:      300,
	}
	cost := computeSpeechCost(&p, usage, nil, 0, serviceTier{})
	require.NotNil(t, cost)
	require.NotNil(t, cost.InputCostDetails)
	require.NotNil(t, cost.OutputCostDetails)
	assert.InDelta(t, 0.0002, cost.InputCostDetails.TextCost, 1e-12)  // 200 * 0.000001
	assert.InDelta(t, 0.005, cost.OutputCostDetails.AudioCost, 1e-12) // 100 * 0.00005
	assert.Zero(t, cost.OutputCostDetails.TextCost)
}

// TestComputeTranscriptionCost_BreakdownDetails asserts STT splits audio input / text
// output, and that a mixed audio+text input reconciles AudioCost + TextCost to the total.
func TestComputeTranscriptionCost_BreakdownDetails(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:      bifrost.Ptr(0.000005),
		OutputCostPerToken:     bifrost.Ptr(0.000015),
		InputCostPerAudioToken: bifrost.Ptr(0.00001),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
	}
	audioDetails := &schemas.TranscriptionUsageInputTokenDetails{
		AudioTokens: 1500,
		TextTokens:  500,
	}
	cost := computeTranscriptionCost(&p, usage, nil, audioDetails, serviceTier{})
	require.NotNil(t, cost)
	require.NotNil(t, cost.InputCostDetails)
	require.NotNil(t, cost.OutputCostDetails)
	assert.InDelta(t, 0.015, cost.InputCostDetails.AudioCost, 1e-12)  // 1500 * 0.00001
	assert.InDelta(t, 0.0025, cost.InputCostDetails.TextCost, 1e-12)  // 500 * 0.000005
	assert.InDelta(t, 0.0075, cost.OutputCostDetails.TextCost, 1e-12) // 500 * 0.000015
	// Details reconcile with the authoritative side totals.
	assert.InDelta(t, cost.InputCost, cost.InputCostDetails.AudioCost+cost.InputCostDetails.TextCost, 1e-12)
}

func TestComputeRerankCost_NilUsage(t *testing.T) {
	p := configstoreTables.TableModelPricing{InputCostPerToken: new(0.001)}
	assert.Equal(t, 0.0, computeRerankCostTotal(&p, nil, serviceTier{}))
}

// TestComputeCost_MultiModalBreakdown asserts that non-text modalities also
// populate the input/output split (not just the total), so per-model quota
// aggregation attributes their cost to the right buckets. Cache stays text-only.
func TestComputeCost_MultiModalBreakdown(t *testing.T) {
	// Embedding: input-only — the whole cost lands in InputTokensCost.
	embPricing := configstoreTables.TableModelPricing{InputCostPerToken: bifrost.Ptr(0.0000001)}
	emb := computeEmbeddingCost(&embPricing, &schemas.BifrostLLMUsage{PromptTokens: 5000, TotalTokens: 5000}, serviceTier{})
	require.NotNil(t, emb)
	assert.InDelta(t, 0.0005, emb.InputCost, 1e-12)
	assert.Zero(t, emb.OutputCost)
	assert.InDelta(t, emb.InputCost, emb.TotalCost, 1e-12)

	// Rerank: input + output, and search queries billed on the output side.
	rerankPricing := chatPricing(0.000002, 0.000004)
	rr := computeRerankCost(&rerankPricing, &schemas.BifrostLLMUsage{
		PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
	}, serviceTier{})
	require.NotNil(t, rr)
	assert.InDelta(t, 1000*0.000002, rr.InputCost, 1e-12)
	assert.InDelta(t, 500*0.000004, rr.OutputCost, 1e-12)
	assert.InDelta(t, rr.InputCost+rr.OutputCost, rr.TotalCost, 1e-12)

	// Image: input + output tokens split.
	imgPricing := chatPricing(0.000002, 0.000008)
	img := computeImageCost(&imgPricing, &schemas.ImageUsage{
		InputTokens:  1000,
		OutputTokens: 200,
		TotalTokens:  1200,
	}, "", "", serviceTier{})
	require.NotNil(t, img)
	assert.InDelta(t, 1000*0.000002, img.InputCost, 1e-12)
	assert.InDelta(t, 200*0.000008, img.OutputCost, 1e-12)
	assert.InDelta(t, img.InputCost+img.OutputCost, img.TotalCost, 1e-12)
}

// =========================================================================
// 4. computeSpeechCost — unit tests
// =========================================================================

func TestComputeSpeechCost_TokensPreferredOverDuration(t *testing.T) {
	// TTS: input=text tokens, output=audio tokens (preferred over per-second)
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:   bifrost.Ptr(0.0000025),
		OutputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerSecond: bifrost.Ptr(0.00025),
	}
	seconds := 60.0
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 200,
		TotalTokens:      300,
	}
	cost := computeSpeechCostTotal(&p, usage, &seconds, 0, serviceTier{})
	// Input: 100 text tokens * $0.0000025 = $0.00025
	// Output: 200 audio tokens present → uses token rate $0.00001, NOT per-second
	//         200 * $0.00001 = $0.002
	// Total: $0.00225
	assert.InDelta(t, 0.00225, cost, 1e-12)
}

func TestComputeSpeechCost_OutputFallsBackToPerSecond(t *testing.T) {
	// TTS: no output tokens → falls back to per-second output pricing
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:   bifrost.Ptr(0.000001),
		OutputCostPerToken:  bifrost.Ptr(0.000002),
		OutputCostPerSecond: bifrost.Ptr(0.0001),
	}
	seconds := 120.0
	usage := &schemas.BifrostLLMUsage{PromptTokens: 500}
	cost := computeSpeechCostTotal(&p, usage, &seconds, 0, serviceTier{})
	// Input: 500 * $0.000001 = $0.0005
	// Output: no CompletionTokens → falls back to 120 * $0.0001 = $0.012
	// Total: $0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestComputeSpeechCost_OutputAudioTokenRate(t *testing.T) {
	// TTS: output uses OutputCostPerAudioToken when available
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:       bifrost.Ptr(0.000001),
		OutputCostPerToken:      bifrost.Ptr(0.000002),
		OutputCostPerAudioToken: bifrost.Ptr(0.00005),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     200,
		CompletionTokens: 100,
		TotalTokens:      300,
	}
	cost := computeSpeechCostTotal(&p, usage, nil, 0, serviceTier{})
	// Input: 200 * $0.000001 = $0.0002
	// Output: 100 * $0.00005 = $0.005 (OutputCostPerAudioToken preferred)
	// Total: $0.0052
	assert.InDelta(t, 0.0052, cost, 1e-12)
}

func TestComputeSpeechCost_TokenFallback(t *testing.T) {
	p := chatPricing(0.000005, 0.000015)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}
	cost := computeSpeechCostTotal(&p, usage, nil, 0, serviceTier{}) // No audio seconds → token fallback
	// 1000*0.000005 + 500*0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

// A token-billed TTS model (Gemini TTS, gpt-4o-mini-tts) has no per-character rate; the input is the
// tokens the provider reported, not the character count times a per-token price.
func TestComputeSpeechCost_ReportedTokensBeatCharactersWithoutPerCharacterRate(t *testing.T) {
	p := chatPricing(0.0000005, 0.00001)
	usage := &schemas.BifrostLLMUsage{PromptTokens: 15, CompletionTokens: 100, TotalTokens: 115}

	cost := computeSpeechCostTotal(&p, usage, nil, 77, serviceTier{})

	assert.InDelta(t, 15*0.0000005+100*0.00001, cost, 1e-12)
}

func TestComputeSpeechCost_PerCharacterRateStillWins(t *testing.T) {
	p := chatPricing(0.0000005, 0.00001)
	p.InputCostPerCharacter = bifrost.Ptr(0.00003)
	usage := &schemas.BifrostLLMUsage{PromptTokens: 15, CompletionTokens: 100, TotalTokens: 115}

	cost := computeSpeechCostTotal(&p, usage, nil, 77, serviceTier{})

	assert.InDelta(t, 77*0.00003+100*0.00001, cost, 1e-12)
}

func TestComputeSpeechCost_CharactersAreUsedWhenNoTokensAreReported(t *testing.T) {
	p := chatPricing(0.0000005, 0.00001)
	usage := &schemas.BifrostLLMUsage{CompletionTokens: 100, TotalTokens: 100}

	cost := computeSpeechCostTotal(&p, usage, nil, 77, serviceTier{})

	assert.InDelta(t, 77*0.0000005+100*0.00001, cost, 1e-12)
}

func TestComputeSpeechCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     180000,
		CompletionTokens: 30000,
		TotalTokens:      210000,
	}

	cost := computeSpeechCostTotal(&p, usage, nil, 0, serviceTier{})

	assert.InDelta(t, 180000*0.000003+30000*0.000015, cost, 1e-9)
}

func TestComputeSpeechCost_NilUsageNilSeconds(t *testing.T) {
	p := chatPricing(0.000005, 0.000015)
	assert.Equal(t, 0.0, computeSpeechCostTotal(&p, nil, nil, 0, serviceTier{}))
}

// =========================================================================
// 5. computeTranscriptionCost — unit tests
// =========================================================================

func TestComputeTranscriptionCost_DurationBased(t *testing.T) {
	// assemblyai/nano: input_cost_per_second=0.00010278
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.0),
		OutputCostPerToken: bifrost.Ptr(0.0),
		InputCostPerSecond: bifrost.Ptr(0.00010278),
	}
	seconds := 300.0 // 5 minutes
	cost := computeTranscriptionCostTotal(&p, nil, &seconds, nil, serviceTier{})
	// 300 * 0.00010278 = 0.030834
	assert.InDelta(t, 0.030834, cost, 1e-9)
}

func TestComputeTranscriptionCost_AudioTokenDetails(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:      bifrost.Ptr(0.000005),
		OutputCostPerToken:     bifrost.Ptr(0.000015),
		InputCostPerAudioToken: bifrost.Ptr(0.00001),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     2000,
		CompletionTokens: 500,
		TotalTokens:      2500,
	}
	audioDetails := &schemas.TranscriptionUsageInputTokenDetails{
		AudioTokens: 1500,
		TextTokens:  500,
	}
	cost := computeTranscriptionCostTotal(&p, usage, nil, audioDetails, serviceTier{})
	// Audio: 1500*0.00001 = 0.015
	// Text:  500*0.000005 = 0.0025
	// Output: 500*0.000015 = 0.0075
	// Total: 0.025
	assert.InDelta(t, 0.025, cost, 1e-12)
}

func TestComputeTranscriptionCost_TokenFallback(t *testing.T) {
	p := chatPricing(0.000005, 0.000015)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 200,
		TotalTokens:      1200,
	}
	cost := computeTranscriptionCostTotal(&p, usage, nil, nil, serviceTier{})
	// 1000*0.000005 + 200*0.000015 = 0.005 + 0.003 = 0.008
	assert.InDelta(t, 0.008, cost, 1e-12)
}

func TestComputeTranscriptionCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     180000,
		CompletionTokens: 30000,
		TotalTokens:      210000,
	}

	cost := computeTranscriptionCostTotal(&p, usage, nil, nil, serviceTier{})

	assert.InDelta(t, 180000*0.000003+30000*0.000015, cost, 1e-9)
}

func TestComputeTranscriptionCost_TokenDetailsPreferredOverDuration(t *testing.T) {
	// STT: audio token details present → uses tokens, not per-second
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:          bifrost.Ptr(0.000005),
		OutputCostPerToken:         bifrost.Ptr(0.0),
		InputCostPerAudioPerSecond: bifrost.Ptr(0.0001),
		InputCostPerAudioToken:     bifrost.Ptr(0.00001),
	}
	seconds := 60.0
	audioDetails := &schemas.TranscriptionUsageInputTokenDetails{
		AudioTokens: 5000,
		TextTokens:  1000,
	}
	cost := computeTranscriptionCostTotal(&p, nil, &seconds, audioDetails, serviceTier{})
	// Input: audio token details present → tokens preferred over per-second
	//   5000 audio * $0.00001 = $0.05
	//   1000 text  * $0.000005 = $0.005
	// Output: nil usage → $0
	// Total: $0.055
	assert.InDelta(t, 0.055, cost, 1e-12)
}

func TestComputeTranscriptionCost_DurationFallbackWhenNoTokens(t *testing.T) {
	// STT: no audio token details, no prompt tokens → falls back to per-second
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:          bifrost.Ptr(0.000005),
		OutputCostPerToken:         bifrost.Ptr(0.000015),
		InputCostPerAudioPerSecond: bifrost.Ptr(0.0001),
	}
	seconds := 60.0
	usage := &schemas.BifrostLLMUsage{
		CompletionTokens: 200,
		TotalTokens:      200,
	}
	cost := computeTranscriptionCostTotal(&p, usage, &seconds, nil, serviceTier{})
	// Input: no audio details, PromptTokens=0 → falls back to 60 * $0.0001 = $0.006
	// Output: 200 * $0.000015 = $0.003
	// Total: $0.009
	assert.InDelta(t, 0.009, cost, 1e-12)
}

// =========================================================================
// 6. computeImageCost — unit tests
// =========================================================================

func TestComputeImageCost_PerImage(t *testing.T) {
	// dall-e-3 (aiml): output_cost_per_image=$0.052
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.0),
		OutputCostPerToken: bifrost.Ptr(0.0),
		OutputCostPerImage: bifrost.Ptr(0.052),
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{
			NImages: 2,
		},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 2 * 0.052 = 0.104
	assert.InDelta(t, 0.104, cost, 1e-12)
}

func TestComputeImageCost_PerImageDefaultsToOne(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerImage: bifrost.Ptr(0.052),
	}
	usage := &schemas.ImageUsage{} // No token details → defaults to 1 image
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	assert.InDelta(t, 0.052, cost, 1e-12)
}

func TestComputeImageCost_TokenBased(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
	}
	usage := &schemas.ImageUsage{
		InputTokens:  1000,
		OutputTokens: 500,
		TotalTokens:  1500,
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1000*0.000005 + 500*0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestComputeImageCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.ImageUsage{
		InputTokens:  180000,
		OutputTokens: 30000,
		TotalTokens:  210000,
	}

	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})

	assert.InDelta(t, 180000*0.000003+30000*0.000015, cost, 1e-9)
}

func TestComputeImageCost_DerivesTierTokensFromTotalMinusOutputWhenInputMissing(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.ImageUsage{
		OutputTokens: 30000,
		TotalTokens:  240000, // derived input = 210000, so output uses long-context rate
	}

	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})

	assert.InDelta(t, 30000*0.00003, cost, 1e-9)
}

func TestComputeImageCost_DoesNotUseBareTotalTokensAsInputTierTokens(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.OutputCostPerImage = bifrost.Ptr(0.05)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.ImageUsage{
		TotalTokens: 210000, // no input/output split; total includes output, so do not use it as input
	}

	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})

	assert.InDelta(t, 0.05, cost, 1e-9)
}

func TestComputeImageCost_TokenBasedWithDetails(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
	}
	usage := &schemas.ImageUsage{
		InputTokens:  2000,
		OutputTokens: 1000,
		TotalTokens:  3000,
		InputTokensDetails: &schemas.ImageTokenDetails{
			TextTokens:  500,
			ImageTokens: 1500,
		},
		OutputTokensDetails: &schemas.ImageTokenDetails{
			TextTokens:  200,
			ImageTokens: 800,
		},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// Input: (500+1500)*0.000005 = 2000*0.000005 = 0.01
	// Output: (200+800)*0.000015 = 1000*0.000015 = 0.015
	// Total: 0.025
	assert.InDelta(t, 0.025, cost, 1e-12)
}

func TestComputeImageCost_UnattributedOutputTokensBillAsText(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
	}
	// Gemini reports thinking tokens in candidatesTokenCount but not in the per-modality details
	usage := &schemas.ImageUsage{
		OutputTokens:        1257,
		TotalTokens:         1265,
		OutputTokensDetails: &schemas.ImageTokenDetails{ImageTokens: 1120},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1120*0.00006 + 137*0.000003
	assert.InDelta(t, 0.067611, cost, 1e-12)
}

func TestComputeImageCost_ReasoningTokensBillWhenOutputBelowImageDetail(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
	}
	// Live gemini-3.1-flash-image usage: 318 candidates + 372 thoughts, yet 1120 IMAGE tokens in the details
	usage := &schemas.ImageUsage{
		OutputTokens:        690,
		TotalTokens:         698,
		OutputTokensDetails: &schemas.ImageTokenDetails{ImageTokens: 1120, ReasoningTokens: 372},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1120*0.00006 + 372*0.000003
	assert.InDelta(t, 0.068316, cost, 1e-12)
}

func TestComputeImageCost_TextDetailAndReasoningBothBillAsText(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
	}
	// 418 candidates (100 TEXT, rest below the 1120 IMAGE detail) + 372 thoughts
	usage := &schemas.ImageUsage{
		OutputTokens:        790,
		OutputTokensDetails: &schemas.ImageTokenDetails{ImageTokens: 1120, TextTokens: 100, ReasoningTokens: 372},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1120*0.00006 + (100+372)*0.000003
	assert.InDelta(t, 0.068616, cost, 1e-12)
}

func TestComputeImageCost_ReasoningOnlyDetailsKeepTokenPricing(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
		OutputCostPerImage:      bifrost.Ptr(0.045),
	}
	// Gemini usage with thoughtsTokenCount but no candidatesTokensDetails: 1120 candidates + 300 thoughts
	usage := &schemas.ImageUsage{
		OutputTokens:        1420,
		OutputTokensDetails: &schemas.ImageTokenDetails{ReasoningTokens: 300},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1120*0.00006 + 300*0.000003, not the 0.045 per-image fallback
	assert.InDelta(t, 0.0681, cost, 1e-12)
}

func TestComputeImageCost_ReasoningWithoutImageTokenRateKeepsPerImageCharge(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken: bifrost.Ptr(0.000003),
		OutputCostPerImage: bifrost.Ptr(0.045),
	}
	// Two images, 1120 candidates, 300 thoughts, and a row with no image-token rate
	usage := &schemas.ImageUsage{
		OutputTokens:        1420,
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2, ReasoningTokens: 300},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 2*0.045 + 300*0.000003
	assert.InDelta(t, 0.0909, cost, 1e-12)
}

func TestComputeImageCost_ImageCountOnlyDetailsKeepPerImagePricing(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
		OutputCostPerImage:      bifrost.Ptr(0.045),
	}
	usage := &schemas.ImageUsage{
		OutputTokens:        1120,
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2},
	}
	assert.InDelta(t, 0.09, computeImageCostTotal(&p, usage, "", "", serviceTier{}), 1e-12)
}

func TestComputeImageCost_ReasoningTokensNotDoubleCounted(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
	}
	// Typed path: OutputTokens already holds candidates (1120 image + 135) plus 283 thoughts
	usage := &schemas.ImageUsage{
		OutputTokens:        1538,
		OutputTokensDetails: &schemas.ImageTokenDetails{ImageTokens: 1120, ReasoningTokens: 283},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 1120*0.00006 + 418*0.000003
	assert.InDelta(t, 0.068454, cost, 1e-12)
}

// geminiFlashImageStore holds only the image_generation row, as the datasheet ships gemini-3.1-flash-image.
func geminiFlashImageStore(t testing.TB) *Store {
	t.Helper()
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-3.1-flash-image", "gemini", "image_generation"): {
			Model: "gemini-3.1-flash-image", Provider: "gemini", Mode: "image_generation",
			InputCostPerToken:       bifrost.Ptr(0.0000005),
			OutputCostPerToken:      bifrost.Ptr(0.000003),
			OutputCostPerImageToken: bifrost.Ptr(0.00006),
			OutputCostPerImage:      bifrost.Ptr(0.045),
		},
	})
}

func TestCalculateCost_ImageModelOverResponsesUsesImageRow(t *testing.T) {
	imageTokens := 1120
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:         8,
			OutputTokens:        1403,
			TotalTokens:         1411,
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{ImageTokens: &imageTokens},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ResponsesRequest,
			RoutingInfo: routingInfoFor(schemas.Gemini, "gemini-3.1-flash-image"),
		},
	}}
	// 8*0.0000005 + 283*0.000003 + 1120*0.00006
	assert.InDelta(t, 0.068053, geminiFlashImageStore(t).CalculateCost(resp, nil), 1e-12)
}

func TestCalculateCost_ImageModelOverChatUsesImageRow(t *testing.T) {
	imageTokens := 1120
	resp := makeChatResponse(schemas.Gemini, "gemini-3.1-flash-image", &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1120,
		TotalTokens:             1128,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	})
	assert.InDelta(t, 0.067204, geminiFlashImageStore(t).CalculateCost(resp, nil), 1e-12)
}

func TestComputeTextCost_OutputImageTokensUseImageRate(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:       bifrost.Ptr(0.0000005),
		OutputCostPerToken:      bifrost.Ptr(0.000003),
		OutputCostPerImageToken: bifrost.Ptr(0.00006),
	}
	imageTokens := 1120
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1403,
		TotalTokens:             1411,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	}
	cost := computeTextCost(&p, usage, serviceTier{})
	require.NotNil(t, cost.OutputCostDetails)
	assert.InDelta(t, 0.0672, cost.OutputCostDetails.ImageCost, 1e-12)
	assert.InDelta(t, 0.000849, cost.OutputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 0.068053, cost.TotalCost, 1e-12)
}

func TestComputeTextCost_OutputImageTokensWithoutImageRateStayText(t *testing.T) {
	p := chatPricing(0.0000005, 0.000003)
	imageTokens := 1120
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1403,
		TotalTokens:             1411,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	}
	cost := computeTextCost(&p, usage, serviceTier{})
	assert.InDelta(t, 8*0.0000005+1403*0.000003, cost.TotalCost, 1e-12)
	assert.Zero(t, cost.OutputCostDetails.ImageCost)
}

func TestCalculateCost_VertexPrefixedImageModelOverChatUsesImageRow(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-3.1-flash-image", "vertex", "image_generation"): {
			Model: "gemini-3.1-flash-image", Provider: "vertex", Mode: "image_generation",
			InputCostPerToken:       bifrost.Ptr(0.0000005),
			OutputCostPerToken:      bifrost.Ptr(0.000003),
			OutputCostPerImageToken: bifrost.Ptr(0.00006),
		},
	})
	imageTokens := 1120
	resp := makeChatResponse(schemas.Vertex, "google/gemini-3.1-flash-image", &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1120,
		TotalTokens:             1128,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	})
	assert.InDelta(t, 0.067204, s.CalculateCost(resp, nil), 1e-12)
}

func TestCalculateBatchCostDetails_ImageRowFallbackStaysUnpriced(t *testing.T) {
	// Batch settlement has no image-token batch rate, so the chat/responses image fallback must not price the row as text
	s := geminiFlashImageStore(t)
	imageTokens := 1120
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1120,
		TotalTokens:             1128,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	}
	for _, rt := range []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ResponsesRequest} {
		details := s.CalculateBatchCostDetailsForUsage(usage, schemas.Gemini, "gemini-3.1-flash-image", rt, nil)
		assert.False(t, details.Priced, "request type %s", rt)
		assert.Zero(t, details.Cost, "request type %s", rt)
	}
}

func TestCalculateBatchCostDetails_ImageRowFallbackKeepsOverrideOnlyPricing(t *testing.T) {
	// Before the image fallback, a chat override for an image-only model priced batch rows on its own
	s := geminiFlashImageStore(t)
	providerID := "gemini"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "flash-image-chat-batch",
		ScopeKind:        string(ScopeKindProvider),
		ProviderID:       &providerID,
		MatchType:        string(MatchTypeExact),
		Pattern:          "gemini-3.1-flash-image",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token_batches":0.000001,"output_cost_per_token_batches":0.00002}`,
	}}))
	usage := &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 1000, TotalTokens: 1100}
	details := s.CalculateBatchCostDetailsForUsage(usage, schemas.Gemini, "gemini-3.1-flash-image", schemas.ChatCompletionRequest, nil)
	require.True(t, details.Priced)
	// Override rates only, not the catalog image row: 100*0.000001 + 1000*0.00002
	assert.InDelta(t, 0.0201, details.Cost, 1e-12)
}

func TestCalculateCost_TextModelMissStaysUnpriced(t *testing.T) {
	// The image_generation fallback must not invent a price for a model with no row at all
	resp := makeChatResponse(schemas.Gemini, "gemini-unknown", &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20})
	assert.Zero(t, geminiFlashImageStore(t).CalculateCost(resp, nil))
}

func TestComputeImageCost_NilUsage(t *testing.T) {
	p := configstoreTables.TableModelPricing{OutputCostPerImage: new(0.05)}
	assert.Equal(t, 0.0, computeImageCostTotal(&p, nil, "", "", serviceTier{}))
}

func TestComputeImageCost_InputAndOutputPerImage(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerImage:  bifrost.Ptr(0.01),
		OutputCostPerImage: bifrost.Ptr(0.05),
	}
	usage := &schemas.ImageUsage{
		NumInputImages:      3,
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 3 input * $0.01 + 2 output * $0.05 = $0.03 + $0.10 = $0.13
	assert.InDelta(t, 0.13, cost, 1e-12)
}

func TestComputeImageCost_PerPixelOutput(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerPixel: bifrost.Ptr(0.000000019), // ~$0.02 for 1024x1024
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}
	cost := computeImageCostTotal(&p, usage, "1024x1024", "", serviceTier{})
	// 1024*1024 * 1 * 0.000000019 = 1048576 * 0.000000019 ≈ 0.01992
	assert.InDelta(t, 1048576*0.000000019, cost, 1e-12)
}

func TestComputeImageCost_PerPixelInputAndOutput(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerPixel:  bifrost.Ptr(0.00000001),
		OutputCostPerPixel: bifrost.Ptr(0.00000002),
	}
	usage := &schemas.ImageUsage{
		NumInputImages:      2,
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 3},
	}
	cost := computeImageCostTotal(&p, usage, "512x512", "", serviceTier{})
	pixels := 512 * 512 // 262144
	// Input: 262144 * 2 * 0.00000001 = 0.00524288
	// Output: 262144 * 3 * 0.00000002 = 0.01572864
	expected := float64(pixels*2)*0.00000001 + float64(pixels*3)*0.00000002
	assert.InDelta(t, expected, cost, 1e-12)
}

func TestComputeImageCost_TokensPreferredOverPixels(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
		InputCostPerPixel:  bifrost.Ptr(0.00000001),
		OutputCostPerPixel: bifrost.Ptr(0.00000002),
	}
	usage := &schemas.ImageUsage{
		InputTokens:  1000,
		OutputTokens: 500,
		TotalTokens:  1500,
	}
	cost := computeImageCostTotal(&p, usage, "1024x1024", "", serviceTier{})
	// Tokens should win: 1000*0.000005 + 500*0.000015 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestComputeImageCost_PixelsPreferredOverPerImage(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerPixel: bifrost.Ptr(0.00000002),
		OutputCostPerImage: bifrost.Ptr(999.0), // should not be used
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}
	cost := computeImageCostTotal(&p, usage, "256x256", "", serviceTier{})
	// Per-pixel should win: 65536 * 1 * 0.00000002 = 0.00131072
	assert.InDelta(t, 65536*0.00000002, cost, 1e-12)
}

func TestComputeImageCost_PerPixelFallsBackToPerImage_WhenNoSize(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerPixel: bifrost.Ptr(0.00000002),
		OutputCostPerImage: bifrost.Ptr(0.05),
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// No size → pixels=0, falls through to per-image: 2 * $0.05 = $0.10
	assert.InDelta(t, 0.10, cost, 1e-12)
}

func TestComputeImageCost_TokensWithoutTokenRateFallBackToPerImage(t *testing.T) {
	// byteplus/dola-seedream-5-0-pro-260628: only per-image rates, but BytePlus
	// still reports output tokens for the generated image.
	p := configstoreTables.TableModelPricing{
		InputCostPerImage:  bifrost.Ptr(0.003),
		OutputCostPerImage: bifrost.Ptr(0.045),
	}
	usage := &schemas.ImageUsage{
		OutputTokens: 17424,
		TotalTokens:  17424,
		OutputTokensDetails: &schemas.ImageTokenDetails{
			ImageTokens: 17424,
			NImages:     1,
		},
	}
	cost := computeImageCostTotal(&p, usage, "2816x1584", "", serviceTier{})
	// No input images, 1 output image * $0.045
	assert.InDelta(t, 0.045, cost, 1e-12)
}

func TestComputeImageCost_TokensWithZeroTokenRateFallBackToPerImage(t *testing.T) {
	// openrouter/bytedance-seed/seedream-5-0-pro: explicit zero token rates next
	// to a per-image rate.
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.0),
		OutputCostPerToken: bifrost.Ptr(0.0),
		OutputCostPerImage: bifrost.Ptr(0.003),
	}
	usage := &schemas.ImageUsage{
		InputTokens:  120,
		OutputTokens: 4096,
		TotalTokens:  4216,
		OutputTokensDetails: &schemas.ImageTokenDetails{
			ImageTokens: 4096,
			NImages:     2,
		},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 2 output images * $0.003
	assert.InDelta(t, 0.006, cost, 1e-12)
}

func TestComputeImageCost_InputTokensWithoutTokenRateFallBackToPerImage(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerImage:  bifrost.Ptr(0.003),
		OutputCostPerImage: bifrost.Ptr(0.045),
	}
	usage := &schemas.ImageUsage{
		InputTokens:    900,
		NumInputImages: 2,
		InputTokensDetails: &schemas.ImageTokenDetails{
			TextTokens:  100,
			ImageTokens: 800,
		},
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// 2 input images * $0.003 + 1 output image * $0.045
	assert.InDelta(t, 0.051, cost, 1e-12)
}

func TestComputeImageCost_QualityBasedRates(t *testing.T) {
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}
	// Quality-specific rates take precedence over base/size-tier
	p := configstoreTables.TableModelPricing{
		OutputCostPerImage:              bifrost.Ptr(0.01),
		OutputCostPerImageLowQuality:    bifrost.Ptr(0.02),
		OutputCostPerImageMediumQuality: bifrost.Ptr(0.03),
		OutputCostPerImageHighQuality:   bifrost.Ptr(0.04),
		OutputCostPerImageAutoQuality:   bifrost.Ptr(0.05),
	}
	assert.InDelta(t, 0.02, computeImageCostTotal(&p, usage, "", "low", serviceTier{}), 1e-12)
	assert.InDelta(t, 0.03, computeImageCostTotal(&p, usage, "", "medium", serviceTier{}), 1e-12)
	assert.InDelta(t, 0.04, computeImageCostTotal(&p, usage, "", "high", serviceTier{}), 1e-12)
	assert.InDelta(t, 0.05, computeImageCostTotal(&p, usage, "", "auto", serviceTier{}), 1e-12)
	// "hd" does not match any quality case so perImageRate stays nil → size/base fallback.
	assert.InDelta(t, 0.01, computeImageCostTotal(&p, usage, "", "hd", serviceTier{}), 1e-12)
	// Empty quality is treated as auto
	assert.InDelta(t, 0.05, computeImageCostTotal(&p, usage, "", "", serviceTier{}), 1e-12)
}

func TestComputeImageCost_MegapixelTier_SelectsCorrectBand(t *testing.T) {
	// Mirrors replicate/prunaai/p-image-upscale's real tier structure.
	p := configstoreTables.TableModelPricing{
		OutputCostPerImage:                  bifrost.Ptr(0.005),
		OutputCostPerImageAbove4Megapixels:  bifrost.Ptr(0.01),
		OutputCostPerImageAbove8Megapixels:  bifrost.Ptr(0.02),
		OutputCostPerImageAbove16Megapixels: bifrost.Ptr(0.04),
		OutputCostPerImageAbove32Megapixels: bifrost.Ptr(0.06),
		OutputCostPerImageAbove64Megapixels: bifrost.Ptr(0.12),
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}

	// 10MP output (between the 8MP and 16MP thresholds) → $0.02 tier.
	cost := computeImageCostTotal(&p, usage, "1x10000000", "", serviceTier{})
	assert.InDelta(t, 0.02, cost, 1e-12)

	// 2MP output (below the lowest 4MP threshold) → falls back to base rate.
	cost = computeImageCostTotal(&p, usage, "1x2000000", "", serviceTier{})
	assert.InDelta(t, 0.005, cost, 1e-12)

	// 70MP output (above every threshold) → top $0.12 tier.
	cost = computeImageCostTotal(&p, usage, "1x70000000", "", serviceTier{})
	assert.InDelta(t, 0.12, cost, 1e-12)
}

func TestComputeImageCost_MegapixelAndSquaredPixelTiers_Interleave(t *testing.T) {
	// 4096x4096 = 16,777,216px sits BETWEEN the 16MP and 32MP thresholds, not
	// between 8MP and 16MP — the tier ladder must be ordered by actual pixel
	// count, not by field family, or a model using both families would pick
	// the wrong tier.
	p := configstoreTables.TableModelPricing{
		OutputCostPerImage:                     bifrost.Ptr(0.005),
		OutputCostPerImageAbove16Megapixels:    bifrost.Ptr(0.04),
		OutputCostPerImageAbove4096x4096Pixels: bifrost.Ptr(0.30),
	}
	usage := &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 1},
	}

	// 16.5MP: above the 16MP threshold but below 4096x4096 (16,777,216px) → $0.04.
	cost := computeImageCostTotal(&p, usage, "1x16500000", "", serviceTier{})
	assert.InDelta(t, 0.04, cost, 1e-12)

	// 17MP: above both thresholds → the larger (4096x4096) threshold wins → $0.30.
	cost = computeImageCostTotal(&p, usage, "1x17000000", "", serviceTier{})
	assert.InDelta(t, 0.30, cost, 1e-12)
}

func TestParseImagePixels(t *testing.T) {
	assert.Equal(t, 1048576, parseImagePixels("1024x1024"))
	assert.Equal(t, 262144, parseImagePixels("512x512"))
	assert.Equal(t, 1835008, parseImagePixels("1792x1024"))
	assert.Equal(t, 0, parseImagePixels(""))
	assert.Equal(t, 0, parseImagePixels("invalid"))
	assert.Equal(t, 0, parseImagePixels("1024"))
	assert.Equal(t, 0, parseImagePixels("0x1024"))
	assert.Equal(t, 0, parseImagePixels("-1x1024"))
}

// =========================================================================
// 7. computeVideoCost — unit tests
// =========================================================================

func TestComputeVideoCost_DurationBased(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:           bifrost.Ptr(0.000001),
		OutputCostPerToken:          bifrost.Ptr(0.0),
		OutputCostPerVideoPerSecond: bifrost.Ptr(0.001),
	}
	seconds := 30
	usage := &schemas.BifrostLLMUsage{PromptTokens: 500, TotalTokens: 500}
	cost := computeVideoCostTotal(&p, usage, &seconds, serviceTier{})
	// Output: 30 * 0.001 = 0.03
	// Input:  500 * 0.000001 = 0.0005
	// Total:  0.0305
	assert.InDelta(t, 0.0305, cost, 1e-12)
}

func TestComputeVideoCost_TotalAbove200kButInputBelow200kUsesBaseRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000006)
	p.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.00003)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     180000,
		CompletionTokens: 30000,
		TotalTokens:      210000,
	}

	cost := computeVideoCostTotal(&p, usage, nil, serviceTier{})

	assert.InDelta(t, 180000*0.000003+30000*0.000015, cost, 1e-9)
}

func TestComputeVideoCost_OutputCostPerSecondFallback(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:   bifrost.Ptr(0.0),
		OutputCostPerToken:  bifrost.Ptr(0.0),
		OutputCostPerSecond: bifrost.Ptr(0.002),
	}
	seconds := 10
	cost := computeVideoCostTotal(&p, nil, &seconds, serviceTier{})
	assert.InDelta(t, 0.02, cost, 1e-12)
}

func TestComputeVideoCost_NilSeconds(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:           bifrost.Ptr(0.000001),
		OutputCostPerVideoPerSecond: bifrost.Ptr(0.001),
	}
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000}
	cost := computeVideoCostTotal(&p, usage, nil, serviceTier{})
	// Only input tokens: 1000 * 0.000001 = 0.001
	assert.InDelta(t, 0.001, cost, 1e-12)
}

// sizedVideoPricing mirrors sora-2-pro's published rates: $0.30/s at 720p,
// $0.50/s at 1024p, $0.70/s at 1080p, with the unbanded rate as the fallback.
func sizedVideoPricing() configstoreTables.TableModelPricing {
	return configstoreTables.TableModelPricing{
		OutputCostPerVideoPerSecond:      bifrost.Ptr(0.30),
		OutputCostPerVideoPerSecond480p:  bifrost.Ptr(0.10),
		OutputCostPerVideoPerSecond720p:  bifrost.Ptr(0.30),
		OutputCostPerVideoPerSecond1024p: bifrost.Ptr(0.50),
		OutputCostPerVideoPerSecond1080p: bifrost.Ptr(0.70),
		OutputCostPerVideoPerSecond4k:    bifrost.Ptr(0.60),
	}
}

func TestComputeVideoCost_ResolutionBands(t *testing.T) {
	p := sizedVideoPricing()
	seconds := 8

	for _, tc := range []struct {
		name string
		size string
		want float64
	}{
		{"720p landscape", "1280x720", 8 * 0.30},
		{"720p portrait", "720x1280", 8 * 0.30},
		{"1024p landscape", "1792x1024", 8 * 0.50},
		{"1024p portrait", "1024x1792", 8 * 0.50},
		{"1080p landscape", "1920x1080", 8 * 0.70},
		{"1080p portrait", "1080x1920", 8 * 0.70},
		{"4k", "3840x2160", 8 * 0.60},
		// No band matches 480, so this must not round up into the 720p rate.
		{"480p landscape", "854x480", 8 * 0.10},
		{"480p portrait", "480x854", 8 * 0.10},
		// 360 has no band, so it must not round up into the 480p rate.
		{"unlisted resolution falls back", "640x360", 8 * 0.30},
		{"malformed size falls back", "not-a-size", 8 * 0.30},
		{"absent size falls back", "", 8 * 0.30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost := computeVideoCostTotalSized(&p, nil, &seconds, tc.size, 1, serviceTier{})
			assert.InDelta(t, tc.want, cost, 1e-12)
		})
	}
}

// A pricing row carrying no banded rates must price exactly as it did before the
// bands existed.
func TestComputeVideoCost_NoBandedRatesMatchesUnbanded(t *testing.T) {
	p := configstoreTables.TableModelPricing{OutputCostPerVideoPerSecond: bifrost.Ptr(0.001)}
	seconds := 30
	assert.InDelta(t,
		computeVideoCostTotal(&p, nil, &seconds, serviceTier{}),
		computeVideoCostTotalSized(&p, nil, &seconds, "1920x1080", 1, serviceTier{}),
		1e-12)
}

// Seconds is one clip's duration, so a job returning several clips bills for each.
func TestComputeVideoCost_MultipleOutputsBillPerClip(t *testing.T) {
	p := sizedVideoPricing()
	seconds := 8

	assert.InDelta(t, 3*8*0.70, computeVideoCostTotalSized(&p, nil, &seconds, "1920x1080", 3, serviceTier{}), 1e-12)
	// A job that has not yet produced its clips still owes one clip's worth.
	assert.InDelta(t, 8*0.70, computeVideoCostTotalSized(&p, nil, &seconds, "1920x1080", 0, serviceTier{}), 1e-12)
}

// Completion tokens win over the per-second path, and the clip multiplier belongs
// only to the per-second branch — token usage already covers every output.
func TestComputeVideoCost_CompletionTokensIgnoreClipCount(t *testing.T) {
	p := sizedVideoPricing()
	p.OutputCostPerToken = bifrost.Ptr(0.00002)
	seconds := 8
	usage := &schemas.BifrostLLMUsage{CompletionTokens: 1000, TotalTokens: 1000}

	cost := computeVideoCostTotalSized(&p, usage, &seconds, "1920x1080", 4, serviceTier{})

	assert.InDelta(t, 1000*0.00002, cost, 1e-12)
}

// End-to-end through the catalog: a 1080p sora-2-pro job must bill at the 1080p
// rate rather than the base rate its model row carries.
func TestCalculateCost_VideoResolutionBandEndToEnd(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("sora-2-pro", "openai", "video_generation"): {
			Model: "sora-2-pro", Provider: "openai", Mode: "video_generation",
			OutputCostPerVideoPerSecond:      bifrost.Ptr(0.30),
			OutputCostPerVideoPerSecond1080p: bifrost.Ptr(0.70),
		},
	})

	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Status:  schemas.VideoStatusCompleted,
			Seconds: bifrost.Ptr("8"),
			Size:    "1920x1080",
			Videos:  []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL, URL: bifrost.Ptr("https://example.test/v.mp4")}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoGenerationRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "sora-2-pro"),
			},
		},
	}

	assert.InDelta(t, 5.60, s.CalculateCost(resp, nil), 1e-9)
}

// A Seedance task created with return_last_frame lists its final frame (image/jpeg) after the video.
// The frame is not a second clip, so it must not multiply the per-second charge.
func TestCalculateCost_VideoLastFrameImageIsNotAClip(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("seedance", "openai", "video_generation"): {
			Model: "seedance", Provider: "openai", Mode: "video_generation",
			OutputCostPerVideoPerSecond: bifrost.Ptr(0.30),
		},
	})

	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Status:  schemas.VideoStatusCompleted,
			Seconds: bifrost.Ptr("5"),
			Size:    "1280x720",
			Videos: []schemas.VideoOutput{
				{Type: schemas.VideoOutputTypeURL, URL: bifrost.Ptr("https://example.test/v.mp4"), ContentType: "video/mp4"},
				{Type: schemas.VideoOutputTypeURL, URL: bifrost.Ptr("https://example.test/last.jpeg"), ContentType: "image/jpeg"},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoGenerationRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "seedance"),
			},
		},
	}

	assert.InDelta(t, 1.50, s.CalculateCost(resp, nil), 1e-9)
}

// Seedance bills on the task's completion_tokens, not on duration. Its datasheet
// row carries output_cost_per_video_token and no per-second rate.
func seedanceTokenPricedStore(t testing.TB) *Store {
	t.Helper()
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dreamina-seedance-2-0-260128", "byteplus", "video_generation"): {
			Model: "dreamina-seedance-2-0-260128", Provider: "byteplus", Mode: "video_generation",
			OutputCostPerVideoToken: bifrost.Ptr(0.000007),
		},
	})
}

func TestCalculateCost_VideoOutputTokensUseVideoTokenRate(t *testing.T) {
	s := seedanceTokenPricedStore(t)
	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Status:  schemas.VideoStatusCompleted,
			Seconds: bifrost.Ptr("5"),
			Size:    "720p",
			Videos:  []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL, URL: bifrost.Ptr("https://example.test/v.mp4"), ContentType: "video/mp4"}},
			Usage:   &schemas.VideoUsage{OutputTokens: 108900},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoGenerationRequest,
				RoutingInfo: routingInfoFor("byteplus", "dreamina-seedance-2-0-260128"),
			},
		},
	}

	// 108900 tokens * $7.00 / 1M
	assert.InDelta(t, 0.7623, s.CalculateCost(resp, nil), 1e-9)
}

func TestCalculateVideoCostDetails_UsesVideoTokenRate(t *testing.T) {
	s := seedanceTokenPricedStore(t)
	seconds := 5
	dims := VideoPricingDimensions{
		Model:        "dreamina-seedance-2-0-260128",
		RequestType:  schemas.VideoGenerationRequest,
		Seconds:      &seconds,
		Size:         "720p",
		OutputCount:  1,
		OutputTokens: 108900,
	}
	details := s.CalculateVideoCostDetails(dims, "byteplus", nil)
	assert.True(t, details.Priced)
	assert.InDelta(t, 0.7623, details.Cost, 1e-9)
}

// A token count with no token rate on the row must not zero out a per-second rate.
func TestCalculateCost_VideoOutputTokensWithoutTokenRateFallBackToPerSecond(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("sora-2", "openai", "video_generation"): {
			Model: "sora-2", Provider: "openai", Mode: "video_generation",
			OutputCostPerVideoPerSecond: bifrost.Ptr(0.10),
		},
	})
	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Status:  schemas.VideoStatusCompleted,
			Seconds: bifrost.Ptr("4"),
			Size:    "1280x720",
			Videos:  []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL, URL: bifrost.Ptr("https://example.test/v.mp4"), ContentType: "video/mp4"}},
			Usage:   &schemas.VideoUsage{OutputTokens: 50000},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoGenerationRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "sora-2"),
			},
		},
	}

	assert.InDelta(t, 0.40, s.CalculateCost(resp, nil), 1e-9)
}

func TestVideoDimensionsFromResponse_CarriesOutputTokens(t *testing.T) {
	dims := VideoDimensionsFromResponse(&schemas.BifrostVideoGenerationResponse{
		Model: "dreamina-seedance-2-0-260128",
		Usage: &schemas.VideoUsage{OutputTokens: 108900},
	})
	assert.Equal(t, 108900, dims.OutputTokens)

	merged := VideoPricingDimensions{Model: "dreamina-seedance-2-0-260128"}.MergedWith(dims)
	assert.Equal(t, 108900, merged.OutputTokens)
}

func TestVideoDimensionsFromResponse_IgnoresImageOutputs(t *testing.T) {
	resp := &schemas.BifrostVideoGenerationResponse{
		Videos: []schemas.VideoOutput{
			{Type: schemas.VideoOutputTypeURL, ContentType: "video/mp4"},
			{Type: schemas.VideoOutputTypeURL, ContentType: "image/jpeg"},
		},
	}
	assert.Equal(t, 1, VideoDimensionsFromResponse(resp).OutputCount)
}

// =========================================================================
// 8. tieredInputRate / tieredOutputRate
// =========================================================================

func TestTieredInputRate_BelowThreshold(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                bifrost.Ptr(0.000003),
		InputCostPerTokenAbove200kTokens: bifrost.Ptr(0.000006),
	}
	assert.Equal(t, 0.000003, tieredInputRate(&p, 100000, serviceTier{}))
}

func TestTieredInputRate_AboveThreshold(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                bifrost.Ptr(0.000003),
		InputCostPerTokenAbove200kTokens: bifrost.Ptr(0.000006),
	}
	assert.Equal(t, 0.000006, tieredInputRate(&p, 210000, serviceTier{}))
}

func TestTieredInputRate_AboveThresholdNoTieredRate(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken: bifrost.Ptr(0.000003),
	}
	// Falls back to base rate when tiered field is nil
	assert.Equal(t, 0.000003, tieredInputRate(&p, 300000, serviceTier{}))
}

func TestTieredOutputRate_AboveThreshold(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		OutputCostPerToken:                bifrost.Ptr(0.000015),
		OutputCostPerTokenAbove200kTokens: bifrost.Ptr(0.00003),
	}
	assert.Equal(t, 0.00003, tieredOutputRate(&p, 250000, serviceTier{}))
}

// =========================================================================
// 9. extractCostInput — usage extraction
// =========================================================================

func TestExtractCostInput_ChatResponse(t *testing.T) {
	usage := &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{Usage: usage},
	}
	input := extractCostInput(resp)
	require.NotNil(t, input.usage)
	assert.Equal(t, 100, input.usage.PromptTokens)
	assert.Equal(t, 50, input.usage.CompletionTokens)
}

func TestExtractCostInput_EmbeddingResponse(t *testing.T) {
	usage := &schemas.BifrostLLMUsage{PromptTokens: 200, TotalTokens: 200}
	resp := &schemas.BifrostResponse{
		EmbeddingResponse: &schemas.BifrostEmbeddingResponse{Usage: usage},
	}
	input := extractCostInput(resp)
	require.NotNil(t, input.usage)
	assert.Equal(t, 200, input.usage.PromptTokens)
}

func TestExtractCostInput_ImageResponse(t *testing.T) {
	imgUsage := &schemas.ImageUsage{InputTokens: 100, OutputTokens: 200, TotalTokens: 300}
	resp := &schemas.BifrostResponse{
		ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{Usage: imgUsage},
	}
	input := extractCostInput(resp)
	assert.Nil(t, input.usage)
	require.NotNil(t, input.imageUsage)
	assert.Equal(t, 300, input.imageUsage.TotalTokens)
}

func TestExtractCostInput_TranscriptionWithSeconds(t *testing.T) {
	sec := 60.0
	resp := &schemas.BifrostResponse{
		TranscriptionResponse: &schemas.BifrostTranscriptionResponse{
			Usage: &schemas.TranscriptionUsage{
				Seconds:      &sec,
				InputTokens:  bifrost.Ptr(1000),
				OutputTokens: bifrost.Ptr(200),
				TotalTokens:  bifrost.Ptr(1200),
			},
		},
	}
	input := extractCostInput(resp)
	require.NotNil(t, input.usage)
	require.NotNil(t, input.audioSeconds)
	assert.Equal(t, 60.0, *input.audioSeconds)
	assert.Equal(t, 1000, input.usage.PromptTokens)
}

func TestExtractCostInput_SpeechResponse(t *testing.T) {
	resp := &schemas.BifrostResponse{
		SpeechResponse: &schemas.BifrostSpeechResponse{
			Usage: &schemas.SpeechUsage{
				InputTokens:  100,
				OutputTokens: 500,
				TotalTokens:  600,
			},
		},
	}
	input := extractCostInput(resp)
	require.NotNil(t, input.usage)
	assert.Equal(t, 100, input.usage.PromptTokens)
	assert.Equal(t, 500, input.usage.CompletionTokens)
	assert.Equal(t, 600, input.usage.TotalTokens)
}

func TestExtractCostInput_VideoResponse(t *testing.T) {
	sec := "15"
	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Seconds: &sec,
		},
	}
	input := extractCostInput(resp)
	require.NotNil(t, input.videoSeconds)
	assert.Equal(t, 15, *input.videoSeconds)
}

func TestExtractCostInput_VideoResponseInvalidSeconds(t *testing.T) {
	sec := "not-a-number"
	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Seconds: &sec,
		},
	}
	input := extractCostInput(resp)
	assert.Nil(t, input.videoSeconds)
}

// =========================================================================
// 10. Semantic cache billing (calculateCostWithCache)
// =========================================================================

func TestCalculateCost_SemanticCacheDirectHit(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
	})

	hitType := "direct"
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit: true,
					HitType:  &hitType,
				},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

func TestCalculateCost_SemanticCacheSemanticHit(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
	})

	hitType := "semantic"
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit:     true,
					HitType:      &hitType,
					ProviderUsed: &embProvider,
					ModelUsed:    &embModel,
					InputTokens:  &embTokens,
				},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Only embedding cost: 500 * 0.00000002 = 0.00001
	assert.InDelta(t, 0.00001, cost, 1e-12)
}

func TestCalculateCost_SemanticCacheMiss(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit:     false,
					ProviderUsed: &embProvider,
					ModelUsed:    &embModel,
					InputTokens:  &embTokens,
				},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Base cost: 1000*0.000005 + 500*0.000015 = 0.005 + 0.0075 = 0.0125
	// Embedding cost: 500 * 0.00000002 = 0.00001
	// Total: 0.01251
	assert.InDelta(t, 0.01251, cost, 1e-12)
}

func TestCalculateCost_SemanticCacheHitNoEmbeddingInfo(t *testing.T) {
	s := testStoreWithPricing(t, nil)

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit: true,
					// No ProviderUsed, ModelUsed, InputTokens
				},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

// TestCalculateCostBreakdown_SemanticCacheHitIsAdditional verifies a semantic
// cache hit's embedding-lookup cost lands on the additional side
// (SemanticCacheCost), not folded into the request's input.
func TestCalculateCostBreakdown_SemanticCacheHitIsAdditional(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
	})

	hitType := "semantic"
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit: true, HitType: &hitType,
					ProviderUsed: &embProvider, ModelUsed: &embModel, InputTokens: &embTokens,
				},
			},
		},
	}

	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	// Only the embedding lookup: 500 * 0.00000002 = 0.00001, all on the additional side.
	assert.InDelta(t, 0.00001, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00001, bd.AdditionalCostDetails.SemanticCacheCost, 1e-12)
	assert.Zero(t, bd.InputCost)
	assert.InDelta(t, 0.00001, bd.TotalCost, 1e-12)
}

// TestCalculateCostBreakdown_SemanticCacheMissAddsAdditional verifies a cache
// miss prices the full LLM call plus the embedding lookup, with the lookup on
// the additional side and the three sides reconciling to the total.
func TestCalculateCostBreakdown_SemanticCacheMissAddsAdditional(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit:     false,
					ProviderUsed: &embProvider, ModelUsed: &embModel, InputTokens: &embTokens,
				},
			},
		},
	}

	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	// Base: 1000*5e-6 + 500*1.5e-5 = 0.0125. Embedding: 500*2e-8 = 0.00001 (additional).
	assert.InDelta(t, 0.005, bd.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, bd.OutputCost, 1e-12)
	assert.InDelta(t, 0.00001, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00001, bd.AdditionalCostDetails.SemanticCacheCost, 1e-12)
	assert.InDelta(t, 0.01251, bd.TotalCost, 1e-12)
	assert.InDelta(t, bd.TotalCost, bd.InputCost+bd.OutputCost+bd.AdditionalCost, 1e-12)
}

// TestCalculateCostBreakdown_RoutingEmbeddingIsItsOwnDetail verifies the routing
// classification embed lands on the additional side under its own detail line,
// so a breakdown that also carries a guardrail or cache sidecar stays
// attributable to the call that incurred each part. The scalar CalculateCost is
// pinned alongside the breakdown: callers that only read the total must see the
// same billing decision the categories describe.
func TestCalculateCostBreakdown_RoutingEmbeddingIsItsOwnDetail(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
	})

	newResponse := func(countTowardBudgets bool) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType: schemas.ChatCompletionRequest,
					RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
					RoutingMetadata: &schemas.BifrostRoutingMetadata{
						Calls: []schemas.BifrostRoutingCall{embedRoutingCall(500, countTowardBudgets)},
					},
				},
			},
		}
	}

	// Base: 1000*5e-6 + 500*1.5e-5 = 0.0125. Routing embed: 500*2e-8 = 0.00001.
	assert.InDelta(t, 0.01251, s.CalculateCost(newResponse(true), nil), 1e-12)

	bd := s.CalculateCostBreakdown(newResponse(true), nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	assert.InDelta(t, 0.005, bd.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, bd.OutputCost, 1e-12)
	assert.InDelta(t, 0.00001, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00001, bd.AdditionalCostDetails.RoutingCost, 1e-12)
	assert.Zero(t, bd.AdditionalCostDetails.GuardrailCost, "a routing embed must not be reported as a guardrail call")
	assert.InDelta(t, 0.01251, bd.TotalCost, 1e-12)
	assert.InDelta(t, bd.TotalCost, bd.InputCost+bd.OutputCost+bd.AdditionalCost, 1e-12)

	// The detail line tracks the cost actually charged: a request that never
	// opted routing into budget attribution carries neither, and the embed drops
	// out of the total rather than being billed silently.
	assert.InDelta(t, 0.0125, s.CalculateCost(newResponse(false), nil), 1e-12)

	optedOut := s.CalculateCostBreakdown(newResponse(false), nil)
	require.NotNil(t, optedOut)
	assert.Zero(t, optedOut.AdditionalCost)
	if optedOut.AdditionalCostDetails != nil {
		assert.Zero(t, optedOut.AdditionalCostDetails.RoutingCost)
	}
}

// TestCalculateCostBreakdown_SemanticCacheHitAddsRequestSurcharge verifies the
// embedding model's flat CostPerRequest fee is included in the semantic-cache
// lookup cost on a hit, not just the per-token charge.
func TestCalculateCostBreakdown_SemanticCacheHitAddsRequestSurcharge(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002), CostPerRequest: bifrost.Ptr(0.001),
		},
	})

	hitType := "semantic"
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit: true, HitType: &hitType,
					ProviderUsed: &embProvider, ModelUsed: &embModel, InputTokens: &embTokens,
				},
			},
		},
	}

	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	// Lookup: 500*2e-8 + 0.001 request fee = 0.00101, all on the additional side.
	assert.InDelta(t, 0.00101, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00101, bd.AdditionalCostDetails.SemanticCacheCost, 1e-12)
	assert.Zero(t, bd.InputCost)
	assert.InDelta(t, 0.00101, bd.TotalCost, 1e-12)
}

// TestCalculateCostBreakdown_SemanticCacheMissAddsRequestSurcharge verifies the
// embedding CostPerRequest fee is included in the lookup cost on a miss, on top
// of the full LLM call, with the three sides reconciling to the total.
func TestCalculateCostBreakdown_SemanticCacheMissAddsRequestSurcharge(t *testing.T) {
	embProvider := "openai"
	embModel := "text-embedding-3-small"
	embTokens := 500

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000005), OutputCostPerToken: bifrost.Ptr(0.000015),
		},
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002), CostPerRequest: bifrost.Ptr(0.001),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
				CacheDebug: &schemas.BifrostCacheMetadata{
					CacheHit:     false,
					ProviderUsed: &embProvider, ModelUsed: &embModel, InputTokens: &embTokens,
				},
			},
		},
	}

	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	// Base: 1000*5e-6 + 500*1.5e-5 = 0.0125. Embedding: 500*2e-8 + 0.001 = 0.00101 (additional).
	assert.InDelta(t, 0.005, bd.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, bd.OutputCost, 1e-12)
	assert.InDelta(t, 0.00101, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00101, bd.AdditionalCostDetails.SemanticCacheCost, 1e-12)
	assert.InDelta(t, 0.01351, bd.TotalCost, 1e-12)
	assert.InDelta(t, bd.TotalCost, bd.InputCost+bd.OutputCost+bd.AdditionalCost, 1e-12)
}

// TestCalculateCostAddsGuardrailJudgeCost verifies judge cost is additive to the main request.
func TestCalculateCostAddsGuardrailJudgeCost(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000001), OutputCostPerToken: bifrost.Ptr(0.000002),
		},
		makeKeyNormalized("claude-judge", "anthropic", "chat"): {
			Model: "claude-judge", Provider: "anthropic", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000003), OutputCostPerToken: bifrost.Ptr(0.000004),
		},
	})
	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
	})
	resp.GetExtraFields().GuardrailDebug = &schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{
			JudgeProvider:    schemas.Anthropic,
			JudgeModel:       "claude-judge",
			PromptTokens:     20,
			CompletionTokens: 5,
			TotalTokens:      25,
		}},
	}

	// Main: 100*0.000001 + 50*0.000002 = 0.0002.
	// Judge: 20*0.000003 + 5*0.000004 = 0.00008.
	assert.InDelta(t, 0.00028, s.CalculateCost(resp, nil), 1e-12)

	// The judge cost lands on the additional side, not input/output, and the
	// three reconcile to the total.
	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	assert.InDelta(t, 0.0001, bd.InputCost, 1e-12)
	assert.InDelta(t, 0.0001, bd.OutputCost, 1e-12)
	assert.InDelta(t, 0.00008, bd.AdditionalCost, 1e-12)
	require.NotNil(t, bd.AdditionalCostDetails)
	assert.InDelta(t, 0.00008, bd.AdditionalCostDetails.GuardrailCost, 1e-12)
	assert.InDelta(t, bd.TotalCost, bd.InputCost+bd.OutputCost+bd.AdditionalCost, 1e-12)
}

// TestCalculateCostExcludesExternalGuardrailEstimatedCost verifies an external
// guardrail service call's estimated cost is display-only: it never reaches the
// request cost, the guardrail cost, or (through CalculateCost) budgets, while the
// LLM judge call beside it is still billed.
func TestCalculateCostExcludesExternalGuardrailEstimatedCost(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000001), OutputCostPerToken: bifrost.Ptr(0.000002),
		},
		makeKeyNormalized("claude-judge", "anthropic", "chat"): {
			Model: "claude-judge", Provider: "anthropic", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000003), OutputCostPerToken: bifrost.Ptr(0.000004),
		},
	})
	externalCall := schemas.BifrostGuardrailJudgeCall{
		GuardrailProvider: "vendor",
		UsageUnits:        map[string]int{"content_policy_units": 3},
		EstimatedCost:     0.5, // Large on purpose: any leak would dominate the totals.
	}
	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
	})
	resp.GetExtraFields().GuardrailDebug = &schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{
			{
				JudgeProvider:    schemas.Anthropic,
				JudgeModel:       "claude-judge",
				PromptTokens:     20,
				CompletionTokens: 5,
				TotalTokens:      25,
			},
			externalCall,
		},
	}

	// Main 0.0002 plus judge 0.00008; the external call adds nothing.
	assert.InDelta(t, 0.00028, s.CalculateCost(resp, nil), 1e-12)
	bd := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, bd)
	require.NotNil(t, bd.AdditionalCostDetails)
	assert.InDelta(t, 0.00008, bd.AdditionalCostDetails.GuardrailCost, 1e-12)
	assert.InDelta(t, 0.00008, bd.AdditionalCost, 1e-12)
	assert.InDelta(t, 0.00028, bd.TotalCost, 1e-12)

	// The blocked-request path prices guardrail metadata directly.
	assert.Zero(t, s.CalculateGuardrailCost(&schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{externalCall},
	}, nil))
}

// TestCalculateGuardrailCostPreservesUsageDetails verifies cache-aware judge pricing uses detailed usage.
func TestCalculateGuardrailCostPreservesUsageDetails(t *testing.T) {
	pricing := chatPricing(0.00001, 0)
	pricing.Model = "gpt-judge"
	pricing.Provider = "openai"
	pricing.Mode = "chat"
	pricing.CacheReadInputTokenCost = bifrost.Ptr(0.000001)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-judge", "openai", "chat"): pricing,
	})

	cost := s.CalculateGuardrailCost(&schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{
			JudgeProvider: schemas.OpenAI,
			JudgeModel:    "gpt-judge",
			PromptTokens:  10,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedReadTokens: 8,
			},
			TotalTokens: 10,
		}},
	}, nil)

	// Two uncached tokens at $10/M plus eight cached reads at $1/M.
	assert.InDelta(t, 0.000028, cost, 1e-12)
}

// TestCalculateCostDirectCacheHitStillBillsGuardrail verifies cache hits do not hide judge spend.
func TestCalculateCostDirectCacheHitStillBillsGuardrail(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): {
			Model: "gpt-4o-mini", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000001), OutputCostPerToken: bifrost.Ptr(0.000002),
		},
	})
	hitType := "direct"
	resp := makeChatResponse(schemas.OpenAI, "cached-model", nil)
	resp.GetExtraFields().CacheDebug = &schemas.BifrostCacheMetadata{CacheHit: true, HitType: &hitType}
	resp.GetExtraFields().GuardrailDebug = &schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{
			JudgeProvider:    schemas.OpenAI,
			JudgeModel:       "gpt-4o-mini",
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		}},
	}

	assert.InDelta(t, 0.00002, s.CalculateCost(resp, nil), 1e-12)
}

// TestCalculateGuardrailCostUsesJudgeProviderWithoutCallerSelectedKey verifies
// judge pricing retains virtual-key attribution while excluding the caller's
// selected provider key from scoped override matching.
func TestCalculateGuardrailCostUsesJudgeProviderWithoutCallerSelectedKey(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-judge", "anthropic", "chat"): {
			Model:              "claude-judge",
			Provider:           "anthropic",
			Mode:               "chat",
			InputCostPerToken:  bifrost.Ptr(1.0),
			OutputCostPerToken: bifrost.Ptr(0.0),
		},
	})

	virtualKeyID := "vk-caller"
	callerSelectedKeyID := "openai-key"
	judgeProviderID := "anthropic"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "judge-vk-provider",
			ScopeKind:        string(ScopeKindVirtualKeyProvider),
			VirtualKeyID:     &virtualKeyID,
			ProviderID:       &judgeProviderID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "claude-judge",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
		{
			ID:               "caller-vk-provider-key",
			ScopeKind:        string(ScopeKindVirtualKeyProviderKey),
			VirtualKeyID:     &virtualKeyID,
			ProviderID:       &judgeProviderID,
			ProviderKeyID:    &callerSelectedKeyID,
			MatchType:        string(MatchTypeExact),
			Pattern:          "claude-judge",
			RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
			PricingPatchJSON: `{"input_cost_per_token":99}`,
		},
	}))

	cost := s.CalculateGuardrailCost(&schemas.BifrostGuardrailMetadata{
		JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{
			JudgeProvider: schemas.Anthropic,
			JudgeModel:    "claude-judge",
			PromptTokens:  10,
			TotalTokens:   10,
		}},
	}, &LookupScopes{
		VirtualKeyID:  virtualKeyID,
		SelectedKeyID: callerSelectedKeyID,
		Provider:      "openai",
	})

	// The virtual-key + Anthropic override applies (10 * 3). Reusing the
	// caller's selected key would instead select the 99/token override.
	assert.InDelta(t, 30.0, cost, 1e-12)
}

// =========================================================================
// 11. CalculateCost integration — end-to-end
// =========================================================================

func TestCalculateCost_NilResponse(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	assert.Equal(t, 0.0, s.CalculateCost(nil, nil))
}

func TestCalculateCost_ProviderComputedCostPassthrough(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		Cost: &schemas.BifrostCost{
			TotalCost: 0.99, // Provider already calculated
		},
	})

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.99, cost)
}

// Image usage hangs off imageUsage, never input.usage, so it needs its own
// provider-cost short circuit. xAI reports cost_in_usd_ticks, normalized into
// Cost by the provider before billing sees it.
func TestCalculateCost_ImageProviderComputedCostPassthrough(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("grok-imagine-image-quality", "xai", "image_generation"): {
			Model: "grok-imagine-image-quality", Provider: "xai", Mode: "image_generation",
			OutputCostPerImage: bifrost.Ptr(0.5), // deliberately unlike the reported cost
		},
	})

	usage := &schemas.ImageUsage{CostInUsdTicks: bifrost.Ptr(int64(200000000))}
	usage.NormalizeProviderCost()

	resp := makeImageResponse(schemas.XAI, "grok-imagine-image-quality", usage)
	resp.ImageGenerationResponse.Data = []schemas.ImageData{{URL: "https://imgen.x.ai/x.jpeg"}}

	assert.Equal(t, 0.02, s.CalculateCost(resp, nil))
}

// Transcription usage is rebuilt into a new BifrostLLMUsage before pricing, so the
// provider-reported cost has to be carried over for the short circuit to see it.
// The usage is OpenRouter's voxtral response: billed per second, with a fixed
// prompt token count that says nothing about the audio length.
func TestCalculateCost_TranscriptionProviderComputedCostPassthrough(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model:                      "mistralai/voxtral-mini-transcribe-2602",
		Provider:                   "openrouter",
		Mode:                       "audio_transcription",
		InputCostPerAudioPerSecond: bifrost.Ptr(0.0001), // deliberately unlike the reported cost
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})

	var usage schemas.TranscriptionUsage
	require.NoError(t, json.Unmarshal([]byte(`{"seconds":31,"total_tokens":202,"input_tokens":6,"output_tokens":196,"cost":0.001705}`), &usage))
	extra := schemas.BifrostResponseExtraFields{
		RequestType: schemas.TranscriptionRequest,
		RoutingInfo: routingInfoFor(schemas.OpenRouter, pricing.Model),
	}

	resp := &schemas.BifrostResponse{
		TranscriptionResponse: &schemas.BifrostTranscriptionResponse{Usage: &usage, ExtraFields: extra},
	}
	assert.InDelta(t, 0.001705, s.CalculateCost(resp, nil), 1e-12)

	extra.RequestType = schemas.TranscriptionStreamRequest
	streamResp := &schemas.BifrostResponse{
		TranscriptionStreamResponse: &schemas.BifrostTranscriptionStreamResponse{Usage: &usage, ExtraFields: extra},
	}
	assert.InDelta(t, 0.001705, s.CalculateCost(streamResp, nil), 1e-12)
}

// Video/3D provider-reported cost hangs off VideoGenerationResponse.Usage.Cost. Runware reports an
// exact per-task price (and 3D has no datasheet rate), so the reported cost must win verbatim.
func TestCalculateCost_VideoProviderComputedCostPassthrough(t *testing.T) {
	s := testStoreWithPricing(t, nil) // no datasheet entry on purpose: 3D has no rate

	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Usage: &schemas.VideoUsage{Cost: &schemas.BifrostCost{TotalCost: 0.5}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoGenerationRequest,
				RoutingInfo: routingInfoFor(schemas.Runware, "tripo:v3.1@0"),
			},
		},
	}

	assert.Equal(t, 0.5, s.CalculateCost(resp, nil))
}

// The same payload polled back through a retrieve must not be billed: Runware echoes the task cost
// on every getResponse once it has succeeded, so billing the retrieve would charge the job again
// on each poll.
func TestCalculateCost_VideoRetrieveIsNotBilled(t *testing.T) {
	s := testStoreWithPricing(t, nil)

	resp := &schemas.BifrostResponse{
		VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
			Usage: &schemas.VideoUsage{Cost: &schemas.BifrostCost{TotalCost: 0.5}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.VideoRetrieveRequest,
				RoutingInfo: routingInfoFor(schemas.Runware, "tripo:v3.1@0"),
			},
		},
	}

	assert.Zero(t, s.CalculateCost(resp, nil))
}

// A read or cancel of a stored run is a status read too: every GET of a finished Gemini Interaction repeats
// the run's full usage. Only the create is priced; job accounting settles the run once, so a read that
// reports one prices at zero, a cost the provider reported included. A retrieve no run covers, such as an
// OpenAI background response, keeps the cost its provider reports.
func TestCalculateCost_ResponsesLifecycleReadsAreNotBilled(t *testing.T) {
	model := chatPricing(0.000002, 0.000012)
	model.Provider, model.Model = "gemini", "gemini-3.8-flash"
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(model.Model, model.Provider, model.Mode): model,
	})
	priced := func(requestType schemas.RequestType, job *schemas.BifrostPassthroughJob, reported *schemas.BifrostCost) float64 {
		extra := schemas.BifrostResponseExtraFields{RequestType: requestType, RoutingInfo: routingInfoFor(schemas.Gemini, "gemini-3.8-flash")}
		response := &schemas.BifrostResponsesResponse{
			Usage:       &schemas.ResponsesResponseUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, Cost: reported},
			ProviderJob: job, ExtraFields: extra,
		}
		if requestType == schemas.ResponsesRetrieveStreamRequest {
			return store.CalculateCost(&schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: response, ExtraFields: extra}}, nil)
		}
		return store.CalculateCost(&schemas.BifrostResponse{ResponsesResponse: response}, nil)
	}
	run, reported := &schemas.BifrostPassthroughJob{ID: "v1_x", Terminal: true}, &schemas.BifrostCost{TotalCost: 0.5}
	assert.Greater(t, priced(schemas.ResponsesRequest, nil, nil), 0.0, "the create is billed")
	for _, read := range []schemas.RequestType{schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest, schemas.ResponsesCancelRequest} {
		assert.Zero(t, priced(read, run, nil), read)
		assert.Zero(t, priced(read, run, reported), read)
		assert.Zero(t, priced(read, nil, nil), read)
	}
	assert.InDelta(t, 0.5, priced(schemas.ResponsesRetrieveRequest, nil, reported), 1e-9, "no run covers it")
	assert.InDelta(t, 0.5, priced(schemas.ResponsesCancelRequest, nil, reported), 1e-9)
}

// A stored Responses response repeats its full usage on every read once it has finished. The
// work was charged when it ran: from the create, or for a background response from its
// settlement. A retrieve, a streamed replay or a cancel is a read and is not billed again.
func TestCalculateCost_ResponsesReadIsNotBilled(t *testing.T) {
	row := chatPricing(0.000002, 0.000008)
	row.Provider, row.Model = "openai", "gpt-4o-mini"
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(row.Model, row.Provider, row.Mode): row,
	})
	finished := func(requestType schemas.RequestType) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: requestType,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o-mini"),
			},
		}}
	}
	require.InDelta(t, 1000*0.000002+100*0.000008, store.CalculateCost(finished(schemas.ResponsesRequest), nil), 1e-12, "the create is priced")
	for _, read := range []schemas.RequestType{schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest, schemas.ResponsesCancelRequest} {
		assert.Zero(t, store.CalculateCost(finished(read), nil), "%s is a read", read)
		assert.Nil(t, store.CalculateCostBreakdown(finished(read), nil), "%s is a read", read)
	}

	// A server tool is priced at its own model, so it prices even on a read that names no model
	// for the response itself. It is still a read.
	tools := imageGenToolTestStore(t)
	withImage := func(requestType schemas.RequestType, model string) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12, ToolUsage: &schemas.ToolUsage{ImageGen: &schemas.ImageGenToolUsage{
				InputTokens: 100, OutputTokens: 5000, TotalTokens: 5100,
				InputTokensDetails:  &schemas.ImageGenTokenDetails{TextTokens: 100},
				OutputTokensDetails: &schemas.ImageGenTokenDetails{ImageTokens: 5000},
			}}},
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: requestType, RoutingInfo: routingInfoFor(schemas.OpenAI, model)},
		}}
	}
	require.Positive(t, tools.CalculateCost(withImage(schemas.ResponsesRequest, "gpt-6.1-sol"), nil), "the create is charged for the images")
	for _, read := range []schemas.RequestType{schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest, schemas.ResponsesCancelRequest} {
		assert.Zero(t, tools.CalculateCost(withImage(read, ""), nil), "%s repeats the image usage and is not charged for it", read)
		assert.Zero(t, tools.CalculateCost(withImage(read, "gpt-6.1-sol"), nil), "%s repeats the image usage and is not charged for it", read)
	}
}

// A Gemini Interactions poll names no model on the request: the agent that ran comes back on the
// response as ServedModel, and the run is priced at that agent's rates. Without it the record has
// no model to look up and is left unpriced.
func TestCalculateCost_InteractionsPollPricedAtServedAgent(t *testing.T) {
	agent := chatPricing(0.000002, 0.000012)
	agent.Provider, agent.Model = "gemini", "deep-research-preview-04-2026"
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(agent.Model, agent.Provider, agent.Mode): agent,
	})
	usage := &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}}
	poll := func(served string) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
			PassthroughUsage: usage,
			ServedModel:      served,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:     schemas.PassthroughRequest,
				PassthroughPath: "/interactions/int_1",
				RoutingInfo:     routingInfoFor(schemas.Gemini, ""),
			},
		}}
	}
	assert.InDelta(t, 1000*0.000002+100*0.000012, store.CalculateCost(poll(agent.Model), nil), 1e-12)
	assert.Zero(t, store.CalculateCost(poll(""), nil), "with no model anywhere there is nothing to price")
}

// A Vertex deferred interaction reports service_tier "deferred" and bills at the _deferred rates,
// including the >200k deferred rate; a model without deferred rates bills at the standard rates.
func TestCalculateCost_VertexDeferredInteraction(t *testing.T) {
	model := chatPricing(0.000002, 0.000012)
	model.Provider, model.Model = "vertex", "gemini-3.1-pro-preview"
	model.InputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000004)
	model.OutputCostPerTokenAbove200kTokens = bifrost.Ptr(0.000018)
	model.CacheReadInputTokenCost = bifrost.Ptr(0.0000002)
	model.InputCostPerTokenFlex = bifrost.Ptr(0.0000015) // a flex rate must not be used for deferred
	model.InputCostPerTokenDeferred = bifrost.Ptr(0.000001)
	model.OutputCostPerTokenDeferred = bifrost.Ptr(0.000006)
	model.CacheReadInputTokenCostDeferred = bifrost.Ptr(0.0000001)
	model.InputCostPerTokenAbove200kTokensDeferred = bifrost.Ptr(0.000002)
	model.OutputCostPerTokenAbove200kTokensDeferred = bifrost.Ptr(0.000009)
	model.CacheReadInputTokenCostAbove200kTokensDeferred = bifrost.Ptr(0.0000002)
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(model.Model, model.Provider, model.Mode): model,
	})
	run := func(tier string, prompt, cached, completion int) *schemas.BifrostResponse {
		usage := &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{
			PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: cached},
		}}
		if tier != "" {
			st := schemas.BifrostServiceTier(tier)
			usage.ServiceTier = &st
		}
		return &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
			PassthroughUsage: usage,
			ServedModel:      model.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:     schemas.PassthroughRequest,
				PassthroughPath: "/projects/p/locations/global/interactions/int_1",
				RoutingInfo:     routingInfoFor(schemas.Vertex, model.Model),
			},
		}}
	}
	assert.InDelta(t, 600*0.000001+400*0.0000001+100*0.000006, store.CalculateCost(run("deferred", 1000, 400, 100), nil), 1e-12)
	assert.InDelta(t, 600*0.000002+400*0.0000002+100*0.000012, store.CalculateCost(run("", 1000, 400, 100), nil), 1e-12, "standard run")
	assert.InDelta(t, 250000*0.000002+100*0.000009, store.CalculateCost(run("deferred", 250000, 0, 100), nil), 1e-9, ">200k deferred rates")

	plain := chatPricing(0.000002, 0.000012)
	plain.Provider, plain.Model = "vertex", "gemini-3.5-flash"
	store = testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(plain.Model, plain.Provider, plain.Mode): plain,
	})
	resp := run("deferred", 1000, 0, 100)
	resp.PassthroughResponse.ServedModel = plain.Model
	resp.PassthroughResponse.ExtraFields.RoutingInfo = routingInfoFor(schemas.Vertex, plain.Model)
	assert.InDelta(t, 1000*0.000002+100*0.000012, store.CalculateCost(resp, nil), 1e-12, "no deferred rate bills standard")
}

// Muse on Vertex passthrough names the bare model in its body, and its datasheet row is filed under
// responses mode; the publisher path has no :action, so the lookup reaches it through the chat fallback.
func TestCalculateCost_VertexMetaPublisherPassthrough(t *testing.T) {
	muse := chatPricing(0.00000007, 0.00000035)
	muse.Provider, muse.Model, muse.Mode = "vertex", "muse-ember-1.1", "responses"
	store := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(muse.Model, muse.Provider, muse.Mode): muse,
	})
	resp := &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{
		PassthroughUsage: &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 15, CompletionTokens: 46, TotalTokens: 61}},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType:     schemas.PassthroughRequest,
			PassthroughPath: "/projects/p/locations/global/publishers/meta/v1/responses",
			RoutingInfo:     routingInfoFor(schemas.Vertex, "muse-ember-1.1"),
		},
	}}
	assert.InDelta(t, 15*0.00000007+46*0.00000035, store.CalculateCost(resp, nil), 1e-15)
}

// Passthrough responses can carry a provider-reported cost (e.g. Runware's per-task cost read from
// the raw body). It must win verbatim, with no datasheet entry required.
func TestCalculateCost_PassthroughProviderComputedCost(t *testing.T) {
	s := testStoreWithPricing(t, nil) // no datasheet entry: raw passthrough has no rate

	resp := &schemas.BifrostResponse{
		PassthroughResponse: &schemas.BifrostPassthroughResponse{
			PassthroughUsage: &schemas.BifrostPassthroughUsage{Cost: &schemas.BifrostCost{TotalCost: 0.5}},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:     schemas.PassthroughRequest,
				PassthroughPath: "/v1",
				RoutingInfo:     routingInfoFor(schemas.Runware, "tripo:v3.1@0"),
			},
		},
	}

	assert.Equal(t, 0.5, s.CalculateCost(resp, nil))
}

// passthroughUsageToCostInput must not mutate the caller's usage when attaching a provider-reported
// cost — the cost path is read-only (mirrors the DeepCopy invariant in extractCostInput). Without
// the defensive copy, assigning Cost would write back onto the shared response's LLMUsage.
func TestPassthroughUsageToCostInput_DoesNotMutateSourceUsage(t *testing.T) {
	su := &schemas.BifrostPassthroughUsage{
		LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 100},
		Cost:     &schemas.BifrostCost{TotalCost: 0.5},
	}

	input := passthroughUsageToCostInput(su)

	// The returned input carries the provider-reported cost...
	require.NotNil(t, input.usage)
	require.NotNil(t, input.usage.Cost)
	assert.Equal(t, 0.5, input.usage.Cost.TotalCost)
	// ...but the caller's source usage must be left untouched.
	assert.Nil(t, su.LLMUsage.Cost, "passthroughUsageToCostInput must not mutate su.LLMUsage")
}

// Without a reported cost the datasheet still prices the request.
func TestCalculateCost_ImageFallsBackToDatasheetWithoutReportedCost(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("grok-imagine-image-quality", "xai", "image_generation"): {
			Model: "grok-imagine-image-quality", Provider: "xai", Mode: "image_generation",
			OutputCostPerImage: bifrost.Ptr(0.5),
		},
	})

	usage := &schemas.ImageUsage{}
	usage.NormalizeProviderCost()

	resp := makeImageResponse(schemas.XAI, "grok-imagine-image-quality", usage)
	resp.ImageGenerationResponse.Data = []schemas.ImageData{{URL: "https://imgen.x.ai/x.jpeg"}}

	assert.Equal(t, 0.5, s.CalculateCost(resp, nil))
}

func TestCalculateCost_NoUsageData(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", nil)
	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

func TestCalculateCost_ChatCompletion_GPT4o(t *testing.T) {
	// GPT-4o: $5/M input, $15/M output, cache_read=$0.5/M
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken:       bifrost.Ptr(0.000005),
			OutputCostPerToken:      bifrost.Ptr(0.000015),
			CacheReadInputTokenCost: bifrost.Ptr(0.0000005),
		},
	})

	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     10000,
		CompletionTokens: 2000,
		TotalTokens:      12000,
	})

	cost := s.CalculateCost(resp, nil)
	// 10000*0.000005 + 2000*0.000015 = 0.05 + 0.03 = 0.08
	assert.InDelta(t, 0.08, cost, 1e-12)
}

// TestCalculateCost_ChatCompletion_CostPerRequest verifies the flat per-request
// fee is billed once, additive on top of the usual token-based cost.
func TestCalculateCost_ChatCompletion_CostPerRequest(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model: "gpt-4o", Provider: "openai", Mode: "chat",
			InputCostPerToken:  bifrost.Ptr(0.000005),
			OutputCostPerToken: bifrost.Ptr(0.000015),
			CostPerRequest:     bifrost.Ptr(0.01),
		},
	})

	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     10000,
		CompletionTokens: 2000,
		TotalTokens:      12000,
	})

	cost := s.CalculateCost(resp, nil)
	// 10000*0.000005 + 2000*0.000015 + 0.01 (flat) = 0.08 + 0.01 = 0.09
	assert.InDelta(t, 0.09, cost, 1e-12)
}

func TestCalculateCost_ChatCompletion_Claude35Sonnet_WithCache(t *testing.T) {
	// Claude 3.5 Sonnet (Bedrock): $3/M input, $15/M output, cache_read=$0.3/M, cache_creation=$3.75/M
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-3-5-sonnet-20241022-v2:0", "bedrock", "chat"): {
			Model: "anthropic.claude-3-5-sonnet-20241022-v2:0", Provider: "bedrock", Mode: "chat",
			InputCostPerToken:                 bifrost.Ptr(0.000003),
			OutputCostPerToken:                bifrost.Ptr(0.000015),
			CacheReadInputTokenCost:           bifrost.Ptr(0.0000003),
			CacheCreationInputTokenCost:       bifrost.Ptr(0.00000375),
			InputCostPerTokenAbove200kTokens:  bifrost.Ptr(0.000006),
			OutputCostPerTokenAbove200kTokens: bifrost.Ptr(0.00003),
		},
	})

	resp := makeChatResponse(schemas.Bedrock, "anthropic.claude-3-5-sonnet-20241022-v2:0", &schemas.BifrostLLMUsage{
		PromptTokens:     5000,
		CompletionTokens: 1000,
		TotalTokens:      6000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  3000, // 3000 cache read tokens
			CachedWriteTokens: 500,  // 500 cache creation tokens
		},
	})

	cost := s.CalculateCost(resp, nil)
	// Both cached read and write tokens are input-side deductions from promptTokens.
	// Input: (5000-3000-500)*0.000003 + 3000*0.0000003 + 500*0.00000375 = 0.0045 + 0.0009 + 0.001875 = 0.007275
	// Output: 1000*0.000015 = 0.015
	// Total: 0.007275 + 0.015 = 0.022275
	assert.InDelta(t, 0.022275, cost, 1e-12)
}

func TestCalculateCost_Embedding(t *testing.T) {
	// Titan Embed Text v1: $0.1/M input
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("amazon.titan-embed-text-v1", "bedrock", "embedding"): {
			Model: "amazon.titan-embed-text-v1", Provider: "bedrock", Mode: "embedding",
			InputCostPerToken:  bifrost.Ptr(0.0000001),
			OutputCostPerToken: bifrost.Ptr(0.0),
		},
	})

	resp := makeEmbeddingResponse(schemas.Bedrock, "amazon.titan-embed-text-v1", &schemas.BifrostLLMUsage{
		PromptTokens: 10000,
		TotalTokens:  10000,
	})

	cost := s.CalculateCost(resp, nil)
	// 10000 * 0.0000001 = 0.001
	assert.InDelta(t, 0.001, cost, 1e-12)
}

func TestCalculateCost_Rerank(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("amazon.rerank-v1:0", "bedrock", "rerank"): {
			Model: "amazon.rerank-v1:0", Provider: "bedrock", Mode: "rerank",
			InputCostPerToken:  bifrost.Ptr(0.0),
			OutputCostPerToken: bifrost.Ptr(0.0),
		},
	})

	resp := makeRerankResponse(schemas.Bedrock, "amazon.rerank-v1:0", &schemas.BifrostLLMUsage{
		PromptTokens: 500,
		TotalTokens:  500,
	})

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

func TestCalculateCost_ImageGeneration(t *testing.T) {
	// dall-e-3 via aiml: output_cost_per_image=$0.052
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dall-e-3", "aiml", "image_generation"): {
			Model: "dall-e-3", Provider: "aiml", Mode: "image_generation",
			OutputCostPerImage: bifrost.Ptr(0.052),
		},
	})

	resp := makeImageResponse("aiml", "dall-e-3", &schemas.ImageUsage{
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 3},
	})

	cost := s.CalculateCost(resp, nil)
	// 3 * 0.052 = 0.156
	assert.InDelta(t, 0.156, cost, 1e-12)
}

func TestCalculateCost_StreamRequestTypeNormalized(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Stream request type should be normalized to base type
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionStreamRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_WebSocketResponsesFallsBackToChatPricing(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	resp := &schemas.BifrostResponse{
		ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Response: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.WebSocketResponsesRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_NoPricingData(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	resp := makeChatResponse(schemas.OpenAI, "unknown-model", &schemas.BifrostLLMUsage{
		PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
	})
	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

// =========================================================================
// 12. Pricing resolution — getPricing fallback logic
// =========================================================================

func TestGetPricing_DirectLookup(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestCalculateCost_TogetherAliasUsesTogetherAIPricingWithCache(t *testing.T) {
	const model = "zai-org/GLM-5.2"
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(model, "together_ai", "chat"): {
			Model:                   model,
			Provider:                "together_ai",
			Mode:                    "chat",
			InputCostPerToken:       bifrost.Ptr(1.40 / 1_000_000),
			CacheReadInputTokenCost: bifrost.Ptr(0.26 / 1_000_000),
			OutputCostPerToken:      bifrost.Ptr(4.40 / 1_000_000),
		},
	})
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     36_807_862,
		CompletionTokens: 54_932,
		TotalTokens:      36_862_794,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 33_829_760,
		},
	}

	cost := s.CalculateCost(makeChatResponse("together", model, usage), nil)
	assert.InDelta(t, 13.2067812, cost, 1e-9)
}

func TestGetPricing_GeminiFallsBackToVertex(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-2.0-flash", "vertex", "chat"): {
			Model: "gemini-2.0-flash", Provider: "vertex", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.0000001), OutputCostPerToken: bifrost.Ptr(0.0000004),
		},
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "gemini", Model: "gemini-2.0-flash"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "gemini"})
	assert.Equal(t, 0.0000001, derefF(p.InputCostPerToken))
}

func TestGetPricing_VertexStripsProviderPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-2.0-flash", "vertex", "chat"): chatPricing(0.0000001, 0.0000004),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "vertex", Model: "google/gemini-2.0-flash"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "vertex"})
	assert.Equal(t, 0.0000001, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockAddsAnthropicPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-3-5-sonnet-20241022-v2:0", "bedrock", "chat"): chatPricing(0.000003, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "claude-3-5-sonnet-20241022-v2:0"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock"})
	assert.Equal(t, 0.000003, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockAddsOpenAIPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-oss-120b", "bedrock", "chat"): chatPricing(0.00000015, 0.0000006),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "gpt-oss-120b"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000015, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockAddsGooglePrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("google.gemma-4-31b", "bedrock", "chat"): chatPricing(0.00000014, 0.0000004),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "gemma-4-31b"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000014, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockAddsXAIPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("xai.grok-4.3", "bedrock", "chat"): chatPricing(0.00000125, 0.0000025),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "grok-4.3"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000125, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleFallsBackToBedrock(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-oss-120b", "bedrock", "chat"): chatPricing(0.00000015, 0.0000006),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "openai.gpt-oss-120b"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000015, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleResponsesFallsBackToBedrockChat(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-oss-120b", "bedrock", "chat"): chatPricing(0.00000015, 0.0000006),
	})
	// bedrock_mantle provider + responses request → try bedrock + responses → try bedrock + chat
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "openai.gpt-oss-120b"}, schemas.ResponsesRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000015, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleAddsAnthropicPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-3-5-sonnet-20241022-v2:0", "bedrock", "chat"): chatPricing(0.000003, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "claude-3-5-sonnet-20241022-v2:0"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.000003, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleAddsOpenAIPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-oss-120b", "bedrock", "chat"): chatPricing(0.00000015, 0.0000006),
	})
	// bedrock_mantle folds onto bedrock, then the openai. prefix retry fires
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "gpt-oss-120b"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00000015, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleResponsesAddsOpenAIPrefix(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-5.5", "bedrock", "responses"): chatPricing(0.0000055, 0.000033),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "gpt-5.5"}, schemas.ResponsesRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.0000055, derefF(p.InputCostPerToken))
}

func TestGetPricing_ResponsesFallsBackToChat(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ResponsesRequest, LookupScopes{Provider: "openai"})
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestGetPricing_ResponsesStreamFallsBackToChat(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ResponsesStreamRequest, LookupScopes{Provider: "openai"})
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

// TestCalculateCost_RealtimeCatalogMode verifies text and audio usage are priced from realtime rows.
func TestCalculateCost_RealtimeCatalogMode(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model: "gpt-realtime", Provider: "openai", Mode: "realtime",
		InputCostPerToken: bifrost.Ptr(0.000004), OutputCostPerToken: bifrost.Ptr(0.000016),
		InputCostPerAudioToken: bifrost.Ptr(0.000032), OutputCostPerAudioToken: bifrost.Ptr(0.000064),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens: 100, OutputTokens: 50, TotalTokens: 150,
			InputTokensDetails:  &schemas.ResponsesResponseInputTokens{TextTokens: 40, AudioTokens: 60},
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{TextTokens: 20, AudioTokens: 30},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.RealtimeRequest, RoutingInfo: routingInfoFor(schemas.OpenAI, pricing.Model),
		},
	}}
	breakdown := s.CalculateCostBreakdown(resp, nil)
	require.NotNil(t, breakdown)
	assert.InDelta(t, 0.00432, breakdown.TotalCost, 1e-12)
	assert.InDelta(t, 0.00192, breakdown.InputCostDetails.AudioCost, 1e-12)
	assert.InDelta(t, 0.00192, breakdown.OutputCostDetails.AudioCost, 1e-12)
}

// TestGetPricing_RealtimeModeOrder verifies realtime, responses, then chat precedence.
func TestGetPricing_RealtimeModeOrder(t *testing.T) {
	for _, modes := range [][]string{{"realtime", "responses", "chat"}, {"responses", "chat"}, {"chat"}} {
		t.Run(modes[0], func(t *testing.T) {
			entries := map[string]configstoreTables.TableModelPricing{}
			for i, mode := range modes {
				entries[makeKeyNormalized("gpt-realtime", "openai", mode)] = chatPricing(float64(i+1), 0)
			}
			s := testStoreWithPricing(t, entries)
			pricing := s.resolvePricing(routingInfoFor(schemas.OpenAI, "gpt-realtime"), schemas.RealtimeRequest, LookupScopes{Provider: "openai"})
			require.NotNil(t, pricing)
			assert.Equal(t, 1.0, derefF(pricing.InputCostPerToken))
		})
	}
}

func TestGetPricing_RealtimeFallsBackToChat(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.RealtimeRequest, LookupScopes{Provider: "openai"})
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestGetPricing_ChatFallsBackToResponses(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "responses"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, p)
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestGetPricing_ChatStreamFallsBackToResponses(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "responses"): chatPricing(0.000005, 0.000015),
	})
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionStreamRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, p)
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestGetPricing_BedrockMantleChatStreamFallsBackToBedrockResponses(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-5.5", "bedrock", "responses"): chatPricing(0.0000055, 0.000033),
	})
	// The datasheet files openai.gpt-5.5 as responses-only, but bedrock serves it
	// over chat completions too: bedrock_mantle folds onto bedrock, chat mode
	// misses, and the responses row is used.
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock_mantle", Model: "openai.gpt-5.5"}, schemas.ChatCompletionStreamRequest, LookupScopes{Provider: "bedrock_mantle"})
	require.NotNil(t, p)
	assert.Equal(t, 0.0000055, derefF(p.InputCostPerToken))
	assert.Equal(t, 0.000033, derefF(p.OutputCostPerToken))
}

func TestGetPricing_BedrockChatAddsOpenAIPrefixThenFallsBackToResponses(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("openai.gpt-5.5", "bedrock", "responses"): chatPricing(0.0000055, 0.000033),
	})
	// Bare model name + chat request: the openai. prefix retry fires, then the
	// prefixed key falls back to responses mode.
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "gpt-5.5"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock"})
	require.NotNil(t, p)
	assert.Equal(t, 0.0000055, derefF(p.InputCostPerToken))
}

func TestGetPricing_ExactModeWinsOverFallback(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"):      chatPricing(0.000005, 0.000015),
		makeKeyNormalized("gpt-4o", "openai", "responses"): chatPricing(0.000009, 0.000036),
	})
	chat := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, chat)
	assert.Equal(t, 0.000005, derefF(chat.InputCostPerToken))

	responses := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}, schemas.ResponsesRequest, LookupScopes{Provider: "openai"})
	require.NotNil(t, responses)
	assert.Equal(t, 0.000009, derefF(responses.InputCostPerToken))
}

func TestGetPricing_GeminiChatFallsBackToVertexResponses(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-2.0-flash", "vertex", "responses"): chatPricing(0.0000001, 0.0000004),
	})
	// gemini provider + chat request → try vertex + chat → try vertex + responses
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "gemini", Model: "gemini-2.0-flash"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "gemini"})
	require.NotNil(t, p)
	assert.Equal(t, 0.0000001, derefF(p.InputCostPerToken))
}

func TestGetPricing_GeminiResponsesFallsBackToVertexChat(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gemini-2.0-flash", "vertex", "chat"): chatPricing(0.0000001, 0.0000004),
	})
	// gemini provider + responses request → try vertex + responses → try vertex + chat
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "gemini", Model: "gemini-2.0-flash"}, schemas.ResponsesRequest, LookupScopes{Provider: "gemini"})
	assert.Equal(t, 0.0000001, derefF(p.InputCostPerToken))
}

func TestGetPricing_NotFound(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "nonexistent"}, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai"})
	assert.Nil(t, p)
}

// =========================================================================
// 13. resolvePricing — deployment fallback
// =========================================================================

func TestResolvePricing_DeploymentFallback(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("my-deployment", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Model not found directly, but deployment matches
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o-custom", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "my-deployment"}}, schemas.ChatCompletionRequest, LookupScopes{})
	require.NotNil(t, p)
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestResolvePricing_ResolvedModelHasPriority(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"):        chatPricing(0.000005, 0.000015),
		makeKeyNormalized("my-deployment", "openai", "chat"): chatPricing(0.000001, 0.000002),
	})

	// Resolved model ("my-deployment") is looked up first and has priority
	// over the originally requested model ("gpt-4o").
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "my-deployment"}}, schemas.ChatCompletionRequest, LookupScopes{})
	require.NotNil(t, p)
	assert.Equal(t, 0.000001, derefF(p.InputCostPerToken))
}

func TestResolvePricing_PatternAliasPricesExpandedModelID(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-opus-5", "bedrock", "chat"):    chatPricing(0.000005, 0.000025),
		makeKeyNormalized("us.anthropic.claude-opus-5", "bedrock", "chat"): chatPricing(0.0000055, 0.0000275),
	})
	aliases := schemas.KeyAliases{"regex:(claude-.*)": {ModelID: "us.anthropic.$1"}}
	ac := aliases.ResolveConfig("claude-opus-5")
	require.NotNil(t, ac)

	// The regional row wins over the base row the requested name falls back to.
	info := schemas.RoutingInfo{Provider: "bedrock", Model: "claude-opus-5", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: ac.ModelID, ModelName: ac.ModelName}}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{})
	require.NotNil(t, p)
	assert.Equal(t, 0.0000055, derefF(p.InputCostPerToken))

	// An upstream id with no row of its own is priced from the requested name.
	info.ResolvedKeyAlias.ModelID = "global.anthropic.claude-opus-5"
	p = s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{})
	require.NotNil(t, p)
	assert.Equal(t, 0.000005, derefF(p.InputCostPerToken))
}

func TestResolvePricing_NothingFound(t *testing.T) {
	s := testStoreWithPricing(t, nil)
	p := s.resolvePricing(schemas.RoutingInfo{Provider: "openai", Model: "unknown"}, schemas.ChatCompletionRequest, LookupScopes{})
	assert.Nil(t, p)
}

// =========================================================================
// 14. normalizeStreamRequestType
// =========================================================================

func TestNormalizeStreamRequestType(t *testing.T) {
	tests := []struct {
		input    schemas.RequestType
		expected schemas.RequestType
	}{
		{schemas.ChatCompletionStreamRequest, schemas.ChatCompletionRequest},
		{schemas.TextCompletionStreamRequest, schemas.TextCompletionRequest},
		{schemas.ResponsesStreamRequest, schemas.ResponsesRequest},
		{schemas.SpeechStreamRequest, schemas.SpeechRequest},
		{schemas.TranscriptionStreamRequest, schemas.TranscriptionRequest},
		{schemas.ImageGenerationStreamRequest, schemas.ImageGenerationRequest},
		{schemas.ImageEditStreamRequest, schemas.ImageEditRequest},
		{schemas.RealtimeRequest, schemas.RealtimeRequest},             // realtime is its own base type
		{schemas.ChatCompletionRequest, schemas.ChatCompletionRequest}, // non-stream unchanged
		{schemas.EmbeddingRequest, schemas.EmbeddingRequest},           // non-stream unchanged
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, normalizeStreamRequestType(tt.input), "for input %s", tt.input)
	}
}

// =========================================================================
// 15. responsesUsageToBifrostUsage
// =========================================================================

func TestResponsesUsageToBifrostUsage_Basic(t *testing.T) {
	u := &schemas.ResponsesResponseUsage{
		InputTokens:  100,
		OutputTokens: 50,
		TotalTokens:  150,
	}
	result := responsesUsageToBifrostUsage(u)
	assert.Equal(t, 100, result.PromptTokens)
	assert.Equal(t, 50, result.CompletionTokens)
	assert.Equal(t, 150, result.TotalTokens)
	assert.Nil(t, result.PromptTokensDetails)
	assert.Nil(t, result.CompletionTokensDetails)
}

func TestResponsesUsageToBifrostUsage_WithTokenDetails(t *testing.T) {
	numQueries := 2
	u := &schemas.ResponsesResponseUsage{
		InputTokens:  1000,
		OutputTokens: 500,
		TotalTokens:  1500,
		InputTokensDetails: &schemas.ResponsesResponseInputTokens{
			CachedReadTokens:  300,
			CachedWriteTokens: 50,
			TextTokens:        600,
			AudioTokens:       50,
			ImageTokens:       50,
		},
		OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
			ReasoningTokens:  100,
			NumSearchQueries: &numQueries,
		},
		ToolUsage: &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: numQueries}},
	}
	result := responsesUsageToBifrostUsage(u)

	require.NotNil(t, result.PromptTokensDetails)
	assert.Equal(t, 300, result.PromptTokensDetails.CachedReadTokens)
	assert.Equal(t, 50, result.PromptTokensDetails.CachedWriteTokens)
	assert.Equal(t, 600, result.PromptTokensDetails.TextTokens)
	assert.Equal(t, 50, result.PromptTokensDetails.AudioTokens)
	assert.Equal(t, 50, result.PromptTokensDetails.ImageTokens)

	require.NotNil(t, result.CompletionTokensDetails)
	assert.Equal(t, 100, result.CompletionTokensDetails.ReasoningTokens)
	require.NotNil(t, result.CompletionTokensDetails.NumSearchQueries)
	assert.Equal(t, 2, *result.CompletionTokensDetails.NumSearchQueries)
	assert.Equal(t, 2, result.ToolUsage.WebSearch.NumRequests)
}

// =========================================================================
// 16. Edge cases
// =========================================================================

func TestCalculateCost_200kTier_EndToEnd(t *testing.T) {
	// Claude 3.5 Sonnet Bedrock with 200k tier pricing
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-3-5-sonnet-20240620-v1:0", "bedrock", "chat"): {
			Model: "anthropic.claude-3-5-sonnet-20240620-v1:0", Provider: "bedrock", Mode: "chat",
			InputCostPerToken:                          bifrost.Ptr(0.000003),
			OutputCostPerToken:                         bifrost.Ptr(0.000015),
			InputCostPerTokenAbove200kTokens:           bifrost.Ptr(0.000006),
			OutputCostPerTokenAbove200kTokens:          bifrost.Ptr(0.00003),
			CacheReadInputTokenCost:                    bifrost.Ptr(0.0000003),
			CacheCreationInputTokenCost:                bifrost.Ptr(0.00000375),
			CacheReadInputTokenCostAbove200kTokens:     bifrost.Ptr(0.0000006),
			CacheCreationInputTokenCostAbove200kTokens: bifrost.Ptr(0.0000075),
		},
	})

	resp := makeChatResponse(schemas.Bedrock, "anthropic.claude-3-5-sonnet-20240620-v1:0", &schemas.BifrostLLMUsage{
		PromptTokens:     210000,
		CompletionTokens: 20000,
		TotalTokens:      230000, // input is above 200k
	})

	cost := s.CalculateCost(resp, nil)
	// Tiered rate: input=0.000006, output=0.00003
	// 210000*0.000006 + 20000*0.00003 = 1.26 + 0.6 = 1.86
	assert.InDelta(t, 1.86, cost, 1e-9)
}

func TestCalculateCost_272kTier_EndToEnd(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-3-7-sonnet", "anthropic", "chat"): {
			Model:                                  "claude-3-7-sonnet",
			Provider:                               "anthropic",
			Mode:                                   "chat",
			InputCostPerToken:                      new(0.000003),
			OutputCostPerToken:                     new(0.000015),
			InputCostPerTokenAbove200kTokens:       new(0.000006),
			OutputCostPerTokenAbove200kTokens:      new(0.00003),
			InputCostPerTokenAbove272kTokens:       new(0.000009),
			OutputCostPerTokenAbove272kTokens:      new(0.000045),
			CacheReadInputTokenCost:                new(0.0000003),
			CacheReadInputTokenCostAbove200kTokens: new(0.0000006),
			CacheReadInputTokenCostAbove272kTokens: new(0.0000009),
		},
	})

	resp := makeChatResponse(schemas.Anthropic, "claude-3-7-sonnet", &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000, // input is above 272k
	})

	cost := s.CalculateCost(resp, nil)
	// Tiered rate: input=0.000009, output=0.000045
	// 280000*0.000009 + 30000*0.000045 = 2.52 + 1.35 = 3.87
	assert.InDelta(t, 3.87, cost, 1e-9)
}

func TestCalculateCost_272kTier_CacheReadFallbackChain(t *testing.T) {
	// Verifies the 272k cache read rate takes precedence over 200k and base rates
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-3-7-sonnet", "anthropic", "chat"): {
			Model:                                  "claude-3-7-sonnet",
			Provider:                               "anthropic",
			Mode:                                   "chat",
			InputCostPerToken:                      new(0.000003),
			OutputCostPerToken:                     new(0.000015),
			InputCostPerTokenAbove272kTokens:       new(0.000009),
			OutputCostPerTokenAbove272kTokens:      new(0.000045),
			CacheReadInputTokenCost:                new(0.0000003),
			CacheReadInputTokenCostAbove200kTokens: new(0.0000006),
			CacheReadInputTokenCostAbove272kTokens: new(0.0000009),
		},
	})

	resp := makeChatResponse(schemas.Anthropic, "claude-3-7-sonnet", &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 50000,
		},
	})

	cost := s.CalculateCost(resp, nil)
	// Non-cached input: (280000-50000) * 0.000009 = 230000 * 0.000009 = 2.07
	// Cached read (272k rate): 50000 * 0.0000009 = 0.045
	// Output: 30000 * 0.000045 = 1.35
	// Total: 2.07 + 0.045 + 1.35 = 3.465
	assert.InDelta(t, 3.465, cost, 1e-9)
}

// =========================================================================
// Priority tier tests
// =========================================================================

func TestComputeTextCost_PriorityUsesInputOutputPriorityRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenPriority = new(0.000006)
	p.OutputCostPerTokenPriority = new(0.00003)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})

	// Uses priority rates: 1000*0.000006 + 500*0.00003 = 0.006 + 0.015 = 0.021
	assert.InDelta(t, 0.021, cost, 1e-12)
}

func TestComputeTextCost_NonPriorityIgnoresPriorityRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenPriority = new(0.000006)
	p.OutputCostPerTokenPriority = new(0.00003)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Uses base rates, ignores priority fields: 1000*0.000003 + 500*0.000015 = 0.003 + 0.0075 = 0.0105
	assert.InDelta(t, 0.0105, cost, 1e-12)
}

func TestComputeTextCost_Priority272kTier(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenPriority = new(0.000006)
	p.OutputCostPerTokenPriority = new(0.00003)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.InputCostPerTokenAbove272kTokensPriority = new(0.000012)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)
	p.OutputCostPerTokenAbove272kTokensPriority = new(0.00006)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})

	// Uses 272k priority rates: 280000*0.000012 + 30000*0.00006 = 3.36 + 1.80 = 5.16
	assert.InDelta(t, 5.16, cost, 1e-9)
}

func TestComputeTextCost_Priority272kTierFallsBackToNonPriority272k(t *testing.T) {
	// Priority flag set but no priority-specific 272k rate — fall back to non-priority 272k
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     280000,
		CompletionTokens: 30000,
		TotalTokens:      310000,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})

	// Falls back to non-priority 272k rate: 280000*0.000009 + 30000*0.000045 = 2.52 + 1.35 = 3.87
	assert.InDelta(t, 3.87, cost, 1e-9)
}

func TestComputeTextCost_PriorityCacheReadRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenPriority = new(0.000006)
	p.OutputCostPerTokenPriority = new(0.00003)
	p.CacheReadInputTokenCost = new(0.0000003)
	p.CacheReadInputTokenCostPriority = new(0.0000006)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 400,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})

	// Non-cached input: (1000-400)*0.000006 = 600*0.000006 = 0.0036
	// Cached read (priority rate): 400*0.0000006 = 0.00024
	// Output: 500*0.00003 = 0.015
	// Total: 0.0036 + 0.00024 + 0.015 = 0.01884
	assert.InDelta(t, 0.01884, cost, 1e-12)
}

func TestCalculateCost_PriorityTier_EndToEnd(t *testing.T) {
	tier := schemas.BifrostServiceTierPriority
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model:                      "gpt-4o",
			Provider:                   "openai",
			Mode:                       "chat",
			InputCostPerToken:          new(0.000005),
			OutputCostPerToken:         new(0.000015),
			InputCostPerTokenPriority:  new(0.000010),
			OutputCostPerTokenPriority: new(0.000030),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ServiceTier: &tier,
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     1000,
				CompletionTokens: 500,
				TotalTokens:      1500,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Priority rates: 1000*0.000010 + 500*0.000030 = 0.010 + 0.015 = 0.025
	assert.InDelta(t, 0.025, cost, 1e-12)
}

func TestCalculateCost_NonPriorityServiceTier_UsesBaseRate(t *testing.T) {
	tier := schemas.BifrostServiceTierAuto
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model:                      "gpt-4o",
			Provider:                   "openai",
			Mode:                       "chat",
			InputCostPerToken:          new(0.000005),
			OutputCostPerToken:         new(0.000015),
			InputCostPerTokenPriority:  new(0.000010),
			OutputCostPerTokenPriority: new(0.000030),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ServiceTier: &tier,
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     1000,
				CompletionTokens: 500,
				TotalTokens:      1500,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Base rates (not priority): 1000*0.000005 + 500*0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestTieredCacheReadRate_FallbackOrder(t *testing.T) {
	// 272k rate takes precedence over 200k, 200k over base, base over input rate
	t.Run("uses_272k_when_above_272k", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostAbove200kTokens = new(0.0000006)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		assert.Equal(t, 0.0000009, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{}))
	})
	t.Run("uses_200k_when_between_200k_and_272k", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostAbove200kTokens = new(0.0000006)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		assert.Equal(t, 0.0000006, tieredCacheReadInputTokenRate(&p, 230000, serviceTier{}))
	})
	t.Run("uses_base_cache_rate_when_below_200k", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostAbove200kTokens = new(0.0000006)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		assert.Equal(t, 0.0000003, tieredCacheReadInputTokenRate(&p, 1500, serviceTier{}))
	})
	t.Run("falls_back_to_input_rate_when_no_cache_rate_set", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		// No cache rates set at all
		assert.Equal(t, 0.000003, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{}))
	})
	t.Run("priority_uses_272k_priority_rate", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostPriority = new(0.0000006)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		p.CacheReadInputTokenCostAbove272kTokensPriority = new(0.0000012)
		assert.Equal(t, 0.0000012, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{isPriority: true}))
	})
	t.Run("priority_falls_back_to_272k_non_priority_when_priority_rate_missing", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		assert.Equal(t, 0.0000009, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{isPriority: true}))
	})
	t.Run("priority_uses_priority_base_cache_rate_below_tiers", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostPriority = new(0.0000006)
		assert.Equal(t, 0.0000006, tieredCacheReadInputTokenRate(&p, 1500, serviceTier{isPriority: true}))
	})
	t.Run("flex_uses_flex_cache_rate", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostFlex = new(0.0000005)
		assert.Equal(t, 0.0000005, tieredCacheReadInputTokenRate(&p, 1500, serviceTier{isFlex: true}))
	})
	t.Run("flex_uses_flex_cache_rate_regardless_of_token_count", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		p.CacheReadInputTokenCostFlex = new(0.0000005)
		p.CacheReadInputTokenCostAbove272kTokens = new(0.0000009)
		// Even above 272k, flex flat rate takes precedence
		assert.Equal(t, 0.0000005, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{isFlex: true}))
	})
	t.Run("flex_falls_back_to_base_cache_rate_when_no_flex_cache_rate", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCost = new(0.0000003)
		// No flex cache rate — falls back to base cache rate
		assert.Equal(t, 0.0000003, tieredCacheReadInputTokenRate(&p, 1500, serviceTier{isFlex: true}))
	})
	t.Run("flex_wins_over_272k_priority_and_priority_base_when_all_present", func(t *testing.T) {
		p := chatPricing(0.000003, 0.000015)
		p.CacheReadInputTokenCostAbove272kTokens = new(5e-7)
		p.CacheReadInputTokenCostFlex = new(1.3e-7)
		p.CacheReadInputTokenCostPriority = new(5e-7)
		p.CacheReadInputTokenCostAbove272kTokensPriority = new(0.000001)
		// token count exceeds 272k — but flex flat rate should still win
		assert.Equal(t, 1.3e-7, tieredCacheReadInputTokenRate(&p, 280000, serviceTier{isFlex: true}))
	})
}

// =========================================================================
// tierFromResponse tests
// =========================================================================

func TestTierFromResponse_Priority(t *testing.T) {
	s := schemas.BifrostServiceTierPriority
	tier := tierFromResponse(&s, nil, nil)
	assert.True(t, tier.isPriority)
	assert.False(t, tier.isFlex)
}

func TestTierFromResponse_Flex(t *testing.T) {
	s := schemas.BifrostServiceTierFlex
	tier := tierFromResponse(&s, nil, nil)
	assert.False(t, tier.isPriority)
	assert.True(t, tier.isFlex)
}

func TestTierFromResponse_Ultrafast(t *testing.T) {
	s := schemas.BifrostServiceTierUltrafast
	tier := tierFromResponse(&s, nil, nil)
	assert.False(t, tier.isPriority)
	assert.False(t, tier.isFlex)
	assert.True(t, tier.isUltrafast)
}

// OpenAI renamed Priority processing to Fast mode on 2026-07-30 and accepts
// service_tier "priority" and "fast" interchangeably, so "fast" bills on the
// priority columns. It must not flip isFast, which is the Anthropic speed flag.
func TestTierFromResponse_Fast(t *testing.T) {
	s := schemas.BifrostServiceTierFast
	tier := tierFromResponse(&s, nil, nil)
	assert.True(t, tier.isPriority)
	assert.False(t, tier.isFlex)
	assert.False(t, tier.isUltrafast)
	assert.False(t, tier.isFast)
}

func TestUltrafastRates(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                    new(1.0),
		OutputCostPerToken:                   new(2.0),
		CacheReadInputTokenCost:              new(0.5),
		CacheCreationInputTokenCost:          new(0.75),
		InputCostPerTokenUltrafast:           new(3.0),
		OutputCostPerTokenUltrafast:          new(6.0),
		CacheReadInputTokenCostUltrafast:     new(1.5),
		CacheCreationInputTokenCostUltrafast: new(2.25),
	}
	tier := serviceTier{isUltrafast: true}
	assert.Equal(t, 3.0, tieredInputRate(&p, 1000, tier))
	assert.Equal(t, 6.0, tieredOutputRate(&p, 1000, tier))
	assert.Equal(t, 1.5, tieredCacheReadInputTokenRate(&p, 1000, tier))
	assert.Equal(t, 2.25, tieredCacheCreationInputTokenRate(&p, 1000, tier))
}

func TestUltrafastRatesFallBackToStandardWhenUnconfigured(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:           new(1.0),
		OutputCostPerToken:          new(2.0),
		CacheReadInputTokenCost:     new(0.5),
		CacheCreationInputTokenCost: new(0.75),
	}
	tier := serviceTier{isUltrafast: true}
	assert.Equal(t, 1.0, tieredInputRate(&p, 1000, tier))
	assert.Equal(t, 2.0, tieredOutputRate(&p, 1000, tier))
	assert.Equal(t, 0.5, tieredCacheReadInputTokenRate(&p, 1000, tier))
	assert.Equal(t, 0.75, tieredCacheCreationInputTokenRate(&p, 1000, tier))
}

func TestUltrafastAbove272kRates(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                                   new(1.0),
		OutputCostPerToken:                                  new(2.0),
		CacheReadInputTokenCost:                             new(0.5),
		CacheCreationInputTokenCost:                         new(0.75),
		InputCostPerTokenAbove272kTokens:                    new(10.0),
		OutputCostPerTokenAbove272kTokens:                   new(20.0),
		CacheReadInputTokenCostAbove272kTokens:              new(5.0),
		CacheCreationInputTokenCostAbove272kTokens:          new(7.5),
		InputCostPerTokenUltrafast:                          new(3.0),
		OutputCostPerTokenUltrafast:                         new(6.0),
		CacheReadInputTokenCostUltrafast:                    new(1.5),
		CacheCreationInputTokenCostUltrafast:                new(2.25),
		InputCostPerTokenAbove272kTokensUltrafast:           new(30.0),
		OutputCostPerTokenAbove272kTokensUltrafast:          new(60.0),
		CacheReadInputTokenCostAbove272kTokensUltrafast:     new(15.0),
		CacheCreationInputTokenCostAbove272kTokensUltrafast: new(22.5),
	}
	tier := serviceTier{isUltrafast: true}
	above := TokenTierAbove272K + 1

	assert.Equal(t, 30.0, tieredInputRate(&p, above, tier))
	assert.Equal(t, 60.0, tieredOutputRate(&p, above, tier))
	assert.Equal(t, 15.0, tieredCacheReadInputTokenRate(&p, above, tier))
	assert.Equal(t, 22.5, tieredCacheCreationInputTokenRate(&p, above, tier))

	// At or below the boundary the flat ultrafast rate still applies.
	assert.Equal(t, 3.0, tieredInputRate(&p, TokenTierAbove272K, tier))
	assert.Equal(t, 6.0, tieredOutputRate(&p, TokenTierAbove272K, tier))
	assert.Equal(t, 1.5, tieredCacheReadInputTokenRate(&p, TokenTierAbove272K, tier))
	assert.Equal(t, 2.25, tieredCacheCreationInputTokenRate(&p, TokenTierAbove272K, tier))

	// Standard tier above 272k is unaffected by the ultrafast long-context rates.
	assert.Equal(t, 10.0, tieredInputRate(&p, above, serviceTier{}))
	assert.Equal(t, 20.0, tieredOutputRate(&p, above, serviceTier{}))
	assert.Equal(t, 5.0, tieredCacheReadInputTokenRate(&p, above, serviceTier{}))
	assert.Equal(t, 7.5, tieredCacheCreationInputTokenRate(&p, above, serviceTier{}))
}

func TestUltrafastAbove272kFallsBackToFlatUltrafast(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:                          new(1.0),
		OutputCostPerToken:                         new(2.0),
		CacheReadInputTokenCost:                    new(0.5),
		CacheCreationInputTokenCost:                new(0.75),
		InputCostPerTokenAbove272kTokens:           new(10.0),
		OutputCostPerTokenAbove272kTokens:          new(20.0),
		CacheReadInputTokenCostAbove272kTokens:     new(5.0),
		CacheCreationInputTokenCostAbove272kTokens: new(7.5),
		InputCostPerTokenUltrafast:                 new(3.0),
		OutputCostPerTokenUltrafast:                new(6.0),
		CacheReadInputTokenCostUltrafast:           new(1.5),
		CacheCreationInputTokenCostUltrafast:       new(2.25),
	}
	tier := serviceTier{isUltrafast: true}
	above := TokenTierAbove272K + 1
	assert.Equal(t, 3.0, tieredInputRate(&p, above, tier))
	assert.Equal(t, 6.0, tieredOutputRate(&p, above, tier))
	assert.Equal(t, 1.5, tieredCacheReadInputTokenRate(&p, above, tier))
	assert.Equal(t, 2.25, tieredCacheCreationInputTokenRate(&p, above, tier))
}

// TestUltrafastAbove272kFromDatasheetJSON feeds the gpt-6-astra datasheet entry
// through the production JSON -> row conversion, so a missing json tag or
// conversion-map line for the long-context ultrafast rates fails here.
func TestUltrafastAbove272kFromDatasheetJSON(t *testing.T) {
	p := pricingRowFromDatasheetJSON(t, "gpt-6-astra", `{
		"provider": "openai", "mode": "responses", "base_model": "gpt-6-astra",
		"input_cost_per_token": 0.00001,
		"input_cost_per_token_above_272k_tokens": 0.00002,
		"input_cost_per_token_ultrafast": 0.00006,
		"input_cost_per_token_above_272k_tokens_ultrafast": 0.00012,
		"output_cost_per_token_ultrafast": 0.0003,
		"output_cost_per_token_above_272k_tokens_ultrafast": 0.00045,
		"cache_read_input_token_cost_ultrafast": 0.000006,
		"cache_read_input_token_cost_above_272k_tokens_ultrafast": 0.000012,
		"cache_creation_input_token_cost_ultrafast": 0.000075,
		"cache_creation_input_token_cost_above_272k_tokens_ultrafast": 0.00015
	}`)
	tier := serviceTier{isUltrafast: true}
	short, long := 100_000, 300_000

	assert.InDelta(t, 0.00006, tieredInputRate(&p, short, tier), 1e-15)
	assert.InDelta(t, 0.00012, tieredInputRate(&p, long, tier), 1e-15)
	assert.InDelta(t, 0.0003, tieredOutputRate(&p, short, tier), 1e-15)
	assert.InDelta(t, 0.00045, tieredOutputRate(&p, long, tier), 1e-15)
	assert.InDelta(t, 0.000006, tieredCacheReadInputTokenRate(&p, short, tier), 1e-15)
	assert.InDelta(t, 0.000012, tieredCacheReadInputTokenRate(&p, long, tier), 1e-15)
	assert.InDelta(t, 0.000075, tieredCacheCreationInputTokenRate(&p, short, tier), 1e-15)
	assert.InDelta(t, 0.00015, tieredCacheCreationInputTokenRate(&p, long, tier), 1e-15)

	roundTrip := convertTablePricingToEntry(&p)
	require.NotNil(t, roundTrip.InputCostPerTokenAbove272kTokensUltrafast)
	require.NotNil(t, roundTrip.OutputCostPerTokenAbove272kTokensUltrafast)
	require.NotNil(t, roundTrip.CacheReadInputTokenCostAbove272kTokensUltrafast)
	require.NotNil(t, roundTrip.CacheCreationInputTokenCostAbove272kTokensUltrafast)
}

func TestTierFromResponse_Default(t *testing.T) {
	for _, s := range []schemas.BifrostServiceTier{schemas.BifrostServiceTierAuto, schemas.BifrostServiceTierDefault, ""} {
		tier := tierFromResponse(&s, nil, nil)
		assert.False(t, tier.isPriority, "expected no priority for %q", s)
		assert.False(t, tier.isFlex, "expected no flex for %q", s)
		assert.False(t, tier.isUltrafast, "expected no ultrafast for %q", s)
	}
}

func TestTierFromResponse_Nil(t *testing.T) {
	tier := tierFromResponse(nil, nil, nil)
	assert.False(t, tier.isPriority)
	assert.False(t, tier.isFlex)
}

// =========================================================================
// Flex tier tests
// =========================================================================

func TestComputeTextCost_FlexUsesFlexRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenFlex = new(0.0000015)
	p.OutputCostPerTokenFlex = new(0.0000075)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})

	// Flex rates: 1000*0.0000015 + 500*0.0000075 = 0.0015 + 0.00375 = 0.00525
	assert.InDelta(t, 0.00525, cost, 1e-12)
}

func TestComputeTextCost_NonFlexIgnoresFlexRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenFlex = new(0.0000015)
	p.OutputCostPerTokenFlex = new(0.0000075)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})

	// Base rates, flex fields ignored: 1000*0.000003 + 500*0.000015 = 0.003 + 0.0075 = 0.0105
	assert.InDelta(t, 0.0105, cost, 1e-12)
}

func TestComputeTextCost_FlexIgnoresTokenTiers(t *testing.T) {
	// Flex is a flat rate — token-count tiers (272k, 200k, 128k) do not apply.
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenFlex = new(0.0000015)
	p.OutputCostPerTokenFlex = new(0.0000075)
	p.InputCostPerTokenAbove272kTokens = new(0.000009)
	p.OutputCostPerTokenAbove272kTokens = new(0.000045)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     250000,
		CompletionTokens: 30000,
		TotalTokens:      280000,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})

	// Flex flat rate overrides 272k tier: 250000*0.0000015 + 30000*0.0000075 = 0.375 + 0.225 = 0.60
	assert.InDelta(t, 0.60, cost, 1e-9)
}

func TestComputeTextCost_FlexCacheReadRate(t *testing.T) {
	p := chatPricing(0.000003, 0.000015)
	p.InputCostPerTokenFlex = new(0.0000015)
	p.OutputCostPerTokenFlex = new(0.0000075)
	p.CacheReadInputTokenCost = new(0.0000003)
	p.CacheReadInputTokenCostFlex = new(0.0000006)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 400,
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})

	// Non-cached input: (1000-400)*0.0000015 = 600*0.0000015 = 0.0009
	// Cached read (flex rate): 400*0.0000006 = 0.00024
	// Output: 500*0.0000075 = 0.00375
	// Total: 0.0009 + 0.00024 + 0.00375 = 0.00489
	assert.InDelta(t, 0.00489, cost, 1e-12)
}

func TestComputeTextCost_FlexFallsBackToBaseWhenNoFlexRate(t *testing.T) {
	// isFlex set but no flex fields configured — falls back to base rates.
	p := chatPricing(0.000003, 0.000015)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})

	// Base rates used as fallback: 1000*0.000003 + 500*0.000015 = 0.003 + 0.0075 = 0.0105
	assert.InDelta(t, 0.0105, cost, 1e-12)
}

func TestCalculateCost_FlexTier_EndToEnd(t *testing.T) {
	tier := schemas.BifrostServiceTierFlex
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): {
			Model:                  "gpt-4o",
			Provider:               "openai",
			Mode:                   "chat",
			InputCostPerToken:      new(0.000005),
			OutputCostPerToken:     new(0.000015),
			InputCostPerTokenFlex:  new(0.0000025),
			OutputCostPerTokenFlex: new(0.0000075),
		},
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ServiceTier: &tier,
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     1000,
				CompletionTokens: 500,
				TotalTokens:      1500,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Flex rates: 1000*0.0000025 + 500*0.0000075 = 0.0025 + 0.00375 = 0.00625
	assert.InDelta(t, 0.00625, cost, 1e-12)
}

func TestCalculateCost_FlexTier_FallsBackToBaseWhenNoFlexRate(t *testing.T) {
	tier := schemas.BifrostServiceTierFlex
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ServiceTier: &tier,
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens:     1000,
				CompletionTokens: 500,
				TotalTokens:      1500,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// No flex rates configured — falls back to base: 1000*0.000005 + 500*0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_ProviderCostZeroTotalStillCalculates(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Provider cost present but TotalCost is 0 → our calculation runs
	resp := makeChatResponse(schemas.OpenAI, "gpt-4o", &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
		Cost: &schemas.BifrostCost{
			TotalCost: 0,
		},
	})

	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_AllCachedTokens(t *testing.T) {
	// All prompt tokens are from cache
	p := chatPricing(0.000005, 0.000015)
	p.CacheReadInputTokenCost = bifrost.Ptr(0.0000005)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 0,
		TotalTokens:      1000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 1000, // All cached
		},
	}

	cost := computeTextCostTotal(&p, usage, serviceTier{})
	// Non-cached: 0, cached: 1000*0.0000005 = 0.0005
	assert.InDelta(t, 0.0005, cost, 1e-12)
}

// =========================================================================
// Nil usage fallbacks — per-unit pricing when no token data is reported
// =========================================================================

func TestCalculateCost_ImageGeneration_NilUsage_PerImagePricing(t *testing.T) {
	// Image response exists but Usage is nil — should default to 1 image with per-image pricing
	pricing := configstoreTables.TableModelPricing{
		Model:              "dall-e-3",
		Provider:           "openai",
		Mode:               "image_generation",
		InputCostPerToken:  bifrost.Ptr(0.0),
		OutputCostPerImage: bifrost.Ptr(0.04),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dall-e-3", "openai", "image_generation"): pricing,
	})

	resp := makeImageResponse("openai", "dall-e-3", nil)
	cost := s.CalculateCost(resp, nil)
	// 1 image * $0.04 = $0.04
	assert.InDelta(t, 0.04, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_ReportedTokensPerImagePricing(t *testing.T) {
	// BytePlus Seedream reports output tokens but the datasheet row prices per image.
	pricing := configstoreTables.TableModelPricing{
		Model:              "dola-seedream-5-0-pro-260628",
		Provider:           "byteplus",
		Mode:               "image_generation",
		InputCostPerImage:  bifrost.Ptr(0.003),
		OutputCostPerImage: bifrost.Ptr(0.045),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dola-seedream-5-0-pro-260628", "byteplus", "image_generation"): pricing,
	})

	resp := makeImageResponse("byteplus", "dola-seedream-5-0-pro-260628", &schemas.ImageUsage{
		OutputTokens: 17424,
		TotalTokens:  17424,
		OutputTokensDetails: &schemas.ImageTokenDetails{
			ImageTokens: 17424,
		},
	})
	resp.ImageGenerationResponse.Data = []schemas.ImageData{{URL: "https://example.com/a.jpeg"}}
	cost := s.CalculateCost(resp, nil)
	// 1 output image * $0.045
	assert.InDelta(t, 0.045, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_NilUsage_InputAndOutputPerImage(t *testing.T) {
	// Both input and output per-image pricing, but no NumInputImages set
	pricing := configstoreTables.TableModelPricing{
		Model:              "test-image-model",
		Provider:           "test",
		Mode:               "image_generation",
		InputCostPerImage:  bifrost.Ptr(0.01),
		OutputCostPerImage: bifrost.Ptr(0.04),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("test-image-model", "test", "image_generation"): pricing,
	})

	resp := makeImageResponse("test", "test-image-model", nil)
	cost := s.CalculateCost(resp, nil)
	// NumInputImages is 0 (not populated from request), so only output pricing applies
	// 1 output image * $0.04 = $0.04
	assert.InDelta(t, 0.04, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_WithInputImages(t *testing.T) {
	// Input + output per-image pricing with NumInputImages populated from request
	pricing := configstoreTables.TableModelPricing{
		Model:              "gpt-image-1",
		Provider:           "openai",
		Mode:               "image_generation",
		InputCostPerImage:  bifrost.Ptr(0.01),
		OutputCostPerImage: bifrost.Ptr(0.04),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): pricing,
	})

	resp := makeImageResponse("openai", "gpt-image-1", &schemas.ImageUsage{
		NumInputImages: 2,
	})
	cost := s.CalculateCost(resp, nil)
	// 2 input images * $0.01 + 1 output image * $0.04 = $0.06
	assert.InDelta(t, 0.06, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_OutputCountFromData(t *testing.T) {
	// Output image count derived from len(Data) via populateOutputImageCount
	pricing := configstoreTables.TableModelPricing{
		Model:              "dall-e-3",
		Provider:           "openai",
		Mode:               "image_generation",
		OutputCostPerImage: bifrost.Ptr(0.04),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dall-e-3", "openai", "image_generation"): pricing,
	})

	resp := &schemas.BifrostResponse{
		ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{
			Data: []schemas.ImageData{
				{URL: "https://example.com/img1.png", Index: 0},
				{URL: "https://example.com/img2.png", Index: 1},
				{URL: "https://example.com/img3.png", Index: 2},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ImageGenerationRequest,
				RoutingInfo: routingInfoFor("openai", "dall-e-3"),
			},
		},
	}
	cost := s.CalculateCost(resp, nil)
	// 3 output images * $0.04 = $0.12
	assert.InDelta(t, 0.12, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_NilUsage_NoPerImagePricing(t *testing.T) {
	// No per-image pricing and no tokens — should return 0
	pricing := configstoreTables.TableModelPricing{
		Model:              "token-only-model",
		Provider:           "test",
		Mode:               "image_generation",
		InputCostPerToken:  bifrost.Ptr(0.000001),
		OutputCostPerToken: bifrost.Ptr(0.000002),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("token-only-model", "test", "image_generation"): pricing,
	})

	resp := makeImageResponse("test", "token-only-model", nil)
	cost := s.CalculateCost(resp, nil)
	// No per-image pricing and all tokens are zero → 0
	assert.InDelta(t, 0.0, cost, 1e-12)
}

func TestCalculateCost_ImageGeneration_EmptyUsage_PerImagePricing(t *testing.T) {
	// Usage exists but all fields are zero — same as nil usage, should use per-image pricing
	pricing := configstoreTables.TableModelPricing{
		Model:              "dall-e-3",
		Provider:           "openai",
		Mode:               "image_generation",
		OutputCostPerImage: bifrost.Ptr(0.04),
	}

	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("dall-e-3", "openai", "image_generation"): pricing,
	})

	resp := makeImageResponse("openai", "dall-e-3", &schemas.ImageUsage{})
	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.04, cost, 1e-12)
}

func TestComputeImageCost_MixedInputTokensOutputPerImage(t *testing.T) {
	// Input has tokens (text prompt), output has no tokens but per-image pricing
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
		OutputCostPerImage: bifrost.Ptr(0.04),
	}
	usage := &schemas.ImageUsage{
		InputTokens:         500,
		OutputTokensDetails: &schemas.ImageTokenDetails{NImages: 2},
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// Input: 500 tokens * $0.000005 = $0.0025
	// Output: no output tokens → falls back to 2 images * $0.04 = $0.08
	assert.InDelta(t, 0.0825, cost, 1e-12)
}

func TestComputeImageCost_MixedInputPerImageOutputTokens(t *testing.T) {
	// Input has no tokens but per-image count, output has tokens
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
		InputCostPerImage:  bifrost.Ptr(0.01),
	}
	usage := &schemas.ImageUsage{
		NumInputImages: 3,
		OutputTokens:   1000,
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// Input: no input tokens → falls back to 3 images * $0.01 = $0.03
	// Output: 1000 tokens * $0.000015 = $0.015
	assert.InDelta(t, 0.045, cost, 1e-12)
}

func TestComputeImageCost_BothHaveTokens_IgnoresPerImage(t *testing.T) {
	// Both sides have tokens — per-image pricing is ignored
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000005),
		OutputCostPerToken: bifrost.Ptr(0.000015),
		InputCostPerImage:  bifrost.Ptr(0.01),
		OutputCostPerImage: bifrost.Ptr(0.04),
	}
	usage := &schemas.ImageUsage{
		InputTokens:    200,
		OutputTokens:   800,
		TotalTokens:    1000,
		NumInputImages: 3,
	}
	cost := computeImageCostTotal(&p, usage, "", "", serviceTier{})
	// Input: 200 * $0.000005 = $0.001 (tokens present, per-image ignored)
	// Output: 800 * $0.000015 = $0.012 (tokens present, per-image ignored)
	assert.InDelta(t, 0.013, cost, 1e-12)
}

func TestCalculateCost_ResponsesWithCodeInterpreter(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4.1", "openai", "chat"): chatPricing(0.000002, 0.000008),
	})

	ciType := schemas.ResponsesMessageTypeCodeInterpreterCall
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  579,
				OutputTokens: 334,
				TotalTokens:  913,
			},
			Output: []schemas.ResponsesMessage{
				{Type: &ciType},
				{Type: &ciType},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ResponsesRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4.1"),
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Token cost only: 579*0.000002 + 334*0.000008 = 0.001158 + 0.002672 = 0.003830
	// Session cost is now tracked via ContainerCreateRequest, not per-response
	assert.InDelta(t, 0.003830, cost, 1e-6)
}

// ---------------------------------------------------------------------------
// computeContainerCreationCost
// ---------------------------------------------------------------------------

func TestComputeContainerCreationCost_Basic(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		Model:                         "container",
		Provider:                      "openai",
		Mode:                          "chat",
		CodeInterpreterCostPerSession: bifrost.Ptr(0.03),
	}
	assert.InDelta(t, 0.03, computeContainerCreationCostTotal(&p), 1e-12)
}

func TestComputeContainerCreationCost_NilPricing(t *testing.T) {
	assert.Equal(t, 0.0, computeContainerCreationCostTotal(nil))
}

func TestComputeContainerCreationCost_NilRate(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		Model:    "container",
		Provider: "openai",
		Mode:     "chat",
	}
	assert.Equal(t, 0.0, computeContainerCreationCostTotal(&p))
}

// ---------------------------------------------------------------------------
// ContainerCreateRequest end-to-end via CalculateCost
// ---------------------------------------------------------------------------

func TestCalculateCost_ContainerCreate_NoMemoryLimit(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("container", "openai", "chat"): {
			Model:                         "container",
			Provider:                      "openai",
			Mode:                          "chat",
			CodeInterpreterCostPerSession: bifrost.Ptr(0.03),
		},
	})

	resp := &schemas.BifrostResponse{
		ContainerCreateResponse: &schemas.BifrostContainerCreateResponse{
			ID:   "cntr_abc123",
			Name: "test-container",
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ContainerCreateRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.03, cost, 1e-12)
}

func TestCalculateCost_ContainerCreate_MemorySpecificEntry(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("container", "openai", "chat"): {
			Model:                         "container",
			Provider:                      "openai",
			Mode:                          "chat",
			CodeInterpreterCostPerSession: bifrost.Ptr(0.03),
		},
		makeKeyNormalized("container-4g", "openai", "chat"): {
			Model:                         "container-4g",
			Provider:                      "openai",
			Mode:                          "chat",
			CodeInterpreterCostPerSession: bifrost.Ptr(0.12),
		},
	})

	resp := &schemas.BifrostResponse{
		ContainerCreateResponse: &schemas.BifrostContainerCreateResponse{
			ID:          "cntr_abc123",
			Name:        "test-container",
			MemoryLimit: "4g",
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ContainerCreateRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.12, cost, 1e-12)
}

func TestCalculateCost_ContainerCreate_FallsBackToBaseEntry(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("container", "openai", "chat"): {
			Model:                         "container",
			Provider:                      "openai",
			Mode:                          "chat",
			CodeInterpreterCostPerSession: bifrost.Ptr(0.03),
		},
	})

	resp := &schemas.BifrostResponse{
		ContainerCreateResponse: &schemas.BifrostContainerCreateResponse{
			ID:          "cntr_abc123",
			Name:        "test-container",
			MemoryLimit: "4g",
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ContainerCreateRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI},
			},
		},
	}

	// No container-4g entry — should fall back to base "container" rate
	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 0.03, cost, 1e-12)
}

func TestCalculateCost_ContainerCreate_NoEntry(t *testing.T) {
	s := testStoreWithPricing(t, nil)

	resp := &schemas.BifrostResponse{
		ContainerCreateResponse: &schemas.BifrostContainerCreateResponse{
			ID:   "cntr_abc123",
			Name: "test-container",
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ContainerCreateRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI},
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

// ---------------------------------------------------------------------------
// Backward-compat: RoutingInfo missing → synthesize from deprecated triplet
//
// Covers callers stuck on the legacy ExtraFields shape:
//   - LoggerPlugin.RecalculateCosts replaying logs written before RoutingInfo existed
//   - Third-party plugins / SDK users that haven't migrated to RoutingInfo
//
// The fallback only fires when RoutingInfo is fully empty (zero Provider,
// zero Model, nil ResolvedKeyAlias). Any partial population is trusted.
// ---------------------------------------------------------------------------

func TestCalculateCost_BackCompat_LegacyFieldsOnly_NoAlias(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Caller populates only the deprecated triplet — no RoutingInfo.
	// Pricing should fall back to Provider + OriginalModelRequested.
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// 1000 * 0.000005 + 500 * 0.000015 = 0.005 + 0.0075 = 0.0125
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_BackCompat_LegacyFieldsOnly_WithAlias(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("my-deployment", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Caller populates only the deprecated triplet with a distinct
	// ResolvedModelUsed (i.e. an alias was matched at original request time
	// and the wire model differs from the caller-facing name). The fallback
	// should route ResolvedModelUsed into ResolvedKeyAlias.ModelID so the
	// catalog lookup hits the deployment-keyed entry.
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "my-alias-name",
				ResolvedModelUsed:      "my-deployment",
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// 1000 * 0.000005 + 500 * 0.000015 = 0.0125, charged via the deployment-keyed entry
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_BackCompat_RoutingInfoWinsOverLegacyFields(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
		makeKeyNormalized("gemini-2.0-flash", "gemini", "chat"): {
			Model:              "gemini-2.0-flash",
			Provider:           "gemini",
			Mode:               "chat",
			InputCostPerToken:  bifrost.Ptr(0.0000001),
			OutputCostPerToken: bifrost.Ptr(0.0000004),
		},
	})

	// Both populated. The modern fields (RoutingInfo) must win — the
	// fallback only fires when RoutingInfo is fully unset.
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				RoutingInfo:            routingInfoFor(schemas.OpenAI, "gpt-4o"),
				Provider:               schemas.Gemini,
				OriginalModelRequested: "gemini-2.0-flash",
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	// Priced via RoutingInfo → openai/gpt-4o → 0.0125 (not the gemini rate).
	assert.InDelta(t, 0.0125, cost, 1e-12)
}

func TestCalculateCost_BackCompat_BothEmpty_ReturnsZero(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// Neither RoutingInfo nor the deprecated triplet are populated.
	// Pricing has no way to identify the model; cost is 0.
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

func TestCalculateCost_BackCompat_PartialRoutingInfo_NoFallback(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	// RoutingInfo has Model but no Provider. The legacy Provider field is
	// also set. The fallback MUST NOT fire — partial RoutingInfo means the
	// caller intended to use RoutingInfo. With Provider unset on RoutingInfo,
	// the catalog lookup fails and cost is 0. (This guards the trigger
	// against false positives.)
	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Model: "gpt-4o"},
				Provider:    schemas.OpenAI,
			},
		},
	}

	cost := s.CalculateCost(resp, nil)
	assert.Equal(t, 0.0, cost)
}

// TestCalculateCostForUsage_MatchesCalculateCost verifies the cost-from-usage helper:
// billing a bare usage object (the failure/cancel path) yields exactly the same
// cost as billing a full BifrostResponse carrying that usage (the success path),
// so failed-but-token-consuming requests are charged at identical rates.
func TestCalculateCostForUsage_MatchesCalculateCost(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-4o"),
			},
		},
	}

	respCost := s.CalculateCost(resp, nil)
	usageCost := s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"}, schemas.ChatCompletionRequest, nil)

	assert.Greater(t, respCost, 0.0, "response cost should be positive")
	assert.Equal(t, respCost, usageCost, "bare-usage cost must equal full-response cost")
}

// TestCalculateCostBreakdownForUsage_CarriesSplit verifies the breakdown variant
// returns the same total as the scalar path and carries the input/output split
// so bare-usage billing can denormalize per category.
func TestCalculateCostBreakdownForUsage_CarriesSplit(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})

	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}

	bd := s.CalculateCostBreakdownForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, bd)
	// 1000*0.000005 input, 500*0.000015 output.
	assert.InDelta(t, 0.005, bd.InputCost, 1e-12)
	assert.InDelta(t, 0.0075, bd.OutputCost, 1e-12)
	assert.InDelta(t, bd.TotalCost, bd.InputCost+bd.OutputCost+bd.AdditionalCost, 1e-12)
	// Total matches the scalar path exactly.
	assert.Equal(t, s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"}, schemas.ChatCompletionRequest, nil), bd.TotalCost)
}

// TestCalculateCostForUsage_NilUsageIsZero verifies the helper bills nothing
// when there is no usage (e.g. a failure that consumed no tokens).
func TestCalculateCostForUsage_NilUsageIsZero(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o", "openai", "chat"): chatPricing(0.000005, 0.000015),
	})
	assert.Equal(t, 0.0, s.CalculateCostForUsage(nil, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"}, schemas.ChatCompletionRequest, nil))
}

// TestCalculateCostForUsage_AppliesServedTier verifies the cancel/failure billing
// path honors the served Anthropic tier carried internally on the usage (fast mode
// + data residency), so interrupted fast or US-residency streams keep their
// multiplier instead of being billed as standard/global.
func TestCalculateCostForUsage_AppliesServedTier(t *testing.T) {
	p := chatPricing(0.000005, 0.000015) // base $5/$15 per MTok
	p.InputCostPerTokenFast = bifrost.Ptr(0.00001)
	p.OutputCostPerTokenFast = bifrost.Ptr(0.00003)
	p.InferenceGeoUSMultiplier = bifrost.Ptr(1.1)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-x", "anthropic", "chat"): p,
	})
	mk := func(speed, geo *string) *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500, Speed: speed, InferenceGeo: geo}
	}
	cost := func(u *schemas.BifrostLLMUsage) float64 {
		return s.CalculateCostForUsage(u, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-x"}, schemas.ChatCompletionRequest, nil)
	}
	fast, us := "fast", "us"

	// No served tier → base rate.
	assert.InDelta(t, 1000*0.000005+500*0.000015, cost(mk(nil, nil)), 1e-12)
	// speed:"fast" → flat fast rate.
	assert.InDelta(t, 1000*0.00001+500*0.00003, cost(mk(&fast, nil)), 1e-12)
	// inference_geo:"us" → 1.1x on base.
	assert.InDelta(t, (1000*0.000005+500*0.000015)*1.1, cost(mk(nil, &us)), 1e-12)
}

func TestCalculateCostForUsage_ResolvesAliases(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-6-astra-2026-09-03", "azure", "chat"): chatPricing(0.00001, 0.00003),
		makeKeyNormalized("gpt-4o", "openai", "chat"):                chatPricing(0.000005, 0.000015),
		makeKeyNormalized("claude-fallback", "anthropic", "chat"):    chatPricing(0.000004, 0.00002),
	})
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}

	t.Run("falls back from unpriced deployment alias to requested model", func(t *testing.T) {
		ri := schemas.RoutingInfo{
			Provider:         schemas.Azure,
			Model:            "gpt-6-astra-2026-09-03",
			ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-6-astra-2026-09-03-global_standard"},
		}
		want := 1000*0.00001 + 500*0.00003
		assert.InDelta(t, want, s.CalculateCostForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil), 1e-12)
		bd := s.CalculateCostBreakdownForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil)
		require.NotNil(t, bd)
		assert.InDelta(t, want, bd.TotalCost, 1e-12)
	})

	t.Run("prefers alias ModelName over unpriced ModelID and requested alias", func(t *testing.T) {
		canonical := "gpt-4o"
		ri := schemas.RoutingInfo{
			Provider:         schemas.OpenAI,
			Model:            "my-gpt",
			ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "custom-deploy", ModelName: &canonical},
		}
		want := 1000*0.000005 + 500*0.000015
		assert.InDelta(t, want, s.CalculateCostForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	})

	t.Run("uses alias ModelID when requested model is unpriced", func(t *testing.T) {
		ri := schemas.RoutingInfo{
			Provider:         schemas.OpenAI,
			Model:            "my-gpt",
			ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-4o"},
		}
		want := 1000*0.000005 + 500*0.000015
		assert.InDelta(t, want, s.CalculateCostForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	})

	t.Run("uses usage ServerSideFallbackModel when RoutingInfo does not set one", func(t *testing.T) {
		fb := "claude-fallback"
		fbUsage := &schemas.BifrostLLMUsage{
			PromptTokens:            1000,
			CompletionTokens:        500,
			TotalTokens:             1500,
			ServerSideFallbackModel: &fb,
		}
		ri := schemas.RoutingInfo{
			Provider:         schemas.Anthropic,
			Model:            "gpt-4o",
			ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "unpriced-deploy"},
		}
		want := 1000*0.000004 + 500*0.00002
		assert.InDelta(t, want, s.CalculateCostForUsage(fbUsage, ri, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	})

	t.Run("preserves RoutingInfo ServerSideFallbackModel over usage field", func(t *testing.T) {
		riFB := "claude-fallback"
		usageFB := "unpriced-fallback"
		fbUsage := &schemas.BifrostLLMUsage{
			PromptTokens:            1000,
			CompletionTokens:        500,
			TotalTokens:             1500,
			ServerSideFallbackModel: &usageFB,
		}
		ri := schemas.RoutingInfo{
			Provider:                schemas.Anthropic,
			Model:                   "unpriced-primary",
			ServerSideFallbackModel: &riFB,
		}
		want := 1000*0.000004 + 500*0.00002
		assert.InDelta(t, want, s.CalculateCostForUsage(fbUsage, ri, schemas.ChatCompletionStreamRequest, nil), 1e-12)
	})
}

func TestCalculateCostBreakdownForUsage_ProcessingRegionFallback(t *testing.T) {
	s := regionalUpliftStore(t)
	const base = 1000*0.000002 + 100*0.000008

	t.Run("falls back to RoutingInfo.ProcessingRegion when usage.InferenceGeo is absent", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
		ri := schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional", ProcessingRegion: schemas.ProcessingRegionUS}
		bd := s.CalculateCostBreakdownForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil)
		require.NotNil(t, bd)
		assert.InDelta(t, base*1.1, bd.TotalCost, 1e-12)
	})

	t.Run("preserves usage.InferenceGeo over RoutingInfo.ProcessingRegion", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
			InferenceGeo: bifrost.Ptr(schemas.InferenceGeoEU),
		}
		ri := schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-regional", ProcessingRegion: schemas.ProcessingRegionUS}
		bd := s.CalculateCostBreakdownForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil)
		require.NotNil(t, bd)
		assert.InDelta(t, base*1.2, bd.TotalCost, 1e-12)
	})
}

func BenchmarkCalculateCostForUsage_AliasFallback(b *testing.B) {
	s := testStoreWithPricing(b, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-6-astra-2026-09-03", "azure", "chat"): chatPricing(0.00001, 0.00003),
	})
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
	ri := schemas.RoutingInfo{
		Provider:         schemas.Azure,
		Model:            "gpt-6-astra-2026-09-03",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-6-astra-2026-09-03-global_standard"},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = s.CalculateCostForUsage(usage, ri, schemas.ChatCompletionStreamRequest, nil)
	}
}

// ===========================================================================
// Golden per-model OpenAI pricing tests
//
// These feed the exact published OpenAI rates through the real datasheet
// JSON -> TableModelPricing conversion (convertEntryToTablePricing) and assert
// the invoice cost for every service tier and context window. They pin two
// things at once: the rate-selection ladders in cost.go, and the field wiring
// that carries each new rate from the datasheet JSON into the pricing row.
//
// NOTE: the numbers below are the source of truth for *expected billing*,
// transcribed from the OpenAI pricing page. The live per-model values arrive
// via the datasheet sync (not this repo), so these tests validate the compute
// engine + wiring, not the sync payload.
// ===========================================================================

// pricingRowFromDatasheetJSON parses a datasheet entry (the shape stored in the
// synced pricing catalog) and runs the production JSON -> row conversion, so a
// dropped json tag or a missing conversion-map line would fail these tests.
func pricingRowFromDatasheetJSON(t *testing.T, modelKey, blob string) configstoreTables.TableModelPricing {
	t.Helper()
	var entry Entry
	require.NoError(t, json.Unmarshal([]byte(blob), &entry))
	return convertEntryToTablePricing(modelKey, entry)
}

// Datasheet entries (pricing fields only) for the gpt-5.6 flagship family.
// Cache writes are the cache_creation_* fields. Short/long context are the
// base vs _above_272k rates.
const (
	gpt56SolDatasheet = `{
		"provider": "openai", "mode": "chat", "base_model": "gpt-5.6-sol",
		"input_cost_per_token": 0.000005,
		"input_cost_per_token_above_272k_tokens": 0.00001,
		"input_cost_per_token_flex": 0.0000025,
		"input_cost_per_token_flex_above_272k_tokens": 0.000005,
		"input_cost_per_token_priority": 0.00001,
		"output_cost_per_token": 0.00003,
		"output_cost_per_token_above_272k_tokens": 0.000045,
		"output_cost_per_token_flex": 0.000015,
		"output_cost_per_token_flex_above_272k_tokens": 0.0000225,
		"output_cost_per_token_priority": 0.00006,
		"cache_read_input_token_cost": 0.0000005,
		"cache_read_input_token_cost_above_272k_tokens": 0.000001,
		"cache_read_input_token_cost_flex": 0.00000025,
		"cache_read_input_token_cost_flex_above_272k_tokens": 0.0000005,
		"cache_read_input_token_cost_priority": 0.000001,
		"cache_creation_input_token_cost": 0.00000625,
		"cache_creation_input_token_cost_above_272k_tokens": 0.0000125,
		"cache_creation_input_token_cost_flex": 0.000003125,
		"cache_creation_input_token_cost_flex_above_272k_tokens": 0.00000625,
		"cache_creation_input_token_cost_priority": 0.0000125
	}`
	gpt56TerraDatasheet = `{
		"provider": "openai", "mode": "chat", "base_model": "gpt-5.6-terra",
		"input_cost_per_token": 0.0000025,
		"input_cost_per_token_above_272k_tokens": 0.000005,
		"input_cost_per_token_flex": 0.00000125,
		"input_cost_per_token_flex_above_272k_tokens": 0.0000025,
		"input_cost_per_token_priority": 0.000005,
		"output_cost_per_token": 0.000015,
		"output_cost_per_token_above_272k_tokens": 0.0000225,
		"output_cost_per_token_flex": 0.0000075,
		"output_cost_per_token_flex_above_272k_tokens": 0.00001125,
		"output_cost_per_token_priority": 0.00003,
		"cache_read_input_token_cost": 0.00000025,
		"cache_read_input_token_cost_above_272k_tokens": 0.0000005,
		"cache_read_input_token_cost_flex": 0.000000125,
		"cache_read_input_token_cost_flex_above_272k_tokens": 0.00000025,
		"cache_read_input_token_cost_priority": 0.0000005,
		"cache_creation_input_token_cost": 0.000003125,
		"cache_creation_input_token_cost_above_272k_tokens": 0.00000625,
		"cache_creation_input_token_cost_flex": 0.0000015625,
		"cache_creation_input_token_cost_flex_above_272k_tokens": 0.000003125,
		"cache_creation_input_token_cost_priority": 0.00000625
	}`
	gpt56LunaDatasheet = `{
		"provider": "openai", "mode": "chat", "base_model": "gpt-5.6-luna",
		"input_cost_per_token": 0.000001,
		"input_cost_per_token_above_272k_tokens": 0.000002,
		"input_cost_per_token_flex": 0.0000005,
		"input_cost_per_token_flex_above_272k_tokens": 0.000001,
		"input_cost_per_token_priority": 0.000002,
		"output_cost_per_token": 0.000006,
		"output_cost_per_token_above_272k_tokens": 0.000009,
		"output_cost_per_token_flex": 0.000003,
		"output_cost_per_token_flex_above_272k_tokens": 0.0000045,
		"output_cost_per_token_priority": 0.000012,
		"cache_read_input_token_cost": 0.0000001,
		"cache_read_input_token_cost_above_272k_tokens": 0.0000002,
		"cache_read_input_token_cost_flex": 0.00000005,
		"cache_read_input_token_cost_flex_above_272k_tokens": 0.0000001,
		"cache_read_input_token_cost_priority": 0.0000002,
		"cache_creation_input_token_cost": 0.00000125,
		"cache_creation_input_token_cost_above_272k_tokens": 0.0000025,
		"cache_creation_input_token_cost_flex": 0.000000625,
		"cache_creation_input_token_cost_flex_above_272k_tokens": 0.00000125,
		"cache_creation_input_token_cost_priority": 0.0000025
	}`
	// gpt-5.5: long-context tiering but NO published cache-write rate ("-").
	gpt55Datasheet = `{
		"provider": "openai", "mode": "chat", "base_model": "gpt-5.5",
		"input_cost_per_token": 0.000005,
		"input_cost_per_token_above_272k_tokens": 0.00001,
		"input_cost_per_token_flex": 0.0000025,
		"input_cost_per_token_flex_above_272k_tokens": 0.000005,
		"input_cost_per_token_priority": 0.0000125,
		"output_cost_per_token": 0.00003,
		"output_cost_per_token_above_272k_tokens": 0.000045,
		"output_cost_per_token_flex": 0.000015,
		"output_cost_per_token_flex_above_272k_tokens": 0.0000225,
		"output_cost_per_token_priority": 0.000075,
		"cache_read_input_token_cost": 0.0000005,
		"cache_read_input_token_cost_above_272k_tokens": 0.000001,
		"cache_read_input_token_cost_flex": 0.00000025,
		"cache_read_input_token_cost_flex_above_272k_tokens": 0.0000005,
		"cache_read_input_token_cost_priority": 0.00000125
	}`
	// gpt-5.4-mini: NO long-context tier and NO cache-write rate.
	gpt54MiniDatasheet = `{
		"provider": "openai", "mode": "chat", "base_model": "gpt-5.4-mini",
		"input_cost_per_token": 0.00000075,
		"input_cost_per_token_flex": 0.000000375,
		"input_cost_per_token_priority": 0.0000015,
		"output_cost_per_token": 0.0000045,
		"output_cost_per_token_flex": 0.00000225,
		"output_cost_per_token_priority": 0.000009,
		"cache_read_input_token_cost": 0.000000075,
		"cache_read_input_token_cost_flex": 0.0000000375,
		"cache_read_input_token_cost_priority": 0.00000015
	}`
)

// TestGoldenOpenAIPricing_GPT56Family asserts the exact invoice cost for every
// (tier x context) cell of the gpt-5.6 pricing tables, including cache read and
// cache write. Each row hardcodes the rate that *should* apply, so a mis-selected
// tier or context bucket fails the assertion.
func TestGoldenOpenAIPricing_GPT56Family(t *testing.T) {
	sol := pricingRowFromDatasheetJSON(t, "gpt-5.6-sol", gpt56SolDatasheet)
	terra := pricingRowFromDatasheetJSON(t, "gpt-5.6-terra", gpt56TerraDatasheet)
	luna := pricingRowFromDatasheetJSON(t, "gpt-5.6-luna", gpt56LunaDatasheet)

	// Short context stays under 272k; long context crosses it.
	const (
		shortPrompt, shortRead, shortWrite, shortOut = 10000, 4000, 2000, 1000
		longPrompt, longRead, longWrite, longOut     = 300000, 100000, 50000, 1000
	)

	type rates struct{ in, cacheRead, cacheWrite, out float64 }
	cases := []struct {
		name    string
		pricing configstoreTables.TableModelPricing
		tier    serviceTier
		long    bool
		r       rates
	}{
		// gpt-5.6-sol
		{"sol/standard/short", sol, serviceTier{}, false, rates{0.000005, 0.0000005, 0.00000625, 0.00003}},
		{"sol/standard/long", sol, serviceTier{}, true, rates{0.00001, 0.000001, 0.0000125, 0.000045}},
		{"sol/flex/short", sol, serviceTier{isFlex: true}, false, rates{0.0000025, 0.00000025, 0.000003125, 0.000015}},
		{"sol/flex/long", sol, serviceTier{isFlex: true}, true, rates{0.000005, 0.0000005, 0.00000625, 0.0000225}},
		{"sol/priority/short", sol, serviceTier{isPriority: true}, false, rates{0.00001, 0.000001, 0.0000125, 0.00006}},
		// gpt-5.6-terra
		{"terra/standard/short", terra, serviceTier{}, false, rates{0.0000025, 0.00000025, 0.000003125, 0.000015}},
		{"terra/standard/long", terra, serviceTier{}, true, rates{0.000005, 0.0000005, 0.00000625, 0.0000225}},
		{"terra/flex/short", terra, serviceTier{isFlex: true}, false, rates{0.00000125, 0.000000125, 0.0000015625, 0.0000075}},
		{"terra/flex/long", terra, serviceTier{isFlex: true}, true, rates{0.0000025, 0.00000025, 0.000003125, 0.00001125}},
		{"terra/priority/short", terra, serviceTier{isPriority: true}, false, rates{0.000005, 0.0000005, 0.00000625, 0.00003}},
		// gpt-5.6-luna
		{"luna/standard/short", luna, serviceTier{}, false, rates{0.000001, 0.0000001, 0.00000125, 0.000006}},
		{"luna/standard/long", luna, serviceTier{}, true, rates{0.000002, 0.0000002, 0.0000025, 0.000009}},
		{"luna/flex/short", luna, serviceTier{isFlex: true}, false, rates{0.0000005, 0.00000005, 0.000000625, 0.000003}},
		{"luna/flex/long", luna, serviceTier{isFlex: true}, true, rates{0.000001, 0.0000001, 0.00000125, 0.0000045}},
		{"luna/priority/short", luna, serviceTier{isPriority: true}, false, rates{0.000002, 0.0000002, 0.0000025, 0.000012}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt, read, write, out := shortPrompt, shortRead, shortWrite, shortOut
			if tc.long {
				prompt, read, write, out = longPrompt, longRead, longWrite, longOut
			}
			usage := &schemas.BifrostLLMUsage{
				PromptTokens:     prompt,
				CompletionTokens: out,
				TotalTokens:      prompt + out,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					CachedReadTokens:  read,
					CachedWriteTokens: write,
				},
			}
			p := tc.pricing
			cost := computeTextCostTotal(&p, usage, tc.tier)
			nonCached := prompt - read - write
			want := float64(nonCached)*tc.r.in + float64(read)*tc.r.cacheRead + float64(write)*tc.r.cacheWrite + float64(out)*tc.r.out
			assert.InDelta(t, want, cost, 1e-9)
		})
	}
}

// gpt6AstraDatasheet is the live openai/gpt-6-astra entry (pricing fields only).
// OpenAI publishes the Fast tier (ex-Priority, renamed 2026-07-30) and the
// datasheet stores it under the _priority keys: $20/$2/$25/$100 per 1M short
// context, $40/$4/$50/$150 above 272k.
const gpt6AstraDatasheet = `{
		"provider": "openai", "mode": "responses", "base_model": "gpt-6-astra",
		"input_cost_per_token": 0.00001,
		"input_cost_per_token_above_272k_tokens": 0.00002,
		"input_cost_per_token_priority": 0.00002,
		"input_cost_per_token_above_272k_tokens_priority": 0.00004,
		"output_cost_per_token": 0.00005,
		"output_cost_per_token_above_272k_tokens": 0.000075,
		"output_cost_per_token_priority": 0.0001,
		"output_cost_per_token_above_272k_tokens_priority": 0.00015,
		"cache_read_input_token_cost": 0.000001,
		"cache_read_input_token_cost_above_272k_tokens": 0.000002,
		"cache_read_input_token_cost_priority": 0.000002,
		"cache_read_input_token_cost_above_272k_tokens_priority": 0.000004,
		"cache_creation_input_token_cost": 0.0000125,
		"cache_creation_input_token_cost_above_272k_tokens": 0.000025,
		"cache_creation_input_token_cost_priority": 0.000025,
		"cache_creation_input_token_cost_above_272k_tokens_priority": 0.00005
	}`

// TestGoldenOpenAIPricing_GPT6AstraFast drives the served service_tier string
// through tierFromResponse (not a pre-built serviceTier) so the wire value
// "fast" is what selects the rates. The short-context row is the exact usage
// from a customer report that Bifrost billed at standard ($0.00886) instead of
// Fast ($0.01772). The "default" rows pin the downgrade path: OpenAI echoes
// service_tier "default" when it serves a Fast request at standard speed and
// charges standard rates.
func TestGoldenOpenAIPricing_GPT6AstraFast(t *testing.T) {
	astra := pricingRowFromDatasheetJSON(t, "gpt-6-astra", gpt6AstraDatasheet)

	type rates struct{ in, cacheRead, out float64 }
	cases := []struct {
		name              string
		served            schemas.BifrostServiceTier
		prompt, read, out int
		r                 rates
	}{
		// Reported request: 7283 input (7280 cached), 31 output, no cache writes.
		{"fast/short", schemas.BifrostServiceTierFast, 7283, 7280, 31, rates{0.00002, 0.000002, 0.0001}},
		{"priority/short", schemas.BifrostServiceTierPriority, 7283, 7280, 31, rates{0.00002, 0.000002, 0.0001}},
		{"default/short", schemas.BifrostServiceTierDefault, 7283, 7280, 31, rates{0.00001, 0.000001, 0.00005}},
		// Above 272k the long-context priority columns apply.
		{"fast/long", schemas.BifrostServiceTierFast, 300000, 100000, 1000, rates{0.00004, 0.000004, 0.00015}},
		{"default/long", schemas.BifrostServiceTierDefault, 300000, 100000, 1000, rates{0.00002, 0.000002, 0.000075}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			usage := &schemas.BifrostLLMUsage{
				PromptTokens:     tc.prompt,
				CompletionTokens: tc.out,
				TotalTokens:      tc.prompt + tc.out,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					CachedReadTokens: tc.read,
				},
			}
			served := tc.served
			p := astra
			cost := computeTextCostTotal(&p, usage, tierFromResponse(&served, nil, nil))
			nonCached := tc.prompt - tc.read
			want := float64(nonCached)*tc.r.in + float64(tc.read)*tc.r.cacheRead + float64(tc.out)*tc.r.out
			assert.InDelta(t, want, cost, 1e-9)
		})
	}

	// The reported invoice, in dollars: 3 x $20/M + 7280 x $2/M + 31 x $100/M.
	fast := schemas.BifrostServiceTierFast
	reported := &schemas.BifrostLLMUsage{
		PromptTokens: 7283, CompletionTokens: 31, TotalTokens: 7314,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 7280},
	}
	assert.InDelta(t, 0.017720, computeTextCostTotal(&astra, reported, tierFromResponse(&fast, nil, nil)), 1e-9)
}

// TestGoldenOpenAIPricing_GPT6AstraFastLongContextCacheWrite pins the Fast
// (priority-column) cache-write rate above 272k through the production JSON -> row
// conversion: OpenAI publishes $50/M for Fast cache writes on long context, twice
// the $25/M short-context Fast rate, and the datasheet carries it as
// cache_creation_input_token_cost_above_272k_tokens_priority.
func TestGoldenOpenAIPricing_GPT6AstraFastLongContextCacheWrite(t *testing.T) {
	astra := pricingRowFromDatasheetJSON(t, "gpt-6-astra", gpt6AstraDatasheet)
	fast := schemas.BifrostServiceTierFast
	tier := tierFromResponse(&fast, nil, nil)

	// 272k is the boundary: at or below it the flat $25/M Fast rate applies.
	assert.InDelta(t, 0.000025, tieredCacheCreationInputTokenRate(&astra, TokenTierAbove272K, tier), 1e-15)
	assert.InDelta(t, 0.00005, tieredCacheCreationInputTokenRate(&astra, 300000, tier), 1e-15)
	// Standard above 272k is unaffected.
	assert.InDelta(t, 0.000025, tieredCacheCreationInputTokenRate(&astra, 300000, serviceTier{}), 1e-15)

	// Long-context Fast invoice with cache writes: 200k uncached x $40/M + 50k read x $4/M
	// + 50k write x $50/M + 1k out x $150/M.
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 300000, CompletionTokens: 1000, TotalTokens: 301000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 50000, CachedWriteTokens: 50000},
	}
	want := 200000*0.00004 + 50000*0.000004 + 50000*0.00005 + 1000*0.00015
	assert.InDelta(t, want, computeTextCostTotal(&astra, usage, tier), 1e-9)
}

// TestGoldenOpenAIPricing_NoCacheWriteModels covers models that OpenAI prices
// without a cache-write rate (gpt-5.5) and without a long-context tier
// (gpt-5.4-mini): cache-write tokens fall back to the input rate, and a >272k
// request on a model with no long-context rate stays on the base rate.
func TestGoldenOpenAIPricing_NoCacheWriteModels(t *testing.T) {
	gpt55 := pricingRowFromDatasheetJSON(t, "gpt-5.5", gpt55Datasheet)
	gpt54mini := pricingRowFromDatasheetJSON(t, "gpt-5.4-mini", gpt54MiniDatasheet)

	// gpt-5.5 has no cache-write rate: write tokens bill at the (long-context) input rate.
	t.Run("gpt-5.5/standard/long: cache-write falls back to input rate", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens: 300000, CompletionTokens: 1000, TotalTokens: 301000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 100000, CachedWriteTokens: 50000},
		}
		p := gpt55
		cost := computeTextCostTotal(&p, usage, serviceTier{})
		// non-cached 150000*0.00001 + read 100000*0.000001 + write 50000*0.00001 (input fallback) + out 1000*0.000045
		want := 150000*0.00001 + 100000*0.000001 + 50000*0.00001 + 1000*0.000045
		assert.InDelta(t, want, cost, 1e-9)
	})

	t.Run("gpt-5.5/flex/short", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens: 10000, CompletionTokens: 1000, TotalTokens: 11000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 4000},
		}
		p := gpt55
		cost := computeTextCostTotal(&p, usage, serviceTier{isFlex: true})
		want := 6000*0.0000025 + 4000*0.00000025 + 1000*0.000015
		assert.InDelta(t, want, cost, 1e-12)
	})

	t.Run("gpt-5.5/priority/short", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens: 10000, CompletionTokens: 1000, TotalTokens: 11000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 4000},
		}
		p := gpt55
		cost := computeTextCostTotal(&p, usage, serviceTier{isPriority: true})
		want := 6000*0.0000125 + 4000*0.00000125 + 1000*0.000075
		assert.InDelta(t, want, cost, 1e-9)
	})

	// gpt-5.4-mini has no long-context rate: a >272k request must use the base rate.
	t.Run("gpt-5.4-mini/standard/above-272k uses base rate", func(t *testing.T) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens: 300000, CompletionTokens: 1000, TotalTokens: 301000,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 50000},
		}
		p := gpt54mini
		cost := computeTextCostTotal(&p, usage, serviceTier{})
		want := 250000*0.00000075 + 50000*0.000000075 + 1000*0.0000045
		assert.InDelta(t, want, cost, 1e-9)
	})
}

// TestCalculateCost_GPT56_Responses_FlexLongContext_EndToEnd drives the full
// pipeline for a gpt-5.6 Responses call: service_tier=flex + a >272k prompt with
// cache writes, through tier detection, usage mapping, pricing lookup, and cost.
func TestCalculateCost_GPT56_Responses_FlexLongContext_EndToEnd(t *testing.T) {
	sol := pricingRowFromDatasheetJSON(t, "gpt-5.6-sol", gpt56SolDatasheet)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-5.6-sol", "openai", "responses"): sol,
	})
	tier := schemas.BifrostServiceTierFlex
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			ServiceTier: &tier,
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  300000,
				OutputTokens: 1000,
				TotalTokens:  301000,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					CachedReadTokens:  100000,
					CachedWriteTokens: 50000,
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ResponsesRequest,
				RoutingInfo: routingInfoFor(schemas.OpenAI, "gpt-5.6-sol"),
			},
		},
	}
	cost := s.CalculateCost(resp, nil)
	// flex long-context: 150000*0.000005 + 100000*0.0000005 + 50000*0.00000625 + 1000*0.0000225
	want := 150000*0.000005 + 100000*0.0000005 + 50000*0.00000625 + 1000*0.0000225
	assert.InDelta(t, want, cost, 1e-9)
}

// TestTieredCacheCreationRate_PriorityWinsOver200kBand verifies a priority cache-write
// request in the 200k–272k band uses the flat priority rate, not the standard >200k
// rate. The priority cache-write rate is flat, so it must take precedence over the
// standard context tiers.
func TestTieredCacheCreationRate_PriorityWinsOver200kBand(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		CacheCreationInputTokenCost:                bifrost.Ptr(0.000001),
		CacheCreationInputTokenCostAbove200kTokens: bifrost.Ptr(0.000002), // standard >200k — must NOT win for priority
		CacheCreationInputTokenCostPriority:        bifrost.Ptr(0.000005), // flat priority — must win
	}
	// 250k tokens: >200k and ≤272k.
	assert.Equal(t, 0.000005, tieredCacheCreationInputTokenRate(&p, 250000, serviceTier{isPriority: true}))
	// Non-priority at the same size still uses the standard >200k rate.
	assert.Equal(t, 0.000002, tieredCacheCreationInputTokenRate(&p, 250000, serviceTier{}))
}

// TestTieredCacheCreationRate_PriorityAbove272k verifies the long-context priority
// cache-write column wins above 272k and that, when a catalog lacks it, the flat
// priority rate still covers the whole context window (never the standard >272k rate).
func TestTieredCacheCreationRate_PriorityAbove272k(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		CacheCreationInputTokenCost:                        bifrost.Ptr(0.000001),
		CacheCreationInputTokenCostAbove272kTokens:         bifrost.Ptr(0.000002),
		CacheCreationInputTokenCostPriority:                bifrost.Ptr(0.000005),
		CacheCreationInputTokenCostAbove272kTokensPriority: bifrost.Ptr(0.00001),
	}
	priority := serviceTier{isPriority: true}
	assert.Equal(t, 0.00001, tieredCacheCreationInputTokenRate(&p, 300000, priority))
	assert.Equal(t, 0.000005, tieredCacheCreationInputTokenRate(&p, TokenTierAbove272K, priority))
	assert.Equal(t, 0.000002, tieredCacheCreationInputTokenRate(&p, 300000, serviceTier{}))

	p.CacheCreationInputTokenCostAbove272kTokensPriority = nil
	assert.Equal(t, 0.000005, tieredCacheCreationInputTokenRate(&p, 300000, priority), "flat priority covers >272k when the long-context column is absent")
}

// ---------------------------------------------------------------------------
// Anthropic server-side fallback: price the model that actually served
// ---------------------------------------------------------------------------

// seedFallbackPricing loads the real published Fable 5 / Opus 4.8 rates. Fable 5
// is exactly 2x Opus 4.8 on both input and output, which is what makes pricing a
// fallback-served turn against the requested model a clean doubling.
func seedFallbackPricing(s *Store) {
	s.pricingData.Put(makeKeyNormalized("claude-fable-5", "anthropic", "responses"), configstoreTables.TableModelPricing{
		Model: "claude-fable-5", Provider: "anthropic", Mode: "responses",
		InputCostPerToken:  bifrost.Ptr(10.0 / 1_000_000),
		OutputCostPerToken: bifrost.Ptr(50.0 / 1_000_000),
	})
	s.pricingData.Put(makeKeyNormalized("claude-opus-4-8", "anthropic", "responses"), configstoreTables.TableModelPricing{
		Model: "claude-opus-4-8", Provider: "anthropic", Mode: "responses",
		InputCostPerToken:  bifrost.Ptr(5.0 / 1_000_000),
		OutputCostPerToken: bifrost.Ptr(25.0 / 1_000_000),
	})
}

// fallbackResponse mirrors a real server-side-fallback payload: the caller asked
// for claude-fable-5, claude-opus-4-8 served, and the top-level usage mirrors the
// serving attempt.
func fallbackResponse(servingModel *string, in, out int) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Model: "claude-opus-4-8",
			Usage: &schemas.ResponsesResponseUsage{InputTokens: in, OutputTokens: out},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ResponsesRequest,
				RoutingInfo: schemas.RoutingInfo{
					Provider:                schemas.Anthropic,
					Model:                   "claude-fable-5",
					ServerSideFallbackModel: servingModel,
				},
			},
		},
	}
}

func TestCalculateCost_ServerSideFallback_PricesServingModel(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	// Real payload: 31 in / 257 out, served by Opus after Fable declined.
	// Before the fix this returned the Fable figure, which is exactly double.
	resp := fallbackResponse(bifrost.Ptr("claude-opus-4-8"), 31, 257)
	assert.InDelta(t, 31*(5.0/1_000_000)+257*(25.0/1_000_000), s.CalculateCost(resp, nil), 1e-12,
		"expected Opus 4.8 rates (the serving model), not Fable 5")
}

// No handoff — the overwhelming majority of responses — must be untouched, even
// though the response's own model field names a different model.
func TestCalculateCost_NoServerSideFallback_UsesRoutingModel(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	resp := fallbackResponse(nil, 31, 257)
	assert.InDelta(t, 31*(10.0/1_000_000)+257*(50.0/1_000_000), s.CalculateCost(resp, nil), 1e-12,
		"without a recorded handoff, pricing must stay on the requested model")
}

// An unpriceable serving model falls through the candidate chain to the
// requested model rather than collapsing the cost to zero.
func TestCalculateCost_ServerSideFallback_UnknownServingModelFallsThrough(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	resp := fallbackResponse(bifrost.Ptr("claude-not-in-catalog"), 31, 257)
	cost := s.CalculateCost(resp, nil)
	assert.InDelta(t, 31*(10.0/1_000_000)+257*(50.0/1_000_000), cost, 1e-12)
	assert.NotZero(t, cost, "an unknown serving model must not zero the cost")
}

// A key alias would otherwise win the lookup; the serving model outranks it.
func TestCalculateCost_ServerSideFallback_OutranksKeyAlias(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	resp := fallbackResponse(bifrost.Ptr("claude-opus-4-8"), 31, 257)
	resp.ResponsesResponse.ExtraFields.RoutingInfo.Model = "my-fast-alias"
	resp.ResponsesResponse.ExtraFields.RoutingInfo.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{
		ModelID:   "claude-fable-5",
		ModelName: bifrost.Ptr("claude-fable-5"),
	}

	assert.InDelta(t, 31*(5.0/1_000_000)+257*(25.0/1_000_000), s.CalculateCost(resp, nil), 1e-12,
		"the alias must not outrank the model that actually served")
}

// Overrides follow the serving model, so a negotiated rate for the model that
// actually ran is the one that applies.
func TestCalculateCost_ServerSideFallback_OverridesKeyOnServingModel(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)
	providerID := "anthropic"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "opus-negotiated-rate",
		ScopeKind:        string(ScopeKindProvider),
		ProviderID:       &providerID,
		MatchType:        string(MatchTypeExact),
		Pattern:          "claude-opus-4-8",
		RequestTypes:     []schemas.RequestType{schemas.ResponsesRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002}`,
	}}))

	resp := fallbackResponse(bifrost.Ptr("claude-opus-4-8"), 31, 257)
	assert.InDelta(t, 31*0.000001+257*0.000002, s.CalculateCost(resp, nil), 1e-12,
		"an override for the serving model must apply to a fallback-served turn")
}

// Streaming is billed through CalculateCostForUsage, which receives only
// (usage, provider, requestedModel) and never sees RoutingInfo. A live
// fallback-served stream (38 in / 345 out, served by Opus after Fable declined)
// was reported at $0.01763 — exactly the Fable figure, i.e. double.
func TestCalculateCostForUsage_ServerSideFallback_PricesServingModel(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            38,
		CompletionTokens:        345,
		TotalTokens:             383,
		ServerSideFallbackModel: bifrost.Ptr("claude-opus-4-8"),
	}
	got := s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-fable-5"}, schemas.ResponsesRequest, nil)
	assert.InDelta(t, 38*(5.0/1_000_000)+345*(25.0/1_000_000), got, 1e-12,
		"expected Opus 4.8 rates for a fallback-served stream")
	assert.InDelta(t, 0.008815, got, 1e-6, "expected the Opus figure, not the $0.01763 Fable one")
}

// Sticky-routed stream: a single fallback_message iteration, 38 in / 320 out,
// reported live at $0.01638 (Fable). Should be $0.00819.
func TestCalculateCostForUsage_ServerSideFallback_StickyStream(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 38, CompletionTokens: 320, TotalTokens: 358,
		ServerSideFallbackModel: bifrost.Ptr("claude-opus-4-8"),
	}
	assert.InDelta(t, 0.00819,
		s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-fable-5"}, schemas.ResponsesRequest, nil), 1e-6)
}

// No handoff: the bare-usage path must keep pricing the requested model.
func TestCalculateCostForUsage_NoServerSideFallback_Unchanged(t *testing.T) {
	s := newTestStore(t)
	seedFallbackPricing(s)

	usage := &schemas.BifrostLLMUsage{PromptTokens: 38, CompletionTokens: 345, TotalTokens: 383}
	assert.InDelta(t, 38*(10.0/1_000_000)+345*(50.0/1_000_000),
		s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-fable-5"}, schemas.ResponsesRequest, nil), 1e-12)
}

func TestCalculateCostForUsage_BatchResultsUsesBatchRates(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): {
			Model:                     "gpt-4o-mini",
			Provider:                  "openai",
			Mode:                      "chat",
			InputCostPerToken:         bifrost.Ptr(0.000010),
			OutputCostPerToken:        bifrost.Ptr(0.000020),
			InputCostPerTokenBatches:  bifrost.Ptr(0.000005),
			OutputCostPerTokenBatches: bifrost.Ptr(0.000010),
		},
	})

	cost := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, schemas.BatchResultsRequest, nil)

	assert.InDelta(t, 0.0007, cost, 1e-12)
}

func TestCalculateCostForUsage_BatchCacheRatesStackWithBatchDiscount(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-batch", "anthropic", "chat"): {
			Model:                               "claude-batch",
			Provider:                            "anthropic",
			Mode:                                "chat",
			InputCostPerToken:                   bifrost.Ptr(0.000003),
			OutputCostPerToken:                  bifrost.Ptr(0.000015),
			InputCostPerTokenBatches:            bifrost.Ptr(0.0000015),
			OutputCostPerTokenBatches:           bifrost.Ptr(0.0000075),
			CacheReadInputTokenCost:             bifrost.Ptr(0.0000003),
			CacheCreationInputTokenCost:         bifrost.Ptr(0.00000375),
			CacheCreationInputTokenCostAbove1hr: bifrost.Ptr(0.000006),
		},
	})

	details := s.CalculateBatchCostDetailsForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 100,
		TotalTokens:      1100,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  400,
			CachedWriteTokens: 300,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 200,
				CachedWriteTokens1h: 100,
			},
		},
	}, schemas.Anthropic, "claude-batch", schemas.ChatCompletionRequest, nil)
	cost, priced := details.Cost, details.Priced

	require.True(t, priced)
	// Batch ratio is 0.5. Input: 300*1.5e-6 + 400*0.15e-6 +
	// 200*1.875e-6 + 100*3e-6. Output: 100*7.5e-6.
	assert.InDelta(t, 0.001935, cost, 1e-12)
}

func TestCalculateCostForUsage_BatchAbove200kTierScalesWithBatchDiscount(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-5.x-batch", "openai", "chat"): {
			Model:                                  "gpt-5.x-batch",
			Provider:                               "openai",
			Mode:                                   "chat",
			InputCostPerToken:                      bifrost.Ptr(0.000002),
			OutputCostPerToken:                     bifrost.Ptr(0.000008),
			InputCostPerTokenBatches:               bifrost.Ptr(0.000001),
			OutputCostPerTokenBatches:              bifrost.Ptr(0.000004),
			InputCostPerTokenAbove200kTokens:       bifrost.Ptr(0.000003),
			OutputCostPerTokenAbove200kTokens:      bifrost.Ptr(0.000012),
			CacheReadInputTokenCost:                bifrost.Ptr(0.0000005),
			CacheReadInputTokenCostAbove200kTokens: bifrost.Ptr(0.00000075),
		},
	})

	details := s.CalculateBatchCostDetailsForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     250_000,
		CompletionTokens: 1_000,
		TotalTokens:      251_000,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 50_000,
		},
	}, schemas.OpenAI, "gpt-5.x-batch", schemas.ChatCompletionRequest, nil)
	cost, priced := details.Cost, details.Priced

	require.True(t, priced)
	// batchRatio is 0.5. Above-200k tier applies (250k prompt tokens):
	// non-cached input: 200_000 * (3e-6 * 0.5) = 0.3
	// cached read:       50_000 * (0.75e-6 * 0.5) = 0.01875
	// output:             1_000 * (12e-6 * 0.5) = 0.006
	assert.InDelta(t, 0.32475, cost, 1e-12)
}

func TestCalculateCostForUsage_BatchEmbeddingUsesEmbeddingPricingMode(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("text-embedding-batch", "openai", "embedding"): {
			Model:                    "text-embedding-batch",
			Provider:                 "openai",
			Mode:                     "embedding",
			InputCostPerTokenBatches: bifrost.Ptr(0.00000001),
		},
	})

	details := s.CalculateBatchCostDetailsForUsage(&schemas.BifrostLLMUsage{
		PromptTokens: 1000,
		TotalTokens:  1000,
	}, schemas.OpenAI, "text-embedding-batch", schemas.EmbeddingRequest, nil)
	cost, priced := details.Cost, details.Priced
	require.True(t, priced)
	assert.InDelta(t, 0.00001, cost, 1e-12)
}

// TestCalculateBatchCostDetailsForUsage_DefaultsRateAndReportsIt exercises
// CalculateBatchCostDetailsForUsage directly (not through CalculateCostForUsage)
// to confirm the reported InputCostPerTokenBatches/OutputCostPerTokenBatches
// carry the defaulted rate — accounting.go persists these into the aggregate
// log's model_breakdown, so a nil here would silently lose the rate that was
// actually charged.
func TestCalculateBatchCostDetailsForUsage_DefaultsRateAndReportsIt(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): chatPricing(0.000010, 0.000020),
	})

	details := s.CalculateBatchCostDetailsForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}, schemas.OpenAI, "gpt-4o-mini", schemas.BatchResultsRequest, nil)

	require.True(t, details.Priced)
	assert.InDelta(t, 0.0007, details.Cost, 1e-12)
	require.NotNil(t, details.InputCostPerTokenBatches)
	assert.InDelta(t, 0.000005, *details.InputCostPerTokenBatches, 1e-12)
	require.NotNil(t, details.OutputCostPerTokenBatches)
	assert.InDelta(t, 0.000010, *details.OutputCostPerTokenBatches, 1e-12)
}

// TestCalculateCostForUsage_BatchResultsDefaultsToHalfStandardRate covers a
// model with standard chat pricing but no batch-specific rate: rather than
// refusing to price (the old behavior), it prices at defaultBatchPricingRatio
// of the standard rate. 0.000010/2=0.000005 and 0.000020/2=0.000010 are the
// exact rates TestCalculateCostForUsage_BatchResultsUsesBatchRates sets
// explicitly, so the two tests land on the identical cost by construction.
func TestCalculateCostForUsage_BatchResultsDefaultsToHalfStandardRate(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): chatPricing(0.000010, 0.000020),
	})

	cost := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, schemas.BatchResultsRequest, nil)

	assert.InDelta(t, 0.0007, cost, 1e-12)
}

// TestCalculateCostForUsage_BatchResultsUnpricedWithNoStandardRateEither
// covers a model with no pricing at all — nothing to default 50% of, so it
// must still refuse rather than silently pricing at zero.
func TestCalculateCostForUsage_BatchResultsUnpricedWithNoStandardRateEither(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{})

	cost := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, schemas.BatchResultsRequest, nil)

	assert.Equal(t, 0.0, cost)
}

// TestCalculateCostForUsage_BatchResults_CostPerRequestSurcharge covers the
// BatchResultsRequest branch in computeCostFromInput: it must fall through to
// the shared flat per-request surcharge like every other request type, not
// return early and skip it.
func TestCalculateCostForUsage_BatchResults_CostPerRequestSurcharge(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): {
			Model:                     "gpt-4o-mini",
			Provider:                  "openai",
			Mode:                      "chat",
			InputCostPerToken:         bifrost.Ptr(0.000010),
			OutputCostPerToken:        bifrost.Ptr(0.000020),
			InputCostPerTokenBatches:  bifrost.Ptr(0.000005),
			OutputCostPerTokenBatches: bifrost.Ptr(0.000010),
			CostPerRequest:            bifrost.Ptr(0.01),
		},
	})

	cost := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, schemas.BatchResultsRequest, nil)

	// Token cost matches TestCalculateCostForUsage_BatchResultsUsesBatchRates
	// (0.0007) plus the flat per-request surcharge.
	assert.InDelta(t, 0.0007+0.01, cost, 1e-12)
}

// TestCalculateCostForUsage_BatchResults_InferenceGeoUSMultiplier covers the
// same branch applying the data-residency multiplier: batch pricing and US
// data residency are independent axes, so a batch result carrying
// inference_geo:"us" must still scale token/cache costs by the multiplier.
func TestCalculateCostForUsage_BatchResults_InferenceGeoUSMultiplier(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("claude-batch", "anthropic", "chat"): {
			Model:                     "claude-batch",
			Provider:                  "anthropic",
			Mode:                      "chat",
			InputCostPerToken:         bifrost.Ptr(0.000003),
			OutputCostPerToken:        bifrost.Ptr(0.000015),
			InputCostPerTokenBatches:  bifrost.Ptr(0.0000015),
			OutputCostPerTokenBatches: bifrost.Ptr(0.0000075),
			InferenceGeoUSMultiplier:  bifrost.Ptr(1.1),
		},
	})

	baseCost := 1000*0.0000015 + 100*0.0000075

	withUS := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 100,
		TotalTokens:      1100,
		InferenceGeo:     bifrost.Ptr("us"),
	}, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-batch"}, schemas.BatchResultsRequest, nil)
	assert.InDelta(t, baseCost*1.1, withUS, 1e-12)

	without := s.CalculateCostForUsage(&schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 100,
		TotalTokens:      1100,
	}, schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-batch"}, schemas.BatchResultsRequest, nil)
	assert.InDelta(t, baseCost, without, 1e-12)
}

// TestCalculateBatchCostDetailsForUsage_CostPerRequestSurcharge covers the
// real batch-settlement entry point (used by jobaccounting.summarizeResults
// and the recalculate-costs path, unlike CalculateCostForUsage's batch branch
// which only handles bare billed-usage on a failed retrieve). It must apply
// the same flat per-request surcharge CalculateCostForUsage does, so the two
// entry points never disagree on the cost of identical usage against the
// identical pricing row.
func TestCalculateBatchCostDetailsForUsage_CostPerRequestSurcharge(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-4o-mini", "openai", "chat"): {
			Model:                     "gpt-4o-mini",
			Provider:                  "openai",
			Mode:                      "chat",
			InputCostPerToken:         bifrost.Ptr(0.000010),
			OutputCostPerToken:        bifrost.Ptr(0.000020),
			InputCostPerTokenBatches:  bifrost.Ptr(0.000005),
			OutputCostPerTokenBatches: bifrost.Ptr(0.000010),
			CostPerRequest:            bifrost.Ptr(0.01),
		},
	})

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     100,
		CompletionTokens: 20,
		TotalTokens:      120,
	}

	details := s.CalculateBatchCostDetailsForUsage(usage, schemas.OpenAI, "gpt-4o-mini", schemas.BatchResultsRequest, nil)
	require.True(t, details.Priced)

	viaUsage := s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, schemas.BatchResultsRequest, nil)
	assert.InDelta(t, viaUsage, details.Cost, 1e-12)
	assert.InDelta(t, 0.0007+0.01, details.Cost, 1e-12)
}

func TestCalculateCost_RerankPerQuery(t *testing.T) {
	// Cohere and Bedrock both bill rerank per query rather than per token, so the token rates
	// on these rows are genuinely zero upstream. Before input_cost_per_query was wired, that
	// made every rerank request cost nothing.
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("rerank-v3.5", "cohere", "rerank"): {
			Model: "rerank-v3.5", Provider: "cohere", Mode: "rerank",
			InputCostPerToken:  bifrost.Ptr(0.0),
			OutputCostPerToken: bifrost.Ptr(0.0),
			InputCostPerQuery:  bifrost.Ptr(0.002),
		},
	})

	t.Run("single search unit", func(t *testing.T) {
		resp := makeRerankResponse(schemas.Cohere, "rerank-v3.5", &schemas.BifrostLLMUsage{
			SearchUnits: bifrost.Ptr(1),
		})
		assert.InDelta(t, 0.002, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("multiple search units bill per unit", func(t *testing.T) {
		// A query covers up to 100 document chunks; 150 documents bills as 2.
		resp := makeRerankResponse(schemas.Cohere, "rerank-v3.5", &schemas.BifrostLLMUsage{
			SearchUnits: bifrost.Ptr(2),
		})
		assert.InDelta(t, 0.004, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("usage without search units bills one query", func(t *testing.T) {
		resp := makeRerankResponse(schemas.Cohere, "rerank-v3.5", &schemas.BifrostLLMUsage{
			PromptTokens: 500,
			TotalTokens:  500,
		})
		assert.InDelta(t, 0.002, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("nil usage still bills one query", func(t *testing.T) {
		// Vertex reports no usage on rerank; returning zero would under-report every call.
		resp := makeRerankResponse(schemas.Cohere, "rerank-v3.5", nil)
		assert.InDelta(t, 0.002, s.CalculateCost(resp, nil), 1e-12)
	})
}

// =========================================================================
// computeDecisionCost — unit tests
// =========================================================================

func TestComputeDecisionCost_InputOnlyBilling(t *testing.T) {
	// Typesafe's jev pricing shape: input tokens billed, output tokens free.
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000000042),
		OutputCostPerToken: bifrost.Ptr(0.0),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     50000,
		CompletionTokens: 40,
		TotalTokens:      50040,
	}
	cost := computeDecisionCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, 50000*0.000000042, cost, 1e-12)
}

func TestComputeDecisionCost_OutputRateHonored(t *testing.T) {
	p := configstoreTables.TableModelPricing{
		InputCostPerToken:  bifrost.Ptr(0.000001),
		OutputCostPerToken: bifrost.Ptr(0.000002),
	}
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}
	cost := computeDecisionCostTotal(&p, usage, serviceTier{})
	assert.InDelta(t, 1000*0.000001+500*0.000002, cost, 1e-12)
}

func TestComputeDecisionCost_NilUsage(t *testing.T) {
	p := configstoreTables.TableModelPricing{InputCostPerToken: new(0.000000042)}
	assert.Equal(t, 0.0, computeDecisionCostTotal(&p, nil, serviceTier{}))
}

func TestCalculateCost_DecisionTokenBilling(t *testing.T) {
	// Pins the dispatch arm: an unhandled request type silently falls into
	// CalculateCost's default nil branch and every decision would cost zero.
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("jev-1.13.0", "typesafe", "decisions"): {
			Model: "jev-1.13.0", Provider: "typesafe", Mode: "decisions",
			InputCostPerToken:  bifrost.Ptr(0.000000042),
			OutputCostPerToken: bifrost.Ptr(0.0),
		},
	})

	resp := makeDecisionResponse(schemas.Typesafe, "jev-1.13.0", &schemas.BifrostLLMUsage{
		PromptTokens: 50000,
		TotalTokens:  50000,
	})

	assert.InDelta(t, 50000*0.000000042, s.CalculateCost(resp, nil), 1e-12)
}

// =========================================================================
// Decision rates on a chat row, and their overrides
// =========================================================================

// Rates used across the decision pricing tests. The chat and decision rates
// differ on purpose so a test fails if the wrong set is applied.
const (
	lunaChatInput       = 2e-6
	lunaChatOutput      = 8e-6
	lunaChatAbove272k   = 4e-6
	lunaDecisionInput   = 1e-7
	lunaDecisionOutput  = 3e-7
	decisionTestEpsilon = 1e-12
)

// lunaChatRow builds the gpt-6-luna chat row: chat rates plus a 272k tier, so a
// tier leaking into decision pricing is caught. withDecisionRates adds the
// decision rates the datasheet carries on the same row.
func lunaChatRow(withDecisionRates bool) configstoreTables.TableModelPricing {
	row := configstoreTables.TableModelPricing{
		Model: "gpt-6-luna", Provider: "openai", Mode: "chat",
		InputCostPerToken:                bifrost.Ptr(lunaChatInput),
		OutputCostPerToken:               bifrost.Ptr(lunaChatOutput),
		InputCostPerTokenAbove272kTokens: bifrost.Ptr(lunaChatAbove272k),
	}
	if withDecisionRates {
		row.InputCostPerTokenDecisions = bifrost.Ptr(lunaDecisionInput)
		row.OutputCostPerTokenDecisions = bifrost.Ptr(lunaDecisionOutput)
	}
	return row
}

// lunaStore builds a store holding the given gpt-6-luna chat row.
func lunaStore(t testing.TB, row configstoreTables.TableModelPricing) *Store {
	t.Helper()
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(row.Model, row.Provider, row.Mode): row,
	})
}

// lunaDecisionCost prices a decision on openai/gpt-6-luna with the given usage.
func lunaDecisionCost(s *Store, prompt, completion int) float64 {
	return s.CalculateCost(makeDecisionResponse(schemas.OpenAI, "gpt-6-luna", &schemas.BifrostLLMUsage{
		PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion,
	}), nil)
}

// TestDecisionPricing_NativeUsesDecisionRates pins that a chat row carrying
// decision rates prices a decision from them, not from its chat rates.
func TestDecisionPricing_NativeUsesDecisionRates(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))

	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaDecisionOutput, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_WithoutDecisionRatesUsesChatRates pins the rule for a
// model with no decision rates, whose decision is a chat call by emulation.
func TestDecisionPricing_WithoutDecisionRatesUsesChatRates(t *testing.T) {
	s := lunaStore(t, lunaChatRow(false))

	assert.InDelta(t, 1000*lunaChatInput+50*lunaChatOutput, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_DecisionRatesAreFlat pins that a chat tier cannot override
// the flat decision rate on a prompt past the tier's threshold.
func TestDecisionPricing_DecisionRatesAreFlat(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))

	assert.InDelta(t, 300000*lunaDecisionInput, lunaDecisionCost(s, 300000, 0), decisionTestEpsilon)
}

// TestDecisionPricing_PartialDecisionRates pins that each side uses its decision
// rate when present and the row's own rate when not.
func TestDecisionPricing_PartialDecisionRates(t *testing.T) {
	inputOnly := lunaChatRow(false)
	inputOnly.InputCostPerTokenDecisions = bifrost.Ptr(lunaDecisionInput)
	outputOnly := lunaChatRow(false)
	outputOnly.OutputCostPerTokenDecisions = bifrost.Ptr(lunaDecisionOutput)

	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaChatOutput, lunaDecisionCost(lunaStore(t, inputOnly), 1000, 50), decisionTestEpsilon)
	assert.InDelta(t, 1000*lunaChatInput+50*lunaDecisionOutput, lunaDecisionCost(lunaStore(t, outputOnly), 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_ChatRequestIgnoresDecisionRates pins that decision rates
// never reach a chat request on the same row.
func TestDecisionPricing_ChatRequestIgnoresDecisionRates(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))
	resp := makeChatResponse(schemas.OpenAI, "gpt-6-luna", &schemas.BifrostLLMUsage{
		PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050,
	})

	assert.InDelta(t, 1000*lunaChatInput+50*lunaChatOutput, s.CalculateCost(resp, nil), decisionTestEpsilon)
}

// setLunaOverride installs a provider-scoped override on openai/gpt-6-luna for
// the given request types with the given pricing patch JSON.
func setLunaOverride(t *testing.T, s *Store, patchJSON string, requestTypes ...schemas.RequestType) {
	t.Helper()
	providerID := "openai"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "luna-override",
		ScopeKind:        string(ScopeKindProvider),
		ProviderID:       &providerID,
		MatchType:        string(MatchTypeExact),
		Pattern:          "gpt-6-luna",
		RequestTypes:     requestTypes,
		PricingPatchJSON: patchJSON,
	}}))
}

// TestDecisionPricing_PlainOverrideIsOnlyAFallback pins that the normal input
// rate is the fallback for a decision: an override of it applies when the row
// has no decision rate, and is ignored when the row has one.
func TestDecisionPricing_PlainOverrideIsOnlyAFallback(t *testing.T) {
	withoutRates := lunaStore(t, lunaChatRow(false))
	setLunaOverride(t, withoutRates, `{"input_cost_per_token":0.000005}`, schemas.DecisionRequest)
	assert.InDelta(t, 1000*0.000005+50*lunaChatOutput, lunaDecisionCost(withoutRates, 1000, 50), decisionTestEpsilon)

	withRates := lunaStore(t, lunaChatRow(true))
	setLunaOverride(t, withRates, `{"input_cost_per_token":0.000005}`, schemas.DecisionRequest)
	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaDecisionOutput, lunaDecisionCost(withRates, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_ChatOverrideDoesNotApply pins that an override scoped to
// chat leaves decision pricing alone.
func TestDecisionPricing_ChatOverrideDoesNotApply(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))
	setLunaOverride(t, s, `{"input_cost_per_token":0.000005}`, schemas.ChatCompletionRequest)

	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaDecisionOutput, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_DecisionRateOverrideWins pins that an override setting a
// decision rate, the field mirrored from the datasheet, wins over the datasheet's
// decision rates and over a plain override in the same patch.
func TestDecisionPricing_DecisionRateOverrideWins(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))
	setLunaOverride(t, s, `{"input_cost_per_token":0.000009,"input_cost_per_token_decisions":0.000005,"output_cost_per_token_decisions":0.000006}`, schemas.DecisionRequest)

	assert.InDelta(t, 1000*0.000005+50*0.000006, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_PartialDecisionRateOverrideKeepsOtherSide pins that an
// override of one decision rate leaves the other side at what the row priced it.
func TestDecisionPricing_PartialDecisionRateOverrideKeepsOtherSide(t *testing.T) {
	withRates := lunaStore(t, lunaChatRow(true))
	setLunaOverride(t, withRates, `{"input_cost_per_token_decisions":0.000005}`, schemas.DecisionRequest)
	assert.InDelta(t, 1000*0.000005+50*lunaDecisionOutput, lunaDecisionCost(withRates, 1000, 50), decisionTestEpsilon)

	withoutRates := lunaStore(t, lunaChatRow(false))
	setLunaOverride(t, withoutRates, `{"input_cost_per_token_decisions":0.000005}`, schemas.DecisionRequest)
	assert.InDelta(t, 1000*0.000005+50*lunaChatOutput, lunaDecisionCost(withoutRates, 1000, 50), decisionTestEpsilon)
}

// TestDecisionPricing_DecisionRateOverrideIsFlat pins that decision rates an
// override sets are flat too, past a chat tier's threshold.
func TestDecisionPricing_DecisionRateOverrideIsFlat(t *testing.T) {
	s := lunaStore(t, lunaChatRow(false))
	setLunaOverride(t, s, `{"input_cost_per_token_decisions":0.000005}`, schemas.DecisionRequest)

	assert.InDelta(t, 300000*0.000005, lunaDecisionCost(s, 300000, 0), decisionTestEpsilon)
}

// TestDecisionPricing_DecisionRateOverrideOnChatScopeIsIgnored pins that decision
// rates in an override scoped to chat change neither chat nor decision pricing.
func TestDecisionPricing_DecisionRateOverrideOnChatScopeIsIgnored(t *testing.T) {
	s := lunaStore(t, lunaChatRow(true))
	setLunaOverride(t, s, `{"input_cost_per_token_decisions":0.000005}`, schemas.ChatCompletionRequest)
	chat := makeChatResponse(schemas.OpenAI, "gpt-6-luna", &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050})

	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaDecisionOutput, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
	assert.InDelta(t, 1000*lunaChatInput+50*lunaChatOutput, s.CalculateCost(chat, nil), decisionTestEpsilon)
}

// TestDecisionPricing_OverrideOnlyProviderUsesDecisionRates pins the custom
// provider case: with no catalog row at all, an override on either the decision
// fields or the plain fields prices the decision.
func TestDecisionPricing_OverrideOnlyProviderUsesDecisionRates(t *testing.T) {
	for name, patch := range map[string]string{
		"decision fields": `{"input_cost_per_token_decisions":0.000005,"output_cost_per_token_decisions":0.000006}`,
		"plain fields":    `{"input_cost_per_token":0.000005,"output_cost_per_token":0.000006}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			providerID := "my-laya"
			require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
				ID:               "custom-provider-override",
				ScopeKind:        string(ScopeKindProvider),
				ProviderID:       &providerID,
				MatchType:        string(MatchTypeExact),
				Pattern:          "english",
				RequestTypes:     []schemas.RequestType{schemas.DecisionRequest},
				PricingPatchJSON: patch,
			}}))
			resp := makeDecisionResponse("my-laya", "english", &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 50, TotalTokens: 1050})

			assert.InDelta(t, 1000*0.000005+50*0.000006, s.CalculateCost(resp, nil), decisionTestEpsilon)
		})
	}
}

// TestDecisionPricing_DecisionsModeRowWins pins that a decisions-mode row, as
// Typesafe's Jev models have, is priced from itself and never falls to a chat
// row of the same model.
func TestDecisionPricing_DecisionsModeRowWins(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("jev-1.13.0", "typesafe", "decisions"): {
			Model: "jev-1.13.0", Provider: "typesafe", Mode: "decisions",
			InputCostPerToken: bifrost.Ptr(0.000000042), OutputCostPerToken: bifrost.Ptr(0.0),
		},
		makeKeyNormalized("jev-1.13.0", "typesafe", "chat"): {
			Model: "jev-1.13.0", Provider: "typesafe", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(1.0), OutputCostPerToken: bifrost.Ptr(1.0),
		},
	})
	resp := makeDecisionResponse(schemas.Typesafe, "jev-1.13.0", &schemas.BifrostLLMUsage{PromptTokens: 50000, TotalTokens: 50000})

	assert.InDelta(t, 50000*0.000000042, s.CalculateCost(resp, nil), decisionTestEpsilon)
}

// TestDecisionPricing_NegativeRateIsUnpriced pins that a variable-price row
// (rates of -1) falling back from a decision is left unpriced, not billed as a
// negative cost.
func TestDecisionPricing_NegativeRateIsUnpriced(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("typesafe/jev-router", "openrouter", "chat"): {
			Model: "typesafe/jev-router", Provider: "openrouter", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(-1.0), OutputCostPerToken: bifrost.Ptr(-1.0),
		},
	})
	resp := makeDecisionResponse(schemas.OpenRouter, "typesafe/jev-router", &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 10, TotalTokens: 1010})

	assert.Equal(t, 0.0, s.CalculateCost(resp, nil))
}

// TestDecisionPricing_ResponsesOnlyRowStaysUnpriced pins the known gap: a model
// with only a responses row is not priced for decisions.
func TestDecisionPricing_ResponsesOnlyRowStaysUnpriced(t *testing.T) {
	row := lunaChatRow(true)
	row.Mode = "responses"
	s := lunaStore(t, row)

	assert.Equal(t, 0.0, lunaDecisionCost(s, 1000, 50))
}

// TestDecisionPricing_ProviderFallbacksReachChatRow pins that the Bedrock vendor
// prefix and Vertex prefix-strip lookups retry a decision in chat mode.
func TestDecisionPricing_ProviderFallbacksReachChatRow(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("anthropic.claude-3-5-sonnet-20241022-v2:0", "bedrock", "chat"): {
			Model: "anthropic.claude-3-5-sonnet-20241022-v2:0", Provider: "bedrock", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(3e-6), OutputCostPerToken: bifrost.Ptr(15e-6),
		},
		makeKeyNormalized("claude-3-5-sonnet", "vertex", "chat"): {
			Model: "claude-3-5-sonnet", Provider: "vertex", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(4e-6), OutputCostPerToken: bifrost.Ptr(20e-6),
		},
	})

	bedrock := s.resolvePricing(schemas.RoutingInfo{Provider: "bedrock", Model: "claude-3-5-sonnet-20241022-v2:0"}, schemas.DecisionRequest, LookupScopes{})
	require.NotNil(t, bedrock)
	assert.Equal(t, 3e-6, *bedrock.InputCostPerToken)

	vertex := s.resolvePricing(schemas.RoutingInfo{Provider: "vertex", Model: "anthropic/claude-3-5-sonnet"}, schemas.DecisionRequest, LookupScopes{})
	require.NotNil(t, vertex)
	assert.Equal(t, 4e-6, *vertex.InputCostPerToken)
}

// TestDecisionPricing_KeepsRowLevelFee pins that a flat per-request fee on the
// row is still billed on top of the decision rates.
func TestDecisionPricing_KeepsRowLevelFee(t *testing.T) {
	row := lunaChatRow(true)
	row.CostPerRequest = bifrost.Ptr(0.01)
	s := lunaStore(t, row)

	assert.InDelta(t, 1000*lunaDecisionInput+50*lunaDecisionOutput+0.01, lunaDecisionCost(s, 1000, 50), decisionTestEpsilon)
}

// Prompt-cache rates for the decision cache tests, gpt-6-luna's: cached input
// at a tenth of the input rate and a 30-minute write at 1.25 times it.
const (
	lunaCacheRead  = 1e-8
	lunaCacheWrite = 1.25e-7
)

// lunaDecisionCacheCost prices a decision on openai/gpt-6-luna whose prompt
// includes the given cached reads and writes, and returns the whole cost.
func lunaDecisionCacheCost(s *Store, prompt, cachedRead, cachedWrite int) *schemas.BifrostCost {
	return s.CalculateCostBreakdown(makeDecisionResponse(schemas.OpenAI, "gpt-6-luna", &schemas.BifrostLLMUsage{
		PromptTokens: prompt, TotalTokens: prompt,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: cachedRead, CachedWriteTokens: cachedWrite},
	}), nil)
}

// TestDecisionPricing_CachedTokensUseCacheRates pins how OpenAI bills a
// decision's prompt cache, using the token counts of a live gpt-6-luna call: a
// row without decision rates prices cache reads and writes at its cache rates,
// as chat does, and reports each in the breakdown. Before cache pricing, both
// calls cost the full input rate on every token.
func TestDecisionPricing_CachedTokensUseCacheRates(t *testing.T) {
	row := lunaChatRow(false)
	row.CacheReadInputTokenCost = bifrost.Ptr(lunaCacheRead)
	row.CacheCreationInputTokenCost = bifrost.Ptr(lunaCacheWrite)
	s := lunaStore(t, row)

	write := lunaDecisionCacheCost(s, 3293, 0, 3130)
	require.NotNil(t, write)
	require.NotNil(t, write.InputCostDetails)
	assert.InDelta(t, 163*lunaChatInput, write.InputCostDetails.TextCost, decisionTestEpsilon)
	assert.InDelta(t, 3130*lunaCacheWrite, write.InputCostDetails.CachedWriteCost, decisionTestEpsilon)
	assert.InDelta(t, 163*lunaChatInput+3130*lunaCacheWrite, write.TotalCost, decisionTestEpsilon)

	read := lunaDecisionCacheCost(s, 3293, 3130, 0)
	require.NotNil(t, read)
	assert.InDelta(t, 3130*lunaCacheRead, read.InputCostDetails.CachedReadCost, decisionTestEpsilon)
	assert.InDelta(t, 163*lunaChatInput+3130*lunaCacheRead, read.TotalCost, decisionTestEpsilon)
}

// TestDecisionPricing_CacheRatesBesideDecisionRateAreFlat pins the cache rates
// billed beside a decision rate: the row's flat ones, even past a long-context
// cache tier, and the decision rate itself when the row has no cache rate,
// never the chat input rate.
func TestDecisionPricing_CacheRatesBesideDecisionRateAreFlat(t *testing.T) {
	withCacheRates := lunaChatRow(true)
	withCacheRates.CacheReadInputTokenCost = bifrost.Ptr(lunaCacheRead)
	withCacheRates.CacheReadInputTokenCostAbove272kTokens = bifrost.Ptr(1.0)
	cost := lunaDecisionCacheCost(lunaStore(t, withCacheRates), 300000, 200000, 0)
	require.NotNil(t, cost)
	assert.InDelta(t, 100000*lunaDecisionInput+200000*lunaCacheRead, cost.TotalCost, decisionTestEpsilon)

	withoutCacheRates := lunaDecisionCacheCost(lunaStore(t, lunaChatRow(true)), 3293, 3130, 0)
	require.NotNil(t, withoutCacheRates)
	assert.InDelta(t, 3293*lunaDecisionInput, withoutCacheRates.TotalCost, decisionTestEpsilon)
}

// TestDecisionPricing_WithoutCachedTokensIsUnchanged pins that a decision
// without cached tokens, every decision but a cached OpenAI one, costs and
// reports exactly what it did before cache pricing: the input-rate total and
// no input breakdown.
func TestDecisionPricing_WithoutCachedTokensIsUnchanged(t *testing.T) {
	row := lunaChatRow(true)
	row.CacheReadInputTokenCost = bifrost.Ptr(lunaCacheRead)
	cost := lunaDecisionCacheCost(lunaStore(t, row), 3293, 0, 0)
	require.NotNil(t, cost)
	assert.InDelta(t, 3293*lunaDecisionInput, cost.TotalCost, decisionTestEpsilon)
	assert.Nil(t, cost.InputCostDetails)
}

// TestComputeDecisionCost_NegativeRateIsUnpriced pins the guard directly.
func TestComputeDecisionCost_NegativeRateIsUnpriced(t *testing.T) {
	usage := &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 10, TotalTokens: 1010}

	negativeInput := configstoreTables.TableModelPricing{InputCostPerToken: bifrost.Ptr(-1.0), OutputCostPerToken: bifrost.Ptr(0.0)}
	negativeOutput := configstoreTables.TableModelPricing{InputCostPerToken: bifrost.Ptr(1e-6), OutputCostPerToken: bifrost.Ptr(-1.0)}

	assert.Nil(t, computeDecisionCost(&negativeInput, usage, serviceTier{}))
	assert.Nil(t, computeDecisionCost(&negativeOutput, usage, serviceTier{}))
}

// TestDecisionRates_SurviveEntryAndTableConversion pins that the decision rates
// parse from the datasheet JSON and survive both conversions.
func TestDecisionRates_SurviveEntryAndTableConversion(t *testing.T) {
	var entry Entry
	require.NoError(t, json.Unmarshal([]byte(`{
		"provider": "openai", "mode": "chat", "base_model": "gpt-6-luna",
		"input_cost_per_token": 2e-6, "output_cost_per_token": 8e-6,
		"input_cost_per_token_decisions": 1e-7, "output_cost_per_token_decisions": 3e-7
	}`), &entry))
	require.NotNil(t, entry.InputCostPerTokenDecisions)
	require.NotNil(t, entry.OutputCostPerTokenDecisions)

	row := convertEntryToTablePricing("gpt-6-luna", entry)
	assert.Equal(t, 1e-7, *row.InputCostPerTokenDecisions)
	assert.Equal(t, 3e-7, *row.OutputCostPerTokenDecisions)

	back := convertTablePricingToEntry(&row)
	assert.Equal(t, 1e-7, *back.InputCostPerTokenDecisions)
	assert.Equal(t, 3e-7, *back.OutputCostPerTokenDecisions)
}

func TestCalculateCost_RerankPerTokenStillWorks(t *testing.T) {
	// Voyage and Jina style rerankers bill per token and carry no per-query rate; the two
	// pricing shapes must not interfere.
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("rerank-2", "voyage", "rerank"): {
			Model: "rerank-2", Provider: "voyage", Mode: "rerank",
			InputCostPerToken: bifrost.Ptr(0.00000005),
		},
	})

	resp := makeRerankResponse("voyage", "rerank-2", &schemas.BifrostLLMUsage{
		PromptTokens: 1000,
		TotalTokens:  1000,
	})

	assert.InDelta(t, 0.00005, s.CalculateCost(resp, nil), 1e-12)
}

// =========================================================================
// Per-image rates keyed jointly by size and quality
// =========================================================================

// makeSizedImageResponse builds an image-generation response carrying the size
// and quality parameters that drive per-image rate selection.
func makeSizedImageResponse(provider schemas.ModelProvider, model, size, quality string, nImages int) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{
			Usage: &schemas.ImageUsage{
				OutputTokensDetails: &schemas.ImageTokenDetails{NImages: nImages},
			},
			ImageGenerationResponseParameters: &schemas.ImageGenerationResponseParameters{
				Size:    size,
				Quality: quality,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ImageGenerationRequest,
				RoutingInfo: routingInfoFor(provider, model),
			},
		},
	}
}

// sizeQualityImagePricing mirrors the gpt-image style datasheet rows: a full
// size x quality matrix plus the quality-agnostic size rates.
func sizeQualityImagePricing() configstoreTables.TableModelPricing {
	return configstoreTables.TableModelPricing{
		Model: "gpt-image-1", Provider: "openai", Mode: "image_generation",

		OutputCostPerImageAbove1024x1024PixelsLowQuality: bifrost.Ptr(0.009),
		OutputCostPerImageAbove1024x1536PixelsLowQuality: bifrost.Ptr(0.013),
		OutputCostPerImageAbove1536x1024PixelsLowQuality: bifrost.Ptr(0.013),

		OutputCostPerImageAbove1024x1024PixelsMediumQuality: bifrost.Ptr(0.034),
		OutputCostPerImageAbove1024x1536PixelsMediumQuality: bifrost.Ptr(0.05),
		OutputCostPerImageAbove1536x1024PixelsMediumQuality: bifrost.Ptr(0.05),

		OutputCostPerImageAbove1024x1024PixelsHighQuality: bifrost.Ptr(0.133),
		OutputCostPerImageAbove1024x1536PixelsHighQuality: bifrost.Ptr(0.2),
		OutputCostPerImageAbove1536x1024PixelsHighQuality: bifrost.Ptr(0.2),

		OutputCostPerImageAbove1024x1024PixelsStandardQuality: bifrost.Ptr(0.009),
		OutputCostPerImageAbove1024x1536PixelsStandardQuality: bifrost.Ptr(0.013),
		OutputCostPerImageAbove1536x1024PixelsStandardQuality: bifrost.Ptr(0.013),

		OutputCostPerImageAbove1024x1024Pixels: bifrost.Ptr(0.009),
		OutputCostPerImageAbove1024x1536Pixels: bifrost.Ptr(0.013),
		OutputCostPerImageAbove1536x1024Pixels: bifrost.Ptr(0.013),
	}
}

func TestCalculateCost_ImageGeneration_SizeAndQualityRates(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): sizeQualityImagePricing(),
	})

	tests := []struct {
		name     string
		size     string
		quality  string
		nImages  int
		expected float64
	}{
		{"low 1024x1024", "1024x1024", "low", 1, 0.009},
		{"low 1024x1536", "1024x1536", "low", 1, 0.013},
		{"low 1536x1024", "1536x1024", "low", 1, 0.013},
		{"medium 1024x1024", "1024x1024", "medium", 1, 0.034},
		{"medium 1024x1536", "1024x1536", "medium", 1, 0.05},
		{"medium 1536x1024", "1536x1024", "medium", 1, 0.05},
		{"high 1024x1024", "1024x1024", "high", 1, 0.133},
		{"high 1024x1536", "1024x1536", "high", 1, 0.2},
		{"high 1536x1024", "1536x1024", "high", 1, 0.2},
		{"standard 1024x1024", "1024x1024", "standard", 1, 0.009},
		{"standard 1024x1536", "1024x1536", "standard", 1, 0.013},
		{"standard 1536x1024", "1536x1024", "standard", 1, 0.013},
		// No quality given falls through to the quality-agnostic size rates.
		{"unspecified quality 1024x1536", "1024x1536", "", 1, 0.013},
		{"unspecified quality 1536x1024", "1536x1024", "", 1, 0.013},
		{"unspecified quality 1024x1024", "1024x1024", "", 1, 0.009},
		// Rates are per generated image.
		{"high 1024x1536 x3", "1024x1536", "high", 3, 0.6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cost := s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", tc.size, tc.quality, tc.nImages), nil)
			assert.InDelta(t, tc.expected, cost, 1e-12)
		})
	}
}

// The 1024x1536 and 1536x1024 thresholds have identical pixel counts, so
// selection must key off width and height, not the total.
func TestCalculateCost_ImageGeneration_OrientationDistinguishesEqualPixelCounts(t *testing.T) {
	p := sizeQualityImagePricing()
	p.OutputCostPerImageAbove1024x1536PixelsHighQuality = bifrost.Ptr(0.21)
	p.OutputCostPerImageAbove1536x1024PixelsHighQuality = bifrost.Ptr(0.19)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): p,
	})

	portrait := s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "1024x1536", "high", 1), nil)
	landscape := s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "1536x1024", "high", 1), nil)

	assert.InDelta(t, 0.21, portrait, 1e-12)
	assert.InDelta(t, 0.19, landscape, 1e-12)
}

// An image that clears both orientation thresholds is billed at the 1536x1024
// rate, which rateForSize checks ahead of 1024x1536.
func TestCalculateCost_ImageGeneration_BothOrientationsMatchPrefersLandscape(t *testing.T) {
	p := sizeQualityImagePricing()
	p.OutputCostPerImageAbove1024x1536PixelsHighQuality = bifrost.Ptr(0.21)
	p.OutputCostPerImageAbove1536x1024PixelsHighQuality = bifrost.Ptr(0.19)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): p,
	})

	cost := s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "1536x1536", "high", 1), nil)

	assert.InDelta(t, 0.19, cost, 1e-12)
}

// Joint size+quality rates are more specific than quality-only rates and win
// over them; quality-only still applies when no size+quality rate matches.
func TestCalculateCost_ImageGeneration_SizeQualityBeatsQualityOnly(t *testing.T) {
	p := sizeQualityImagePricing()
	p.OutputCostPerImageHighQuality = bifrost.Ptr(0.5)
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): p,
	})

	// 1024x1536 has a high-quality size rate, which wins over the quality-only 0.5.
	assert.InDelta(t, 0.2, s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "1024x1536", "high", 1), nil), 1e-12)
	// 512x512 has no high-quality size rate, so it falls back to the quality-only rate.
	assert.InDelta(t, 0.5, s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "512x512", "high", 1), nil), 1e-12)
}

// A quality with no configured size rates falls through quality-only, then
// size-only, then the flat per-image rate.
func TestCalculateCost_ImageGeneration_FallsBackThroughRateChain(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("gpt-image-1", "openai", "image_generation"): {
			Model: "gpt-image-1", Provider: "openai", Mode: "image_generation",
			OutputCostPerImageAbove1536x1024Pixels: bifrost.Ptr(0.013),
			OutputCostPerImage:                     bifrost.Ptr(0.004),
		},
	})

	// No standard-quality rates configured, so the size-only rate applies.
	assert.InDelta(t, 0.013, s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "1536x1024", "standard", 1), nil), 1e-12)
	// Below every configured threshold, so the flat per-image rate applies.
	assert.InDelta(t, 0.004, s.CalculateCost(makeSizedImageResponse("openai", "gpt-image-1", "512x512", "standard", 1), nil), 1e-12)
}

func TestParseImageDimensions(t *testing.T) {
	w, h := parseImageDimensions("1024x1536")
	assert.Equal(t, 1024, w)
	assert.Equal(t, 1536, h)

	w, h = parseImageDimensions("1536x1024")
	assert.Equal(t, 1536, w)
	assert.Equal(t, 1024, h)

	for _, bad := range []string{"", "invalid", "1024", "0x1024", "-1x1024"} {
		w, h = parseImageDimensions(bad)
		assert.Equal(t, 0, w, bad)
		assert.Equal(t, 0, h, bad)
	}
}

// ---------------------------------------------------------------------------
// RoutingCallCost / CalculateCost's routing branch
//
// A request that classifies via semantic and then falls back to the llm
// classifier makes two billable calls. These tests pin that both are priced —
// individually and summed — regardless of whether one, the other, or both are
// present, and that CalculateCost attributes each call's cost independently
// of the other call's CountTowardBudgets flag.
// ---------------------------------------------------------------------------

func routingCostTestStore(t testing.TB) *Store {
	t.Helper()
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("text-embedding-3-small", "openai", "embedding"): {
			Model: "text-embedding-3-small", Provider: "openai", Mode: "embedding",
			InputCostPerToken: bifrost.Ptr(0.00000002),
		},
		makeKeyNormalized("claude-haiku-4-5", "anthropic", "chat"): {
			Model: "claude-haiku-4-5", Provider: "anthropic", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(0.000001), OutputCostPerToken: bifrost.Ptr(0.000005),
		},
	})
}

func embedRoutingCall(inputTokens int, countTowardBudgets bool) schemas.BifrostRoutingCall {
	provider, model, tokens := "openai", "text-embedding-3-small", inputTokens
	return schemas.BifrostRoutingCall{
		ProviderUsed: &provider, ModelUsed: &model, InputTokens: &tokens,
		CountTowardBudgets: countTowardBudgets,
	}
}

func llmRoutingCall(inputTokens, outputTokens int, countTowardBudgets bool) schemas.BifrostRoutingCall {
	provider, model, in, out := "anthropic", "claude-haiku-4-5", inputTokens, outputTokens
	return schemas.BifrostRoutingCall{
		ProviderUsed: &provider, ModelUsed: &model, InputTokens: &in, OutputTokens: &out,
		CountTowardBudgets: countTowardBudgets,
	}
}

func TestRoutingCallCost_EmbedOnly(t *testing.T) {
	s := routingCostTestStore(t)
	// 200 tokens * 0.00000002/token
	assert.InDelta(t, 0.000004, s.RoutingCallCost(embedRoutingCall(200, true), nil), 1e-12)
}

func TestRoutingCallCost_LLMOnly(t *testing.T) {
	s := routingCostTestStore(t)
	// 30 input * 0.000001 + 8 output * 0.000005
	want := 30*0.000001 + 8*0.000005
	assert.InDelta(t, want, s.RoutingCallCost(llmRoutingCall(30, 8, true), nil), 1e-12)
}

func TestRoutingCallCost_CostPerRequest(t *testing.T) {
	s := routingCostTestStore(t)
	embeddingPricingKey := makeKeyNormalized("text-embedding-3-small", "openai", "embedding")
	embeddingPricing := lookup(s.pricingData, embeddingPricingKey)
	embeddingPricing.CostPerRequest = bifrost.Ptr(0.01)
	s.pricingData.Put(embeddingPricingKey, embeddingPricing)
	llmPricingKey := makeKeyNormalized("claude-haiku-4-5", "anthropic", "chat")
	llmPricing := lookup(s.pricingData, llmPricingKey)
	llmPricing.CostPerRequest = bifrost.Ptr(0.02)
	s.pricingData.Put(llmPricingKey, llmPricing)

	// The flat fee is added once to each internal provider call, independently
	// of whether the call is the semantic embedding or LLM classifier.
	assert.InDelta(t, 0.01+200*0.00000002, s.RoutingCallCost(embedRoutingCall(200, true), nil), 1e-12)
	assert.InDelta(t, 0.02+30*0.000001+8*0.000005, s.RoutingCallCost(llmRoutingCall(30, 8, true), nil), 1e-12)
}

func TestRoutingCallCost_IgnoresParentSelectedKey(t *testing.T) {
	s := routingCostTestStore(t)
	providerID := "openai"
	selectedKeyID := "parent-key"
	model := "text-embedding-3-small"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{
		{
			ID:               "routing-provider",
			ScopeKind:        string(ScopeKindProvider),
			ProviderID:       &providerID,
			MatchType:        string(MatchTypeExact),
			Pattern:          model,
			RequestTypes:     []schemas.RequestType{schemas.EmbeddingRequest},
			PricingPatchJSON: `{"input_cost_per_token":3}`,
		},
		{
			ID:               "routing-parent-provider-key",
			ScopeKind:        string(ScopeKindProviderKey),
			ProviderKeyID:    &selectedKeyID,
			MatchType:        string(MatchTypeExact),
			Pattern:          model,
			RequestTypes:     []schemas.RequestType{schemas.EmbeddingRequest},
			PricingPatchJSON: `{"input_cost_per_token":99}`,
		},
	}))

	// The provider-scoped override applies, but the parent request's
	// provider-key override must not leak into the routing call.
	assert.InDelta(t, 10*3, s.RoutingCallCost(embedRoutingCall(10, true), &LookupScopes{
		Provider:      "openai",
		SelectedKeyID: selectedKeyID,
	}), 1e-12)
}

// TestCalculateCost_RoutingBranchAttributesEachCallByItsOwnBudgetFlag pins the
// regression this whole redesign fixes: CalculateCost's routing branch must
// price and sum every routing metadata call, and each call's own
// CountTowardBudgets flag — not one flag for the whole stamp — decides
// whether that call's cost folds into the request's total.
func TestCalculateCost_RoutingBranchAttributesEachCallByItsOwnBudgetFlag(t *testing.T) {
	s := routingCostTestStore(t)
	embedCost := 200 * 0.00000002
	llmCost := 30*0.000001 + 8*0.000005

	baseResp := func(routingMetadata *schemas.BifrostRoutingMetadata) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				Usage: &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType:     schemas.ChatCompletionRequest,
					RoutingInfo:     routingInfoFor(schemas.OpenAI, "gpt-4o-mini"),
					RoutingMetadata: routingMetadata,
				},
			},
		}
	}
	s.pricingData.Put(makeKeyNormalized("gpt-4o-mini", "openai", "chat"), configstoreTables.TableModelPricing{
		Model: "gpt-4o-mini", Provider: "openai", Mode: "chat",
		InputCostPerToken: bifrost.Ptr(0.0), OutputCostPerToken: bifrost.Ptr(0.0),
	})

	t.Run("both calls opted in", func(t *testing.T) {
		resp := baseResp(&schemas.BifrostRoutingMetadata{Calls: []schemas.BifrostRoutingCall{
			embedRoutingCall(200, true),
			llmRoutingCall(30, 8, true),
		}})
		assert.InDelta(t, embedCost+llmCost, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("only the embed call opted in — the fix for the overwrite bug", func(t *testing.T) {
		// Before the fix, a single-slot routing metadata record meant the llm call (written
		// second) silently replaced the embed call's usage; the embed's cost was
		// unrecoverable even though it explicitly opted into budget attribution.
		resp := baseResp(&schemas.BifrostRoutingMetadata{Calls: []schemas.BifrostRoutingCall{
			embedRoutingCall(200, true),
			llmRoutingCall(30, 8, false),
		}})
		assert.InDelta(t, embedCost, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("only the llm call opted in", func(t *testing.T) {
		resp := baseResp(&schemas.BifrostRoutingMetadata{Calls: []schemas.BifrostRoutingCall{
			embedRoutingCall(200, false),
			llmRoutingCall(30, 8, true),
		}})
		assert.InDelta(t, llmCost, s.CalculateCost(resp, nil), 1e-12)
	})

	t.Run("neither opted in", func(t *testing.T) {
		resp := baseResp(&schemas.BifrostRoutingMetadata{Calls: []schemas.BifrostRoutingCall{
			embedRoutingCall(200, false),
			llmRoutingCall(30, 8, false),
		}})
		assert.Equal(t, 0.0, s.CalculateCost(resp, nil))
	})

	t.Run("nil routing debug", func(t *testing.T) {
		resp := baseResp(nil)
		assert.Equal(t, 0.0, s.CalculateCost(resp, nil))
	})
}

// --- Video pricing dimensions (the settlement-time pricing basis) ---

// newVideoDimensionTestStore is a catalog carrying the resolution-banded video
// rates, so dimension-driven pricing is exercised against real lookup rather than
// a hand-held pricing row.
func newVideoDimensionTestStore(t *testing.T) *Store {
	t.Helper()
	banded := sizedVideoPricing()
	banded.Model = "sora-2-pro"
	banded.Provider = "openai"
	banded.Mode = "video_generation"
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("sora-2-pro", "openai", "video_generation"): banded,
	})
}

func TestVideoPricingDimensions_MergedWithPrefersObserved(t *testing.T) {
	eight, twelve := 8, 12
	audio := true
	captured := VideoPricingDimensions{
		Model:       "veo-3.1",
		RequestType: schemas.VideoGenerationRequest,
		Seconds:     &eight,
		Size:        "1920x1080",
		Audio:       &audio,
		Extra:       map[string]any{"sample_count": 2},
	}
	// The provider clamped the duration and downscaled: what actually happened
	// wins, because that is what the bill is for.
	observed := VideoPricingDimensions{Seconds: &twelve, Size: "1280x720", OutputCount: 3}

	merged := captured.MergedWith(observed)
	require.NotNil(t, merged.Seconds)
	assert.Equal(t, 12, *merged.Seconds)
	assert.Equal(t, "1280x720", merged.Size)
	assert.Equal(t, 3, merged.OutputCount)
	// Everything the response stayed silent about survives from the request —
	// which for most providers is nearly all of it.
	assert.Equal(t, "veo-3.1", merged.Model)
	assert.Equal(t, schemas.VideoGenerationRequest, merged.RequestType)
	require.NotNil(t, merged.Audio)
	assert.True(t, *merged.Audio)
	assert.Equal(t, 2, merged.Extra["sample_count"])
}

func TestVideoPricingDimensions_MergedWithKeepsCapturedWhenResponseIsSilent(t *testing.T) {
	eight := 8
	captured := VideoPricingDimensions{Model: "veo-3.1", Seconds: &eight, Size: "1920x1080"}

	// The common case: a retrieve that reports nothing but "done".
	merged := captured.MergedWith(VideoPricingDimensions{})
	require.NotNil(t, merged.Seconds)
	assert.Equal(t, 8, *merged.Seconds)
	assert.Equal(t, "1920x1080", merged.Size)
	assert.Equal(t, "veo-3.1", merged.Model)
	assert.Zero(t, merged.OutputCount, "a silent response must not claim the job produced clips")
}

func TestVideoDimensionsFromResponse(t *testing.T) {
	seconds := "8"
	resp := &schemas.BifrostVideoGenerationResponse{
		Model:   "sora-2-pro",
		Seconds: &seconds,
		Size:    "1920x1080",
		Videos:  []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL}, {Type: schemas.VideoOutputTypeURL}},
	}
	dims := VideoDimensionsFromResponse(resp)
	assert.Equal(t, "sora-2-pro", dims.Model)
	require.NotNil(t, dims.Seconds)
	assert.Equal(t, 8, *dims.Seconds)
	assert.Equal(t, "1920x1080", dims.Size)
	assert.Equal(t, 2, dims.OutputCount)
	assert.Nil(t, dims.ProviderCost)
}

func TestVideoDimensionsFromResponse_CarriesProviderCost(t *testing.T) {
	resp := &schemas.BifrostVideoGenerationResponse{
		Model: "runware-video",
		Usage: &schemas.VideoUsage{Cost: &schemas.BifrostCost{TotalCost: 1.23}},
	}
	dims := VideoDimensionsFromResponse(resp)
	require.NotNil(t, dims.ProviderCost)
	assert.InDelta(t, 1.23, *dims.ProviderCost, 1e-12)
}

func TestCalculateVideoCostDetails_ProviderCostWinsOverCatalogRate(t *testing.T) {
	store := newVideoDimensionTestStore(t)
	seconds := 8
	providerCost := 0.42
	dims := VideoPricingDimensions{
		Model:        "sora-2-pro",
		RequestType:  schemas.VideoGenerationRequest,
		Seconds:      &seconds,
		Size:         "1920x1080",
		OutputCount:  1,
		ProviderCost: &providerCost,
	}
	details := store.CalculateVideoCostDetails(dims, schemas.OpenAI, nil)
	assert.True(t, details.Priced)
	assert.True(t, details.ProviderCostUsed)
	assert.InDelta(t, 0.42, details.Cost, 1e-12,
		"a provider that reports its own figure is never overridden by an estimate")
}

func TestCalculateVideoCostDetails_UsesResolutionBandedRate(t *testing.T) {
	store := newVideoDimensionTestStore(t)
	seconds := 8
	dims := VideoPricingDimensions{
		Model:       "sora-2-pro",
		RequestType: schemas.VideoGenerationRequest,
		Seconds:     &seconds,
		Size:        "1920x1080",
		OutputCount: 1,
	}
	details := store.CalculateVideoCostDetails(dims, schemas.OpenAI, nil)
	require.True(t, details.Priced)
	assert.False(t, details.ProviderCostUsed)
	assert.InDelta(t, 8*0.70, details.Cost, 1e-12)
}

func TestCalculateVideoCostDetails_BillsEveryClip(t *testing.T) {
	store := newVideoDimensionTestStore(t)
	seconds := 8
	dims := VideoPricingDimensions{
		Model:       "sora-2-pro",
		RequestType: schemas.VideoGenerationRequest,
		Seconds:     &seconds,
		Size:        "1280x720",
		OutputCount: 3,
	}
	details := store.CalculateVideoCostDetails(dims, schemas.OpenAI, nil)
	require.True(t, details.Priced)
	assert.InDelta(t, 3*8*0.30, details.Cost, 1e-12)
}

func TestCalculateVideoCostDetails_UnknownModelIsUnpriced(t *testing.T) {
	store := newVideoDimensionTestStore(t)
	seconds := 8
	dims := VideoPricingDimensions{Model: "no-such-model", Seconds: &seconds, Size: "1920x1080"}

	details := store.CalculateVideoCostDetails(dims, schemas.OpenAI, nil)
	assert.False(t, details.Priced, "no rate must read as unpriced, never as free")
	assert.Zero(t, details.Cost)
}

func TestCalculateVideoCostDetails_NoDurationIsUnpriced(t *testing.T) {
	store := newVideoDimensionTestStore(t)
	// An upscale job: no duration basis, and no upscale rate published yet. It must
	// park as unpriced rather than be billed as a zero-length generation.
	upscale := "upscale"
	factor := 4
	dims := VideoPricingDimensions{
		Model:         "sora-2-pro",
		RequestType:   schemas.VideoEditRequest,
		Type:          &upscale,
		UpscaleFactor: &factor,
	}
	details := store.CalculateVideoCostDetails(dims, schemas.OpenAI, nil)
	assert.False(t, details.Priced)
	assert.Zero(t, details.Cost)
}

// A queued video has produced nothing and may never produce anything. Billing it
// at submission is the bug the job settler exists to fix: the charge belongs at
// settlement, where the outcome is known.
func TestCalculateCost_QueuedVideoIsNotBilledAtSubmission(t *testing.T) {
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized("sora-2-pro", "openai", "video_generation"): {
			Model: "sora-2-pro", Provider: "openai", Mode: "video_generation",
			OutputCostPerVideoPerSecond:      bifrost.Ptr(0.30),
			OutputCostPerVideoPerSecond1080p: bifrost.Ptr(0.70),
		},
	})

	newResp := func(status schemas.VideoStatus) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{
			VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
				Status:  status,
				Seconds: bifrost.Ptr("8"),
				Size:    "1920x1080",
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType: schemas.VideoGenerationRequest,
					RoutingInfo: routingInfoFor(schemas.OpenAI, "sora-2-pro"),
				},
			},
		}
	}

	// Failed is included deliberately: it used to fall through to computeVideoCost,
	// which bills max(1, clips) — so a failed 8s job was charged for a full clip,
	// while VideoSettler.Settle recorded the same job at zero.
	for _, status := range []schemas.VideoStatus{schemas.VideoStatusQueued, schemas.VideoStatusInProgress, schemas.VideoStatusFailed} {
		assert.Zero(t, s.CalculateCost(newResp(status), nil), string(status))
	}

	// A provider-reported cost on an unfinished job is a quote, not a bill. This is
	// the path that bypassed the gate entirely: extractCostInput routes VideoUsage
	// into input.usage.Cost, which the provider-cost short-circuit returns before
	// any status is consulted.
	for _, status := range []schemas.VideoStatus{schemas.VideoStatusQueued, schemas.VideoStatusInProgress, schemas.VideoStatusFailed} {
		quoted := newResp(status)
		quoted.VideoGenerationResponse.Usage = &schemas.VideoUsage{Cost: &schemas.BifrostCost{TotalCost: 3.21}}
		assert.Zero(t, s.CalculateCost(quoted, nil), "provider cost on %s must not bill at submission", status)
	}

	// A completed job still honours the provider's own figure verbatim.
	priced := newResp(schemas.VideoStatusCompleted)
	priced.VideoGenerationResponse.Videos = []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL}}
	priced.VideoGenerationResponse.Usage = &schemas.VideoUsage{Cost: &schemas.BifrostCost{TotalCost: 3.21}}
	assert.InDelta(t, 3.21, s.CalculateCost(priced, nil), 1e-9)

	// A terminal response still prices inline — that is what settlement drives.
	terminal := newResp(schemas.VideoStatusCompleted)
	terminal.VideoGenerationResponse.Videos = []schemas.VideoOutput{{Type: schemas.VideoOutputTypeURL}}
	assert.InDelta(t, 5.60, s.CalculateCost(terminal, nil), 1e-9)
}

func TestCalculateCostForUsage_LiveVoiceDuration(t *testing.T) {
	pricing := configstoreTables.TableModelPricing{
		Model: "gpt-live-1", Provider: "openai", Mode: "live",
		InputCostPerSecond: new(0.001), CostPerRequest: new(0.01),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
	})
	for _, seconds := range []float64{0, 15, 35} {
		usage := &schemas.BifrostLLMUsage{AudioSeconds: new(seconds)}
		cost := s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: pricing.Model}, schemas.LiveRequest, nil)
		assert.InDelta(t, seconds*0.001, cost, 1e-12)
		assert.InDelta(t, s.CalculateCost(liveVoiceWindow(pricing.Model, seconds), nil), cost, 1e-12,
			"usage carried on an error is priced the same as successful voice usage")
	}
}

// TestCalculateCost_VoiceLiveRates pins Azure Voice Live pricing: a turn marked with the voice_live
// pricing surface uses the model's _voice_live rates, splitting audio into the parts Azure Speech
// handled (standard and custom speech rates) and the rest (audio rate). An unset _voice_live rate falls
// back to the normal rate, and turns without the surface ignore the _voice_live rates entirely.
func TestCalculateCost_VoiceLiveRates(t *testing.T) {
	usage := func(cached int) *schemas.ResponsesResponseUsage {
		return &schemas.ResponsesResponseUsage{
			InputTokens:  200,
			OutputTokens: 120,
			TotalTokens:  320,
			InputTokensDetails: &schemas.ResponsesResponseInputTokens{
				TextTokens:                50,
				AudioTokens:               150,
				CachedReadTokens:          cached,
				StandardSpeechAudioTokens: 100,
			},
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
				TextTokens:                20,
				AudioTokens:               100,
				StandardSpeechAudioTokens: 60,
				CustomSpeechAudioTokens:   40,
			},
		}
	}
	base := configstoreTables.TableModelPricing{
		Model:                   "gpt-realtime",
		Provider:                "azure",
		Mode:                    "responses",
		InputCostPerToken:       bifrost.Ptr(0.000002),
		OutputCostPerToken:      bifrost.Ptr(0.000008),
		CacheReadInputTokenCost: bifrost.Ptr(0.0000005),
		InputCostPerAudioToken:  bifrost.Ptr(0.00004),
		OutputCostPerAudioToken: bifrost.Ptr(0.00008),
	}
	tests := []struct {
		name           string
		surface        schemas.PricingSurface
		voiceLiveRates bool
		cached         int
		wantInput      float64
		wantOutput     float64
	}{
		// Input: 50 text @ 4e-6 + 50 audio @ 3.2e-5 + 100 standard speech @ 1.7e-5.
		// Output: 20 text @ 1.6e-5 + 60 standard speech @ 3.1e-5 + 40 custom speech @ 5.5e-5.
		{name: "voice live turn", surface: schemas.PricingSurfaceVoiceLive, voiceLiveRates: true, wantInput: 0.0035, wantOutput: 0.00438},
		// Input: 10 text @ 4e-6 + 40 cached @ 4e-7 + 50 audio @ 3.2e-5 + 100 standard speech @ 1.7e-5.
		{name: "voice live turn with cached input", surface: schemas.PricingSurfaceVoiceLive, voiceLiveRates: true, cached: 40, wantInput: 0.003356, wantOutput: 0.00438},
		// Input: 50 text @ 2e-6 + 150 audio @ 4e-5. Output: 20 text @ 8e-6 + 100 audio @ 8e-5.
		{name: "voice live turn without _voice_live rates bills the normal rates", surface: schemas.PricingSurfaceVoiceLive, wantInput: 0.0061, wantOutput: 0.00816},
		{name: "other turns ignore the _voice_live rates", voiceLiveRates: true, wantInput: 0.0061, wantOutput: 0.00816},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pricing := base
			if tt.voiceLiveRates {
				pricing.InputCostPerTokenVoiceLive = bifrost.Ptr(0.000004)
				pricing.OutputCostPerTokenVoiceLive = bifrost.Ptr(0.000016)
				pricing.CacheReadInputTokenCostVoiceLive = bifrost.Ptr(0.0000004)
				pricing.InputCostPerAudioTokenVoiceLive = bifrost.Ptr(0.000032)
				pricing.OutputCostPerAudioTokenVoiceLive = bifrost.Ptr(0.000064)
				pricing.InputCostPerStandardSpeechAudioTokenVoiceLive = bifrost.Ptr(0.000017)
				pricing.OutputCostPerStandardSpeechAudioTokenVoiceLive = bifrost.Ptr(0.000031)
				pricing.InputCostPerCustomSpeechAudioTokenVoiceLive = bifrost.Ptr(0.00004)
				pricing.OutputCostPerCustomSpeechAudioTokenVoiceLive = bifrost.Ptr(0.000055)
			}
			s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
				makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
			})
			resp := &schemas.BifrostResponse{
				ResponsesResponse: &schemas.BifrostResponsesResponse{
					Usage: usage(tt.cached),
					ExtraFields: schemas.BifrostResponseExtraFields{
						RequestType:    schemas.RealtimeRequest,
						RoutingInfo:    routingInfoFor(schemas.Azure, "gpt-realtime"),
						PricingSurface: tt.surface,
					},
				},
			}

			bd := s.CalculateCostBreakdown(resp, nil)
			require.NotNil(t, bd)
			assert.InDelta(t, tt.wantInput, bd.InputCost, 1e-12)
			assert.InDelta(t, tt.wantOutput, bd.OutputCost, 1e-12)
			assert.InDelta(t, tt.wantInput+tt.wantOutput, s.CalculateCost(resp, nil), 1e-12)
		})
	}
}

func TestCalculateCost_Avatar(t *testing.T) {
	const standardRate, customRate = 0.50 / 60, 0.60 / 60 // Azure's per-minute real-time avatar prices
	tests := []struct {
		name           string
		standardRate   *float64
		customRate     *float64
		costPerRequest *float64
		avatar         *schemas.AvatarUsage
		want           float64 // avatar cost
		wantFee        float64 // flat per-request fee on the input side
	}{
		{name: "standard avatar", standardRate: new(standardRate), customRate: new(customRate), avatar: &schemas.AvatarUsage{Seconds: 371, Tier: schemas.AvatarTierStandard}, want: 371 * standardRate},
		{name: "an empty tier bills the standard rate", standardRate: new(standardRate), customRate: new(customRate), avatar: &schemas.AvatarUsage{Seconds: 60}, want: 60 * standardRate},
		{name: "custom avatar at the custom rate", standardRate: new(standardRate), customRate: new(customRate), avatar: &schemas.AvatarUsage{Seconds: 100, Tier: schemas.AvatarTierCustom}, want: 100 * customRate},
		{name: "custom avatar without a custom rate bills the standard rate", standardRate: new(standardRate), avatar: &schemas.AvatarUsage{Seconds: 100, Tier: schemas.AvatarTierCustom}, want: 100 * standardRate},
		{name: "custom rate alone does not price a standard avatar", customRate: new(customRate), avatar: &schemas.AvatarUsage{Seconds: 100}},
		{name: "no avatar rates bills nothing", avatar: &schemas.AvatarUsage{Seconds: 120}},
		{name: "no avatar time bills nothing", standardRate: new(standardRate), avatar: &schemas.AvatarUsage{}},
		{name: "an avatar row pays no per-request fee", standardRate: new(standardRate), costPerRequest: new(0.01), avatar: &schemas.AvatarUsage{Seconds: 371}, want: 371 * standardRate},
		{name: "a row without avatar time still pays the per-request fee", standardRate: new(standardRate), costPerRequest: new(0.01), wantFee: 0.01},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pricing := configstoreTables.TableModelPricing{
				Model:                           "gpt-realtime",
				Provider:                        "azure",
				Mode:                            "responses",
				InputCostPerToken:               new(0.000002),
				OutputCostPerToken:              new(0.000008),
				OutputCostPerAvatarSecond:       tt.standardRate,
				OutputCostPerCustomAvatarSecond: tt.customRate,
				CostPerRequest:                  tt.costPerRequest,
			}
			s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
				makeKeyNormalized(pricing.Model, pricing.Provider, pricing.Mode): pricing,
			})
			resp := &schemas.BifrostResponse{
				ResponsesResponse: &schemas.BifrostResponsesResponse{
					Usage: &schemas.ResponsesResponseUsage{Avatar: tt.avatar},
					ExtraFields: schemas.BifrostResponseExtraFields{
						RequestType:    schemas.RealtimeRequest,
						RoutingInfo:    routingInfoFor(schemas.Azure, "gpt-realtime"),
						PricingSurface: schemas.PricingSurfaceVoiceLive,
					},
				},
			}

			assert.InDelta(t, tt.want+tt.wantFee, s.CalculateCost(resp, nil), 1e-12)
			bd := s.CalculateCostBreakdown(resp, nil)
			require.NotNil(t, bd)
			assert.InDelta(t, tt.wantFee, bd.InputCost, 1e-12)
			assert.InDelta(t, tt.want, bd.OutputCost, 1e-12)
			if tt.want > 0 {
				require.NotNil(t, bd.OutputCostDetails)
				assert.InDelta(t, tt.want, bd.OutputCostDetails.AvatarCost, 1e-12)
			}
		})
	}
}

// BenchmarkComputeTextCost_Audio measures token pricing for a realtime turn carrying audio tokens, the
// path the Azure Voice Live rates extend; the voice_live variant adds the speech-category split.
func BenchmarkComputeTextCost_Audio(b *testing.B) {
	p := chatPricing(0.000004, 0.000016)
	p.InputCostPerAudioToken = bifrost.Ptr(0.000032)
	p.OutputCostPerAudioToken = bifrost.Ptr(0.000064)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            200,
		CompletionTokens:        120,
		TotalTokens:             320,
		PromptTokensDetails:     &schemas.ChatPromptTokensDetails{TextTokens: 50, AudioTokens: 150},
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{TextTokens: 20, AudioTokens: 100},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = computeTextCost(&p, usage, serviceTier{})
	}
}

func BenchmarkComputeTextCost_VoiceLiveAudio(b *testing.B) {
	p := chatPricing(0.000002, 0.000008)
	p.InputCostPerTokenVoiceLive = bifrost.Ptr(0.000004)
	p.OutputCostPerTokenVoiceLive = bifrost.Ptr(0.000016)
	p.InputCostPerAudioTokenVoiceLive = bifrost.Ptr(0.000032)
	p.OutputCostPerStandardSpeechAudioTokenVoiceLive = bifrost.Ptr(0.000031)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            200,
		CompletionTokens:        120,
		TotalTokens:             320,
		PromptTokensDetails:     &schemas.ChatPromptTokensDetails{TextTokens: 50, AudioTokens: 150},
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{TextTokens: 20, AudioTokens: 100, StandardSpeechAudioTokens: 100},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = computeTextCost(&p, usage, serviceTier{voiceLive: true})
	}
}

func BenchmarkComputeTextCost_OutputImageTokens(b *testing.B) {
	p := chatPricing(0.0000005, 0.000003)
	p.OutputCostPerImageToken = bifrost.Ptr(0.00006)
	imageTokens := 1120
	usage := &schemas.BifrostLLMUsage{
		PromptTokens:            8,
		CompletionTokens:        1403,
		TotalTokens:             1411,
		CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{ImageTokens: &imageTokens},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = computeTextCost(&p, usage, serviceTier{})
	}
}

// BenchmarkCalculateCost_ImageModelFallback covers the ordinary text lookup (own chat row) next to an
// image-only model priced over Responses, which walks every text lookup before the image_generation row.
func BenchmarkCalculateCost_ImageModelFallback(b *testing.B) {
	store := geminiFlashImageStore(b)
	store.pricingData.Put(makeKeyNormalized("gemini-2.5-flash", "gemini", "chat"), configstoreTables.TableModelPricing{
		Model: "gemini-2.5-flash", Provider: "gemini", Mode: "chat",
		InputCostPerToken: bifrost.Ptr(0.0000003), OutputCostPerToken: bifrost.Ptr(0.0000025),
	})
	textResp := makeChatResponse(schemas.Gemini, "gemini-2.5-flash", &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150})
	imageTokens := 1120
	imageResp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:         8,
			OutputTokens:        1403,
			TotalTokens:         1411,
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{ImageTokens: &imageTokens},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ResponsesRequest,
			RoutingInfo: routingInfoFor(schemas.Gemini, "gemini-3.1-flash-image"),
		},
	}}
	b.Run("text_model", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = store.CalculateCost(textResp, nil)
		}
	})
	b.Run("image_model_over_responses", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = store.CalculateCost(imageResp, nil)
		}
	})
}

// ---------------------------------------------------------------------------
// Container sessions started through a server tool
// ---------------------------------------------------------------------------

func containerSessionTestStore(t testing.TB) *Store {
	t.Helper()
	row := func(model, provider string, rate float64) configstoreTables.TableModelPricing {
		return configstoreTables.TableModelPricing{Model: model, Provider: provider, Mode: "chat", CodeInterpreterCostPerSession: bifrost.Ptr(rate)}
	}
	text := func(model, provider string, in, out, write, read float64) configstoreTables.TableModelPricing {
		return configstoreTables.TableModelPricing{
			Model: model, Provider: provider, Mode: "chat",
			InputCostPerToken: bifrost.Ptr(in), OutputCostPerToken: bifrost.Ptr(out),
			CacheCreationInputTokenCost: bifrost.Ptr(write), CacheReadInputTokenCost: bifrost.Ptr(read),
		}
	}
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKey("container", "openai", "chat"):            row("container", "openai", 0.0075),
		makeKey("container-1g", "openai", "chat"):         row("container-1g", "openai", 0.0075),
		makeKey("container-4g", "openai", "chat"):         row("container-4g", "openai", 0.03),
		makeKey("container", "azure", "chat"):             row("container", "azure", 0.033),
		makeKey("container", "anthropic", "chat"):         row("container", "anthropic", 0.05*5/60),
		makeKey("gpt-6.1-sol", "openai", "chat"):          text("gpt-6.1-sol", "openai", 2e-6, 1e-5, 2.5e-6, 1e-7),
		makeKey("gpt-6.1-sol", "azure", "chat"):           text("gpt-6.1-sol", "azure", 2e-6, 1e-5, 2.5e-6, 1e-7),
		makeKey("claude-sonnet-5-5", "anthropic", "chat"): text("claude-sonnet-5-5", "anthropic", 2e-6, 1e-5, 2.5e-6, 1e-7),
		makeKey("claude-sonnet-5-5", "azure", "chat"):     text("claude-sonnet-5-5", "azure", 2e-6, 1e-5, 2.5e-6, 1e-7),
	})
}

func responsesResultWithSessions(provider schemas.ModelProvider, model string, usage *schemas.ResponsesResponseUsage) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Usage: usage,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ResponsesRequest,
			RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: model},
		},
	}}
}

// The two reported requests: token costs were already right, the container charge was missing.
func TestCalculateCost_ContainerSessions_ReportedRequests(t *testing.T) {
	s := containerSessionTestStore(t)

	openaiUsage := &schemas.ResponsesResponseUsage{
		InputTokens: 1265, OutputTokens: 24, TotalTokens: 1289,
		InputTokensDetails: &schemas.ResponsesResponseInputTokens{CachedWriteTokens: 1109},
		ToolUsage:          &schemas.ToolUsage{ContainerSessions: map[string]int{"1g": 1}},
	}
	cost := s.CalculateCostBreakdown(responsesResultWithSessions(schemas.OpenAI, "gpt-6.1-sol", openaiUsage), nil)
	require.NotNil(t, cost)
	assert.InDelta(t, 0.0108245, cost.TotalCost, 1e-9)
	assert.InDelta(t, 0.0075, cost.InputCostDetails.RequestCost, 1e-12)

	anthropicUsage := &schemas.ResponsesResponseUsage{
		InputTokens: 5861, OutputTokens: 71, TotalTokens: 5932,
		InputTokensDetails: &schemas.ResponsesResponseInputTokens{CachedReadTokens: 2884, CachedWriteTokens: 2971},
		ToolUsage:          &schemas.ToolUsage{ContainerSessions: map[string]int{schemas.ContainerTierDefault: 1}},
	}
	cost = s.CalculateCostBreakdown(responsesResultWithSessions(schemas.Anthropic, "claude-sonnet-5-5", anthropicUsage), nil)
	require.NotNil(t, cost)
	assert.InDelta(t, 0.0126046, cost.TotalCost, 1e-6)
}

func TestCalculateContainerSessionCost(t *testing.T) {
	s := containerSessionTestStore(t)
	tests := []struct {
		name     string
		routing  schemas.RoutingInfo
		sessions map[string]int
		want     float64
	}{
		{"tier entry", schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}, map[string]int{"4g": 1}, 0.03},
		{"several tiers and sessions", schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}, map[string]int{"1g": 2, "4g": 1}, 0.045},
		{"missing tier falls back to the base entry", schemas.RoutingInfo{Provider: schemas.Azure, Model: "gpt-6.1-sol"}, map[string]int{"4g": 1}, 0.033},
		{"claude on azure uses anthropic's rate", schemas.RoutingInfo{Provider: schemas.Azure, Model: "claude-sonnet-5-5"}, map[string]int{schemas.ContainerTierDefault: 1}, 0.05 * 5 / 60},
		{"claude behind an azure deployment alias", schemas.RoutingInfo{Provider: schemas.Azure, Model: "my-deployment", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "claude-sonnet-5-5"}}, map[string]int{schemas.ContainerTierDefault: 1}, 0.05 * 5 / 60},
		{"claude named alias resolving to an openai model", schemas.RoutingInfo{Provider: schemas.Azure, Model: "claude-prod", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-6.1-sol"}}, map[string]int{schemas.ContainerTierDefault: 1}, 0.033},
		{"opaque deployment with a claude model name", schemas.RoutingInfo{Provider: schemas.Azure, Model: "my-deployment", ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "dep-01", ModelName: bifrost.Ptr("claude-sonnet-5-5")}}, map[string]int{schemas.ContainerTierDefault: 1}, 0.05 * 5 / 60},
		{"provider without a container entry", schemas.RoutingInfo{Provider: schemas.Bedrock, Model: "claude-sonnet-5-5"}, map[string]int{schemas.ContainerTierDefault: 1}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := &schemas.BifrostLLMUsage{ToolUsage: &schemas.ToolUsage{ContainerSessions: tt.sessions}}
			cost := s.calculateContainerSessionCost(usage, tt.routing, LookupScopes{})
			if tt.want == 0 {
				assert.Nil(t, cost)
				return
			}
			require.NotNil(t, cost)
			assert.InDelta(t, tt.want, cost.TotalCost, 1e-12)
		})
	}
}

func TestCalculateContainerSessionCost_TierRowWithoutSessionRate(t *testing.T) {
	pricing := map[string]configstoreTables.TableModelPricing{
		makeKey("container-4g", "openai", "chat"): {Model: "container-4g", Provider: "openai", Mode: "chat"},
		makeKey("container", "openai", "chat"):    {Model: "container", Provider: "openai", Mode: "chat", CodeInterpreterCostPerSession: bifrost.Ptr(0.03)},
	}
	usage := &schemas.BifrostLLMUsage{ToolUsage: &schemas.ToolUsage{ContainerSessions: map[string]int{"4g": 1}}}
	routing := schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}

	cost := testStoreWithPricing(t, pricing).calculateContainerSessionCost(usage, routing, LookupScopes{})
	require.NotNil(t, cost)
	assert.InDelta(t, 0.03, cost.TotalCost, 1e-12)

	delete(pricing, makeKey("container", "openai", "chat"))
	assert.Nil(t, testStoreWithPricing(t, pricing).calculateContainerSessionCost(usage, routing, LookupScopes{}))
}

// Repricing a stored log and a cut stream both bill from a bare usage object.
func TestCalculateCost_ContainerSessions_AzureModelRouterUsesServedModel(t *testing.T) {
	s := containerSessionTestStore(t)
	tests := []struct {
		name, routedModel, aliasModelID, servedModel string
		want                                         float64
	}{
		{"claude bills at anthropic's rate", "model-router", "", "claude-sonnet-5-5", 0.05 * 5 / 60},
		{"openai model bills at azure's rate", "model-router", "", "gpt-6.1-sol", 0.033},
		{"unknown served model bills at azure's rate", "model-router", "", "", 0.033},
		{"aliased router serving claude bills at anthropic's rate", "router-prod", "model-router", "claude-sonnet-5-5", 0.05 * 5 / 60},
		{"alias resolving to claude bills at anthropic's rate", "model-router", "claude-sonnet-5-5", "gpt-6.1-sol", 0.05 * 5 / 60},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := &schemas.ResponsesResponseUsage{ToolUsage: &schemas.ToolUsage{ContainerSessions: map[string]int{schemas.ContainerTierDefault: 1}}}
			result := responsesResultWithSessions(schemas.Azure, tt.routedModel, usage)
			result.ResponsesResponse.Model = tt.servedModel
			if tt.aliasModelID != "" {
				result.ResponsesResponse.ExtraFields.RoutingInfo.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: tt.aliasModelID}
			}
			cost := s.CalculateCostBreakdown(result, nil)
			require.NotNil(t, cost)
			assert.InDelta(t, tt.want, cost.TotalCost, 1e-12)
		})
	}
}

func TestCalculateCostBreakdownForUsage_ContainerSessions(t *testing.T) {
	s := containerSessionTestStore(t)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12,
		ToolUsage: &schemas.ToolUsage{ContainerSessions: map[string]int{"1g": 1}},
	}
	cost := s.CalculateCostBreakdownForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}, schemas.ResponsesRequest, nil)
	require.NotNil(t, cost)
	assert.InDelta(t, 10*2e-6+2*1e-5+0.0075, cost.TotalCost, 1e-12)
}

func TestCalculateCost_ContainerSessions_ProviderCostWins(t *testing.T) {
	s := containerSessionTestStore(t)
	usage := &schemas.ResponsesResponseUsage{
		InputTokens: 1, OutputTokens: 1, TotalTokens: 2,
		Cost:      &schemas.BifrostCost{TotalCost: 1.5},
		ToolUsage: &schemas.ToolUsage{ContainerSessions: map[string]int{"1g": 1}},
	}
	assert.InDelta(t, 1.5, s.CalculateCost(responsesResultWithSessions(schemas.OpenAI, "gpt-6.1-sol", usage), nil), 1e-12)
}

// ---------------------------------------------------------------------------
// Image generation tool
// ---------------------------------------------------------------------------

func imageGenToolTestStore(t testing.TB) *Store {
	t.Helper()
	row := func(model, provider string, text, image, out, cachedText, cachedImage float64) configstoreTables.TableModelPricing {
		return configstoreTables.TableModelPricing{
			Model: model, Provider: provider, Mode: "image_generation",
			InputCostPerToken: bifrost.Ptr(text), InputCostPerImageToken: bifrost.Ptr(image), OutputCostPerImageToken: bifrost.Ptr(out),
			CacheReadInputTokenCost: bifrost.Ptr(cachedText), CacheReadInputImageTokenCost: bifrost.Ptr(cachedImage),
		}
	}
	return testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKey("gpt-image-2", "openai", "image_generation"):      row("gpt-image-2", "openai", 5e-6, 8e-6, 3e-5, 1.25e-6, 2e-6),
		makeKey("gpt-image-1-mini", "openai", "image_generation"): row("gpt-image-1-mini", "openai", 2e-6, 2.5e-6, 8e-6, 2e-7, 2.5e-7),
		makeKey("gpt-image-2", "azure", "image_generation"):       row("gpt-image-2", "azure", 5e-6, 8e-6, 3e-5, 1.25e-6, 2e-6),
		makeKey("gpt-6.1-sol", "openai", "chat"): {
			Model: "gpt-6.1-sol", Provider: "openai", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(2e-6), OutputCostPerToken: bifrost.Ptr(1e-5),
		},
		makeKey("gpt-6.1-sol", "azure", "chat"): {
			Model: "gpt-6.1-sol", Provider: "azure", Mode: "chat",
			InputCostPerToken: bifrost.Ptr(2e-6), OutputCostPerToken: bifrost.Ptr(1e-5),
		},
	})
}

func TestCalculateImageGenToolCost(t *testing.T) {
	s := imageGenToolTestStore(t)
	openaiRouting := schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}
	base := func() *schemas.ImageGenToolUsage {
		return &schemas.ImageGenToolUsage{
			InputTokens: 100, OutputTokens: 5000, TotalTokens: 5100,
			InputTokensDetails:  &schemas.ImageGenTokenDetails{TextTokens: 100},
			OutputTokensDetails: &schemas.ImageGenTokenDetails{ImageTokens: 5000},
		}
	}
	withCache := base()
	withCache.InputTokens, withCache.TotalTokens = 1100, 6100
	withCache.InputTokensDetails = &schemas.ImageGenTokenDetails{ImageTokens: 1000, TextTokens: 100}
	withCache.CachedTokensDetails = &schemas.ImageGenCachedTokenDetails{CachedImageTokens: 400, CachedTextTokens: 50}
	cachedNoSplit := base()
	cachedNoSplit.CachedTokens = bifrost.Ptr(50)
	noDetails := &schemas.ImageGenToolUsage{InputTokens: 100, OutputTokens: 5000, TotalTokens: 5100}
	zeroDetails := &schemas.ImageGenToolUsage{
		InputTokens: 100, OutputTokens: 5000, TotalTokens: 5100,
		InputTokensDetails: &schemas.ImageGenTokenDetails{}, OutputTokensDetails: &schemas.ImageGenTokenDetails{},
	}

	tests := []struct {
		name    string
		routing schemas.RoutingInfo
		model   string
		usage   *schemas.ImageGenToolUsage
		want    float64
	}{
		{"default model", openaiRouting, "", base(), 100*5e-6 + 5000*3e-5},
		{"named model", openaiRouting, "gpt-image-1-mini", base(), 100*2e-6 + 5000*8e-6},
		{"cached input at cached rates", openaiRouting, "", withCache, 50*5e-6 + 600*8e-6 + 50*1.25e-6 + 400*2e-6 + 5000*3e-5},
		{"cached count without a split bills in full", openaiRouting, "", cachedNoSplit, 100*5e-6 + 5000*3e-5},
		{"no details: input as text, output as image", openaiRouting, "", noDetails, 100*5e-6 + 5000*3e-5},
		{"empty details act like none", openaiRouting, "", zeroDetails, 100*5e-6 + 5000*3e-5},
		{"zero counts are free", openaiRouting, "", &schemas.ImageGenToolUsage{}, 0},
		{"unknown model is not charged", openaiRouting, "gpt-image-9", base(), 0},
		{"azure is not charged", schemas.RoutingInfo{Provider: schemas.Azure, Model: "gpt-6.1-sol"}, "gpt-image-2", base(), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := s.calculateImageGenToolCost(&schemas.ToolUsage{ImageGen: tt.usage, ImageGenModel: tt.model}, tt.routing, LookupScopes{})
			if tt.want == 0 {
				assert.Nil(t, cost)
				return
			}
			require.NotNil(t, cost)
			assert.InDelta(t, tt.want, cost.TotalCost, 1e-12)
		})
	}
}

func imageGenToolUsage() *schemas.ImageGenToolUsage {
	return &schemas.ImageGenToolUsage{
		InputTokens: 100, OutputTokens: 5000, TotalTokens: 5100,
		InputTokensDetails:  &schemas.ImageGenTokenDetails{TextTokens: 100},
		OutputTokensDetails: &schemas.ImageGenTokenDetails{ImageTokens: 5000},
	}
}

// The tool's tokens are added to the mainline model's, on the side each belongs to.
func TestCalculateCost_ImageGenTool_AddsToModelTokens(t *testing.T) {
	s := imageGenToolTestStore(t)
	usage := &schemas.ResponsesResponseUsage{
		InputTokens: 10, OutputTokens: 2, TotalTokens: 12,
		ToolUsage: &schemas.ToolUsage{ImageGen: imageGenToolUsage()},
	}
	cost := s.CalculateCostBreakdown(responsesResultWithSessions(schemas.OpenAI, "gpt-6.1-sol", usage), nil)
	require.NotNil(t, cost)
	assert.InDelta(t, 10*2e-6+100*5e-6, cost.InputCost, 1e-12)
	assert.InDelta(t, 2*1e-5+5000*3e-5, cost.OutputCost, 1e-12)
	assert.InDelta(t, 10*2e-6+2*1e-5+100*5e-6+5000*3e-5, cost.TotalCost, 1e-12)
	require.NotNil(t, cost.InputCostDetails)
	require.NotNil(t, cost.OutputCostDetails)
	assert.InDelta(t, 10*2e-6, cost.InputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 100*5e-6, cost.InputCostDetails.ImageCost, 1e-12)
	assert.InDelta(t, 2*1e-5, cost.OutputCostDetails.TextCost, 1e-12)
	assert.InDelta(t, 5000*3e-5, cost.OutputCostDetails.ImageCost, 1e-12)

	azure := s.CalculateCostBreakdown(responsesResultWithSessions(schemas.Azure, "gpt-6.1-sol", usage), nil)
	require.NotNil(t, azure)
	assert.InDelta(t, 10*2e-6+2*1e-5, azure.TotalCost, 1e-12, "azure tool tokens stay unpriced")
}

func TestCalculateCostBreakdownForUsage_ImageGenTool(t *testing.T) {
	s := imageGenToolTestStore(t)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12,
		ToolUsage: &schemas.ToolUsage{ImageGen: imageGenToolUsage(), ImageGenModel: "gpt-image-1-mini"},
	}
	cost := s.CalculateCostBreakdownForUsage(usage, schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-6.1-sol"}, schemas.ResponsesRequest, nil)
	require.NotNil(t, cost)
	assert.InDelta(t, 10*2e-6+2*1e-5+100*2e-6+5000*8e-6, cost.TotalCost, 1e-12)
}

// BenchmarkComputeEmbeddingCostRegional measures the embedding cost path with no region and with
// a regional uplift.
func BenchmarkComputeEmbeddingCostRegional(b *testing.B) {
	pricing := configstoreTables.TableModelPricing{
		InputCostPerToken:                    bifrost.Ptr(0.0000001),
		RegionalProcessingUpliftMultiplierUS: bifrost.Ptr(1.1),
	}
	usage := &schemas.BifrostLLMUsage{PromptTokens: 5000, TotalTokens: 5000}
	for _, tc := range []struct {
		name string
		tier serviceTier
	}{{"no region", serviceTier{}}, {"us", serviceTier{inferenceGeo: schemas.InferenceGeoUS}}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = computeEmbeddingCost(&pricing, usage, tc.tier)
			}
		})
	}
}

// BenchmarkResolvePricing_RegionalLookup exercises the regional pricing pass on
// the request path: LookupScopes.Region set for a non-default Bedrock region
// (a hit and a miss). The hit case is the regional row present; the miss case is
// no regional row (falls back to the bare US row).
func BenchmarkResolvePricing_RegionalLookup(b *testing.B) {
	regional := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerToken: bifrost.Ptr(0.00005),
	}
	us := configstoreTables.TableModelPricing{
		Model:              "anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00010),
	}
	b.Run("hit", func(b *testing.B) {
		s := testStoreWithPricing(b, map[string]configstoreTables.TableModelPricing{
			makeKeyNormalized(regional.Model, regional.Provider, regional.Mode): regional,
			makeKeyNormalized(us.Model, us.Provider, us.Mode):                     us,
		})
		info := schemas.RoutingInfo{Provider: "bedrock", Model: "anthropic.claude-sonnet-5"}
		scopes := LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = s.resolvePricing(info, schemas.ChatCompletionRequest, scopes)
		}
	})
	b.Run("miss", func(b *testing.B) {
		s := testStoreWithPricing(b, map[string]configstoreTables.TableModelPricing{
			makeKeyNormalized(us.Model, us.Provider, us.Mode): us,
		})
		info := schemas.RoutingInfo{Provider: "bedrock", Model: "anthropic.claude-sonnet-5"}
		scopes := LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = s.resolvePricing(info, schemas.ChatCompletionRequest, scopes)
		}
	})
}

// TestResolvePricing_RegionalRowWinsForBedrockGovCloud verifies that a GovCloud
// (or other regional) datasheet row beats the bare US row for a bedrock request
// whose region is known via LookupScopes.Region — the region comes from the
// BifrostContext stamp set by resolveBedrockRegion.
func TestResolvePricing_RegionalRowWinsForBedrockGovCloud(t *testing.T) {
	regional := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerToken: bifrost.Ptr(0.00005),
	}
	us := configstoreTables.TableModelPricing{
		Model:              "anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00010),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(regional.Model, regional.Provider, regional.Mode): regional,
		makeKeyNormalized(us.Model, us.Provider, us.Mode):                     us,
	})
	info := schemas.RoutingInfo{Provider: "bedrock", Model: "anthropic.claude-sonnet-5"}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00001, derefF(p.InputCostPerToken))
	assert.Equal(t, 0.00005, derefF(p.OutputCostPerToken))
}

// TestResolvePricing_RegionalRowFallsBackToUSRow verifies that when no regional
// row exists for the configured region, the lookup falls back to the bare
// (US) row rather than returning nil.
func TestResolvePricing_RegionalRowFallsBackToUSRow(t *testing.T) {
	us := configstoreTables.TableModelPricing{
		Model:              "anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00010),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(us.Model, us.Provider, us.Mode): us,
	})
	info := schemas.RoutingInfo{Provider: "bedrock", Model: "anthropic.claude-sonnet-5"}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00002, derefF(p.InputCostPerToken))
	assert.Equal(t, 0.00010, derefF(p.OutputCostPerToken))
}

// TestResolvePricing_RegionalRowRegionPrefixModel verifies that a region-prefixed
// model string (e.g. "us-gov-west-1/anthropic.claude-sonnet-5") is priced by the
// exact-row match — the regional prefix is part of the row, not stripped.
func TestResolvePricing_RegionalRowRegionPrefixModel(t *testing.T) {
	regional := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerToken: bifrost.Ptr(0.00005),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(regional.Model, regional.Provider, regional.Mode): regional,
	})
	info := schemas.RoutingInfo{Provider: "bedrock", Model: "us-gov-west-1/anthropic.claude-sonnet-5"}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00001, derefF(p.InputCostPerToken))
}

// TestResolvePricing_RegionalRowIgnoresNonBedrockProvider verifies the regional
// prefix is only applied for bedrock — openai rows are never re-prefixed.
func TestResolvePricing_RegionalRowIgnoresNonBedrockProvider(t *testing.T) {
	us := configstoreTables.TableModelPricing{
		Model:              "gpt-4o",
		Provider:           "openai",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00010),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(us.Model, us.Provider, us.Mode): us,
	})
	info := schemas.RoutingInfo{Provider: "openai", Model: "gpt-4o"}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "openai", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00002, derefF(p.InputCostPerToken))
}

// TestResolvePricing_RegionalRowWinsOverEarlierBareRow verifies that a regional
// row for a later candidate beats a bare row for an earlier candidate: the
// regional lookup runs before the bare loop, so the first candidate's bare row
// never preempts the regional row for a later one.
func TestResolvePricing_RegionalRowWinsOverEarlierBareRow(t *testing.T) {
	regional := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerToken: bifrost.Ptr(0.00005),
	}
	bare := configstoreTables.TableModelPricing{
		Model:              "earlier-bare-model",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00099),
		OutputCostPerToken: bifrost.Ptr(0.00099),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(regional.Model, regional.Provider, regional.Mode): regional,
		makeKeyNormalized(bare.Model, bare.Provider, bare.Mode):            bare,
	})
	info := schemas.RoutingInfo{
		Provider: "bedrock",
		Model:    "anthropic.claude-sonnet-5",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{
			ModelID:   "anthropic.claude-sonnet-5",
			ModelName: bifrost.Ptr("earlier-bare-model"),
		},
	}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00001, derefF(p.InputCostPerToken), "regional row for the later candidate must win over the bare row for the earlier candidate")
	assert.Equal(t, 0.00005, derefF(p.OutputCostPerToken))
}

// TestResolvePricing_RegionalModelVendorPrefixInferred verifies that a regional
// wire model whose model portion lacks the vendor namespace (e.g.
// "us-gov-west-1/claude-sonnet-5") is priced by the vendor-prefixed regional row
// ("us-gov-west-1/anthropic.claude-sonnet-5"), with the region preserved — for
// every vendor namespace Bedrock infers (anthropic, openai, google, xai) — and
// that the bare row remains the fallback when no regional row exists.
func TestResolvePricing_RegionalModelVendorPrefixInferred(t *testing.T) {
	const region = "us-gov-west-1"
	for _, tc := range []struct {
		name      string
		bareModel string
	}{
		{name: "anthropic", bareModel: "claude-sonnet-5"},
		{name: "openai", bareModel: "gpt-oss-120b"},
		{name: "google", bareModel: "gemma-3-27b"},
		{name: "xai", bareModel: "grok-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vendor := inferBedrockVendorForTest(t, tc.bareModel)
			regional := configstoreTables.TableModelPricing{
				Model:              region + "/" + vendor + tc.bareModel,
				Provider:           "bedrock",
				Mode:               "chat",
				InputCostPerToken:  bifrost.Ptr(0.00001),
				OutputCostPerToken: bifrost.Ptr(0.00005),
			}
			bare := configstoreTables.TableModelPricing{
				Model:              vendor + tc.bareModel,
				Provider:           "bedrock",
				Mode:               "chat",
				InputCostPerToken:  bifrost.Ptr(0.00002),
				OutputCostPerToken: bifrost.Ptr(0.00006),
			}
			s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
				makeKeyNormalized(regional.Model, regional.Provider, regional.Mode): regional,
				makeKeyNormalized(bare.Model, bare.Provider, bare.Mode):             bare,
			})
			info := schemas.RoutingInfo{Provider: "bedrock", Model: region + "/" + tc.bareModel}
			p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: region})
			require.NotNil(t, p)
			assert.Equal(t, 0.00001, derefF(p.InputCostPerToken), "vendor-prefixed regional row must win")
			assert.Equal(t, 0.00005, derefF(p.OutputCostPerToken))
		})
	}

	t.Run("bare row fallback when no regional row exists", func(t *testing.T) {
		bare := configstoreTables.TableModelPricing{
			Model:              "anthropic.claude-sonnet-5",
			Provider:           "bedrock",
			Mode:               "chat",
			InputCostPerToken:  bifrost.Ptr(0.00002),
			OutputCostPerToken: bifrost.Ptr(0.00006),
		}
		s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
			makeKeyNormalized(bare.Model, bare.Provider, bare.Mode): bare,
		})
		// A bare model on a regional run with no regional row: the bare lookup
		// decides the price, exactly as before this change.
		info := schemas.RoutingInfo{Provider: "bedrock", Model: "claude-sonnet-5"}
		p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: region})
		require.NotNil(t, p)
		assert.Equal(t, 0.00002, derefF(p.InputCostPerToken), "bare row must remain the fallback")
		assert.Equal(t, 0.00006, derefF(p.OutputCostPerToken))
	})
}

// inferBedrockVendorForTest returns the vendor namespace getBasePricing infers
// for a bare Bedrock model, failing the test when no family matches (the
// regional-vendor tests only make sense for names a namespace is inferred
// from).
func inferBedrockVendorForTest(t testing.TB, bareModel string) string {
	t.Helper()
	switch {
	case schemas.IsAnthropicModel(bareModel):
		return "anthropic."
	case schemas.IsOpenAIModel(bareModel):
		return "openai."
	case schemas.IsGemmaModel(bareModel) || schemas.IsGeminiModel(bareModel):
		return "google."
	case schemas.IsGrokModel(bareModel):
		return "xai."
	}
	t.Fatalf("no vendor namespace inferred for %q", bareModel)
	return ""
}

// TestResolvePricing_RegionalPassSkipsCandidatesPinnedToAnotherRegion verifies
// that a candidate whose region prefix differs from the request's region does
// not satisfy the regional pass: with no row for the request's own region, the
// bare loop decides the price — an earlier bare candidate beats a later
// candidate pinned to some other region, as it did before the regional pass.
func TestResolvePricing_RegionalPassSkipsCandidatesPinnedToAnotherRegion(t *testing.T) {
	usRow := configstoreTables.TableModelPricing{
		Model:              "grok-3",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00006),
	}
	otherRegionRow := configstoreTables.TableModelPricing{
		Model:              "us-west-2/canonical",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00003),
		OutputCostPerToken: bifrost.Ptr(0.00007),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(usRow.Model, usRow.Provider, usRow.Mode):                 usRow,
		makeKeyNormalized(otherRegionRow.Model, otherRegionRow.Provider, otherRegionRow.Mode): otherRegionRow,
	})
	info := schemas.RoutingInfo{
		Provider:                "bedrock",
		Model:                   "grok-3",
		ServerSideFallbackModel: bifrost.Ptr("grok-3"),
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{
			ModelName: bifrost.Ptr("us-west-2/canonical"),
		},
	}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00002, derefF(p.InputCostPerToken), "the other region's row must not satisfy the regional pass")
	assert.Equal(t, 0.00006, derefF(p.OutputCostPerToken))
}

// TestResolvePricing_RegionalRowAlreadyPrefixedModelName verifies that an
// already-region-prefixed ModelName (e.g. "us-gov-west-1/canonical") is probed
// unchanged in the regional pass and wins over the later ModelID row — the
// candidate order must be preserved.
func TestResolvePricing_RegionalRowAlreadyPrefixedModelName(t *testing.T) {
	modelNameRow := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/canonical",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00001),
		OutputCostPerToken: bifrost.Ptr(0.00005),
	}
	modelIDRow := configstoreTables.TableModelPricing{
		Model:              "us-gov-west-1/anthropic.claude-sonnet-5",
		Provider:           "bedrock",
		Mode:               "chat",
		InputCostPerToken:  bifrost.Ptr(0.00002),
		OutputCostPerToken: bifrost.Ptr(0.00006),
	}
	s := testStoreWithPricing(t, map[string]configstoreTables.TableModelPricing{
		makeKeyNormalized(modelNameRow.Model, modelNameRow.Provider, modelNameRow.Mode): modelNameRow,
		makeKeyNormalized(modelIDRow.Model, modelIDRow.Provider, modelIDRow.Mode):   modelIDRow,
	})
	info := schemas.RoutingInfo{
		Provider: "bedrock",
		Model:    "anthropic.claude-sonnet-5",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{
			ModelID:   "anthropic.claude-sonnet-5",
			ModelName: bifrost.Ptr("us-gov-west-1/canonical"),
		},
	}
	p := s.resolvePricing(info, schemas.ChatCompletionRequest, LookupScopes{Provider: "bedrock", Region: "us-gov-west-1"})
	require.NotNil(t, p)
	assert.Equal(t, 0.00001, derefF(p.InputCostPerToken), "already-prefixed ModelName regional row must win over the later ModelID row")
	assert.Equal(t, 0.00005, derefF(p.OutputCostPerToken))
}
