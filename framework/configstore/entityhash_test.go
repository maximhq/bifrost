package configstore

import (
	"testing"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// hashEntityConfig is a record declaring one of every field config.json can set on it.
func hashEntityConfig() EntityConfig {
	rateLimitID := "rl-1"
	return EntityConfig{
		Type:            "department",
		ID:              "dept-1",
		Name:            "Research",
		SourceID:        new("src-1"),
		Parents:         []EntityParentConfig{{Type: "division", ID: "div-1", Primary: true}, {Type: "division", ID: "div-2"}},
		Budgets:         []tables.TableBudget{{ID: "budget-1", MaxLimit: 10, ResetDuration: "1M"}},
		RateLimitID:     &rateLimitID,
		CalendarAligned: false,
	}
}

// TestGenerateEntityHashCoversEveryField checks that an edit to any field config.json can set on a
// record moves its hash, so boot syncs it, and that the order parents are listed in does not.
func TestGenerateEntityHashCoversEveryField(t *testing.T) {
	base, err := GenerateEntityHash(hashEntityConfig())
	require.NoError(t, err)
	edits := map[string]func(e *EntityConfig){
		"type":               func(e *EntityConfig) { e.Type = "team" },
		"id":                 func(e *EntityConfig) { e.ID = "dept-2" },
		"name":               func(e *EntityConfig) { e.Name = "Research and development" },
		"source_id":          func(e *EntityConfig) { e.SourceID = new("src-2") },
		"a parent":           func(e *EntityConfig) { e.Parents[1].ID = "div-3" },
		"the primary parent": func(e *EntityConfig) { e.Parents[0].Primary, e.Parents[1].Primary = false, true },
		"a budget's limit":   func(e *EntityConfig) { e.Budgets[0].MaxLimit = 20 },
		"a budget's owner":   func(e *EntityConfig) { e.Budgets[0].OwnerType, e.Budgets[0].OwnerID = new("department"), new("dept-1") },
		"rate_limit_id":      func(e *EntityConfig) { e.RateLimitID = new("rl-2") },
		"an inline rate limit": func(e *EntityConfig) {
			e.RateLimit = &tables.TableRateLimit{ID: "rl-inline", RequestMaxLimit: new(int64(5))}
		},
		"calendar_aligned":        func(e *EntityConfig) { e.CalendarAligned = true },
		"disable_content_logging": func(e *EntityConfig) { e.DisableContentLogging = new(true) },
		"profile":                 func(e *EntityConfig) { e.ParsedProfile = map[string]any{"region": "eu"} },
		"config":                  func(e *EntityConfig) { e.ParsedConfig = map[string]any{"tier": "gold"} },
		"claims":                  func(e *EntityConfig) { e.ParsedClaims = map[string]any{"dept": "r"} },
		"access_profile":          func(e *EntityConfig) { e.AccessProfile = "research" },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			e := hashEntityConfig()
			edit(&e)
			got, err := GenerateEntityHash(e)
			require.NoError(t, err)
			require.NotEqual(t, base, got, "an edit to %s is a change", name)
		})
	}
	t.Run("parent order", func(t *testing.T) {
		e := hashEntityConfig()
		e.Parents[0], e.Parents[1] = e.Parents[1], e.Parents[0]
		got, err := GenerateEntityHash(e)
		require.NoError(t, err)
		require.Equal(t, base, got, "listing the same parents in another order is no change")
	})
}

// TestGenerateEntityTypeHashCoversEveryField checks that an edit to any field config.json can set on
// an entity type moves its hash, and that the order member types are listed in does not.
func TestGenerateEntityTypeHashCoversEveryField(t *testing.T) {
	declared := func() EntityTypeConfig {
		return EntityTypeConfig{Slug: "division", Name: "Division", Icon: "building", Attachment: tables.EntityAttachmentEntities, MemberTypes: []string{"department", "team"}}
	}
	base, err := GenerateEntityTypeHash(declared())
	require.NoError(t, err)
	edits := map[string]func(t *EntityTypeConfig){
		"slug":          func(t *EntityTypeConfig) { t.Slug = "region" },
		"name":          func(t *EntityTypeConfig) { t.Name = "Region" },
		"icon":          func(t *EntityTypeConfig) { t.Icon = "globe" },
		"attachment":    func(t *EntityTypeConfig) { t.Attachment = tables.EntityAttachmentUsers },
		"member_types":  func(t *EntityTypeConfig) { t.MemberTypes = []string{"team"} },
		"display_order": func(t *EntityTypeConfig) { t.DisplayOrder = new(3) },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			d := declared()
			edit(&d)
			got, err := GenerateEntityTypeHash(d)
			require.NoError(t, err)
			require.NotEqual(t, base, got, "an edit to %s is a change", name)
		})
	}
	t.Run("member type order", func(t *testing.T) {
		d := declared()
		d.MemberTypes = []string{"team", "department"}
		got, err := GenerateEntityTypeHash(d)
		require.NoError(t, err)
		require.Equal(t, base, got, "listing the same member types in another order is no change")
	})
}
