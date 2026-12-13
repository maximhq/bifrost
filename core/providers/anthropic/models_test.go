package anthropic

import (
	"encoding/json"
	"fmt"
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestToAnthropicListModelsResponseContextLengthFallback checks that a positive context
// length fills an unset input limit.
func TestToAnthropicListModelsResponseContextLengthFallback(t *testing.T) {
	ctxLen, maxIn, zero := 131072, 200000, 0
	resp := ToAnthropicListModelsResponse(&schemas.BifrostListModelsResponse{
		Data: []schemas.Model{
			{ID: "anthropic/only-context", ContextLength: &ctxLen},
			{ID: "anthropic/both", ContextLength: &ctxLen, MaxInputTokens: &maxIn},
			{ID: "anthropic/neither"},
			{ID: "anthropic/zero-context", ContextLength: &zero},
			{ID: "anthropic/dup"},
			{ID: "mistral/dup", ContextLength: &ctxLen},
		},
	})
	if got := resp.Data[4].MaxInputTokens; got == nil || *got != ctxLen {
		t.Fatalf("duplicate row must fill a missing limit: want %d, got %v", ctxLen, got)
	}
	if got := resp.Data[0].MaxInputTokens; got == nil || *got != ctxLen {
		t.Fatalf("context_length only: want %d, got %v", ctxLen, got)
	}
	if got := resp.Data[1].MaxInputTokens; got == nil || *got != maxIn {
		t.Fatalf("max_input_tokens must win over context_length: want %d, got %v", maxIn, got)
	}
	if resp.Data[2].MaxInputTokens != nil {
		t.Fatalf("no figure must stay unset, got %v", *resp.Data[2].MaxInputTokens)
	}
	if got := resp.Data[3].MaxInputTokens; got != nil {
		t.Fatalf("zero context length must stay unset, got %d", *got)
	}
}

func TestToAnthropicListModelsResponse_NamesAndDescriptions(t *testing.T) {
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		// Backfilled alias with a generated name; the catalog name wins.
		{ID: "bedrock/claude-fable-5-1", Name: schemas.Ptr("Claude Fable 5 1"), NormalizedName: schemas.Ptr("Claude Fable 5.1")},
		// Same id from another provider with a real name and a catalog description.
		{ID: "anthropic/claude-fable-5-1", Name: schemas.Ptr("Claude Fable 5.1 (Preview)"), AdditionalAttributes: map[string]string{"description": "Fast and cheap"}},
		// Catalog display_name and description override the provider.
		{ID: "anthropic/claude-opus-5-5", Name: schemas.Ptr("Claude Opus 5.5"), Description: schemas.Ptr("upstream"), AdditionalAttributes: map[string]string{"display_name": "Opus 5.5", "description": " Best for hard tasks "}},
		// Nothing to improve on: keep the raw id as the name, no description.
		{ID: "azure/claude-haiku-4-5-2", Name: schemas.Ptr("")},
		// Provider description is used when the catalog has none.
		{ID: "anthropic/claude-sonnet-5", Name: schemas.Ptr("Claude Sonnet 5"), Description: schemas.Ptr("Balanced")},
		// A later duplicate's catalog description replaces an earlier provider description.
		{ID: "anthropic/claude-haiku-5", Name: schemas.Ptr("Claude Haiku 5"), Description: schemas.Ptr("upstream")},
		{ID: "bedrock/claude-haiku-5", AdditionalAttributes: map[string]string{"description": "Catalog wins"}},
	}}

	got := ToAnthropicListModelsResponse(resp)

	want := []struct{ id, name, desc string }{
		{"claude-fable-5-1", "Claude Fable 5.1 (Preview)", "Fast and cheap"},
		{"claude-opus-5-5", "Opus 5.5", "Best for hard tasks"},
		{"claude-haiku-4-5-2", "", ""},
		{"claude-sonnet-5", "Claude Sonnet 5", "Balanced"},
		{"claude-haiku-5", "Claude Haiku 5", "Catalog wins"},
	}
	if len(got.Data) != len(want) {
		t.Fatalf("got %d models, want %d: %+v", len(got.Data), len(want), got.Data)
	}
	for i, w := range want {
		m := got.Data[i]
		if m.ID != w.id || m.DisplayName != w.name || m.Description != w.desc {
			t.Errorf("model %d = {%q %q %q}, want {%q %q %q}", i, m.ID, m.DisplayName, m.Description, w.id, w.name, w.desc)
		}
	}
}

func TestToAnthropicListModelsResponse_DescriptionOmittedWhenEmpty(t *testing.T) {
	got := ToAnthropicListModelsResponse(&schemas.BifrostListModelsResponse{Data: []schemas.Model{{ID: "anthropic/claude-sonnet-5"}}})
	raw, err := json.Marshal(got.Data[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["description"]; ok {
		t.Errorf("description should be omitted when empty: %s", raw)
	}
}

func TestAnthropicModelDescription_ReachesBifrostModel(t *testing.T) {
	upstream := &AnthropicListModelsResponse{Data: []AnthropicModel{
		{ID: "claude-sonnet-5", DisplayName: "Claude Sonnet 5", Description: " Balanced "},
		{ID: "claude-haiku-5", DisplayName: "Claude Haiku 5", Description: "  "},
	}}
	got := upstream.ToBifrostListModelsResponse(schemas.Anthropic, nil, nil, nil, true)
	descs := map[string]*string{}
	for _, m := range got.Data {
		descs[m.ID] = m.Description
	}
	if d := descs["anthropic/claude-sonnet-5"]; d == nil || *d != "Balanced" {
		t.Errorf("sonnet description = %v, want Balanced", d)
	}
	if d, ok := descs["anthropic/claude-haiku-5"]; !ok || d != nil {
		t.Errorf("haiku description = %v (listed %v), want nil", d, ok)
	}

	// Round trip back to the Anthropic shape keeps the upstream description.
	back := ToAnthropicListModelsResponse(got)
	if back.Data[0].Description != "Balanced" {
		t.Errorf("round trip description = %q, want Balanced", back.Data[0].Description)
	}

	retrieved := (&AnthropicModel{ID: "claude-sonnet-5", Description: "Balanced"}).ToBifrostModelRetrieveResponse(schemas.Anthropic)
	if retrieved.Description == nil || *retrieved.Description != "Balanced" {
		t.Errorf("retrieve description = %v, want Balanced", retrieved.Description)
	}
}

func TestNameGeneratedFromID(t *testing.T) {
	ids := []string{"claude-fable-5-1", "claude_3_opus", "anthropic.claude-opus-5-5", "-claude--haiku-", "claude-opus-4-5-20251101", "gpt-4o", "x"}
	for _, id := range ids {
		if gen := providerUtils.ToDisplayName(id); !nameGeneratedFromID(gen, id) {
			t.Errorf("nameGeneratedFromID(%q, %q) = false, want true", gen, id)
		}
	}
	for _, tc := range []struct{ name, id string }{
		{"Claude Fable 5.1", "claude-fable-5-1"},
		{"Claude Fable 5", "claude-fable-5-1"},
		{"Claude Fable 5 1 Preview", "claude-fable-5-1"},
		{"", "claude-fable-5-1"},
		{"Opus 5.5", "claude-opus-5-5"},
	} {
		if nameGeneratedFromID(tc.name, tc.id) {
			t.Errorf("nameGeneratedFromID(%q, %q) = true, want false", tc.name, tc.id)
		}
	}
}

// benchListModels mimics a multi-provider listing: three providers serving the same ids, with a mix of generated, real and catalog names.
func benchListModels(n int) *schemas.BifrostListModelsResponse {
	providers := []string{"anthropic", "bedrock", "vertex"}
	data := make([]schemas.Model, 0, n)
	for i := 0; len(data) < n; i++ {
		id := fmt.Sprintf("claude-model-%d-%d", i/10, i%10)
		for _, p := range providers {
			m := schemas.Model{ID: p + "/" + id, Created: schemas.Ptr(int64(1700000000))}
			switch i % 3 {
			case 0:
				m.Name = schemas.Ptr(fmt.Sprintf("Claude Model %d %d", i/10, i%10))
				m.NormalizedName = schemas.Ptr(fmt.Sprintf("Claude Model %d.%d", i/10, i%10))
			case 1:
				m.Name = schemas.Ptr(fmt.Sprintf("Claude Model %d.%d", i/10, i%10))
				m.Description = schemas.Ptr("Provider description")
			default:
				m.Name = schemas.Ptr("")
				m.AdditionalAttributes = map[string]string{"display_name": "Custom", "description": "Catalog description"}
			}
			data = append(data, m)
		}
	}
	return &schemas.BifrostListModelsResponse{Data: data}
}

func BenchmarkToAnthropicListModelsResponse(b *testing.B) {
	for _, n := range []int{300, 3000} {
		resp := benchListModels(n)
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = ToAnthropicListModelsResponse(resp)
			}
		})
	}
}
