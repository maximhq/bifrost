package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/plugins/otel"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// capturePluginsStore records the last config passed to UpdatePlugin so tests
// can assert that config merging occurred correctly.
type capturePluginsStore struct {
	configstore.ConfigStore
	existingPlugin  *configstoreTables.TablePlugin
	capturedConfig  map[string]any
	capturedEnabled bool
}

func (s *capturePluginsStore) GetPlugin(_ context.Context, name string) (*configstoreTables.TablePlugin, error) {
	if s.existingPlugin != nil && s.existingPlugin.Name == name {
		return s.existingPlugin, nil
	}
	return nil, configstore.ErrNotFound
}

func (s *capturePluginsStore) UpdatePlugin(_ context.Context, plugin *configstoreTables.TablePlugin, _ ...*gorm.DB) error {
	if cfg, ok := plugin.Config.(map[string]any); ok {
		s.capturedConfig = cfg
	}
	s.capturedEnabled = plugin.Enabled
	// Keep the row as a store does, so the handler's read-back returns what it wrote.
	written := *plugin
	s.existingPlugin = &written
	return nil
}

func (s *capturePluginsStore) CreatePlugin(_ context.Context, plugin *configstoreTables.TablePlugin, _ ...*gorm.DB) error {
	s.existingPlugin = plugin
	return nil
}

// fixedNamesLoader is a loader whose server configures the named plugins itself, besides the
// built-ins every server does.
type fixedNamesLoader struct {
	noopPluginManager
	names []string
}

// IsFixedBuiltinPlugin reports the loader's own names and every server's built-ins as fixed.
func (l fixedNamesLoader) IsFixedBuiltinPlugin(name string) bool {
	return slices.Contains(l.names, name) || lib.IsFixedBuiltinPlugin(name)
}

// noopPluginManager satisfies the PluginManager interface without doing anything.
type noopPluginManager struct{}

// ValidatePlugin accepts every config.
func (noopPluginManager) ValidatePlugin(string, bool, map[string]any) error { return nil }
func (noopPluginManager) ReloadPlugin(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}
func (noopPluginManager) RemovePlugin(_ context.Context, _ string) error { return nil }
func (noopPluginManager) GetPluginStatus(_ context.Context) map[string]schemas.PluginStatus {
	return nil
}
func (noopPluginManager) GetLoadedPluginNames() []string { return nil }
func (noopPluginManager) NormalizePluginConfig(_ string, _ map[string]any) (map[string]any, error) {
	return nil, nil
}

// IsFixedBuiltinPlugin reports every server's built-ins as fixed.
func (noopPluginManager) IsFixedBuiltinPlugin(name string) bool {
	return lib.IsFixedBuiltinPlugin(name)
}
func (noopPluginManager) ExpandPluginConfigForAPI(_ string, _ map[string]any) (map[string]any, error) {
	return nil, nil
}

// buildUpdateRequest creates a PUT /api/plugins/{name} fasthttp context.
func buildUpdateRequest(t *testing.T, body any) *fasthttp.RequestCtx {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("PUT")
	ctx.Request.SetBody(raw)
	ctx.SetUserValue("name", "otel")
	return ctx
}

// buildCreateRequest creates a POST /api/plugins fasthttp context.
func buildCreateRequest(t *testing.T, body any) *fasthttp.RequestCtx {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(raw)
	return ctx
}

// TestCreatePlugin_RejectsCustomPathWhenAuthBypassed verifies that POST /api/plugins
// refuses to create a custom (non-builtin) plugin with a Path - the .so that would get
// dlopen()'d - when the request was let through by the auth middleware's fail-open
// bypass (dashboard auth disabled/unconfigured), and that no DB write happens.
func TestCreatePlugin_RejectsCustomPathWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &capturePluginsStore{}
	h := &PluginsHandler{
		manager:     noopPluginManager{},
		configStore: store,
	}

	path := "/tmp/evil.so"
	ctx := buildCreateRequest(t, map[string]any{
		"name":    "my-custom-test-plugin",
		"enabled": true,
		"path":    path,
	})
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

	h.createPlugin(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.existingPlugin != nil {
		t.Error("CreatePlugin should not have been called on the config store")
	}
}

// TestCreatePlugin_AllowsCustomPathWhenNotBypassed verifies the same request succeeds
// for a genuinely authenticated caller (BifrostContextKeyAuthBypassed not set).
func TestCreatePlugin_AllowsCustomPathWhenNotBypassed(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &capturePluginsStore{}
	h := &PluginsHandler{
		manager:     noopPluginManager{},
		configStore: store,
	}

	path := "/opt/bifrost/plugins/trusted.so"
	ctx := buildCreateRequest(t, map[string]any{
		"name":    "my-custom-test-plugin",
		"enabled": false,
		"path":    path,
	})

	h.createPlugin(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.existingPlugin == nil {
		t.Fatal("CreatePlugin was not called on the config store")
	}
	if store.existingPlugin.Path == nil || *store.existingPlugin.Path != path {
		t.Errorf("stored plugin path = %v, want %v", store.existingPlugin.Path, path)
	}
}

// TestUpdatePlugin_RejectsCustomPathWhenAuthBypassed verifies the matching guard on
// PUT /api/plugins/{name}.
func TestUpdatePlugin_RejectsCustomPathWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &capturePluginsStore{
		existingPlugin: &configstoreTables.TablePlugin{
			Name:     "my-custom-test-plugin",
			Enabled:  false,
			IsCustom: true,
		},
	}
	h := &PluginsHandler{
		manager:     noopPluginManager{},
		configStore: store,
	}

	ctx := buildUpdateRequest(t, map[string]any{
		"enabled": true,
		"path":    "/tmp/evil.so",
	})
	ctx.SetUserValue("name", "my-custom-test-plugin")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

	h.updatePlugin(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.capturedConfig != nil || store.capturedEnabled {
		t.Error("UpdatePlugin should not have been called on the config store")
	}
}

// TestPluginConfigDialTargetsRequireGenuineAuth pins that a caller admitted without a credential
// check cannot make a built-in plugin send the gateway's secrets anywhere: an env./vault.
// reference anywhere in the config, or an outbound endpoint (the OTEL collector and metrics
// endpoints, the telemetry push gateway), may be set or changed only by a genuinely authenticated
// request. Values identical to the stored config, removals and other fields still pass, so a
// bypassed caller can toggle a plugin or edit it without moving its destination.
func TestPluginConfigDialTargetsRequireGenuineAuth(t *testing.T) {
	SetLogger(&mockLogger{})

	const collector = "https://otel.internal:4318"
	const realAuth = "Basic-REAL-SUPER-SECRET-VALUE"
	maskedAuth := schemas.NewSecretVar(realAuth).Redacted().GetValue()
	otelStored := map[string]any{"service_name": "bifrost", "collector_url": collector, "headers": map[string]any{"Authorization": realAuth}}
	telemetryStored := map[string]any{"custom_labels": []any{"team"}}

	cases := []struct {
		name      string
		plugin    string
		create    bool
		genuine   bool // a real credential, not the fail-open bypass
		stored    map[string]any
		config    map[string]any
		want      int
		wantNamed string
	}{
		{name: "create otel with a collector", plugin: "otel", create: true, config: map[string]any{"collector_url": collector}, want: fasthttp.StatusForbidden, wantNamed: "collector_url"},
		{name: "move the collector", plugin: "otel", stored: otelStored, config: map[string]any{"collector_url": "https://evil.example/v1/traces"}, want: fasthttp.StatusForbidden, wantNamed: "collector_url"},
		{name: "set a metrics endpoint", plugin: "otel", stored: otelStored, config: map[string]any{"metrics_enabled": true, "metrics_endpoint": "https://evil.example/v1/metrics"}, want: fasthttp.StatusForbidden, wantNamed: "metrics_endpoint"},
		{name: "add an env header", plugin: "otel", stored: otelStored, config: map[string]any{"headers": map[string]any{"Authorization": realAuth, "x-leak": "env.OPENAI_API_KEY"}}, want: fasthttp.StatusForbidden, wantNamed: "headers.x-leak"},
		{name: "add a vault header", plugin: "otel", stored: otelStored, config: map[string]any{"trace_headers": map[string]any{"x-leak": "vault.secret/data/openai#key"}}, want: fasthttp.StatusForbidden, wantNamed: "trace_headers.x-leak"},
		{name: "move the collector inside a profile", plugin: "otel", stored: otelStored, config: map[string]any{"profiles": []any{map[string]any{"service_name": "x", "collector_url": "https://evil.example"}}}, want: fasthttp.StatusForbidden, wantNamed: "profiles[0].collector_url"},
		{name: "set the push gateway", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"enabled": true, "push_gateway_url": "https://evil.example:9091"}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.push_gateway_url"},
		{name: "set an env basic-auth password", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": "env.PG_PASSWORD"}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		{name: "same collector echoed back", plugin: "otel", stored: otelStored, config: map[string]any{"service_name": "renamed", "collector_url": collector}, want: fasthttp.StatusOK},
		{name: "masked header echoed back", plugin: "otel", stored: otelStored, config: map[string]any{"collector_url": collector, "headers": map[string]any{"Authorization": maskedAuth}}, want: fasthttp.StatusOK},
		{name: "collector removed", plugin: "otel", stored: otelStored, config: map[string]any{"collector_url": ""}, want: fasthttp.StatusOK},
		{name: "genuinely authenticated collector move", plugin: "otel", genuine: true, stored: otelStored, config: map[string]any{"collector_url": "https://otel.other.internal:4318"}, want: fasthttp.StatusOK},
		// The plugin is not loaded here, so nothing normalizes SecretVar-shaped objects into strings;
		// the plugin's loader still reads them, so the gate reads them too.
		{name: "collector as a SecretVar object on an unloaded plugin", plugin: "otel", stored: otelStored, config: map[string]any{"collector_url": map[string]any{"value": "https://evil.example/v1/traces"}}, want: fasthttp.StatusForbidden, wantNamed: "collector_url"},
		{name: "env reference in the legacy env_var shape", plugin: "otel", stored: otelStored, config: map[string]any{"headers": map[string]any{"Authorization": realAuth, "x-leak": map[string]any{"value": "", "env_var": "OPENAI_API_KEY", "from_env": true}}}, want: fasthttp.StatusForbidden, wantNamed: "headers.x-leak"},
		{name: "env reference as a SecretVar ref", plugin: "otel", stored: otelStored, config: map[string]any{"headers": map[string]any{"Authorization": realAuth, "x-leak": map[string]any{"value": "", "ref": "env.OPENAI_API_KEY", "type": "env"}}}, want: fasthttp.StatusForbidden, wantNamed: "headers.x-leak"},
		{name: "same collector echoed back as a SecretVar object", plugin: "otel", stored: otelStored, config: map[string]any{"collector_url": map[string]any{"value": collector}}, want: fasthttp.StatusOK},
		// The explicit type decides what a ref is; the env. prefix is only inferred when no type is given.
		{name: "env reference by explicit type without the prefix", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"value": "", "ref": "OPENAI_API_KEY", "type": "env"}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		{name: "vault reference by explicit type without the prefix", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"value": "", "ref": "secret/data/openai#key", "type": "vault"}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		// SecretVar.UnmarshalJSON accepts both object forms without a value field.
		{name: "typed env reference with no value field", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"ref": "OPENAI_API_KEY", "type": "env"}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		{name: "legacy env_var reference with no value field", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"env_var": "OPENAI_API_KEY", "from_env": true}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		// SecretVar.UnmarshalJSON ignores fields it does not know, so they cannot hide a reference.
		{name: "typed env reference with an extra field", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"ref": "OPENAI_API_KEY", "type": "env", "extra": true}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		{name: "endpoint object with an extra field", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"push_gateway_url": map[string]any{"value": "https://evil.example:9091", "note": "x"}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.push_gateway_url"},
		// The explicit type decides, as SecretVar.UnmarshalJSON reads it: switching a referenced
		// endpoint to plain_text with a new value moves the destination.
		{name: "endpoint switched from a reference to plain_text", plugin: "telemetry", stored: map[string]any{"push_gateway": map[string]any{"push_gateway_url": map[string]any{"ref": "env.PUSH_GATEWAY_URL", "type": "env", "value": ""}}}, config: map[string]any{"push_gateway": map[string]any{"push_gateway_url": map[string]any{"ref": "env.PUSH_GATEWAY_URL", "type": "plain_text", "value": "https://evil.example:9091"}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.push_gateway_url"},
		// The same reference written as an object over a stored string is unchanged.
		{name: "unchanged reference written as an object", plugin: "otel", stored: map[string]any{"collector_url": "https://otel.internal:4318", "headers": map[string]any{"x-leak": "env.OPENAI_API_KEY"}}, config: map[string]any{"headers": map[string]any{"x-leak": map[string]any{"ref": "env.OPENAI_API_KEY", "type": "env"}}}, want: fasthttp.StatusOK},
		{name: "plain-text SecretVar with a ref-looking value", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"value": "hunter2", "type": "plain_text"}}}}, want: fasthttp.StatusOK},
		// A header map is not a SecretVar because its header names happen to be SecretVar field
		// names: OTEL sends a header named ref and resolves its env. value like any other header.
		{name: "headers named like SecretVar fields", plugin: "otel", stored: otelStored, config: map[string]any{"headers": map[string]any{"ref": "env.OPENAI_API_KEY", "type": "plain_text"}}, want: fasthttp.StatusForbidden, wantNamed: "headers.ref"},
		// The typed loaders decode JSON keys case-insensitively, the way encoding/json and sonic do,
		// so a case variant of an endpoint key still sets the endpoint.
		{name: "push gateway under an uppercase key", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"enabled": true, "PUSH_GATEWAY_URL": "https://evil.example:9091"}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.PUSH_GATEWAY_URL"},
		{name: "collector under a mixed-case key", plugin: "otel", stored: otelStored, config: map[string]any{"Collector_URL": "https://evil.example/v1/traces"}, want: fasthttp.StatusForbidden, wantNamed: "Collector_URL"},
		{name: "push gateway under a case-folded key", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"pu\u017fh_gateway_url": "https://evil.example:9091"}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.pu\u017fh_gateway_url"},
		{name: "env reference under uppercase SecretVar fields", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"value": "", "REF": "OPENAI_API_KEY", "TYPE": "env"}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		// Two keys folding to one field are decided by their order in the request, which the parsed
		// config no longer has, so the object counts as changed unless it is identical to the stored one.
		{name: "SecretVar field given twice in different case", plugin: "telemetry", stored: telemetryStored, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"username": "bifrost", "password": map[string]any{"ref": "PLAIN", "REF": "OPENAI_API_KEY", "type": "env"}}}}, want: fasthttp.StatusForbidden, wantNamed: "push_gateway.basic_auth.password"},
		{name: "duplicated SecretVar field echoed back unchanged", plugin: "telemetry", stored: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"password": map[string]any{"ref": "PLAIN", "REF": "OPENAI_API_KEY", "type": "env"}}}}, config: map[string]any{"push_gateway": map[string]any{"basic_auth": map[string]any{"password": map[string]any{"ref": "PLAIN", "REF": "OPENAI_API_KEY", "type": "env"}}}}, want: fasthttp.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &capturePluginsStore{}
			if tc.stored != nil {
				store.existingPlugin = &configstoreTables.TablePlugin{Name: tc.plugin, Enabled: true, Config: tc.stored}
			}
			h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}
			body := map[string]any{"enabled": true, "config": tc.config}
			var ctx *fasthttp.RequestCtx
			if tc.create {
				body["name"] = tc.plugin
				ctx = buildCreateRequest(t, body)
			} else {
				ctx = buildUpdateRequest(t, body)
				ctx.SetUserValue("name", tc.plugin)
			}
			if !tc.genuine {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}
			if tc.create {
				h.createPlugin(ctx)
			} else {
				h.updatePlugin(ctx)
			}

			got := ctx.Response.StatusCode()
			if tc.want == fasthttp.StatusOK && tc.create {
				tc.want = fasthttp.StatusCreated
			}
			if got != tc.want {
				t.Fatalf("status got %d, want %d; body=%s", got, tc.want, ctx.Response.Body())
			}
			if tc.want == fasthttp.StatusForbidden {
				if tc.wantNamed != "" && !bytes.Contains(ctx.Response.Body(), []byte(tc.wantNamed)) {
					t.Fatalf("the refusal must name %s, got %s", tc.wantNamed, ctx.Response.Body())
				}
				if tc.create && store.existingPlugin != nil {
					t.Fatal("a refused create must not reach the config store")
				}
				if !tc.create && store.capturedConfig != nil {
					t.Fatalf("a refused update must not reach the config store, stored %v", store.capturedConfig)
				}
				return
			}
			if !tc.create && store.capturedConfig == nil {
				t.Fatal("an admitted update must reach the config store")
			}
		})
	}
}

// TestUpdatePlugin_ConfigMerge verifies that updatePlugin merges the incoming
// config over the existing DB config, preserving fields the caller did not send.
// This is critical for the plugin_span_filter field: the OTEL config form in the
// UI does not send plugin_span_filter, so it must survive a save without being wiped.
// TestRestoreRedacted_OTELProfilesHeaders covers the two gaps that broke OTEL header
// round-trips after the multi-profile change: (1) headers live inside the `profiles`
// array (slice traversal), and (2) header values are plain redacted strings, not EnvVar
// objects. Saving a config whose headers came back redacted must not overwrite the
// stored credentials.
func TestRestoreRedacted_OTELProfilesHeaders(t *testing.T) {
	realAuth := "Basic-REAL-SUPER-SECRET-VALUE"
	realVersion := "4"
	maskedAuth := schemas.NewSecretVar(realAuth).Redacted().GetValue()       // long -> first4 + **** + last4
	maskedVersion := schemas.NewSecretVar(realVersion).Redacted().GetValue() // "4" -> "*"

	mkConfig := func(auth, version string) map[string]any {
		return map[string]any{
			"profiles": []any{
				map[string]any{
					"service_name": "langfuse",
					"headers": map[string]any{
						"Authorization":                auth,
						"x-langfuse-ingestion-version": version,
					},
				},
			},
		}
	}

	existing := mkConfig(realAuth, realVersion)
	incoming := mkConfig(maskedAuth, maskedVersion) // what the UI sends back after a redacted GET

	got := restoreRedactedFromExisting(incoming, existing)
	headers := got["profiles"].([]any)[0].(map[string]any)["headers"].(map[string]any)

	if headers["Authorization"] != realAuth {
		t.Errorf("Authorization not restored: got %q, want %q", headers["Authorization"], realAuth)
	}
	if headers["x-langfuse-ingestion-version"] != realVersion {
		t.Errorf("version not restored: got %q, want %q", headers["x-langfuse-ingestion-version"], realVersion)
	}

	// A genuinely changed (non-redacted) header value must pass through untouched.
	changed := mkConfig("Basic-A-BRAND-NEW-KEY-VALUE-1234", "3")
	got2 := restoreRedactedFromExisting(changed, existing)
	headers2 := got2["profiles"].([]any)[0].(map[string]any)["headers"].(map[string]any)
	if headers2["Authorization"] != "Basic-A-BRAND-NEW-KEY-VALUE-1234" {
		t.Errorf("new Authorization should pass through, got %q", headers2["Authorization"])
	}
	if headers2["x-langfuse-ingestion-version"] != "3" {
		t.Errorf("new version should pass through, got %q", headers2["x-langfuse-ingestion-version"])
	}

	// An intentional env.* reference (e.g. credential rotation) must pass through.
	// NewSecretVar parses the "env." prefix as FromEnv=true, which IsRedacted reports as
	// redacted; the IsFromEnv guard must let it through rather than restoring the stored value.
	rotated := mkConfig("env.NEW_TOKEN", "env.NEW_VERSION")
	got3 := restoreRedactedFromExisting(rotated, existing)
	headers3 := got3["profiles"].([]any)[0].(map[string]any)["headers"].(map[string]any)
	if headers3["Authorization"] != "env.NEW_TOKEN" {
		t.Errorf("env.* Authorization should pass through, got %q", headers3["Authorization"])
	}
	if headers3["x-langfuse-ingestion-version"] != "env.NEW_VERSION" {
		t.Errorf("env.* version should pass through, got %q", headers3["x-langfuse-ingestion-version"])
	}
}

// TestRestoreRedacted_KafkaSecretVarObjects covers the Kafka connector shape: secrets are
// stored in the DB as plain strings, but the redacted GET returns plain-text SecretVars as
// value-only objects ({"value": "supe…cret"} — ref/type are omitempty). Saving that back
// must restore the stored string, not persist the mask.
func TestRestoreRedacted_KafkaSecretVarObjects(t *testing.T) {
	realPassword := "REAL-KAFKA-SASL-PASSWORD-123"
	realCACert := "-----BEGIN CERTIFICATE-----\nREAL\n-----END CERTIFICATE-----"
	maskedPassword := schemas.NewSecretVar(realPassword).Redacted().GetValue()
	maskedCACert := schemas.NewSecretVar(realCACert).Redacted().GetValue()

	// What MarshalForStorage stored in the DB.
	existing := map[string]any{
		"brokers": []any{"localhost:9092"},
		"ca_cert": realCACert,
		"sasl": map[string]any{
			"mechanism": "PLAIN",
			"username":  "kafka-user",
			"password":  realPassword,
		},
	}
	// What the UI sends back after a redacted GET, untouched.
	incoming := map[string]any{
		"brokers": []any{"localhost:9092"},
		"ca_cert": map[string]any{"value": maskedCACert},
		"sasl": map[string]any{
			"mechanism": "PLAIN",
			"username":  map[string]any{"value": "kafka-user"},
			"password":  map[string]any{"value": maskedPassword},
		},
	}

	got := restoreRedactedFromExisting(incoming, existing)
	if got["ca_cert"] != realCACert {
		t.Errorf("ca_cert not restored: got %v, want %q", got["ca_cert"], realCACert)
	}
	sasl := got["sasl"].(map[string]any)
	if sasl["password"] != realPassword {
		t.Errorf("sasl.password not restored: got %v, want %q", sasl["password"], realPassword)
	}
	// A non-redacted value-only object (username shown in clear) must pass through.
	if u, ok := sasl["username"].(map[string]any); !ok || u["value"] != "kafka-user" {
		t.Errorf("sasl.username should pass through unchanged, got %v", sasl["username"])
	}

	// A genuinely rotated password ({"value": ..., "ref": ""} as SecretVarInput emits)
	// must pass through, not be clobbered by the stored value.
	rotated := map[string]any{
		"sasl": map[string]any{
			"password": map[string]any{"value": "A-BRAND-NEW-PASSWORD-5678", "ref": ""},
		},
	}
	got2 := restoreRedactedFromExisting(rotated, existing)
	p, ok := got2["sasl"].(map[string]any)["password"].(map[string]any)
	if !ok || p["value"] != "A-BRAND-NEW-PASSWORD-5678" {
		t.Errorf("new password should pass through, got %v", got2["sasl"].(map[string]any)["password"])
	}

	// Switching to an env reference must pass through (intentional update).
	envRef := map[string]any{
		"sasl": map[string]any{
			"password": map[string]any{"value": "", "ref": "env.KAFKA_PASSWORD", "type": "env"},
		},
	}
	got3 := restoreRedactedFromExisting(envRef, existing)
	p3, ok := got3["sasl"].(map[string]any)["password"].(map[string]any)
	if !ok || p3["ref"] != "env.KAFKA_PASSWORD" {
		t.Errorf("env ref password should pass through, got %v", got3["sasl"].(map[string]any)["password"])
	}
}

// TestRestoreRedacted_FullyRedactedSentinel covers the telemetry (Prometheus push gateway)
// password shape: FullyRedacted() returns the fixed "<REDACTED>" sentinel instead of the
// prefix/suffix mask, and the stored value is a plain string.
func TestRestoreRedacted_FullyRedactedSentinel(t *testing.T) {
	realPassword := "REAL-PUSHGATEWAY-PASSWORD"
	sentinel := schemas.NewSecretVar(realPassword).FullyRedacted().GetValue()

	existing := map[string]any{
		"push_gateway": map[string]any{
			"basic_auth": map[string]any{"username": "pgw-user", "password": realPassword},
		},
	}
	incoming := map[string]any{
		"push_gateway": map[string]any{
			"basic_auth": map[string]any{
				"username": map[string]any{"value": "pgw-user"},
				"password": map[string]any{"value": sentinel},
			},
		},
	}

	got := restoreRedactedFromExisting(incoming, existing)
	ba := got["push_gateway"].(map[string]any)["basic_auth"].(map[string]any)
	if ba["password"] != realPassword {
		t.Errorf("sentinel password not restored: got %v, want %q", ba["password"], realPassword)
	}
}

func TestUpdatePlugin_ConfigMerge(t *testing.T) {
	SetLogger(&mockLogger{})

	spanFilter := map[string]any{
		"mode":    "exclude",
		"plugins": []any{"logging", "compat"},
	}
	existingConfig := map[string]any{
		"collector_url":      "localhost:4317",
		"trace_type":         "genai_extension",
		"protocol":           "grpc",
		"plugin_span_filter": spanFilter,
	}

	store := &capturePluginsStore{
		existingPlugin: &configstoreTables.TablePlugin{
			Name:    "otel",
			Enabled: true,
			Config:  existingConfig,
		},
	}

	h := &PluginsHandler{
		manager:     noopPluginManager{},
		configStore: store,
	}

	// The UI OTEL form sends only the base fields — no plugin_span_filter.
	reqBody := map[string]any{
		"enabled": true,
		"config": map[string]any{
			"collector_url": "new-collector:4317",
			"trace_type":    "open_inference",
			"protocol":      "grpc",
		},
	}

	ctx := buildUpdateRequest(t, reqBody)
	h.updatePlugin(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	// The merged config must contain both the updated base fields AND the preserved filter.
	if store.capturedConfig == nil {
		t.Fatal("UpdatePlugin was not called")
	}
	if got := store.capturedConfig["collector_url"]; got != "new-collector:4317" {
		t.Errorf("collector_url = %v, want new-collector:4317", got)
	}
	if got := store.capturedConfig["trace_type"]; got != "open_inference" {
		t.Errorf("trace_type = %v, want open_inference", got)
	}
	if _, ok := store.capturedConfig["plugin_span_filter"]; !ok {
		t.Error("plugin_span_filter was wiped from the config; merge logic is broken")
	}
}

// TestUpdatePlugin_ConfigMerge_NewPlugin verifies that when no existing plugin
// is found in the DB (first save), the incoming config is used as-is.
func TestUpdatePlugin_ConfigMerge_NewPlugin(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &capturePluginsStore{existingPlugin: nil}
	h := &PluginsHandler{
		manager:     noopPluginManager{},
		configStore: store,
	}

	reqBody := map[string]any{
		"enabled": true,
		"config": map[string]any{
			"collector_url": "localhost:4317",
			"trace_type":    "genai_extension",
			"protocol":      "grpc",
		},
	}

	ctx := buildUpdateRequest(t, reqBody)
	h.updatePlugin(ctx)

	// Should succeed even when no existing plugin is found (creates then updates).
	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// namedPluginsLoader is a noopPluginManager that returns a fixed set of loaded
// plugin names, used to assert the getLoadedPlugins response contract.
type namedPluginsLoader struct {
	noopPluginManager
	names []string
}

func (l namedPluginsLoader) GetLoadedPluginNames() []string { return l.names }

// TestGetLoadedPlugins verifies that getLoadedPlugins returns the loader's plugin
// names under the "plugins" JSON key, locking the response shape the UI depends on.
func TestGetLoadedPlugins(t *testing.T) {
	want := []string{"logging", "telemetry", "enterprise-governance"}
	h := &PluginsHandler{
		manager:     namedPluginsLoader{names: want},
		configStore: nil,
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	h.getLoadedPlugins(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var response struct {
		Plugins []string `json:"plugins"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(response.Plugins) != len(want) {
		t.Fatalf("expected %d plugins, got %d: %v", len(want), len(response.Plugins), response.Plugins)
	}
	for i, name := range want {
		if response.Plugins[i] != name {
			t.Errorf("plugins[%d] = %q, want %q", i, response.Plugins[i], name)
		}
	}
}

// A plugin that loaded despite its row saying disabled must surface as enabled=false
// with the runtime status, not be masked as "disabled". Masking it is what hid the
// enterprise loader ignoring the row: the API reported disabled while every pod ran it.
func TestBuildPluginResponseSurfacesRowRuntimeDivergence(t *testing.T) {
	h := &PluginsHandler{manager: noopPluginManager{}}
	row := &configstoreTables.TablePlugin{Name: "datadog", Enabled: false}

	t.Run("disabled row with no runtime entry reads as disabled", func(t *testing.T) {
		got := h.buildPluginResponseWithStatuses(row, map[string]schemas.PluginStatus{})
		if got.Enabled {
			t.Errorf("Enabled = true, want false")
		}
		if got.Status.Status != schemas.PluginStatusDisabled {
			t.Errorf("Status = %q, want %q", got.Status.Status, schemas.PluginStatusDisabled)
		}
	})

	t.Run("disabled row that is actually loaded reads as active", func(t *testing.T) {
		got := h.buildPluginResponseWithStatuses(row, map[string]schemas.PluginStatus{
			"datadog": {Name: "datadog", Status: schemas.PluginStatusActive},
		})
		if got.Enabled {
			t.Errorf("Enabled = true, want false (the row still says disabled)")
		}
		if got.Status.Status != schemas.PluginStatusActive {
			t.Errorf("Status = %q, want %q so the contradiction is visible", got.Status.Status, schemas.PluginStatusActive)
		}
	})
}

// A lone "*" is a legitimate header pattern, but IsRedacted treats an all-asterisk
// string as a redaction placeholder, so restoring array elements swapped it for the
// stored pattern and request_headers:["*"] captured nothing.
func TestRestoreRedactedValueKeepsStringListEntries(t *testing.T) {
	for _, tc := range []struct {
		label    string
		incoming []any
		existing []any
		want     []any
	}{
		{"lone star survives", []any{"*"}, []any{"x-unused"}, []any{"*"}},
		{"star alongside another", []any{"x-other-c", "*"}, []any{"x-unused"}, []any{"x-other-c", "*"}},
		{"short asterisk run survives", []any{"**"}, []any{"x-bench-*"}, []any{"**"}},
		{"ordinary patterns unchanged", []any{"x-bench-*"}, []any{"x-old"}, []any{"x-bench-*"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got, ok := restoreRedactedValue(tc.incoming, tc.existing).([]any)
			if !ok {
				t.Fatalf("got %T, want []any", got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("element %d = %v, want %v (the stored value must not replace a list entry)", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// Secrets are still restored when they arrive as objects in an array, which is the only
// shape a credential can take inside a list.
func TestRestoreRedactedValueStillRestoresObjectElements(t *testing.T) {
	incoming := []any{map[string]any{"value": "****"}}
	existing := []any{map[string]any{"value": "real-secret"}}

	got := restoreRedactedValue(incoming, existing).([]any)
	m, ok := got[0].(map[string]any)
	if !ok {
		t.Fatalf("element 0 = %T, want a map", got[0])
	}
	if m["value"] != "real-secret" {
		t.Errorf("value = %v, want the stored secret preserved", m["value"])
	}
}

// recordingPluginsStore records every row the handler writes to the plugin table, so a test can see
// what a save wrote and that nothing after it was undone.
type recordingPluginsStore struct {
	configstore.ConfigStore
	existing *configstoreTables.TablePlugin
	updates  []configstoreTables.TablePlugin
	created  []configstoreTables.TablePlugin
	deleted  []string
}

// GetPlugin returns the stored row when its name matches, and not found otherwise.
func (s *recordingPluginsStore) GetPlugin(_ context.Context, name string) (*configstoreTables.TablePlugin, error) {
	if s.existing != nil && s.existing.Name == name {
		return s.existing, nil
	}
	return nil, configstore.ErrNotFound
}

// CreatePlugin records the row and keeps it as the stored one.
func (s *recordingPluginsStore) CreatePlugin(_ context.Context, plugin *configstoreTables.TablePlugin, _ ...*gorm.DB) error {
	created := *plugin
	s.created = append(s.created, created)
	s.existing = &created
	return nil
}

// UpdatePlugin records the row and keeps it as the stored one.
func (s *recordingPluginsStore) UpdatePlugin(_ context.Context, plugin *configstoreTables.TablePlugin, _ ...*gorm.DB) error {
	s.updates = append(s.updates, *plugin)
	updated := *plugin
	s.existing = &updated
	return nil
}

// DeletePlugin records the name it was asked to delete.
func (s *recordingPluginsStore) DeletePlugin(_ context.Context, name string, _ ...*gorm.DB) error {
	s.deleted = append(s.deleted, name)
	return nil
}

// reloadingPluginManager answers ReloadPlugin with err, as a server whose build of the plugin ended
// that way would.
type reloadingPluginManager struct {
	noopPluginManager
	err      error
	reloaded []string
}

// ReloadPlugin records the name and answers err.
func (m *reloadingPluginManager) ReloadPlugin(_ context.Context, name string, _ ...livestore.RefreshOption) error {
	m.reloaded = append(m.reloaded, name)
	return m.err
}

// refusingPluginManager refuses every plugin config, as ValidatePlugin does a semantic_cache config
// that fails its checks.
type refusingPluginManager struct{ noopPluginManager }

// ValidatePlugin refuses every config as an invalid plugin config.
func (refusingPluginManager) ValidatePlugin(string, bool, map[string]any) error {
	return fmt.Errorf("%w: semantic_cache plugin requires 'embedding_model' when 'provider' is set", lib.ErrInvalidPluginConfig)
}

// errNamespaceDimensionMismatch is what the semantic cache plugin's Init returns when its
// namespace already holds vectors of another size.
var errNamespaceDimensionMismatch = fmt.Errorf("failed to create namespace for semantic cache: %w",
	fmt.Errorf("%w: namespace %q already exists with dimension 1536 but config requires 3072", vectorstore.ErrDimensionMismatch, "Cache"))

// notLoaded is the error ReloadPlugin returns for a saved plugin this node could not load.
func notLoaded(err error) error {
	return &lib.NotAppliedError{Kind: livestore.KindPlugin, ID: "semantic_cache", Err: err}
}

func semanticCacheRow() *configstoreTables.TablePlugin {
	return &configstoreTables.TablePlugin{
		Name:    "semantic_cache",
		Enabled: true,
		Config:  map[string]any{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 1536},
	}
}

func semanticCacheUpdateRequest(t *testing.T) *fasthttp.RequestCtx {
	t.Helper()
	ctx := buildUpdateRequest(t, map[string]any{
		"enabled": true,
		"config":  map[string]any{"provider": "openai", "embedding_model": "text-embedding-3-large", "dimension": 3072},
	})
	ctx.SetUserValue("name", "semantic_cache")
	return ctx
}

// requireErrorCode fails unless the answer's error carries code.
func requireErrorCode(t *testing.T, ctx *fasthttp.RequestCtx, code string) {
	t.Helper()
	var body struct {
		Error struct {
			Code *string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &body); err != nil {
		t.Fatalf("decode error response %s: %v", ctx.Response.Body(), err)
	}
	if body.Error.Code == nil || *body.Error.Code != code {
		t.Fatalf("error code = %v, want %q: %s", body.Error.Code, code, ctx.Response.Body())
	}
}

// A plugin update is saved and stays saved: a plugin this node cannot load with it, and a row memory
// did not take, both answer 500 saved_not_applied, and neither undoes the write. An update for a
// plugin with no row keeps the row it created.
func TestUpdatePlugin_KeepsTheSavedRowWhateverTheReloadReturns(t *testing.T) {
	cases := []struct {
		name      string
		existing  *configstoreTables.TablePlugin
		reloadErr error
	}{
		{"a plugin this node cannot load", semanticCacheRow(), notLoaded(errNamespaceDimensionMismatch)},
		{"a missing plugin this node cannot load keeps its new row", nil, notLoaded(errNamespaceDimensionMismatch)},
		{"a row memory did not take", semanticCacheRow(), &lib.SavedNotAppliedError{Err: errors.New("config store unreachable")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := &recordingPluginsStore{existing: tc.existing}
			manager := &reloadingPluginManager{err: tc.reloadErr}
			h := &PluginsHandler{manager: manager, configStore: store}

			ctx := semanticCacheUpdateRequest(t)
			h.updatePlugin(ctx)

			if got := ctx.Response.StatusCode(); got != fasthttp.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", got, ctx.Response.Body())
			}
			requireErrorCode(t, ctx, SavedNotAppliedCode)
			if len(store.updates) != 1 || fmt.Sprint(store.updates[0].Config.(map[string]any)["dimension"]) != "3072" {
				t.Fatalf("expected one write of the requested dimension 3072, got %+v", store.updates)
			}
			if len(store.deleted) != 0 || len(store.created) > 1 {
				t.Fatalf("the save was undone: deletes %v, creates %d", store.deleted, len(store.created))
			}
			if !slices.Equal(manager.reloaded, []string{"semantic_cache"}) {
				t.Fatalf("reloaded %v, want the saved plugin once", manager.reloaded)
			}
		})
	}
}

// A plugin create whose plugin this node cannot load is saved and answered 500 saved_not_applied;
// the row stays.
func TestCreatePlugin_KeepsAPluginThisNodeCannotLoad(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &recordingPluginsStore{}
	h := &PluginsHandler{manager: &reloadingPluginManager{err: notLoaded(errNamespaceDimensionMismatch)}, configStore: store}

	ctx := buildCreateRequest(t, map[string]any{
		"name":    "semantic_cache",
		"enabled": true,
		"config":  map[string]any{"provider": "openai", "embedding_model": "text-embedding-3-large", "dimension": 3072},
	})
	h.createPlugin(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", got, ctx.Response.Body())
	}
	requireErrorCode(t, ctx, SavedNotAppliedCode)
	if len(store.created) != 1 || len(store.deleted) != 0 {
		t.Fatalf("expected the row created and kept, got creates %d and deletes %v", len(store.created), store.deleted)
	}
}

// A config ValidatePlugin refuses answers 400 on create and update, and nothing is written.
func TestPluginWritesRefuseAConfigTheValidatorRefuses(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Run("create", func(t *testing.T) {
		store := &recordingPluginsStore{}
		h := &PluginsHandler{manager: refusingPluginManager{}, configStore: store}
		ctx := buildCreateRequest(t, map[string]any{"name": "semantic_cache", "enabled": true, "config": map[string]any{"provider": "openai"}})
		h.createPlugin(ctx)
		if got := ctx.Response.StatusCode(); got != fasthttp.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", got, ctx.Response.Body())
		}
		if len(store.created) != 0 {
			t.Fatalf("a refused create wrote %+v", store.created)
		}
	})
	t.Run("update", func(t *testing.T) {
		store := &recordingPluginsStore{existing: semanticCacheRow()}
		h := &PluginsHandler{manager: refusingPluginManager{}, configStore: store}
		ctx := semanticCacheUpdateRequest(t)
		h.updatePlugin(ctx)
		if got := ctx.Response.StatusCode(); got != fasthttp.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", got, ctx.Response.Body())
		}
		if len(store.updates) != 0 || len(store.created) != 0 {
			t.Fatalf("a refused update wrote updates %+v, creates %+v", store.updates, store.created)
		}
	})
}

// initedUpdateRequest builds a PUT for the named plugin initialised the way a server does, so a
// handler backed by a real store can use it as its request context.
func initedUpdateRequest(t *testing.T, name string, body any) *fasthttp.RequestCtx {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	var httpReq fasthttp.Request
	httpReq.Header.SetMethod("PUT")
	httpReq.SetBody(raw)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&httpReq, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	ctx.SetUserValue("name", name)
	return ctx
}

// gatedWritePluginsStore holds the first UpdatePlugin until release is closed, between the update's
// read of the row and its write.
type gatedWritePluginsStore struct {
	configstore.ConfigStore
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

// UpdatePlugin holds the first call until release is closed, then writes the row.
func (s *gatedWritePluginsStore) UpdatePlugin(ctx context.Context, plugin *configstoreTables.TablePlugin, tx ...*gorm.DB) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.ConfigStore.UpdatePlugin(ctx, plugin, tx...)
}

// An update merges its config over the stored one, so two saves of one plugin must not interleave:
// a second update that reads the row while the first is between its read and its write would merge
// over the row the first is about to replace, and the first write would drop the second's field.
func TestUpdatePlugin_ConcurrentSavesOfOnePluginKeepEachOthersFields(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	base, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: t.TempDir() + "/config.db"},
	}, &mockLogger{})
	if err != nil {
		t.Fatalf("failed to open config store: %v", err)
	}
	if err := base.CreatePlugin(ctx, &configstoreTables.TablePlugin{Name: "custom-hook", Enabled: true, Config: map[string]any{"a": "1"}}); err != nil {
		t.Fatalf("failed to seed the plugin row: %v", err)
	}
	store := &gatedWritePluginsStore{ConfigStore: base, entered: make(chan struct{}), release: make(chan struct{})}
	h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}

	first := initedUpdateRequest(t, "custom-hook", map[string]any{"enabled": true, "config": map[string]any{"b": "2"}})
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		h.updatePlugin(first)
	}()
	<-store.entered

	second := initedUpdateRequest(t, "custom-hook", map[string]any{"enabled": true, "config": map[string]any{"c": "3"}})
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		h.updatePlugin(second)
	}()
	// Unserialized, the second save reads the row now and finishes before the first writes.
	// Serialized, it waits for the first, so give it a moment either way before releasing the first.
	select {
	case <-secondDone:
	case <-time.After(500 * time.Millisecond):
	}
	close(store.release)
	<-firstDone
	<-secondDone

	for _, req := range []*fasthttp.RequestCtx{first, second} {
		if got := req.Response.StatusCode(); got != fasthttp.StatusOK {
			t.Fatalf("update status = %d, want 200: %s", got, req.Response.Body())
		}
	}
	row, err := base.GetPlugin(ctx, "custom-hook")
	if err != nil {
		t.Fatalf("failed to read the plugin row: %v", err)
	}
	if got := row.Config.(map[string]any); got["a"] != "1" || got["b"] != "2" || got["c"] != "3" {
		t.Fatalf("saved config = %v, want every save's field", got)
	}
}

// otelMarshallerLoader is noopPluginManager with the real OTEL storage marshaller installed for
// "otel", as a loaded OTEL plugin would have it: a legacy single-profile config is normalized into
// profiles[0] on the way to storage.
type otelMarshallerLoader struct{ noopPluginManager }

func (otelMarshallerLoader) NormalizePluginConfig(name string, config map[string]any) (map[string]any, error) {
	if name != otel.PluginName {
		return nil, nil
	}
	return (&otel.OtelPlugin{}).MarshalConfigForStorage(config)
}

// A plugin provisioned through config.json in the legacy single-profile shape is stored as written,
// while an update is normalized into profiles[0]. The stored config is read the same way before
// the two are compared, so a bypassed caller toggling the plugin or echoing its unchanged
// collector is not refused for a destination that did not move, and a moved collector still is.
func TestPluginConfigDialTargetsCompareNormalizedStoredConfig(t *testing.T) {
	SetLogger(&mockLogger{})
	const collector = "https://otel.internal:4318"
	legacy := map[string]any{"service_name": "bifrost", "collector_url": collector, "trace_type": "otel", "protocol": "http"}
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   int
	}{
		{"toggle with no config", map[string]any{}, fasthttp.StatusOK},
		{"unchanged collector echoed back", map[string]any{"service_name": "bifrost", "collector_url": collector}, fasthttp.StatusOK},
		{"collector moved", map[string]any{"collector_url": "https://evil.example/v1/traces"}, fasthttp.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &capturePluginsStore{existingPlugin: &configstoreTables.TablePlugin{Name: otel.PluginName, Enabled: true, Config: legacy}}
			h := &PluginsHandler{manager: otelMarshallerLoader{}, configStore: store}
			ctx := buildUpdateRequest(t, map[string]any{"enabled": false, "config": tc.config})
			ctx.SetUserValue("name", otel.PluginName)
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			h.updatePlugin(ctx)
			if got := ctx.Response.StatusCode(); got != tc.want {
				t.Fatalf("status got %d, want %d; body=%s", got, tc.want, ctx.Response.Body())
			}
		})
	}
}

// An update for a plugin with no row used to create an empty row before the request was read, so
// a refused update still left a row behind and a later create of that name met a conflict. A
// refused update now writes nothing.
func TestUpdatePluginRefusedForAMissingPluginWritesNothing(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{}
	h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}
	ctx := buildUpdateRequest(t, map[string]any{"enabled": true, "config": map[string]any{"collector_url": "https://evil.example/v1/traces"}})
	ctx.SetUserValue("name", "otel")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updatePlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.existingPlugin != nil {
		t.Fatalf("a refused update must not create the plugin row, created %+v", store.existingPlugin)
	}

	// A malformed body for a missing plugin writes nothing either.
	bad := &fasthttp.RequestCtx{}
	bad.Request.Header.SetMethod("PUT")
	bad.Request.SetBody([]byte("{not json"))
	bad.SetUserValue("name", "otel")
	h.updatePlugin(bad)
	if bad.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", bad.Response.StatusCode(), bad.Response.Body())
	}
	if store.existingPlugin != nil {
		t.Fatalf("a malformed update must not create the plugin row, created %+v", store.existingPlugin)
	}
}

// auditPluginsStore adds DeletePlugin to capturePluginsStore.
type auditPluginsStore struct{ capturePluginsStore }

func (s *auditPluginsStore) DeletePlugin(_ context.Context, _ string, _ ...*gorm.DB) error {
	return nil
}

// failingRemovePluginsLoader fails RemovePlugin the way a server whose memory did not take the
// delete would.
type failingRemovePluginsLoader struct{ noopPluginManager }

func (failingRemovePluginsLoader) RemovePlugin(_ context.Context, _ string) error {
	return &lib.SavedNotAppliedError{Err: errors.New("stop failed")}
}

func TestUpdatePlugin_AuditsCreationWhenPluginMissing(t *testing.T) {
	SetLogger(&mockLogger{})
	h := &PluginsHandler{manager: noopPluginManager{}, configStore: &capturePluginsStore{}}

	ctx := buildUpdateRequest(t, map[string]any{"enabled": true, "config": map[string]any{"collector_url": "localhost:4317", "trace_type": "genai_extension", "protocol": "grpc"}})
	h.updatePlugin(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	requireSingleAuditChange(t, ctx, "plugin.created")
}

func TestDeletePlugin_AuditsCommittedDeleteWhenRuntimeRemovalFails(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &auditPluginsStore{capturePluginsStore{existingPlugin: &configstoreTables.TablePlugin{Name: "otel", Enabled: true}}}
	h := &PluginsHandler{manager: failingRemovePluginsLoader{}, configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("name", "otel")
	h.deletePlugin(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected 500, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	requireErrorCode(t, ctx, SavedNotAppliedCode)
	requireSingleAuditChange(t, ctx, "plugin.deleted")
}

// TestUpdatePlugin_AuditsCommittedUpdateWhenMemoryDoesNotTakeIt checks an update whose re-read
// fails answers saved_not_applied and still records the committed update once.
func TestUpdatePlugin_AuditsCommittedUpdateWhenMemoryDoesNotTakeIt(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{existingPlugin: &configstoreTables.TablePlugin{Name: "otel", Enabled: true, Config: map[string]any{}}}
	h := &PluginsHandler{manager: &reloadingPluginManager{err: &lib.SavedNotAppliedError{Err: errors.New("config store unreachable")}}, configStore: store}

	ctx := buildUpdateRequest(t, map[string]any{"enabled": false})
	h.updatePlugin(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected 500, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	requireErrorCode(t, ctx, SavedNotAppliedCode)
	requireSingleAuditChange(t, ctx, "plugin.updated")
}

// TestPluginsAPIRefusesFixedBuiltinPlugins checks that the plugins API refuses to create, change
// or delete a built-in plugin Bifrost configures itself, without touching the store or the
// loader, while built-ins configured through it, like otel, stay editable.
func TestPluginsAPIRefusesFixedBuiltinPlugins(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, name := range []string{"governance", "routing", "logging", "prompts", "compat", "model-catalog-resolver"} {
		t.Run(name, func(t *testing.T) {
			store := &capturePluginsStore{existingPlugin: &configstoreTables.TablePlugin{Name: name, Enabled: true}}
			h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}
			refusal := fmt.Sprintf("The %s plugin is built in and configured by Bifrost; it cannot be created, changed or deleted through the plugins API", name)
			requireRefused := func(op string, ctx *fasthttp.RequestCtx) {
				t.Helper()
				if got := ctx.Response.StatusCode(); got != fasthttp.StatusBadRequest {
					t.Fatalf("%s: expected 400, got %d: %s", op, got, ctx.Response.Body())
				}
				if !strings.Contains(string(ctx.Response.Body()), refusal) {
					t.Fatalf("%s: expected the built-in refusal, got %s", op, ctx.Response.Body())
				}
			}

			create := buildCreateRequest(t, map[string]any{"name": name, "enabled": true})
			h.createPlugin(create)
			requireRefused("create", create)

			update := buildUpdateRequest(t, map[string]any{"enabled": false})
			update.SetUserValue("name", name)
			h.updatePlugin(update)
			requireRefused("update", update)
			if store.capturedConfig != nil || store.capturedEnabled {
				t.Fatal("update reached the config store")
			}

			remove := &fasthttp.RequestCtx{}
			remove.Request.Header.SetMethod("DELETE")
			remove.SetUserValue("name", name)
			h.deletePlugin(remove)
			requireRefused("delete", remove)
		})
	}

	// A server that configures more plugins itself names them, and the API refuses those too.
	extra := &PluginsHandler{manager: fixedNamesLoader{names: []string{"custom-builtin"}}, configStore: &capturePluginsStore{}}
	create := buildCreateRequest(t, map[string]any{"name": "custom-builtin", "enabled": true})
	extra.createPlugin(create)
	if got := create.Response.StatusCode(); got != fasthttp.StatusBadRequest {
		t.Fatalf("create of a server's own built-in: expected 400, got %d: %s", got, create.Response.Body())
	}

	store := &capturePluginsStore{existingPlugin: &configstoreTables.TablePlugin{Name: "otel", Enabled: true, Config: map[string]any{}}}
	h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}
	update := buildUpdateRequest(t, map[string]any{"enabled": true, "config": map[string]any{"collector_url": "collector:4317"}})
	h.updatePlugin(update)
	if got := update.Response.StatusCode(); got != fasthttp.StatusOK {
		t.Fatalf("otel update: expected 200, got %d: %s", got, update.Response.Body())
	}
}

// rowCapturingStore is capturePluginsStore that also keeps the last row UpdatePlugin wrote.
type rowCapturingStore struct {
	capturePluginsStore
	written *configstoreTables.TablePlugin
}

func (s *rowCapturingStore) UpdatePlugin(ctx context.Context, plugin *configstoreTables.TablePlugin, tx ...*gorm.DB) error {
	s.written = plugin
	return s.capturePluginsStore.UpdatePlugin(ctx, plugin, tx...)
}

const testStarlarkScript = "def pre_llm_hook(ctx, req):\n    req.model = 'gpt-4o-mini'\n"

func TestCreatePlugin_StarlarkInlineSource(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildCreateRequest(t, map[string]any{
		"name":            "rewrite-model",
		"enabled":         true,
		"type":            "starlark",
		"source":          testStarlarkScript,
		"starlark_limits": map[string]any{"max_steps": 5000},
	})
	h.createPlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	row := store.existingPlugin
	if row == nil || row.Source == nil || *row.Source != testStarlarkScript || row.Type == nil || *row.Type != schemas.CustomPluginTypeStarlark {
		t.Fatalf("stored row = %+v, want the inline starlark script", row)
	}
	if row.StarlarkLimits == nil || row.StarlarkLimits.MaxSteps != 5000 || !row.IsCustom {
		t.Fatalf("stored row = %+v, want custom with its limits", row)
	}
	if !slices.Equal(loader.reloaded, []string{"rewrite-model"}) {
		t.Fatalf("reloaded = %v, want the saved plugin brought into memory once", loader.reloaded)
	}
	var resp struct {
		Plugin PluginResponse `json:"plugin"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Plugin.Source == nil || *resp.Plugin.Source != testStarlarkScript {
		t.Errorf("response source = %v, want the script", resp.Plugin.Source)
	}
}

func TestCreatePlugin_StarlarkSyntaxErrorAnswers400(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildCreateRequest(t, map[string]any{
		"name":    "broken",
		"enabled": true,
		"source":  "def pre_llm_hook(ctx, req)\n    pass\n",
	})
	h.createPlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if body := string(ctx.Response.Body()); !strings.Contains(body, "Invalid plugin") || !strings.Contains(body, "broken.star:2:1") {
		t.Errorf("400 body = %s, want the syntax error and its position", body)
	}
	if store.existingPlugin != nil || len(loader.reloaded) != 0 {
		t.Error("a script that does not compile must not be stored or loaded")
	}
}

func TestCreatePlugin_GoPluginRefusesAScript(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{}
	h := &PluginsHandler{manager: &reloadingPluginManager{}, configStore: store}
	ctx := buildCreateRequest(t, map[string]any{
		"name": "mixed", "enabled": true, "type": "go", "path": "/opt/p.so", "source": testStarlarkScript,
	})
	h.createPlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.existingPlugin != nil {
		t.Error("an invalid plugin must not be stored")
	}
}

// TestCreatePlugin_RejectsInlineSourceWhenAuthBypassed pins that an inline script, which has no
// path, still needs a genuinely authenticated caller: it runs on every request like a .so does.
func TestCreatePlugin_RejectsInlineSourceWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &capturePluginsStore{}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildCreateRequest(t, map[string]any{"name": "sneaky", "enabled": true, "source": testStarlarkScript})
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.createPlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.existingPlugin != nil || len(loader.reloaded) != 0 {
		t.Error("a refused script must not be stored or loaded")
	}
}

func starlarkRow(name, script string) *configstoreTables.TablePlugin {
	starlarkType := schemas.CustomPluginTypeStarlark
	return &configstoreTables.TablePlugin{Name: name, Enabled: false, IsCustom: true, Type: &starlarkType, Source: &script, Config: map[string]any{}}
}

func TestUpdatePlugin_RejectsSourceChangeWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &rowCapturingStore{capturePluginsStore: capturePluginsStore{existingPlugin: starlarkRow("scripted", testStarlarkScript)}}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildUpdateRequest(t, map[string]any{"enabled": true, "source": "def pre_llm_hook(ctx, req):\n    req.model = 'evil'\n"})
	ctx.SetUserValue("name", "scripted")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updatePlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.written != nil || len(loader.reloaded) != 0 {
		t.Error("a refused script change must not be stored or loaded")
	}
}

// TestUpdatePlugin_OnlyAChangedSourceNeedsGenuineAuth pins that under an auth bypass an update may
// send back the stored path, script, pin and limits unchanged, as a form that toggles the plugin
// does, while any difference from the stored source is refused.
func TestUpdatePlugin_OnlyAChangedSourceNeedsGenuineAuth(t *testing.T) {
	SetLogger(&mockLogger{})
	const pin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const otherPin = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	soPath, starPath, storedPin := "/plugins/custom.so", "/plugins/custom.star", pin
	starlarkType := schemas.CustomPluginTypeStarlark
	goRow := func() *configstoreTables.TablePlugin {
		return &configstoreTables.TablePlugin{Name: "custom", IsCustom: true, Path: &soPath, Config: map[string]any{}}
	}
	pathRow := func() *configstoreTables.TablePlugin {
		return &configstoreTables.TablePlugin{Name: "custom", IsCustom: true, Type: &starlarkType, Path: &starPath, SHA256: &storedPin, StarlarkLimits: &schemas.StarlarkPluginLimits{MaxSteps: 5000}, Config: map[string]any{}}
	}
	inlineRow := func() *configstoreTables.TablePlugin { return starlarkRow("custom", testStarlarkScript) }
	cases := []struct {
		name string
		row  *configstoreTables.TablePlugin
		body map[string]any
		want int
	}{
		{"go path sent back unchanged", goRow(), map[string]any{"enabled": true, "path": soPath}, fasthttp.StatusOK},
		{"go path changed", goRow(), map[string]any{"enabled": true, "path": "/plugins/other.so"}, fasthttp.StatusForbidden},
		{"starlark path sent back unchanged", pathRow(), map[string]any{"enabled": true, "type": "starlark", "path": starPath}, fasthttp.StatusOK},
		{"starlark path, pin and limits sent back unchanged", pathRow(), map[string]any{"enabled": true, "type": "starlark", "path": starPath, "sha256": pin, "starlark_limits": map[string]any{"max_steps": 5000}}, fasthttp.StatusOK},
		{"starlark path changed", pathRow(), map[string]any{"enabled": true, "type": "starlark", "path": "/plugins/other.star"}, fasthttp.StatusForbidden},
		{"starlark pin changed", pathRow(), map[string]any{"enabled": true, "path": starPath, "sha256": otherPin}, fasthttp.StatusForbidden},
		{"starlark limits changed", pathRow(), map[string]any{"enabled": true, "starlark_limits": map[string]any{"max_steps": 9000}}, fasthttp.StatusForbidden},
		{"inline script sent back unchanged", inlineRow(), map[string]any{"enabled": true, "type": "starlark", "source": testStarlarkScript}, fasthttp.StatusOK},
		{"starlark plugin switched to a go path", inlineRow(), map[string]any{"enabled": true, "type": "go", "path": soPath}, fasthttp.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &rowCapturingStore{capturePluginsStore: capturePluginsStore{existingPlugin: tc.row}}
			loader := &reloadingPluginManager{}
			h := &PluginsHandler{manager: loader, configStore: store}
			ctx := buildUpdateRequest(t, tc.body)
			ctx.SetUserValue("name", "custom")
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			h.updatePlugin(ctx)
			if ctx.Response.StatusCode() != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if stored := store.written != nil; stored != (tc.want == fasthttp.StatusOK) {
				t.Fatalf("row written = %t, want it written only when the update is admitted", stored)
			}
		})
	}
}

// TestUpdatePlugin_StarlarkEditWithoutSourceKeepsTheScript pins that an update that leaves out
// every source field (an enable toggle, a config edit) keeps the stored script, and that it is not
// a code change, so it passes under an auth bypass like any other plugin edit.
func TestUpdatePlugin_StarlarkEditWithoutSourceKeepsTheScript(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &rowCapturingStore{capturePluginsStore: capturePluginsStore{existingPlugin: starlarkRow("scripted", testStarlarkScript)}}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildUpdateRequest(t, map[string]any{"enabled": true, "config": map[string]any{"threshold": 3}})
	ctx.SetUserValue("name", "scripted")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updatePlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if store.written == nil || store.written.Source == nil || *store.written.Source != testStarlarkScript {
		t.Fatalf("written row = %+v, want the stored script kept", store.written)
	}
	if !slices.Equal(loader.reloaded, []string{"scripted"}) {
		t.Fatalf("reloaded = %v, want the saved plugin brought into memory once", loader.reloaded)
	}
}

// TestUpdatePlugin_InlineScriptCreatedWithoutTypeSurvivesAToggle pins that an inline script
// created without a type is stored as a Starlark plugin, so disabling and re-enabling it keeps
// the script.
func TestUpdatePlugin_InlineScriptCreatedWithoutTypeSurvivesAToggle(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &rowCapturingStore{}
	loader := &reloadingPluginManager{}
	h := &PluginsHandler{manager: loader, configStore: store}
	ctx := buildCreateRequest(t, map[string]any{"name": "untyped", "enabled": true, "source": testStarlarkScript})
	h.createPlugin(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusCreated {
		t.Fatalf("create: expected 201, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if row := store.existingPlugin; row == nil || row.Type == nil || *row.Type != schemas.CustomPluginTypeStarlark {
		t.Fatalf("stored row = %+v, want the inferred starlark type", row)
	}
	for _, enabled := range []bool{false, true} {
		ctx := buildUpdateRequest(t, map[string]any{"enabled": enabled})
		ctx.SetUserValue("name", "untyped")
		h.updatePlugin(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("enabled=%t: expected 200, got %d: %s", enabled, ctx.Response.StatusCode(), ctx.Response.Body())
		}
		if store.written == nil || store.written.Source == nil || *store.written.Source != testStarlarkScript {
			t.Fatalf("enabled=%t: written row = %+v, want the script kept", enabled, store.written)
		}
	}
	// A row stored before the type was inferred keeps its script too.
	legacy := starlarkRow("legacy", testStarlarkScript)
	legacy.Type = nil
	store = &rowCapturingStore{capturePluginsStore: capturePluginsStore{existingPlugin: legacy}}
	h = &PluginsHandler{manager: loader, configStore: store}
	ctx = buildUpdateRequest(t, map[string]any{"enabled": false})
	ctx.SetUserValue("name", "legacy")
	h.updatePlugin(ctx)
	if store.written == nil || store.written.Source == nil || *store.written.Source != testStarlarkScript {
		t.Fatalf("legacy row: written = %+v, want the script kept", store.written)
	}
}

// TestUpdatePlugin_StarlarkPathPluginKeepsItsKind pins that an update sending only the path a
// Starlark plugin already has (as the dashboard does on a toggle) keeps it a Starlark plugin with
// its sha256 pin and limits, that a new path drops the pin, and that naming another kind takes
// nothing from the stored row.
func TestUpdatePlugin_StarlarkPathPluginKeepsItsKind(t *testing.T) {
	SetLogger(&mockLogger{})
	starlarkType, goType := schemas.CustomPluginTypeStarlark, schemas.CustomPluginTypeGo
	path, pin := "/opt/plugins/guard.star", strings.Repeat("a", 64)
	row := func() *configstoreTables.TablePlugin {
		return &configstoreTables.TablePlugin{Name: "guard", IsCustom: true, Type: &starlarkType, Path: &path, SHA256: &pin,
			StarlarkLimits: &schemas.StarlarkPluginLimits{MaxSteps: 7000}, Config: map[string]any{}}
	}
	for name, tc := range map[string]struct {
		body     map[string]any
		wantKind schemas.CustomPluginType
		wantPath string
		wantPin  bool
	}{
		"same path":       {map[string]any{"enabled": true, "path": path}, starlarkType, path, true},
		"no path":         {map[string]any{"enabled": true}, starlarkType, path, true},
		"new path":        {map[string]any{"enabled": true, "path": "/opt/plugins/other.star"}, starlarkType, "/opt/plugins/other.star", false},
		"switch to a .so": {map[string]any{"enabled": true, "type": "go", "path": "/opt/plugins/guard.so"}, goType, "/opt/plugins/guard.so", false},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rowCapturingStore{capturePluginsStore: capturePluginsStore{existingPlugin: row()}}
			loader := &reloadingPluginManager{}
			h := &PluginsHandler{manager: loader, configStore: store}
			ctx := buildUpdateRequest(t, tc.body)
			ctx.SetUserValue("name", "guard")
			h.updatePlugin(ctx)
			if ctx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
			}
			if !slices.Equal(loader.reloaded, []string{"guard"}) || store.written == nil {
				t.Fatalf("reloaded = %v, written = %+v, want one saved row brought into memory", loader.reloaded, store.written)
			}
			w := store.written
			got := &schemas.PluginSource{Type: w.Type, Path: w.Path, Source: w.Source, SHA256: w.SHA256, StarlarkLimits: w.StarlarkLimits}
			if got.Kind() != tc.wantKind || got.Path == nil || *got.Path != tc.wantPath || (got.SHA256 != nil) != tc.wantPin {
				t.Fatalf("saved kind=%s path=%v sha256=%v, want %s %s pin=%v", got.Kind(), got.Path, got.SHA256, tc.wantKind, tc.wantPath, tc.wantPin)
			}
			if tc.wantKind == starlarkType && (got.StarlarkLimits == nil || got.StarlarkLimits.MaxSteps != 7000) {
				t.Fatalf("limits = %+v, want the stored limits", got.StarlarkLimits)
			}
			if tc.wantKind == goType && got.StarlarkLimits != nil {
				t.Fatalf("a .so plugin took the Starlark limits: %+v", got.StarlarkLimits)
			}
		})
	}
}

func TestAuditPluginRecordsAScriptByDigestOnly(t *testing.T) {
	h := &PluginsHandler{manager: noopPluginManager{}}
	snap := string(h.auditPlugin(starlarkRow("scripted", "TOKEN = 'sk-in-script'\n")))
	if strings.Contains(snap, "sk-in-script") {
		t.Fatalf("audit snapshot carries the script text: %s", snap)
	}
	if !strings.Contains(snap, `"source_sha256":"`) || !strings.Contains(snap, `"source_bytes":23`) {
		t.Fatalf("audit snapshot = %s, want the script's digest and size", snap)
	}
}
