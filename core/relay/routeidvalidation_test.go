package relay

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdateRefusesRepeatedRouteIDs checks an update sending one route ID twice is refused, as a
// create is, rather than having the repeat quietly replaced.
func TestUpdateRefusesRepeatedRouteIDs(t *testing.T) {
	m := NewManager(newMemRelayStore(), nil)
	cfg := bearerConfig("tavily", "https://api.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}}
	created, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	id := created.Routes[0].ID
	edit := bearerConfig("tavily", "https://api.example.com")
	edit.Routes = []schemas.RelayRouteConfig{{ID: id, Method: "POST", Path: "/search"}, {ID: id, Method: "POST", Path: "/extract"}}
	_, err = m.Update(context.Background(), "tavily", edit)
	assert.ErrorIs(t, err, ErrInvalidConfig)
}

// TestUpdateServesRoutesInStoredOrder checks an edit that reorders routes goes live in the order the
// store keeps (existing routes first, new ones after), since equal-rank routes break ties on it.
func TestUpdateServesRoutesInStoredOrder(t *testing.T) {
	m := NewManager(newMemRelayStore(), nil)
	cfg := bearerConfig("tavily", "https://api.example.com")
	cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}, {Method: "POST", Path: "/extract"}}
	created, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	search, extract := created.Routes[0].ID, created.Routes[1].ID
	edit := bearerConfig("tavily", "https://api.example.com")
	edit.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/crawl"}, {ID: extract, Method: "POST", Path: "/extract"}, {ID: search, Method: "POST", Path: "/search"}}
	updated, err := m.Update(context.Background(), "tavily", edit)
	require.NoError(t, err)
	paths := make([]string, len(updated.Routes))
	for i, route := range updated.Routes {
		paths[i] = route.Path
	}
	assert.Equal(t, []string{"/search", "/extract", "/crawl"}, paths)
}
