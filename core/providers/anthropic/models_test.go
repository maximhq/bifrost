package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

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
	}}

	got := ToAnthropicListModelsResponse(resp)

	want := []struct{ id, name, desc string }{
		{"claude-fable-5-1", "Claude Fable 5.1 (Preview)", "Fast and cheap"},
		{"claude-opus-5-5", "Opus 5.5", "Best for hard tasks"},
		{"claude-haiku-4-5-2", "", ""},
		{"claude-sonnet-5", "Claude Sonnet 5", "Balanced"},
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
