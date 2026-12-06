package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	ossHandlers "github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/stretchr/testify/require"
	"github.com/twsl/bifrost/twsl/migrations"
	"github.com/twsl/bifrost/twsl/plugins/circuitbreaker"
	editionstore "github.com/twsl/bifrost/twsl/store"
	"github.com/twsl/bifrost/twsl/types"
	"github.com/valyala/fasthttp"
)

type fakeCircuitBreakerManager struct {
	configs []*types.CircuitBreakerConfig
	states  map[string]circuitbreaker.CircuitState
	err     error
}

func (m *fakeCircuitBreakerManager) ReloadPolicies(config *types.CircuitBreakerConfig) error {
	if m.err != nil {
		return m.err
	}
	m.configs = append(m.configs, config)
	return nil
}

func (m *fakeCircuitBreakerManager) State() map[string]circuitbreaker.CircuitState {
	if m.states == nil {
		return map[string]circuitbreaker.CircuitState{}
	}
	return m.states
}

func newCircuitBreakerTestHandler(t *testing.T) (*CircuitBreakerHandler, *fakeCircuitBreakerManager, configstore.ConfigStore) {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, migrations.NoopLogger())
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(context.Background()) })
	require.NoError(t, migrations.RegisterCircuitBreakerTable(ctx, store.DB(), migrations.NoopLogger()))
	manager := &fakeCircuitBreakerManager{}
	h, err := NewCircuitBreakerHandler(manager, store)
	require.NoError(t, err)
	return h, manager, store
}

func circuitBreakerCtx(body string, name string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.SetBodyString(body)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	if name != "" {
		ctx.SetUserValue("name", name)
	}
	return ctx
}

const testPolicyJSON = `{
	"name": "azure-spillover",
	"enabled": true,
	"primary_provider": "azure",
	"primary_model": "gpt-4o-ptu",
	"fallback_provider": "azure",
	"fallback_model": "gpt-4o-paygo",
	"condition": {"operator": "OR", "signals": [{"source": "response_header", "header_name": "X-Spill", "header_value": "true"}]},
	"default_cooldown": "30s"
}`

func TestCircuitBreakerPolicyCRUD(t *testing.T) {
	h, manager, store := newCircuitBreakerTestHandler(t)
	ctx := context.Background()

	create := circuitBreakerCtx(testPolicyJSON, "")
	h.createPolicy(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), string(create.Response.Body()))
	var created types.CircuitBreakerPolicy
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	require.Equal(t, "azure-spillover", created.Name)
	require.Equal(t, "OR", created.Condition.Operator)
	require.Equal(t, 30*1000*1000*1000, int(created.DefaultCooldown.Duration))
	require.Len(t, manager.configs, 1)

	list := circuitBreakerCtx("", "")
	h.listPolicies(list)
	require.Equal(t, fasthttp.StatusOK, list.Response.StatusCode())
	var listed struct {
		Policies []types.CircuitBreakerPolicy `json:"policies"`
		Count    int                          `json:"count"`
	}
	require.NoError(t, json.Unmarshal(list.Response.Body(), &listed))
	require.Equal(t, 1, listed.Count)

	updateBody := `{
		"name": "azure-spillover",
		"enabled": false,
		"primary_provider": "azure",
		"primary_model": "gpt-4o-ptu",
		"fallback_provider": "azure",
		"fallback_model": "gpt-4o-paygo",
		"condition": {"operator": "AND", "signals": [
			{"source": "response_header", "header_name": "X-Spill"},
			{"source": "response_header", "header_name": "X-Region", "header_contains": "east"}
		]},
		"default_cooldown": "5m"
	}`
	update := circuitBreakerCtx(updateBody, "azure-spillover")
	h.updatePolicy(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	stored, err := editionstore.Get(ctx, store)
	require.NoError(t, err)
	require.Len(t, stored.Policies, 1)
	require.False(t, stored.Policies[0].Enabled)
	require.Equal(t, "AND", stored.Policies[0].Condition.Operator)
	require.Len(t, stored.Policies[0].Condition.Signals, 2)

	state := circuitBreakerCtx("", "")
	h.getState(state)
	require.Equal(t, fasthttp.StatusOK, state.Response.StatusCode())
	require.JSONEq(t, `{"circuits":{}}`, string(state.Response.Body()))

	deleteCtx := circuitBreakerCtx("", "azure-spillover")
	h.deletePolicy(deleteCtx)
	require.Equal(t, fasthttp.StatusOK, deleteCtx.Response.StatusCode(), string(deleteCtx.Response.Body()))
	stored, err = editionstore.Get(ctx, store)
	require.NoError(t, err)
	require.Empty(t, stored.Policies)
}

func TestCircuitBreakerPolicyWriteFailures(t *testing.T) {
	h, _, _ := newCircuitBreakerTestHandler(t)

	invalid := circuitBreakerCtx(`{"name":"bad","enabled":true}`, "")
	h.createPolicy(invalid)
	require.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode())

	create := circuitBreakerCtx(testPolicyJSON, "")
	h.createPolicy(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode())

	duplicate := circuitBreakerCtx(testPolicyJSON, "")
	h.createPolicy(duplicate)
	require.Equal(t, fasthttp.StatusConflict, duplicate.Response.StatusCode())

	missing := circuitBreakerCtx(testPolicyJSON, "does-not-exist")
	h.updatePolicy(missing)
	require.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode())
}

func TestCircuitBreakerReloadFailureIsSavedNotApplied(t *testing.T) {
	h, manager, _ := newCircuitBreakerTestHandler(t)
	manager.err = errors.New("memory reload failed")

	create := circuitBreakerCtx(testPolicyJSON, "")
	h.createPolicy(create)
	require.Equal(t, fasthttp.StatusInternalServerError, create.Response.StatusCode())
	require.Contains(t, string(create.Response.Body()), ossHandlers.SavedNotAppliedCode)
}
