package handlers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/fasthttp/router"
	"github.com/stretchr/testify/require"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// mockRoutingManager is a RoutingManager for handler tests: it accepts every analyzer config, and
// tests embed it and override the methods they exercise.
type mockRoutingManager struct {
	RoutingManager
}

// ValidateComplexityAnalyzerConfig accepts every config.
func (m *mockRoutingManager) ValidateComplexityAnalyzerConfig(_ context.Context, _ *complexity.AnalyzerConfig) error {
	return nil
}

// TestRoutingRuleAndComplexityRouterPathsAreNotServed pins that the routing handler registers no
// route for the paths of routing rules or of the Complexity Router's settings and status, on the
// /api/routing path or the /api/governance path, so a router holding only the routing routes
// answers 404 for each method on them. On the gateway the dashboard's catch-all serves GET, so
// there a GET answers 404 and any other method 405.
func TestRoutingRuleAndComplexityRouterPathsAreNotServed(t *testing.T) {
	r := router.New()
	(&RoutingHandler{}).RegisterRoutes(r)

	unserved := []struct {
		methods          []string
		current, earlier string
	}{
		{[]string{fasthttp.MethodGet, fasthttp.MethodPost}, "/api/routing/rules", "/api/governance/routing-rules"},
		{[]string{fasthttp.MethodGet, fasthttp.MethodPut, fasthttp.MethodDelete}, "/api/routing/rules/rule-1", "/api/governance/routing-rules/rule-1"},
		{[]string{fasthttp.MethodGet, fasthttp.MethodPut}, "/api/routing/complexity-analyzer-config", "/api/governance/complexity-analyzer-config"},
		{[]string{fasthttp.MethodPost}, "/api/routing/complexity-analyzer-config/reset", "/api/governance/complexity-analyzer-config/reset"},
		{[]string{fasthttp.MethodGet}, "/api/routing/complexity-analyzer-status", ""},
		{[]string{fasthttp.MethodPost}, "/api/routing/complexity-analyzer-status/retry", ""},
	}
	for _, paths := range unserved {
		for _, method := range paths.methods {
			for _, path := range []string{paths.current, paths.earlier} {
				if path == "" {
					continue
				}
				t.Run(method+" "+path, func(t *testing.T) {
					ctx := &fasthttp.RequestCtx{}
					ctx.Request.Header.SetMethod(method)
					ctx.Request.SetRequestURI(path)
					ctx.Request.SetBody([]byte(`{"name":"anything"}`))
					r.Handler(ctx)
					require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
				})
			}
		}
	}
}

// scopeRefusingStore is the real store with router writes that refuse the user scope "hidden-user"
// with ErrNotFound and save nothing, the way a store that holds users refuses one the caller cannot
// see. A routing save on the router "vanishing" deletes it first and answers ErrNotFound, as a save
// landing after a concurrent delete does. A routing save on the router "unreadable" answers
// ErrNotFound and fails every later read of that router with a database error.
type scopeRefusingStore struct {
	configstore.ConfigStore
	// unreadable is set once a routing save on the router "unreadable" was refused.
	unreadable *atomic.Bool
}

// refusedScope returns the error a scopeRefusingStore answers for a write to scope, or nil when it
// saves the write.
func refusedScope(scope string, scopeID *string) error {
	if scope == "user" && scopeID != nil && *scopeID == "hidden-user" {
		return fmt.Errorf("user %s: %w", *scopeID, configstore.ErrNotFound)
	}
	return nil
}

// CreateModelRouter refuses a router routed to the hidden user and saves any other.
func (s scopeRefusingStore) CreateModelRouter(ctx context.Context, modelRouter *configstore.ModelRouter, tx ...*gorm.DB) error {
	if modelRouter.Routing != nil {
		if err := refusedScope(modelRouter.Routing.Scope, modelRouter.Routing.ScopeID); err != nil {
			return err
		}
	}
	return s.ConfigStore.CreateModelRouter(ctx, modelRouter, tx...)
}

// GetModelRouter fails with a database error for the router "unreadable" once its routing save was
// refused, and reads any other router from the store.
func (s scopeRefusingStore) GetModelRouter(ctx context.Context, id string) (*configstore.ModelRouter, error) {
	if id == "unreadable" && s.unreadable.Load() {
		return nil, errors.New("database is locked")
	}
	return s.ConfigStore.GetModelRouter(ctx, id)
}

// SetModelRouterRouting refuses routing to the hidden user, deletes the router "vanishing" and
// answers ErrNotFound, refuses the router "unreadable" with ErrNotFound and makes it unreadable,
// and saves any other routing.
func (s scopeRefusingStore) SetModelRouterRouting(ctx context.Context, routerID string, routing configstore.ModelRouterRouting, tx ...*gorm.DB) error {
	if routerID == "unreadable" {
		s.unreadable.Store(true)
		return configstore.ErrNotFound
	}
	if routerID == "vanishing" {
		if err := s.ConfigStore.DeleteModelRouter(ctx, routerID); err != nil {
			return err
		}
		return configstore.ErrNotFound
	}
	if err := refusedScope(routing.Scope, routing.ScopeID); err != nil {
		return err
	}
	return s.ConfigStore.SetModelRouterRouting(ctx, routerID, routing, tx...)
}

// TestRoutingWritesAnswer400WhenTheStoreRefusesTheScope checks that a model router write the store
// refuses with ErrNotFound is answered 400 with the store's message, on create and on update, with
// nothing saved or reloaded; that a scope the store accepts is saved; that a routing save on a router
// deleted before it lands is still 404; that one whose router can no longer be read is 500, not 400;
// and that the store alone, which holds no users, accepts any user id.
func TestRoutingWritesAnswer400WhenTheStoreRefusesTheScope(t *testing.T) {
	SetLogger(&mockLogger{})
	base := setupPricingOverrideHandlerStore(t)
	store := scopeRefusingStore{ConfigStore: base, unreadable: &atomic.Bool{}}
	routers := &modelRouterManagerFake{}
	routerHandler := &RoutingHandler{configStore: store, manager: routers}
	userRouting := func(userID string) string {
		return `"routing":{"enabled":true,"scope":"user","scope_id":"` + userID + `"}`
	}

	status, body := call(t, routerHandler.createModelRouter, modelRouterBody("on-hidden-user", "On hidden user", userRouting("hidden-user")), nil)
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body))
	_, err := base.GetModelRouter(context.Background(), "on-hidden-user")
	require.ErrorIs(t, err, configstore.ErrNotFound, "a refused router create saves nothing")
	require.Empty(t, routers.reloadedRouters, "and reloads nothing")

	modelRouterOK(t, routerHandler.createModelRouter, modelRouterBody("on-visible-user", "On visible user", userRouting("visible-user")), nil)
	require.Equal(t, []string{"on-visible-user"}, routers.reloadedRouters)

	status, body = call(t, routerHandler.setModelRouterRouting, `{"scope_id":"hidden-user"}`, modelRouterPath("on-visible-user"))
	require.Equal(t, fasthttp.StatusBadRequest, status, "%v", body)
	require.Equal(t, "user hidden-user: not found", modelRouterErrorMessage(body))
	storedRouter, err := base.GetModelRouter(context.Background(), "on-visible-user")
	require.NoError(t, err)
	require.Equal(t, "visible-user", *storedRouter.Routing.ScopeID, "a refused routing update leaves the router on its user")
	require.Empty(t, routers.reloadedRouting, "and reloads nothing")

	modelRouterOK(t, routerHandler.createModelRouter, routerBody("vanishing", "Vanishing"), nil)
	status, body = call(t, routerHandler.setModelRouterRouting, `{"enabled":true}`, modelRouterPath("vanishing"))
	require.Equal(t, fasthttp.StatusNotFound, status, "a router deleted before its routing save is still not found: %v", body)

	modelRouterOK(t, routerHandler.createModelRouter, routerBody("unreadable", "Unreadable"), nil)
	status, body = call(t, routerHandler.setModelRouterRouting, `{"enabled":true}`, modelRouterPath("unreadable"))
	require.Equal(t, fasthttp.StatusInternalServerError, status, "a refused routing save whose router cannot be read again is a server failure: %v", body)
	require.Equal(t, "failed to get model router: database is locked", modelRouterErrorMessage(body))
	require.Empty(t, routers.reloadedRouting, "and reloads nothing")

	plainRouters := &RoutingHandler{configStore: base, manager: &modelRouterManagerFake{}}
	modelRouterOK(t, plainRouters.createModelRouter, modelRouterBody("plain-store", "Plain store", userRouting("hidden-user")), nil)
}

// A model router can be scoped to a record of any entity type, and is refused when that type or
// record does not exist.
func TestModelRouterScopedToEntityType(t *testing.T) {
	h, _, store := modelRouterHandler(t)
	ctx := context.Background()
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{Slug: "region", Name: "Region", Attachment: tables.EntityAttachmentEntities, ParsedMemberTypes: []string{tables.EntityTypeCustomer}}))
	require.NoError(t, store.CreateEntity(ctx, &tables.TableEntity{EntityType: "region", ID: "emea", Name: "EMEA"}))

	create := func(id, scope, scopeID string) (int, map[string]any) {
		return call(t, h.createModelRouter, modelRouterBody(id, id, fmt.Sprintf(`"routing":{"scope":%q,"scope_id":%q,"priority":0}`, scope, scopeID)), nil)
	}

	status, body := create("emea-router", "region", "emea")
	require.Equal(t, fasthttp.StatusOK, status, "%v", body)

	status, body = create("apac-router", "region", "apac")
	require.Equal(t, fasthttp.StatusBadRequest, status)
	require.Contains(t, fmt.Sprint(body), "region 'apac' not found")

	status, body = create("dept-router", "department", "eng")
	require.Equal(t, fasthttp.StatusBadRequest, status)
	require.Contains(t, fmt.Sprint(body), "entity type 'department' not found")

	status, body = create("bad-router", "Not A Slug", "x")
	require.Equal(t, fasthttp.StatusBadRequest, status)
	require.Contains(t, fmt.Sprint(body), "invalid scope")
}
