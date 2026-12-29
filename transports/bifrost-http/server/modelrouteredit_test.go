package server

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestAHashKeptBesideARoutersSettingsIsNoEditToServe checks what a reload of a router's targets or routing
// takes for an edit it has to serve whole, which restarts the router's classifier: a changed setting does,
// and targets, routing, the row's times and the hashes a save keeps beside the settings do not.
func TestAHashKeptBesideARoutersSettingsIsNoEditToServe(t *testing.T) {
	_, plugin := modelRouterServer(t)
	for name, tc := range map[string]struct {
		change func(r *configstore.ModelRouter)
		served bool
	}{
		"nothing":                   {change: func(*configstore.ModelRouter) {}},
		"its targets":               {change: func(r *configstore.ModelRouter) { r.Targets[0].Model = schemas.Ptr("gpt-4o-mini") }},
		"its routing":               {change: func(r *configstore.ModelRouter) { r.Routing.Enabled = true }},
		"its hash":                  {change: func(r *configstore.ModelRouter) { r.ConfigHash = "later" }},
		"the hash of its keywords":  {change: func(r *configstore.ModelRouter) { r.ConfigHashes.SimpleKeywords = "later" }},
		"its embedding fingerprint": {change: func(r *configstore.ModelRouter) { r.EmbeddingFingerprint = "later" }},
		"its times":                 {change: func(r *configstore.ModelRouter) { r.CreatedAt, r.UpdatedAt = time.Now(), time.Now() }},
		"a setting":                 {change: func(r *configstore.ModelRouter) { r.Name = "Later" }, served: true},
	} {
		t.Run(name, func(t *testing.T) {
			saved := func() *configstore.ModelRouter {
				return &configstore.ModelRouter{ID: "eu", Name: "EU", Mode: tables.ModelRouterModeConditional, Routing: &configstore.ModelRouterRouting{Scope: "global"},
					Targets: []tables.TableModelRouterTarget{{Provider: schemas.Ptr("azure"), Model: schemas.Ptr("gpt-4o"), Weight: 1}}}
			}
			after := saved()
			tc.change(after)
			served, err := serveMissedModelRouterEdit(plugin, saved(), after)
			require.NoError(t, err)
			require.Equal(t, tc.served, served)
		})
	}
}
