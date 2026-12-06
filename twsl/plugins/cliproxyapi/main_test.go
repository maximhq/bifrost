package cliproxyapi

import (
	"errors"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

type fakeStore struct {
	configstore.ConfigStore
	keys    []tables.TableVirtualKey
	byID    map[string]*tables.TableVirtualKey
	listErr error
	getErr  error
}

func newTestPlugin(t *testing.T, store configstore.ConfigStore) *Plugin {
	t.Helper()
	p, err := Init(&Config{}, bifrost.NewDefaultLogger(schemas.LogLevelError), store, nil)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

func TestInit(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	if _, err := Init(nil, nil, &fakeStore{}, nil); err == nil {
		t.Fatal("expected an error when logger is missing")
	}
	store := &fakeStore{}
	if _, err := Init(nil, logger, nil, nil); err == nil {
		t.Fatal("expected an error when config store is missing")
	}
	p, err := Init(nil, logger, store, nil)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if p.GetName() != PluginName || p.Cleanup() != nil {
		t.Fatalf("unexpected plugin identity or cleanup result")
	}
}

func TestRoutesUseBothWireFormatsAndV1Names(t *testing.T) {
	want := []struct{ name, path string }{
		{"v1.credentials", "/v8/management/credentials"},
		{"v1.credentialModels", "/v8/management/credentials/models"},
		{"v1.apiCall", "/v8/management/requests/api-call"},
		{"v1.cooldownReset", "/v8/management/routing/cooldown/reset"},
		{"v1.authFiles", "/v0/management/auth-files"},
		{"v1.authFileModels", "/v0/management/auth-files/models"},
		{"v1.legacyAPICall", "/v0/management/api-call"},
		{"v1.resetQuota", "/v0/management/reset-quota"},
	}
	if len(Routes) != len(want) {
		t.Fatalf("got %d routes, want %d", len(Routes), len(want))
	}
	for i, r := range Routes {
		if r.Name != want[i].name || r.Path != want[i].path {
			t.Errorf("route %d = (%s, %s), want (%s, %s)", i, r.Name, r.Path, want[i].name, want[i].path)
		}
	}
}

func TestStoreErrorsAreReturned(t *testing.T) {
	p := newTestPlugin(t, &fakeStore{listErr: errors.New("db down")})
	if _, err := p.Credentials(t.Context()); err == nil {
		t.Fatal("expected credentials to fail when the store fails")
	}
}

func TestFactorySkipsWhenStoreIsMissing(t *testing.T) {
	plugin, err := New(t.Context(), &lib.Config{}, nil)
	if err != nil || plugin != nil {
		t.Fatalf("New without a config store = (%v, %v), want (nil, nil)", plugin, err)
	}
}

func TestFactorySkipsWhenDisabled(t *testing.T) {
	cfg := &lib.Config{
		ConfigStore: &fakeStore{},
		PluginConfigs: []*schemas.PluginConfig{{
			Name: PluginName, Enabled: false,
		}},
	}
	plugin, err := New(t.Context(), cfg, nil)
	if err != nil || plugin != nil {
		t.Fatalf("New when disabled = (%v, %v), want (nil, nil)", plugin, err)
	}
}

func TestFactoryBuildsAdapterWithConfigEntry(t *testing.T) {
	cfg := &lib.Config{
		ConfigStore: &fakeStore{},
		PluginConfigs: []*schemas.PluginConfig{{
			Name: PluginName, Enabled: true, Config: map[string]any{},
		}},
	}
	plugin, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if plugin == nil || plugin.GetName() != PluginName {
		t.Fatalf("plugin = %v, want %s", plugin, PluginName)
	}
}
