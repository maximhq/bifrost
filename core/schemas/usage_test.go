package schemas

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Scope guard only: non-completion zero omission is a known follow-up, not the desired contract.
func TestNonCompletionUsageRemainsUnchanged(t *testing.T) {
	for _, usage := range []*BifrostLLMUsage{
		{},
		{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true},
		{PromptTokens: 39, TotalTokens: 39},
		{SearchUnits: Ptr(1)},
	} {
		for _, tc := range []struct {
			name     string
			response any
		}{
			{"embedding", &BifrostEmbeddingResponse{Usage: usage}},
			{"rerank", &BifrostRerankResponse{Usage: usage}},
			{"decision", &BifrostDecisionResponse{Usage: usage}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wire, err := MarshalSorted(tc.response)
				if err != nil {
					t.Fatal(err)
				}
				var body struct {
					Usage map[string]json.RawMessage `json:"usage"`
				}
				if err := json.Unmarshal(wire, &body); err != nil {
					t.Fatal(err)
				}
				for field, count := range map[string]int{
					"prompt_tokens": usage.PromptTokens, "completion_tokens": usage.CompletionTokens,
				} {
					if _, exists := body.Usage[field]; exists != (count != 0) {
						t.Errorf("%s presence changed for non-completion usage: %s", field, wire)
					}
				}
			})
		}
	}
}

// Keep the prompt/completion presence matrix here; provider and transport tests cover wiring.
func TestCompletionWirePreservesReportedTokenCounts(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`null`, `null`},
		// Scope guard: an absent total_tokens still defaults to zero. Tracking its
		// presence is a known follow-up, not the behavior this fix establishes.
		{`{}`, `{"total_tokens":0}`},
		{`{"total_tokens":12}`, `{"total_tokens":12}`},
		{`{"prompt_tokens":null,"completion_tokens":null,"total_tokens":12}`, `{"total_tokens":12}`},
		{`{"prompt_tokens":0,"total_tokens":12}`, `{"prompt_tokens":0,"total_tokens":12}`},
		{`{"completion_tokens":0,"total_tokens":12}`, `{"completion_tokens":0,"total_tokens":12}`},
		{`{"prompt_tokens":12,"total_tokens":12}`, `{"prompt_tokens":12,"total_tokens":12}`},
		{`{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`},
		{`{"prompt_tokens":0,"completion_tokens":2,"total_tokens":2}`, `{"prompt_tokens":0,"completion_tokens":2,"total_tokens":2}`},
		{`{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}`, `{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}`},
		{`{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`, `{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var usage *BifrostLLMUsage
			require.NoError(t, Unmarshal([]byte(tc.input), &usage))
			usage.PreserveTokenCountZeros([]byte(`{"usage":`+tc.input+`}`), "usage.prompt_tokens", "usage.completion_tokens")
			before := usage.DeepCopy()
			chat := &BifrostChatResponse{ID: "usage-test", Model: "fixture", Usage: usage}
			text := &BifrostTextCompletionResponse{ID: "usage-test", Model: "fixture", Usage: usage}
			if !usage.hasExplicitZeroTokens() {
				require.Same(t, chat, chat.WithPreservedUsage())
				require.Same(t, text, text.WithPreservedUsage())
			}
			for name, response := range map[string]any{
				"chat": chat.WithPreservedUsage(), "text": text.WithPreservedUsage(),
				"chat via Responses": chat.ToBifrostResponsesResponse().ToBifrostChatResponse().WithPreservedUsage(),
				"chat stream":        &BifrostStreamChunk{BifrostChatResponse: chat},
				"text stream":        &BifrostStreamChunk{BifrostTextCompletionResponse: text},
			} {
				for encoder, marshal := range map[string]func(any) ([]byte, error){"sonic": MarshalSorted, "stdlib": json.Marshal} {
					t.Run(name+"/"+encoder, func(t *testing.T) {
						wire, err := marshal(response)
						require.NoError(t, err)
						var body struct {
							ID, Model string
							Usage     json.RawMessage
						}
						require.NoError(t, json.Unmarshal(wire, &body))
						require.Equal(t, "usage-test", body.ID)
						require.Equal(t, "fixture", body.Model)
						// Exact JSON equality checks both values and missing fields.
						require.JSONEq(t, tc.want, string(body.Usage))
					})
				}
			}
			require.Equal(t, before, usage, "serialization must not mutate shared usage")
		})
	}
}

func TestMergeBifrostLLMUsageExplicitZero(t *testing.T) {
	zero := &BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}
	for _, tc := range []struct {
		name        string
		left, right *BifrostLLMUsage
		reported    bool
	}{
		{"both reported", zero, zero, true},
		{"unknown earlier turn", &BifrostLLMUsage{TotalTokens: 12}, zero, false},
		{"unknown later turn", zero, &BifrostLLMUsage{TotalTokens: 12}, false},
		{"absent earlier turn", nil, zero, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := MergeBifrostLLMUsage(tc.left, tc.right).DeepCopy()
			wire, err := MarshalSorted((&BifrostChatResponse{Usage: usage}).WithPreservedUsage())
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Usage map[string]json.RawMessage `json:"usage"`
			}
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"prompt_tokens", "completion_tokens"} {
				if _, exists := body.Usage[field]; exists != tc.reported {
					t.Errorf("%s presence wrong: %s", field, wire)
				}
			}
		})
	}
}

// A cancelled turn's estimated usage is merged with the turns that finished before it.
// Dropping the marker there hides the estimate from logging, which then keeps the
// partial usage and cost it captured before the cancel.
func TestMergeBifrostLLMUsageKeepsEstimation(t *testing.T) {
	exact := &BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	estimated := func(prompt, completion bool, tokenizer string) *BifrostLLMUsage {
		return &BifrostLLMUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10,
			Estimation: &TokenUsageEstimation{Prompt: prompt, Completion: completion, Tokenizer: tokenizer}}
	}
	for _, tc := range []struct {
		name        string
		left, right *BifrostLLMUsage
		want        *TokenUsageEstimation
	}{
		{"neither estimated", exact, exact, nil},
		{"estimated later turn", exact, estimated(false, true, "o200k_base"), &TokenUsageEstimation{Completion: true, Tokenizer: "o200k_base"}},
		{"estimated earlier turn", estimated(true, false, "o200k_base"), exact, &TokenUsageEstimation{Prompt: true, Tokenizer: "o200k_base"}},
		{"same tokenizer", estimated(true, false, "anthropic"), estimated(false, true, "anthropic"), &TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "anthropic"}},
		{"different tokenizers", estimated(false, true, "anthropic"), estimated(false, true, "o200k_base"), &TokenUsageEstimation{Completion: true, Tokenizer: "mixed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := MergeBifrostLLMUsage(tc.left, tc.right)
			require.Equal(t, tc.want, merged.Estimation)
			if tc.want != nil {
				require.NotSame(t, tc.left.Estimation, merged.Estimation, "merged usage must not alias an input marker")
				require.NotSame(t, tc.right.Estimation, merged.Estimation, "merged usage must not alias an input marker")
			}
		})
	}
}

// The estimation marker travels with usage through every hop a cancelled stream's bill
// takes: the copy logging stores, the Responses shape, and the wire.
func TestUsageEstimationSurvivesCopyConversionAndWire(t *testing.T) {
	marker := TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "anthropic"}
	usage := &BifrostLLMUsage{PromptTokens: 12, CompletionTokens: 3, TotalTokens: 15, Estimation: new(marker)}

	copied := usage.DeepCopy()
	require.Equal(t, &marker, copied.Estimation)
	require.NotSame(t, usage.Estimation, copied.Estimation, "DeepCopy must clone the marker")
	copied.Estimation.Tokenizer = "edited"
	require.Equal(t, "anthropic", usage.Estimation.Tokenizer, "editing the copy must not reach the original")

	responses := usage.ToResponsesResponseUsage()
	require.Equal(t, &marker, responses.Estimation, "chat to Responses usage")
	require.Equal(t, &marker, responses.ToBifrostLLMUsage().Estimation, "Responses to chat usage")

	for name, v := range map[string]any{"chat": usage, "responses": responses} {
		wire, err := MarshalSorted(v)
		require.NoError(t, err)
		var decoded struct {
			Estimation *TokenUsageEstimation `json:"estimation"`
		}
		require.NoError(t, json.Unmarshal(wire, &decoded), name)
		require.Equal(t, &marker, decoded.Estimation, "%s wire: %s", name, wire)
	}

	// Provider-reported usage carries no marker on the wire.
	for name, v := range map[string]any{"chat": &BifrostLLMUsage{PromptTokens: 12, TotalTokens: 12}, "responses": &ResponsesResponseUsage{InputTokens: 12, TotalTokens: 12}} {
		wire, err := MarshalSorted(v)
		require.NoError(t, err)
		require.NotContains(t, string(wire), "estimation", name)
	}
}

func TestMergeBifrostLLMUsage(t *testing.T) {
	base := &BifrostLLMUsage{
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		PromptTokensDetails: &ChatPromptTokensDetails{
			TextTokens:        3,
			AudioTokens:       2,
			ImageTokens:       1,
			CachedReadTokens:  4,
			CachedWriteTokens: 6,
			CachedWriteTokenDetails: &ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 2,
				CachedWriteTokens1h: 4,
			},
		},
		CompletionTokensDetails: &ChatCompletionTokensDetails{
			TextTokens:               1,
			AcceptedPredictionTokens: 2,
			AudioTokens:              3,
			CitationTokens:           new(4),
			NumSearchQueries:         new(5),
			ReasoningTokens:          6,
			ImageTokens:              new(7),
			RejectedPredictionTokens: 8,
		},
		ToolUsage: &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 2}},
		Cost: &BifrostCost{
			InputCost:             1,
			InputCostDetails:      &InputCostDetails{TextCost: 1},
			OutputCost:            2,
			OutputCostDetails:     &OutputCostDetails{TextCost: 2},
			AdditionalCost:        3,
			AdditionalCostDetails: &AdditionalCostDetails{GuardrailCost: 3},
			TotalCost:             6,
		},
	}
	add := &BifrostLLMUsage{
		PromptTokens:     20,
		CompletionTokens: 7,
		TotalTokens:      27,
		PromptTokensDetails: &ChatPromptTokensDetails{
			TextTokens:        5,
			AudioTokens:       4,
			ImageTokens:       3,
			CachedReadTokens:  2,
			CachedWriteTokens: 1,
			CachedWriteTokenDetails: &ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 8,
				CachedWriteTokens1h: 9,
			},
		},
		CompletionTokensDetails: &ChatCompletionTokensDetails{
			TextTokens:               8,
			AcceptedPredictionTokens: 9,
			AudioTokens:              10,
			CitationTokens:           new(11),
			NumSearchQueries:         new(12),
			ReasoningTokens:          13,
			ImageTokens:              new(14),
			RejectedPredictionTokens: 15,
		},
		ToolUsage: &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 3}},
		Cost: &BifrostCost{
			InputCost:             10,
			InputCostDetails:      &InputCostDetails{TextCost: 10},
			OutputCost:            20,
			OutputCostDetails:     &OutputCostDetails{TextCost: 20},
			AdditionalCost:        30,
			AdditionalCostDetails: &AdditionalCostDetails{GuardrailCost: 30},
			TotalCost:             60,
		},
	}

	merged := MergeBifrostLLMUsage(base, add)
	if merged.PromptTokens != 30 || merged.CompletionTokens != 12 || merged.TotalTokens != 42 {
		t.Fatalf("unexpected token totals: %+v", merged)
	}
	if got := merged.ToolUsage.WebSearch.NumRequests; got != 5 {
		t.Fatalf("tool_usage web search = %d, want 5", got)
	}
	if merged.ToolUsage == base.ToolUsage || merged.ToolUsage == add.ToolUsage {
		t.Fatal("merged tool_usage aliases an input")
	}
	if merged.PromptTokensDetails.TextTokens != 8 ||
		merged.PromptTokensDetails.AudioTokens != 6 ||
		merged.PromptTokensDetails.ImageTokens != 4 ||
		merged.PromptTokensDetails.CachedReadTokens != 6 ||
		merged.PromptTokensDetails.CachedWriteTokens != 7 {
		t.Fatalf("unexpected prompt details: %+v", merged.PromptTokensDetails)
	}
	if merged.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m != 10 ||
		merged.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h != 13 {
		t.Fatalf("unexpected cache write details: %+v", merged.PromptTokensDetails.CachedWriteTokenDetails)
	}
	if merged.CompletionTokensDetails.TextTokens != 9 ||
		merged.CompletionTokensDetails.AcceptedPredictionTokens != 11 ||
		merged.CompletionTokensDetails.AudioTokens != 13 ||
		*merged.CompletionTokensDetails.CitationTokens != 15 ||
		*merged.CompletionTokensDetails.NumSearchQueries != 17 ||
		merged.CompletionTokensDetails.ReasoningTokens != 19 ||
		*merged.CompletionTokensDetails.ImageTokens != 21 ||
		merged.CompletionTokensDetails.RejectedPredictionTokens != 23 {
		t.Fatalf("unexpected completion details: %+v", merged.CompletionTokensDetails)
	}
	if merged.Cost.InputCost != 11 ||
		merged.Cost.OutputCost != 22 ||
		merged.Cost.AdditionalCost != 33 ||
		merged.Cost.TotalCost != 66 ||
		merged.Cost.InputCostDetails.TextCost != 11 ||
		merged.Cost.OutputCostDetails.TextCost != 22 ||
		merged.Cost.AdditionalCostDetails.GuardrailCost != 33 {
		t.Fatalf("unexpected cost: %+v", merged.Cost)
	}
}

func TestMergeBifrostLLMUsageNilInputs(t *testing.T) {
	usage := &BifrostLLMUsage{PromptTokens: 3, TotalTokens: 3}

	if got := MergeBifrostLLMUsage(nil, nil); got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
	if got := MergeBifrostLLMUsage(usage, nil); got != usage {
		t.Fatalf("expected base usage returned for nil add")
	}
	if got := MergeBifrostLLMUsage(nil, usage); got != usage {
		t.Fatalf("expected added usage returned for nil base")
	}
}

func TestToolUsageRoundTripsResponsesAndChatUsage(t *testing.T) {
	ru := &ResponsesResponseUsage{TotalTokens: 1, ToolUsage: &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 4}}}
	cu := ru.ToBifrostLLMUsage()
	if got := cu.ToolUsage.WebSearch.NumRequests; got != 4 {
		t.Fatalf("chat tool_usage = %d, want 4", got)
	}
	if got := cu.ToResponsesResponseUsage().ToolUsage.WebSearch.NumRequests; got != 4 {
		t.Fatalf("responses tool_usage = %d, want 4", got)
	}
	if cp := cu.DeepCopy(); cp.ToolUsage == cu.ToolUsage || cp.ToolUsage.WebSearch.NumRequests != 4 {
		t.Fatal("DeepCopy must own tool_usage")
	}
	var parsed ResponsesResponseUsage
	if err := Unmarshal([]byte(`{"total_tokens":1,"tool_usage":{"web_search":{"num_requests":1}}}`), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.ToolUsage.WebSearch.NumRequests != 1 {
		t.Fatal("tool_usage.web_search.num_requests not decoded")
	}
}

func TestToolUsageAddHandlesNilOperands(t *testing.T) {
	var none *ToolUsage
	if none.Add(nil) != nil {
		t.Fatal("nil + nil must stay nil")
	}
	one := &ToolUsage{WebSearch: &WebSearchToolUsage{NumRequests: 2}}
	for _, sum := range []*ToolUsage{none.Add(one), one.Add(nil)} {
		if sum == one || sum.WebSearch == one.WebSearch || sum.WebSearch.NumRequests != 2 {
			t.Fatalf("sum with nil must be an owned copy of the other side, got %+v", sum)
		}
	}
	if got := (&ToolUsage{}).Add(one).WebSearch.NumRequests; got != 2 {
		t.Fatalf("empty + one = %d, want 2", got)
	}
}

func TestMergeBifrostLLMUsageKeepsIterations(t *testing.T) {
	earlier := &BifrostLLMUsage{PromptTokens: 10, TotalTokens: 10, Iterations: []ResponsesResponseUsage{{Type: Ptr("advisor_message"), InputTokens: 100}}}
	billed := &BifrostLLMUsage{PromptTokens: 20, TotalTokens: 20, Iterations: []ResponsesResponseUsage{{Type: Ptr("advisor_message"), InputTokens: 200}}}

	merged := MergeBifrostLLMUsage(earlier, billed)
	if len(merged.Iterations) != 2 || merged.Iterations[0].InputTokens != 100 || merged.Iterations[1].InputTokens != 200 {
		t.Fatalf("merged Iterations = %+v, want both turns' passes in order", merged.Iterations)
	}
	merged.Iterations[0].InputTokens = 999
	if earlier.Iterations[0].InputTokens != 100 {
		t.Fatal("merged Iterations aliases the base usage")
	}
}

func TestPreserveTokenCountZerosResetsFlags(t *testing.T) {
	for _, counts := range [][2]int{{12, 0}, {0, 12}, {12, 12}} {
		usage := &BifrostLLMUsage{PromptTokens: counts[0], CompletionTokens: counts[1], PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}
		usage.PreserveTokenCountZeros([]byte(`{"total_tokens":12}`), "prompt_tokens", "completion_tokens")
		require.False(t, usage.PromptTokensExplicitZero)
		require.False(t, usage.CompletionTokensExplicitZero)
	}
}

// TestAsyncJobResponsePreservesZeroUsage pins that async poll JSON keeps explicit
// zeros while Result keeps its Go type, and other result types are unchanged.
func TestAsyncJobResponsePreservesZeroUsage(t *testing.T) {
	zero := &BifrostLLMUsage{PromptTokensExplicitZero: true, CompletionTokensExplicitZero: true}
	for name, tc := range map[string]struct {
		result any
		usage  string
	}{
		"chat zero":    {&BifrostChatResponse{ID: "c", Usage: zero}, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`},
		"text zero":    {&BifrostTextCompletionResponse{ID: "t", Usage: zero}, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`},
		"chat missing": {&BifrostChatResponse{ID: "m", Usage: &BifrostLLMUsage{TotalTokens: 12}}, `{"total_tokens":12}`},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &AsyncJobResponse{ID: "job", Status: AsyncJobStatusCompleted, Result: tc.result}
			wire, err := MarshalSorted(resp)
			require.NoError(t, err)
			var poll struct {
				Result struct{ Usage json.RawMessage }
			}
			require.NoError(t, json.Unmarshal(wire, &poll))
			require.JSONEq(t, tc.usage, string(poll.Result.Usage))
			require.Same(t, tc.result, resp.Result, "marshal must not replace Result")
		})
	}
	t.Run("other result and no result unchanged", func(t *testing.T) {
		type plain AsyncJobResponse
		for _, resp := range []AsyncJobResponse{
			{ID: "e", Status: AsyncJobStatusCompleted, Result: &BifrostEmbeddingResponse{Model: "m"}},
			{ID: "p", Status: AsyncJobStatusPending},
		} {
			want, err := MarshalSorted(plain(resp))
			require.NoError(t, err)
			got, err := MarshalSorted(resp)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		}
	})
}

// TestPreserveTokenCountZerosLookupShapes pins the single parent lookup and its
// fallback: nested parents, non-object parents and paths without a shared parent.
func TestPreserveTokenCountZerosLookupShapes(t *testing.T) {
	for _, tc := range []struct {
		name, data, prompt, completion string
		usage                          BifrostLLMUsage
		wantPrompt, wantCompletion     bool
	}{
		{"nested parent", `{"response":{"usage":{"input_tokens":0,"output_tokens":0}}}`, "response.usage.input_tokens", "response.usage.output_tokens", BifrostLLMUsage{}, true, true},
		{"one zero one nonzero", `{"usage":{"prompt_tokens":4,"completion_tokens":0}}`, "usage.prompt_tokens", "usage.completion_tokens", BifrostLLMUsage{PromptTokens: 4}, false, true},
		{"null and missing", `{"usage":{"prompt_tokens":null}}`, "usage.prompt_tokens", "usage.completion_tokens", BifrostLLMUsage{}, false, false},
		{"string zero", `{"usage":{"prompt_tokens":"0","completion_tokens":0}}`, "usage.prompt_tokens", "usage.completion_tokens", BifrostLLMUsage{}, false, true},
		{"parent not object", `{"usage":[0,0]}`, "usage.prompt_tokens", "usage.completion_tokens", BifrostLLMUsage{}, false, false},
		{"parent missing", `{"other":{"prompt_tokens":0}}`, "usage.prompt_tokens", "usage.completion_tokens", BifrostLLMUsage{}, false, false},
		{"different parents", `{"a":{"prompt_tokens":0},"b":{"completion_tokens":0}}`, "a.prompt_tokens", "b.completion_tokens", BifrostLLMUsage{}, true, true},
		{"top level", `{"prompt_tokens":0,"completion_tokens":1}`, "prompt_tokens", "completion_tokens", BifrostLLMUsage{CompletionTokens: 1}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := tc.usage
			usage.PreserveTokenCountZeros([]byte(tc.data), tc.prompt, tc.completion)
			require.Equal(t, tc.wantPrompt, usage.PromptTokensExplicitZero, "prompt")
			require.Equal(t, tc.wantCompletion, usage.CompletionTokensExplicitZero, "completion")
		})
	}
}

// BenchmarkPreserveTokenCountZeros measures the presence lookup alone, with the
// usage object after a small and a 64 KiB message body.
func BenchmarkPreserveTokenCountZeros(b *testing.B) {
	for _, size := range []int{64, 64 << 10} {
		content := strings.Repeat("x", size)
		for _, tc := range []struct {
			name  string
			usage string
			base  BifrostLLMUsage
		}{
			{"zero", `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, BifrostLLMUsage{}},
			{"missing", `{"total_tokens":12}`, BifrostLLMUsage{TotalTokens: 12}},
			{"nonzero", `{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`, BifrostLLMUsage{PromptTokens: 3, CompletionTokens: 2}},
		} {
			data := []byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"` + content + `"}}],"usage":` + tc.usage + `}`)
			b.Run(fmt.Sprintf("%s/%dB", tc.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					usage := tc.base
					usage.PreserveTokenCountZeros(data, "usage.prompt_tokens", "usage.completion_tokens")
				}
			})
		}
	}
}

func TestBifrostLLMUsageAddTokenCounts(t *testing.T) {
	total := &BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}

	total.AddTokenCounts(nil)
	require.Equal(t, 110, total.TotalTokens, "nothing to add")
	require.Nil(t, total.PromptTokensDetails)

	total.AddTokenCounts(&BifrostLLMUsage{
		PromptTokens:            150,
		CompletionTokens:        60,
		TotalTokens:             210,
		PromptTokensDetails:     &ChatPromptTokensDetails{TextTokens: 100, AudioTokens: 50, CachedReadTokens: 7},
		CompletionTokensDetails: &ChatCompletionTokensDetails{AudioTokens: 40, ReasoningTokens: 20},
	})
	require.Equal(t, 250, total.PromptTokens)
	require.Equal(t, 70, total.CompletionTokens)
	require.Equal(t, 320, total.TotalTokens)
	require.Equal(t, ChatPromptTokensDetails{TextTokens: 100, AudioTokens: 50, CachedReadTokens: 7}, *total.PromptTokensDetails, "details the total did not have yet")
	require.Equal(t, 20, total.CompletionTokensDetails.ReasoningTokens)

	total.AddTokenCounts(&BifrostLLMUsage{PromptTokensDetails: &ChatPromptTokensDetails{AudioTokens: 5}})
	require.Equal(t, 55, total.PromptTokensDetails.AudioTokens, "details it already had")
	require.Equal(t, 250, total.PromptTokens)
}

func TestReportedZeroTokenDetails(t *testing.T) {
	checkUsage := func(t *testing.T, want string, wire []byte, err error) {
		t.Helper()
		require.NoError(t, err)
		var body struct {
			Usage    json.RawMessage
			Response *struct{ Usage json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(wire, &body))
		if body.Response != nil {
			body.Usage = body.Response.Usage
		}
		require.JSONEq(t, want, string(body.Usage))
	}

	t.Run("chat", func(t *testing.T) {
		const input = `{"usage":{
			"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,
			"prompt_tokens_details":{"text_tokens":5,"audio_tokens":0,"video_tokens":0,"image_tokens":null,
				"cached_read_tokens":0,"cached_write_tokens":0,"custom_speech_audio_tokens":0},
			"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"video_tokens":2,
				"image_tokens":0,"accepted_prediction_tokens":null,"rejected_prediction_tokens":0}
		}}`
		const want = `{
			"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,
			"prompt_tokens_details":{"text_tokens":5,"audio_tokens":0,"video_tokens":0,
				"cached_read_tokens":0,"cached_write_tokens":0,"cached_tokens":0,"cache_write_tokens":0,
				"custom_speech_audio_tokens":0},
			"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"video_tokens":2,
				"image_tokens":0,"rejected_prediction_tokens":0}
		}`
		var unary BifrostChatResponse
		require.NoError(t, json.Unmarshal([]byte(input), &unary))
		wire, err := json.Marshal(&unary)
		checkUsage(t, want, wire, err)

		var streamed BifrostChatResponse
		require.NoError(t, Unmarshal([]byte(input), &streamed))
		wire, err = MarshalSorted(&BifrostStreamChunk{BifrostChatResponse: &streamed})
		checkUsage(t, want, wire, err)
	})

	t.Run("responses", func(t *testing.T) {
		const input = `{"usage":{
			"input_tokens":5,"output_tokens":2,"total_tokens":7,
			"input_tokens_details":{"text_tokens":5,"audio_tokens":0,"video_tokens":0,"image_tokens":null},
			"output_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"video_tokens":2,
				"image_tokens":0,"accepted_prediction_tokens":null,"rejected_prediction_tokens":0}
		}}`
		const want = `{
			"input_tokens":5,"output_tokens":2,"total_tokens":7,
			"input_tokens_details":{"text_tokens":5,"audio_tokens":0,"video_tokens":0,
				"cached_read_tokens":0,"cached_write_tokens":0,"cached_tokens":0,"cache_write_tokens":0},
			"output_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"video_tokens":2,
				"image_tokens":0,"rejected_prediction_tokens":0}
		}`
		var unary BifrostResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(input), &unary))
		wire, err := json.Marshal(&unary)
		checkUsage(t, want, wire, err)

		var streamed BifrostResponsesResponse
		require.NoError(t, Unmarshal([]byte(input), &streamed))
		wire, err = MarshalSorted(&BifrostStreamChunk{BifrostResponsesStreamResponse: &BifrostResponsesStreamResponse{
			Type: ResponsesStreamResponseTypeCompleted, Response: &streamed,
		}})
		checkUsage(t, want, wire, err)
	})
}

func TestReportedZeroTokenDetailsAcrossConversionsAndSums(t *testing.T) {
	var original BifrostLLMUsage
	require.NoError(t, Unmarshal([]byte(`{
		"completion_tokens_details":{"reasoning_tokens":0,"video_tokens":2},
		"prompt_tokens_details":{"audio_tokens":0,"video_tokens":0}
	}`), &original))
	converted := original.ToResponsesResponseUsage().ToBifrostLLMUsage().DeepCopy()
	require.Zero(t, converted.CompletionTokensDetails.ReasoningTokens)
	require.Zero(t, converted.PromptTokensDetails.AudioTokens)

	withKnownZero := MergeBifrostLLMUsage(&original, converted)
	wire, err := MarshalSorted(withKnownZero.CompletionTokensDetails)
	require.NoError(t, err)
	require.JSONEq(t, `{"reasoning_tokens":0,"video_tokens":4}`, string(wire))

	withUnknown := MergeBifrostLLMUsage(converted, &BifrostLLMUsage{TotalTokens: 10})
	wire, err = MarshalSorted(withUnknown.CompletionTokensDetails)
	require.NoError(t, err)
	require.JSONEq(t, `{"video_tokens":2}`, string(wire))
}

func BenchmarkChatTokenDetailsRoundTrip(b *testing.B) {
	for name, input := range map[string]string{
		"nonzero": `{"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20,"prompt_tokens_details":{"text_tokens":10,"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":3,"audio_tokens":2}}}`,
		"zero":    `{"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20,"prompt_tokens_details":{"audio_tokens":0,"video_tokens":0,"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"image_tokens":0}}}`,
	} {
		b.Run(name, func(b *testing.B) {
			data := []byte(input)
			b.ReportAllocs()
			for b.Loop() {
				var response BifrostChatResponse
				if err := Unmarshal(data, &response); err != nil {
					b.Fatal(err)
				}
				if _, err := MarshalSorted(&response); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
