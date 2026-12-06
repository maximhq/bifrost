package boot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bifrostServer "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	twslconfig "github.com/twsl/bifrost/twsl/config"
	circuitbreaker "github.com/twsl/bifrost/twsl/plugins/circuitbreaker"
	cliproxyapi "github.com/twsl/bifrost/twsl/plugins/cliproxyapi"
	twsltypes "github.com/twsl/bifrost/twsl/types"
)

func settingsWithSection(t *testing.T, section string, value any) *twslconfig.Config {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), twslconfig.FileName)
	body := append([]byte(`{"version":1,"`+section+`":`), raw...)
	body = append(body, '}')
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := twslconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

type testPlugin struct{ name string }

func (p *testPlugin) GetName() string { return p.name }
func (p *testPlugin) Cleanup() error  { return nil }

func TestAfterPluginsInstallsAndOrders(t *testing.T) {
	s := &bifrostServer.BifrostHTTPServer{Config: &lib.Config{LiveStore: livestoretest.New(t)}}
	e := &Edition{}
	e.register("edition-late", func(context.Context, *lib.Config, *twslconfig.Config) (schemas.BasePlugin, error) {
		return &testPlugin{name: "edition-late"}, nil
	}, schemas.PluginPlacementPostBuiltin, 20)
	e.register("edition-early", func(context.Context, *lib.Config, *twslconfig.Config) (schemas.BasePlugin, error) {
		return &testPlugin{name: "edition-early"}, nil
	}, schemas.PluginPlacementPreBuiltin, 10)

	if err := e.AfterPlugins(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	plugins := s.Config.BasePlugins.Load()
	if plugins == nil || len(*plugins) != 2 {
		t.Fatalf("plugins = %v, want 2", plugins)
	}
	if got := (*plugins)[0].GetName(); got != "edition-early" {
		t.Fatalf("first plugin = %s, want edition-early (pre_builtin sorts first)", got)
	}
	if got := (*plugins)[1].GetName(); got != "edition-late" {
		t.Fatalf("second plugin = %s, want edition-late", got)
	}
}

func TestAfterPluginsWithoutPluginsIsNoop(t *testing.T) {
	s := &bifrostServer.BifrostHTTPServer{Config: &lib.Config{}}
	if err := (&Edition{}).AfterPlugins(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if plugins := s.Config.BasePlugins.Load(); plugins != nil {
		t.Fatalf("plugins = %v, want nil", plugins)
	}
}

func TestNewRegistersEditionPlugins(t *testing.T) {
	e := New(nil)
	if len(e.plugins) != 2 {
		t.Fatalf("plugins = %+v, want the cliproxyapi adapter and the circuit breaker", e.plugins)
	}
	if e.plugins[0].name != cliproxyapi.PluginName {
		t.Fatalf("first plugin = %s, want %s", e.plugins[0].name, cliproxyapi.PluginName)
	}
	if e.plugins[1].name != circuitbreaker.PluginName {
		t.Fatalf("second plugin = %s, want %s", e.plugins[1].name, circuitbreaker.PluginName)
	}
}

func TestAfterPluginsPropagatesFactoryError(t *testing.T) {
	s := &bifrostServer.BifrostHTTPServer{Config: &lib.Config{}}
	e := &Edition{}
	e.register("broken", func(context.Context, *lib.Config, *twslconfig.Config) (schemas.BasePlugin, error) {
		return nil, errors.New("boom")
	}, schemas.PluginPlacementPostBuiltin, 1)
	if err := e.AfterPlugins(context.Background(), s); err == nil {
		t.Fatal("expected the factory error")
	}
}

func TestCircuitBreakerFactoryDecodesTwslSection(t *testing.T) {
	seed := twsltypes.CircuitBreakerConfig{Policies: []twsltypes.CircuitBreakerPolicy{{
		Name:             "spillover",
		PrimaryProvider:  "azure",
		PrimaryModel:     "gpt-4o-ptu",
		FallbackProvider: "azure",
		FallbackModel:    "gpt-4o-paygo",
		Condition: twsltypes.CircuitBreakerCondition{
			Operator: "OR",
			Signals: []twsltypes.CircuitBreakerSignal{{
				Source: "response_header", HeaderName: "X-Spill", HeaderValue: "true",
			}},
		},
	}}}
	settings := settingsWithSection(t, circuitBreakerSection, seed)
	plugin, err := newCircuitBreaker(context.Background(), &lib.Config{LiveStore: livestoretest.New(t)}, settings)
	if err != nil {
		t.Fatal(err)
	}
	if plugin.GetName() != circuitbreaker.PluginName {
		t.Fatalf("plugin = %s, want %s", plugin.GetName(), circuitbreaker.PluginName)
	}
}

func TestCircuitBreakerFactoryRejectsInvalidTwslSection(t *testing.T) {
	settings := settingsWithSection(t, circuitBreakerSection, twsltypes.CircuitBreakerConfig{
		Policies: []twsltypes.CircuitBreakerPolicy{{
			Name: "broken", PrimaryProvider: "azure", PrimaryModel: "a", FallbackProvider: "azure", FallbackModel: "b",
			Condition: twsltypes.CircuitBreakerCondition{
				Operator: "OR",
				Signals: []twsltypes.CircuitBreakerSignal{{
					Source: "response_header", HeaderName: "X", HeaderValue: "1", HeaderContains: "1",
				}},
			},
		}},
	})
	if _, err := newCircuitBreaker(context.Background(), &lib.Config{LiveStore: livestoretest.New(t)}, settings); err == nil {
		t.Fatal("expected the invalid twsl.json policy to be rejected")
	}
}
