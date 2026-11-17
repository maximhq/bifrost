package handlers

import (
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// countRegisteredRoute reports how many times a method/path pair appears in the router inventory.
func countRegisteredRoute(r *router.Router, method, path string) int {
	count := 0
	for _, registeredPath := range r.List()[method] {
		if registeredPath == path {
			count++
		}
	}
	return count
}

// TestGovernanceRouteOverridesRegisterExtensions verifies an edition's extension routes are added once
// beside the shared entity routes, without duplicating them.
func TestGovernanceRouteOverridesRegisterExtensions(t *testing.T) {
	r := router.New()
	h := &GovernanceHandler{}
	overrideCalls := 0

	h.RegisterRoutesWithOverrides(r, GovernanceRouteOverrides{
		Extensions: func(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
			overrideCalls++
			r.GET("/api/governance/entities/{entity_type}/{entity_id}/members", func(*fasthttp.RequestCtx) {})
		},
	})

	if overrideCalls != 1 {
		t.Fatalf("override registrar calls = %d, want 1", overrideCalls)
	}
	if got := countRegisteredRoute(r, fasthttp.MethodGet, "/api/governance/entities/{entity_type}"); got != 1 {
		t.Fatalf("GET collection registrations = %d, want 1", got)
	}
	if got := countRegisteredRoute(r, fasthttp.MethodPut, "/api/governance/entities/{entity_type}/{entity_id}"); got != 1 {
		t.Fatalf("PUT item registrations = %d, want 1", got)
	}
	if got := countRegisteredRoute(r, fasthttp.MethodGet, "/api/governance/entities/{entity_type}/{entity_id}/members"); got != 1 {
		t.Fatalf("GET members registrations = %d, want 1", got)
	}
}

// TestGovernanceRouteOverridesDefaultToOSS verifies OSS serves every record through the entity routes
// and no longer registers the retired team and customer routes.
func TestGovernanceRouteOverridesDefaultToOSS(t *testing.T) {
	r := router.New()
	h := &GovernanceHandler{}
	h.RegisterRoutesWithOverrides(r, GovernanceRouteOverrides{})

	for _, route := range []struct {
		method string
		path   string
	}{
		{method: fasthttp.MethodGet, path: "/api/governance/entities/{entity_type}"},
		{method: fasthttp.MethodPost, path: "/api/governance/entities/{entity_type}"},
		{method: fasthttp.MethodGet, path: "/api/governance/entities/{entity_type}/{entity_id}"},
		{method: fasthttp.MethodPut, path: "/api/governance/entities/{entity_type}/{entity_id}"},
		{method: fasthttp.MethodDelete, path: "/api/governance/entities/{entity_type}/{entity_id}"},
		{method: fasthttp.MethodPut, path: "/api/governance/entities/{entity_type}/{entity_id}/links"},
	} {
		if got := countRegisteredRoute(r, route.method, route.path); got != 1 {
			t.Fatalf("%s %s registrations = %d, want 1", route.method, route.path, got)
		}
	}
	for _, path := range []string{"/api/governance/teams", "/api/governance/customers"} {
		if got := countRegisteredRoute(r, fasthttp.MethodGet, path); got != 0 {
			t.Fatalf("retired route %s registrations = %d, want 0", path, got)
		}
	}
}
