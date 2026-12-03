package lib

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/maximhq/bifrost/framework/logstore"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// loadLocalSchema reads the local config.schema.json for use in tests,
// avoiding remote fetches during test execution.
func loadLocalSchema(t *testing.T) []byte {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get current file path")
	}
	schemaPath := filepath.Join(filepath.Dir(filename), "..", "..", "config.schema.json")
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read config.schema.json: %v", err)
	}
	return data
}

func TestValidateConfigSchema_ValidConfig(t *testing.T) {
	// Minimal valid config matching the schema
	validConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "default",
						"value": "sk-test-key",
						"weight": 1.0,
						"models": ["gpt-4"]
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_AgentOAuthRequiresCompleteConfig(t *testing.T) {
	validConfig := `{
		"agents": [{
			"name": "oauth-agent",
			"agent_card_url": "https://agent.example/.well-known/agent-card.json",
			"runtime_auth": {
				"type": "oauth",
				"oauth": {
					"token_url": "https://auth.example/token",
					"client_id": "client-id",
					"client_secret": "client-secret"
				}
			}
		}]
	}`
	if err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected complete Agent OAuth config to pass validation: %v", err)
	}

	invalidConfigs := map[string]string{
		"missing oauth object": strings.Replace(validConfig, `,
				"oauth": {
					"token_url": "https://auth.example/token",
					"client_id": "client-id",
					"client_secret": "client-secret"
				}`, "", 1),
		"empty oauth object": strings.Replace(validConfig, `"oauth": {
					"token_url": "https://auth.example/token",
					"client_id": "client-id",
					"client_secret": "client-secret"
				}`, `"oauth": {}`, 1),
		"missing client ID": strings.Replace(validConfig, `
					"client_id": "client-id",`, "", 1),
		"missing client secret": strings.Replace(validConfig, `
					"client_secret": "client-secret"`, "", 1),
		"missing OAuth endpoint": strings.Replace(validConfig, `
					"token_url": "https://auth.example/token",`, "", 1),
		"environment reference endpoint": strings.Replace(validConfig,
			"https://auth.example/token", "env.OAUTH_TOKEN_URL", 1),
		"vault reference endpoint": strings.Replace(validConfig,
			"https://auth.example/token", "vault.oauth-token-url", 1),
		"non-HTTP endpoint": strings.Replace(validConfig,
			"https://auth.example/token", "ftp://auth.example/token", 1),
		"endpoint with userinfo": strings.Replace(validConfig,
			"https://auth.example/token", "https://user:pass@auth.example/token", 1),
		"endpoint without host": strings.Replace(validConfig,
			"https://auth.example/token", "https:///token", 1),
		"malformed endpoint": strings.Replace(validConfig,
			"https://auth.example/token", "not-a-url", 1),
	}
	for name, config := range invalidConfigs {
		t.Run(name, func(t *testing.T) {
			if err := ValidateConfigSchema([]byte(config), loadLocalSchema(t)); err == nil {
				t.Fatal("expected incomplete Agent OAuth config to fail validation")
			}
		})
	}
}

func TestValidateConfigSchema_AgentOAuthRejectsUnknownFields(t *testing.T) {
	validConfig := `{
		"agents": [{
			"name": "oauth-agent",
			"agent_card_url": "https://agent.example/.well-known/agent-card.json",
			"runtime_auth": {
				"type": "oauth",
				"oauth": {
					"token_url": "https://auth.example/token",
					"client_id": "client-id",
					"client_secret": "client-secret",
					"scopes": ["agent.invoke"],
					"resource": "https://agent.example"
				}
			}
		}]
	}`
	if err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected documented Agent OAuth fields to pass validation: %v", err)
	}

	invalidConfig := strings.Replace(validConfig, `"client_secret": "client-secret"`, `"client_secert": "client-secret"`, 1)
	if err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t)); err == nil {
		t.Fatal("expected an unknown Agent OAuth field to fail validation")
	}
}

// TestValidateConfigSchema_WarpSection: the warp section takes every Warp settings field, topics
// included, and refuses values the settings page would refuse.
// TestValidateConfigSchema_GlobalProxyTypes: the file accepts the global proxy types the
// settings endpoint accepts (http, socks5) and still refuses tcp, which has no dialer.
func TestValidateConfigSchema_GlobalProxyTypes(t *testing.T) {
	for _, tc := range []struct {
		proxyType string
		valid     bool
	}{
		{"http", true},
		{"socks5", true},
		{"tcp", false},
	} {
		t.Run(tc.proxyType, func(t *testing.T) {
			config := `{"proxy_config": {"enabled": true, "type": "` + tc.proxyType + `", "url": "socks5://10.0.0.5:1080", "enable_for_inference": true}}`
			err := ValidateConfigSchema([]byte(config), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Fatalf("expected proxy_config.type %q to pass validation: %v", tc.proxyType, err)
			}
			if !tc.valid && err == nil {
				t.Fatalf("expected proxy_config.type %q to fail validation", tc.proxyType)
			}
		})
	}
}

// TestValidateConfigSchema_RelayBodyOverrides pins that body_overrides is accepted on a relay and a
// route with any JSON value, and that a key the relay would refuse (path syntax, an array index) is
// refused when config.json loads.
func TestValidateConfigSchema_RelayBodyOverrides(t *testing.T) {
	relay := func(endpoint, route string) string {
		return `{"relays": [{"name": "tavily", "base_url": "https://api.tavily.com", "auth": {"type": "bearer"}, "credential": {"value": "tvly-x"},
			"body_overrides": ` + endpoint + `, "routes": [{"method": "POST", "path": "/search", "body_overrides": ` + route + `}]}]}`
	}
	for _, tc := range []struct {
		name     string
		endpoint string
		route    string
		valid    bool
	}{
		{"any JSON values", `{"include_usage": true}`, `{"options.depth": "advanced", "limits": {"max": 3}, "tags": [1], "x": null, "max_results": 5}`, true},
		{"hyphen and digits inside a key", `{"x-trace-2": "a"}`, `{"v2.flag": true}`, true},
		{"array index", `{}`, `{"items.0": 1}`, false},
		{"path syntax", `{"items.#.id": 1}`, `{}`, false},
		{"empty segment", `{"a..b": 1}`, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(relay(tc.endpoint, tc.route)), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Fatalf("expected body_overrides to pass validation: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected body_overrides to fail validation")
			}
		})
	}
}

// TestValidateConfigSchema_ObjectStorageTags pins that the schema rejects the tag specs the loader refuses,
// in every table.
func TestValidateConfigSchema_ObjectStorageTags(t *testing.T) {
	for _, table := range []string{"logs", "mcp_logs", "agent_logs", "relay_logs"} {
		for _, tc := range []struct {
			name  string
			tag   string
			valid bool
		}{
			{"field", `{"key": "team", "field": "status"}`, true},
			{"literal value", `{"key": "team", "value": "platform"}`, true},
			{"env value", `{"key": "env", "value": "env.DEPLOY_ENV"}`, true},
			{"neither field nor value", `{"key": "team"}`, false},
			{"both field and value", `{"key": "team", "field": "status", "value": "platform"}`, false},
			{"empty key", `{"key": "", "field": "status"}`, false},
			{"blank key", `{"key": "   ", "field": "status"}`, false},
			{"aws prefix", `{"key": "AWS:team", "value": "x"}`, false},
			{"value over the limit", `{"key": "team", "value": "` + strings.Repeat("v", 257) + `"}`, false},
			{"allowed punctuation", `{"key": "cost+center=a.b_c:d/e@f-g", "value": "a b+c=d.e_f:g/h@i-j"}`, true},
			{"unicode key", `{"key": "équipe", "value": "plateforme"}`, true},
			{"hash in key", `{"key": "cost#center", "value": "platform"}`, false},
			{"comma in value", `{"key": "team", "value": "a,b"}`, false},
			{"tab in key", "{\"key\": \"cost\\tcenter\", \"value\": \"x\"}", false},
			{"unknown field", `{"key": "team", "field": "typo_provider"}`, false},
		} {
			t.Run(table+"/"+tc.name, func(t *testing.T) {
				config := `{"client": {"object_storage_tags": {"` + table + `": [` + tc.tag + `]}}}`
				err := ValidateConfigSchema([]byte(config), loadLocalSchema(t))
				if tc.valid && err != nil {
					t.Fatalf("expected the tag to pass validation: %v", err)
				}
				if !tc.valid && err == nil {
					t.Fatal("expected the tag to fail validation")
				}
			})
		}
	}
}

// TestValidateConfigSchema_ObjectStorageTagFieldsMatchTheCatalog pins each table's field list in the schema to the
// loader's catalog: every catalog field passes on its own table, and a field of another table fails.
func TestValidateConfigSchema_ObjectStorageTagFieldsMatchTheCatalog(t *testing.T) {
	catalog := logstore.ObjectStorageTagCatalog()
	validate := func(table, field string) error {
		config := `{"client": {"object_storage_tags": {"` + table + `": [{"key": "k", "field": "` + field + `"}]}}}`
		return ValidateConfigSchema([]byte(config), loadLocalSchema(t))
	}
	for table, entry := range catalog {
		own := make(map[string]bool, len(entry.Fields))
		for _, f := range entry.Fields {
			own[f.Name] = true
			if err := validate(table, f.Name); err != nil {
				t.Errorf("%s field %s fails schema validation: %v", table, f.Name, err)
			}
		}
		for other, otherEntry := range catalog {
			for _, f := range otherEntry.Fields {
				if !own[f.Name] && validate(table, f.Name) == nil {
					t.Errorf("%s accepts %s, a field of %s only", table, f.Name, other)
				}
			}
		}
	}
}

// TestValidateConfigSchema_NoWorkloadIdentityMappings pins that config.json holds no
// workload identity mappings: workloads are mapped to service accounts in the dashboard or
// through the API, and only the trusted issuers live in the file, on the SSO provider.
func TestValidateConfigSchema_NoWorkloadIdentityMappings(t *testing.T) {
	config := `{"workload_identity": {"mappings": [{"name": "CI", "platform": "entra", "object_id": "5b1e2c7a", "service_account": "svc-ci"}]}}`
	if err := ValidateConfigSchema([]byte(config), loadLocalSchema(t)); err == nil {
		t.Fatal("expected a top-level workload_identity section to fail validation")
	}
}

func TestValidateConfigSchema_WarpSection(t *testing.T) {
	validConfig := `{
		"warp": {
			"enabled": true,
			"provider": "anthropic",
			"model": "claude-sonnet-5-5",
			"api_key_id": "warp-key",
			"additional_models": [{"provider": "openai", "model": "gpt-4o", "api_key_id": "other-key"}],
			"max_iterations": 8,
			"request_timeout_seconds": 120,
			"history_retention_days": 30,
			"system_prompt_suffix": "prod keys start with prod-",
			"temperature": 0,
			"reasoning_effort": "low",
			"embedding_provider": "openai",
			"embedding_model": "text-embedding-3-small",
			"embedding_api_key_id": "embed-key",
			"embedding_dimension": 1536,
			"log_vector_store_namespace": "BifrostWarpLogs",
			"semantic_search_threshold": 0.5,
			"semantic_search_limit": 10,
			"topic_discovery_min_requests": 100
		}
	}`
	if err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected a complete warp section to pass validation: %v", err)
	}

	for name, replacement := range map[string][2]string{
		"unknown field":                     {`"model": "claude-sonnet-5-5"`, `"modle": "claude-sonnet-5-5"`},
		"one iteration":                     {`"max_iterations": 8`, `"max_iterations": 1`},
		"temperature above 2":               {`"temperature": 0`, `"temperature": 2.5`},
		"unknown reasoning effort":          {`"reasoning_effort": "low"`, `"reasoning_effort": "extreme"`},
		"negative similarity threshold":     {`"semantic_search_threshold": 0.5`, `"semantic_search_threshold": -0.1`},
		"negative semantic match limit":     {`"semantic_search_limit": 10`, `"semantic_search_limit": -1`},
		"too many semantic matches":         {`"semantic_search_limit": 10`, `"semantic_search_limit": 26`},
		"topic threshold below the minimum": {`"topic_discovery_min_requests": 100`, `"topic_discovery_min_requests": 9`},
		"topic threshold above the maximum": {`"topic_discovery_min_requests": 100`, `"topic_discovery_min_requests": 20001`},
		"additional model without a model":  {`"model": "gpt-4o", `, ``},
		"enabled without a provider":        {`"provider": "anthropic",`, ``},
		"enabled without a model":           {`"model": "claude-sonnet-5-5",`, ``},
	} {
		invalidConfig := strings.Replace(validConfig, replacement[0], replacement[1], 1)
		if invalidConfig == validConfig {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t)); err == nil {
			t.Errorf("%s: expected the warp section to fail validation", name)
		}
	}

	// Zero is what the settings API reads as "reset to the default", so it
	// validates here too. Embedding fields are not required by the schema: an
	// omitted one keeps its stored value, and runtime validation decides
	// whether the result can be enabled. A disabled section needs no model.
	for name, config := range map[string]string{
		"zero search and topic settings": `{"warp": {"enabled": true, "provider": "anthropic", "model": "claude-sonnet-5-5", "semantic_search_threshold": 0, "semantic_search_limit": 0, "topic_discovery_min_requests": 0}}`,
		"enabled without embedding":      `{"warp": {"enabled": true, "provider": "anthropic", "model": "claude-sonnet-5-5"}}`,
		"disabled without a model":       `{"warp": {"enabled": false}}`,
		"enabled left out":               `{"warp": {"system_prompt_suffix": "x"}}`,
	} {
		if err := ValidateConfigSchema([]byte(config), loadLocalSchema(t)); err != nil {
			t.Errorf("%s: expected the warp section to pass validation: %v", name, err)
		}
	}
}

// TestValidateConfigSchema_WarpSectionCoversEverySetting: every field the Warp settings API takes is
// declared in the schema, so a setting added to the page cannot be left out of config.json.
func TestValidateConfigSchema_WarpSectionCoversEverySetting(t *testing.T) {
	var schema struct {
		Defs map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(loadLocalSchema(t), &schema); err != nil {
		t.Fatalf("failed to parse config.schema.json: %v", err)
	}
	declared := schema.Defs["warp_config"].Properties
	// Warp's configuration tools need the Bifrost MCP, which is not released yet, so
	// the schema does not advertise their setting.
	unadvertised := map[string]bool{"management_writes": true}
	inputType := reflect.TypeOf(warp.ConfigInput{})
	fields := map[string]bool{}
	for i := range inputType.NumField() {
		name, _, _ := strings.Cut(inputType.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" || unadvertised[name] {
			continue
		}
		fields[name] = true
		if _, ok := declared[name]; !ok {
			t.Errorf("warp.ConfigInput field %q is missing from $defs.warp_config in config.schema.json", name)
		}
	}
	for name := range declared {
		if !fields[name] {
			t.Errorf("$defs.warp_config declares %q, which warp.ConfigInput does not take", name)
		}
	}
}

// TestValidateConfigSchema_LogsStoreObjectStorageRoutes checks that a route
// with a guardrail match and its own bucket validates, and that an empty
// match or criterion, an unknown outcome or a missing bucket is rejected.
func TestValidateConfigSchema_LogsStoreObjectStorageRoutes(t *testing.T) {
	const valid = `{
		"logs_store": {
			"enabled": true,
			"type": "sqlite",
			"config": {"path": "./logs.db"},
			"object_storage": {"type": "s3", "bucket": "logs"},
			"object_storage_routes": [
				{
					"name": "guardrail-flagged",
					"match": {"guardrail_outcomes": ["blocked", "redacted"], "guardrail_phases": ["input", "output"]},
					"object_storage": {"type": "s3", "bucket": "quarantine", "format": "parquet"}
				},
				{
					"name": "rate-limits",
					"match": {"error_types": ["rate_limit_error"], "status_codes": [429]},
					"object_storage": {"type": "gcs", "bucket": {"value": "", "ref": "env.ERRORS_BUCKET", "type": "env"}}
				},
				{
					"name": "azure-copy",
					"match": {"request_types": ["chat_completion"]},
					"object_storage": {"type": "azure", "bucket": {"value": "copies", "type": "plain_text"}, "endpoint": "https://acct.blob.core.windows.net"}
				},
				{
					"name": "legacy-env",
					"match": {"status_codes": [500]},
					"object_storage": {"type": "s3", "bucket": {"value": "env.LEGACY_BUCKET", "env_var": "env.LEGACY_BUCKET", "from_env": true}}
				}
			]
		}
	}`
	if err := ValidateConfigSchema([]byte(valid), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected routes to validate, got: %v", err)
	}

	invalid := map[string]string{
		"empty match":     `{"name": "r", "match": {}, "object_storage": {"type": "s3", "bucket": "b"}}`,
		"empty criterion": `{"name": "r", "match": {"status_codes": []}, "object_storage": {"type": "s3", "bucket": "b"}}`,
		"unknown outcome": `{"name": "r", "match": {"guardrail_outcomes": ["block"]}, "object_storage": {"type": "s3", "bucket": "b"}}`,
		"unknown field":   `{"name": "r", "match": {"guardrail_outcome": ["blocked"]}, "object_storage": {"type": "s3", "bucket": "b"}}`,
		"missing bucket":  `{"name": "r", "match": {"guardrail_outcomes": ["blocked"]}}`,
		"empty bucket":    `{"name": "r", "match": {"guardrail_outcomes": ["blocked"]}, "object_storage": {"type": "s3", "bucket": {"value": ""}}}`,
		"empty gcs":       `{"name": "r", "match": {"guardrail_outcomes": ["blocked"]}, "object_storage": {"type": "gcs", "bucket": {"value": "", "type": "plain_text"}}}`,
		"bad name":        `{"name": "Bad Name", "match": {"guardrail_outcomes": ["blocked"]}, "object_storage": {"type": "s3", "bucket": "b"}}`,
		"env no flag":     `{"name": "r", "match": {"status_codes": [500]}, "object_storage": {"type": "s3", "bucket": {"value": "", "env_var": "BUCKET"}}}`,
		"env flag false":  `{"name": "r", "match": {"status_codes": [500]}, "object_storage": {"type": "s3", "bucket": {"value": "", "env_var": "BUCKET", "from_env": false}}}`,
		"gcs env no flag": `{"name": "r", "match": {"status_codes": [500]}, "object_storage": {"type": "gcs", "bucket": {"value": "", "env_var": "BUCKET"}}}`,
	}
	for name, route := range invalid {
		t.Run(name, func(t *testing.T) {
			config := `{"logs_store": {"enabled": true, "type": "sqlite", "config": {"path": "./logs.db"}, "object_storage_routes": [` + route + `]}}`
			if err := ValidateConfigSchema([]byte(config), loadLocalSchema(t)); err == nil {
				t.Fatal("expected the route to be rejected")
			}
		})
	}
}

func TestValidateConfigSchema_EmptyObject(t *testing.T) {
	// Empty object should be valid (all properties are optional)
	emptyConfig := `{}`

	err := ValidateConfigSchema([]byte(emptyConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected empty config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_CustomSchemaURL(t *testing.T) {
	schema := loadLocalSchema(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(schema)
	}))
	t.Cleanup(server.Close)
	t.Setenv(ConfigSchemaURLEnv, "")

	config := []byte(`{"$schema":"` + server.URL + `"}`)
	err := ValidateConfigSchema(config)
	if err != nil {
		t.Errorf("expected schema to load from the config's custom $schema URL, got error: %v", err)
	}
}

func TestValidateConfigSchema_CustomSchemaURL_HTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	t.Setenv(ConfigSchemaURLEnv, "")

	config := []byte(`{"$schema":"` + server.URL + `"}`)
	err := ValidateConfigSchema(config)
	if err == nil {
		t.Fatal("expected a non-2xx schema response to fail")
	}
	if !strings.Contains(err.Error(), "failed to get config schema from") {
		t.Errorf("expected load error to name the schema location, got: %v", err)
	}
}

func TestValidateConfigSchema_CustomSchemaFilePath(t *testing.T) {
	schemaPath := filepath.Join(t.TempDir(), "config.schema.json")
	if err := os.WriteFile(schemaPath, loadLocalSchema(t), 0644); err != nil {
		t.Fatalf("failed to write temp schema: %v", err)
	}
	t.Setenv(ConfigSchemaURLEnv, schemaPath)

	err := ValidateConfigSchema([]byte(`{"$schema":"/opt/bifrost/config.schema.json"}`))
	if err != nil {
		t.Errorf("expected custom schema filesystem path to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_ConfigSchemaFilePath(t *testing.T) {
	schemaPath := filepath.Join(t.TempDir(), "config.schema.json")
	if err := os.WriteFile(schemaPath, loadLocalSchema(t), 0644); err != nil {
		t.Fatalf("failed to write temp schema: %v", err)
	}
	oldCandidates := localSchemaCandidates
	localSchemaCandidates = nil
	t.Cleanup(func() { localSchemaCandidates = oldCandidates })

	config := []byte(`{"$schema":"` + schemaPath + `"}`)
	err := ValidateConfigSchema(config)
	if err != nil {
		t.Errorf("expected config $schema filesystem path to load schema, got error: %v", err)
	}
}

func TestValidateConfigSchema_FileURL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "schema dir") // space exercises percent-decoding
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	schemaPath := filepath.Join(dir, "config.schema.json")
	if err := os.WriteFile(schemaPath, loadLocalSchema(t), 0644); err != nil {
		t.Fatalf("failed to write temp schema: %v", err)
	}
	fileURL := "file://" + strings.ReplaceAll(schemaPath, " ", "%20")
	t.Setenv(ConfigSchemaURLEnv, fileURL)

	err := ValidateConfigSchema([]byte(`{"$schema":"/opt/bifrost/config.schema.json"}`))
	if err != nil {
		t.Errorf("expected file:// schema URL to load schema from filesystem, got error: %v", err)
	}
}

func TestFilePathFromSchemaLocation(t *testing.T) {
	cases := map[string]string{
		"/opt/bifrost/config.schema.json":               "/opt/bifrost/config.schema.json",
		"file:///opt/bifrost/config.schema.json":        "/opt/bifrost/config.schema.json",
		"file://localhost/opt/config.schema.json":       "/opt/config.schema.json",
		"file:///opt/my%20dir/config.schema.json":       "/opt/my dir/config.schema.json",
		"https://www.getbifrost.ai/schema-as-path-only": "https://www.getbifrost.ai/schema-as-path-only",
	}
	for input, want := range cases {
		if got := filePathFromSchemaLocation(input); got != want {
			t.Errorf("filePathFromSchemaLocation(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestValidateConfigSchema_InvalidJSON(t *testing.T) {
	invalidJSON := `{invalid json`

	err := ValidateConfigSchema([]byte(invalidJSON), loadLocalSchema(t))
	if err == nil {
		t.Error("expected invalid JSON to fail validation")
	}
	if !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("expected error to mention 'invalid JSON', got: %v", err)
	}
}

func TestValidateConfigSchema_InvalidType(t *testing.T) {
	// client.initial_pool_size should be an integer, not a string
	invalidConfig := `{
		"client": {
			"initial_pool_size": "not-a-number"
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config with wrong type to fail validation")
	}
}

func TestValidateConfigSchema_InvalidEnum(t *testing.T) {
	// vector_store.type must be one of: weaviate, redis, qdrant, pinecone
	invalidConfig := `{
		"vector_store": {
			"enabled": true,
			"type": "invalid-store-type"
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config with invalid enum value to fail validation")
	}
}

func TestValidateConfigSchema_MissingRequiredField(t *testing.T) {
	// governance.budgets items require id, max_limit, and reset_duration
	invalidConfig := `{
		"governance": {
			"budgets": [
				{
					"id": "budget-1"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing required fields to fail validation")
	}
}

func TestValidateConfigSchema_ValidGovernanceConfig(t *testing.T) {
	validConfig := `{
		"governance": {
			"budgets": [
				{
					"id": "budget-1",
					"max_limit": 100.0,
					"reset_duration": "1d"
				}
			],
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Key",
					"value": "vk_test123"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid governance config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_ValidClientConfig(t *testing.T) {
	// allowed_origins with "*" or URI strings (but not both in same array according to oneOf)
	validConfig := `{
		"client": {
			"initial_pool_size": 500,
			"drop_excess_requests": true,
			"enable_logging": true,
			"log_retention_days": 30,
			"allowed_origins": ["https://example.com"]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid client config to pass validation, got error: %v", err)
	}
}

// TestValidateConfigSchema_ClaudeCodeGatewayManagedSettings pins that managed_settings accepts
// null (no policy, what Go writes for an unset value), {} (empty policy) and a policy object.
func TestValidateConfigSchema_ClaudeCodeGatewayManagedSettings(t *testing.T) {
	cfg := func(managed string) []byte {
		return []byte(`{"client": {"oauth2_server_config": {"issuer_url": "https://bifrost.example.com",
			"gateways": {"claude_code": {"enabled": true, "managed_settings": ` + managed + `}}}}}`)
	}
	for _, valid := range []string{`null`, `{}`, `{"permissions": {"deny": ["Bash(rm:*)"]}}`} {
		if err := ValidateConfigSchema(cfg(valid), loadLocalSchema(t)); err != nil {
			t.Errorf("managed_settings %s must be valid, got: %v", valid, err)
		}
	}
	if err := ValidateConfigSchema(cfg(`"not an object"`), loadLocalSchema(t)); err == nil {
		t.Error("a string managed_settings must be rejected")
	}
}

// TestValidateConfigSchema_ClaudeCodeGatewayTelemetryDestinations pins that enabled telemetry
// needs at least one destination, as the config validator does; disabled telemetry needs none.
func TestValidateConfigSchema_ClaudeCodeGatewayTelemetryDestinations(t *testing.T) {
	cfg := func(telemetry string) []byte {
		return []byte(`{"client": {"oauth2_server_config": {"issuer_url": "https://bifrost.example.com",
			"gateways": {"claude_code": {"enabled": true, "telemetry": ` + telemetry + `}}}}}`)
	}
	for _, invalid := range []string{`{"enabled": true}`, `{"enabled": true, "destinations": []}`} {
		if err := ValidateConfigSchema(cfg(invalid), loadLocalSchema(t)); err == nil {
			t.Errorf("telemetry %s must be rejected", invalid)
		}
	}
	for _, valid := range []string{`{"enabled": false}`, `{"enabled": true, "destinations": [{"endpoint": "https://otel.example.com"}]}`} {
		if err := ValidateConfigSchema(cfg(valid), loadLocalSchema(t)); err != nil {
			t.Errorf("telemetry %s must be valid, got: %v", valid, err)
		}
	}
}

func TestValidateConfigSchema_InvalidMinimum(t *testing.T) {
	// initial_pool_size has minimum: 1
	invalidConfig := `{
		"client": {
			"initial_pool_size": 0
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config with value below minimum to fail validation")
	}
}

// =============================================================================
// Provider Key Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_ProviderKey_Valid(t *testing.T) {
	// Valid provider key with all required fields: name, value, weight
	validConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "my-key",
						"value": "sk-test-key-12345",
						"weight": 1.0
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid provider key config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_ProviderKey_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"value": "sk-test-key-12345",
						"weight": 1.0
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in provider key to fail validation")
	}
}

func TestValidateConfigSchema_ProviderKey_MissingWeight(t *testing.T) {
	// Missing required field: weight
	invalidConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "my-key",
						"value": "sk-test-key-12345"
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'weight' in provider key to fail validation")
	}
}

// =============================================================================
// Governance Budget Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_Budget_Valid(t *testing.T) {
	// Valid budget with all required fields: id, max_limit, reset_duration
	validConfig := `{
		"governance": {
			"budgets": [
				{
					"id": "budget-1",
					"max_limit": 100.0,
					"reset_duration": "30d"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid budget config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_Budget_MissingId(t *testing.T) {
	// Missing required field: id
	invalidConfig := `{
		"governance": {
			"budgets": [
				{
					"max_limit": 100.0,
					"reset_duration": "30d"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'id' in budget to fail validation")
	}
}

func TestValidateConfigSchema_Budget_MissingMaxLimit(t *testing.T) {
	// Missing required field: max_limit
	invalidConfig := `{
		"governance": {
			"budgets": [
				{
					"id": "budget-1",
					"reset_duration": "30d"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'max_limit' in budget to fail validation")
	}
}

func TestValidateConfigSchema_Budget_MissingResetDuration(t *testing.T) {
	// Missing required field: reset_duration
	invalidConfig := `{
		"governance": {
			"budgets": [
				{
					"id": "budget-1",
					"max_limit": 100.0
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'reset_duration' in budget to fail validation")
	}
}

// =============================================================================
// Governance Rate Limit Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_RateLimit_Valid(t *testing.T) {
	// Valid rate limit with required field: id
	validConfig := `{
		"governance": {
			"rate_limits": [
				{
					"id": "rate-limit-1",
					"token_max_limit": 10000,
					"token_reset_duration": "1h"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid rate limit config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_RateLimit_MissingId(t *testing.T) {
	// Missing required field: id
	invalidConfig := `{
		"governance": {
			"rate_limits": [
				{
					"token_max_limit": 10000,
					"token_reset_duration": "1h"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'id' in rate limit to fail validation")
	}
}

// =============================================================================
// Governance Customer Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_Customer_Valid(t *testing.T) {
	// Valid customer with all required fields: id, name
	validConfig := `{
		"governance": {
			"customers": [
				{
					"id": "customer-1",
					"name": "Acme Corp"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid customer config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_Customer_MissingId(t *testing.T) {
	// Missing required field: id
	invalidConfig := `{
		"governance": {
			"customers": [
				{
					"name": "Acme Corp"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'id' in customer to fail validation")
	}
}

func TestValidateConfigSchema_Customer_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"governance": {
			"customers": [
				{
					"id": "customer-1"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in customer to fail validation")
	}
}

// =============================================================================
// Governance Team Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_Team_Valid(t *testing.T) {
	// Valid team with all required fields: id, name
	validConfig := `{
		"governance": {
			"teams": [
				{
					"id": "team-1",
					"name": "Engineering"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid team config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_Team_MissingId(t *testing.T) {
	// Missing required field: id
	invalidConfig := `{
		"governance": {
			"teams": [
				{
					"name": "Engineering"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'id' in team to fail validation")
	}
}

func TestValidateConfigSchema_Team_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"governance": {
			"teams": [
				{
					"id": "team-1"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in team to fail validation")
	}
}

// =============================================================================
// Governance Virtual Key Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_VirtualKey_Valid(t *testing.T) {
	// Valid virtual key with all required fields: id, name, value
	validConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Virtual Key",
					"value": "vk_test_123456"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid virtual key config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_VirtualKey_MissingId(t *testing.T) {
	// Missing required field: id
	invalidConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"name": "Test Virtual Key",
					"value": "vk_test_123456"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'id' in virtual key to fail validation")
	}
}

func TestValidateConfigSchema_VirtualKey_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"value": "vk_test_123456"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in virtual key to fail validation")
	}
}

// =============================================================================
// Virtual Key Provider Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_VirtualKeyProviderConfig_Valid(t *testing.T) {
	// Valid virtual key provider config with required field: provider
	validConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Virtual Key",
					"value": "vk_test_123456",
					"provider_configs": [
						{
							"provider": "openai"
						}
					]
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid virtual key provider config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_VirtualKeyProviderConfig_MissingProvider(t *testing.T) {
	// Missing required field: provider
	invalidConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Virtual Key",
					"value": "vk_test_123456",
					"provider_configs": [
						{
							"weight": 1.0
						}
					]
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'provider' in virtual key provider config to fail validation")
	}
}

// =============================================================================
// Virtual Key MCP Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_VirtualKeyMCPConfig_Valid(t *testing.T) {
	// Valid virtual key MCP config identifying the MCP client by mcp_client_id (DB form)
	validConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Virtual Key",
					"value": "vk_test_123456",
					"mcp_configs": [
						{
							"mcp_client_id": 1
						}
					]
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid virtual key MCP config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_VirtualKeyMCPConfig_ValidWithClientName(t *testing.T) {
	// Valid virtual key MCP config identifying the MCP client by mcp_client_name
	// (config-file form — resolved to mcp_client_id at startup). Either identifier
	// alone is sufficient; neither is required at the JSON Schema level.
	validConfig := `{
		"governance": {
			"virtual_keys": [
				{
					"id": "vk-1",
					"name": "Test Virtual Key",
					"value": "vk_test_123456",
					"mcp_configs": [
						{
							"mcp_client_name": "my-mcp-client",
							"tools_to_execute": ["tool1"]
						}
					]
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected virtual key MCP config with mcp_client_name to pass validation, got error: %v", err)
	}
}

// =============================================================================
// MCP Client Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_MCPClientConfig_Valid_Stdio(t *testing.T) {
	// Valid MCP client config with stdio connection type
	validConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "stdio",
					"stdio_config": {
						"command": "/usr/bin/my-tool"
					}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid MCP client config (stdio) to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_MCPClientConfig_Valid_Sse(t *testing.T) {
	// Valid MCP client config with sse connection type
	validConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "sse",
					"connection_string": "http://localhost:8080"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid MCP client config (sse) to pass validation, got error: %v", err)
	}
}

// TestValidateConfigSchema_MCPClientConfig_ClientCredentialsTransports: client_credentials is a
// shared credential, so SSE takes it like HTTP; a STDIO subprocess has nothing to send it to.
func TestValidateConfigSchema_MCPClientConfig_ClientCredentialsTransports(t *testing.T) {
	client := func(transport string) string {
		target := `"connection_string": "https://mcp.example.com/mcp"`
		if transport == "stdio" {
			target = `"stdio_config": {"command": "npx", "args": []}`
		}
		return `{"mcp": {"client_configs": [{"name": "cc", "connection_type": "` + transport + `", ` + target +
			`, "auth_type": "client_credentials", "client_credentials": {"client_id": "svc", "client_secret": "env.CC_SECRET"}}]}}`
	}
	for _, transport := range []string{"http", "sse"} {
		if err := ValidateConfigSchema([]byte(client(transport)), loadLocalSchema(t)); err != nil {
			t.Errorf("expected client_credentials on %s to pass validation, got error: %v", transport, err)
		}
	}
	if err := ValidateConfigSchema([]byte(client("stdio")), loadLocalSchema(t)); err == nil {
		t.Error("expected client_credentials on stdio to fail validation")
	}
}

// TestValidateConfigSchema_MCPClientConfig_ClientCredentialsBlock: the schema refuses what
// MCPClientCredentialsConfig.Validate refuses: no credential or both, auth_method without a
// secret, and key_id, signing_algorithm or assertion_audience without a private key. Empty
// optional settings stay valid.
func TestValidateConfigSchema_MCPClientConfig_ClientCredentialsBlock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block string
		valid bool
	}{
		{"secret only", `"client_id": "svc", "client_secret": "s"`, true},
		{"key only", `"client_id": "svc", "private_key": "pem"`, true},
		{"no credential", `"client_id": "svc"`, false},
		{"both credentials", `"client_id": "svc", "client_secret": "s", "private_key": "pem"`, false},
		{"secret with auth_method", `"client_id": "svc", "client_secret": "s", "auth_method": "client_secret_post"`, true},
		{"key with signing_algorithm and key_id", `"client_id": "svc", "private_key": "pem", "signing_algorithm": "ES256", "key_id": "k1"`, true},
		{"secret with an empty signing_algorithm", `"client_id": "svc", "client_secret": "s", "signing_algorithm": ""`, true},
		{"key with an empty auth_method", `"client_id": "svc", "private_key": "pem", "auth_method": ""`, true},
		{"secret with signing_algorithm", `"client_id": "svc", "client_secret": "s", "signing_algorithm": "RS256"`, false},
		{"secret with key_id", `"client_id": "svc", "client_secret": "s", "key_id": "k1"`, false},
		{"secret with assertion_audience", `"client_id": "svc", "client_secret": "s", "assertion_audience": "https://as.example.com"`, false},
		{"key with auth_method", `"client_id": "svc", "private_key": "pem", "auth_method": "client_secret_post"`, false},
		{"secret with audience", `"client_id": "svc", "client_secret": "s", "audience": "https://api.example.com"`, true},
		{"key with audience", `"client_id": "svc", "private_key": "pem", "audience": "https://api.example.com"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"mcp": {"client_configs": [{"name": "cc", "connection_type": "http", "connection_string": "https://mcp.example.com/mcp", ` +
				`"auth_type": "client_credentials", "client_credentials": {` + tc.block + `}}]}}`
			err := ValidateConfigSchema([]byte(config), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Errorf("expected valid, got error: %v", err)
			}
			if !tc.valid && err == nil {
				t.Error("expected a validation error")
			}
		})
	}
}

// TestValidateConfigSchema_MCPClientConfig_AWSSigV4: the aws_sigv4 block is required
// for its auth type and forbidden on others, its fields are checked, and the auth
// type is accepted on http, sse and openapi but not stdio.
func TestValidateConfigSchema_MCPClientConfig_AWSSigV4(t *testing.T) {
	client := func(fields string) string {
		return `{"mcp": {"client_configs": [{"name": "gateway", ` + fields + `}]}}`
	}
	const http = `"connection_type": "http", "connection_string": "https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp", `
	valid := map[string]string{
		"region only":        http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-gov-west-1"}`,
		"assumed role":       http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "service": "bedrock-agentcore", "role_arn": "env.GATEWAY_ROLE_ARN", "external_id": "ext", "session_name": "bifrost"}`,
		"references":         http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "env.AWS_REGION", "role_arn": "vault.aws/gateway-role", "session_name": "env.GATEWAY_SESSION"}`,
		"sse":                `"connection_type": "sse", "connection_string": "https://mcp.example.com/sse", "auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "service": "lambda"}`,
		"openapi":            `"connection_type": "openapi", "openapi_config": {"spec_url": "https://api.example.com/openapi.json"}, "auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "service": "execute-api"}`,
		"empty session name": http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "role_arn": "arn:aws:iam::123456789012:role/r", "session_name": ""}`,
	}
	for name, fields := range valid {
		if err := ValidateConfigSchema([]byte(client(fields)), loadLocalSchema(t)); err != nil {
			t.Errorf("%s: expected valid, got %v", name, err)
		}
	}
	invalid := map[string]string{
		"missing block":             http + `"auth_type": "aws_sigv4"`,
		"block on another type":     http + `"auth_type": "headers", "aws_sigv4": {"region": "us-east-1"}`,
		"missing region":            http + `"auth_type": "aws_sigv4", "aws_sigv4": {"service": "lambda"}`,
		"malformed region":          http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "US East"}`,
		"service outside allowlist": http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "service": "s3"}`,
		"external id without role":  http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "external_id": "ext"}`,
		"role ARN not a role":       http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "role_arn": "arn:aws:iam::123456789012:user/u"}`,
		"role ARN short account":    http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "role_arn": "arn:aws:iam::1234:role/r"}`,
		"session name too short":    http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "role_arn": "arn:aws:iam::123456789012:role/r", "session_name": "a"}`,
		"session name too long":     http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "role_arn": "arn:aws:iam::123456789012:role/r", "session_name": "` + strings.Repeat("s", 65) + `"}`,
		"unknown field":             http + `"auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1", "access_key": "AKIA"}`,
		"stdio":                     `"connection_type": "stdio", "stdio_config": {"command": "npx", "args": []}, "auth_type": "aws_sigv4", "aws_sigv4": {"region": "us-east-1"}`,
	}
	for name, fields := range invalid {
		if err := ValidateConfigSchema([]byte(client(fields)), loadLocalSchema(t)); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

// TestValidateConfigSchema_MCPClientOAuthUseClientMetadataDocument: oauth_config takes the
// use_client_metadata_document toggle, and it reaches the client's pending OAuth config.
func TestValidateConfigSchema_MCPClientOAuthUseClientMetadataDocument(t *testing.T) {
	client := `{
		"name": "linear",
		"connection_type": "http",
		"connection_string": "https://mcp.linear.app/mcp",
		"auth_type": "oauth",
		"oauth_config": {
			"authorize_url": "https://linear.app/oauth/authorize",
			"token_url": "https://api.linear.app/oauth/token",
			"use_client_metadata_document": true
		}
	}`
	if err := ValidateConfigSchema([]byte(`{"mcp": {"client_configs": [`+client+`]}}`), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected use_client_metadata_document to pass validation: %v", err)
	}
	var parsed schemas.MCPClientConfig
	if err := json.Unmarshal([]byte(client), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.PendingOAuthConfig == nil || !parsed.PendingOAuthConfig.UseClientMetadataDocument {
		t.Fatal("use_client_metadata_document did not reach the pending OAuth config")
	}
}

func TestValidateConfigSchema_MCPClientConfig_Valid_Http(t *testing.T) {
	// Valid MCP client config with http connection type
	validConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "http",
					"connection_string": "http://localhost:8080"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid MCP client config (http) to pass validation, got error: %v", err)
	}
}

// TestValidateConfigSchema_MCPClientConfig_PerUserDiscovery: per_user_discovery
// discovers each caller's tools with their own credential, so the schema accepts
// it only on a per-user auth type, and not on an openapi client.
func TestValidateConfigSchema_MCPClientConfig_PerUserDiscovery(t *testing.T) {
	schema := loadLocalSchema(t)
	for _, tc := range []struct {
		name   string
		client string
		valid  bool
	}{
		{"per_user_headers", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "per_user_headers", "per_user_header_keys": ["x-api-key"]`, true},
		{"per_user_oauth", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "per_user_oauth"`, true},
		{"token_exchange", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "token_exchange", "token_exchange": {"audience": "api://notes", "client_id": "exchange-app"}`, true},
		{"headers", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "headers"`, false},
		{"oauth", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "oauth"`, false},
		{"no auth_type", `"connection_type": "http", "connection_string": "http://localhost:3001/mcp"`, false},
		{"openapi per_user_headers", `"connection_type": "openapi", "auth_type": "per_user_headers", "per_user_header_keys": ["x-api-key"], "openapi_config": {"spec_url": "https://example.com/openapi.json"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"mcp": {"client_configs": [{"name": "notes", ` + tc.client + `, "per_user_discovery": true}]}}`
			err := ValidateConfigSchema([]byte(config), schema)
			if tc.valid && err != nil {
				t.Errorf("expected per_user_discovery to be accepted, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Error("expected per_user_discovery to be rejected")
			}
		})
	}

	off := `{"mcp": {"client_configs": [{"name": "notes", "connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "headers", "per_user_discovery": false}]}}`
	if err := ValidateConfigSchema([]byte(off), schema); err != nil {
		t.Errorf("expected per_user_discovery false to be accepted on any auth type, got: %v", err)
	}
}

func TestValidateConfigSchema_MCPClientConfig_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"connection_type": "stdio",
					"stdio_config": {
						"command": "/usr/bin/my-tool"
					}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in MCP client config to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_MissingConnectionType(t *testing.T) {
	// Missing required field: connection_type
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"stdio_config": {
						"command": "/usr/bin/my-tool"
					}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'connection_type' in MCP client config to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_MissingStdioConfig(t *testing.T) {
	// Missing conditional required field: stdio_config when connection_type is stdio
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "stdio"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'stdio_config' for stdio connection type to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_MissingWebsocketConfig(t *testing.T) {
	// Missing conditional required field: websocket_config when connection_type is websocket
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "websocket"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'websocket_config' for websocket connection type to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_MissingHttpConfig(t *testing.T) {
	// Missing conditional required field: http_config when connection_type is http
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "http"
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'http_config' for http connection type to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_StdioConfig_MissingCommand(t *testing.T) {
	// Missing required field in stdio_config: command
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "stdio",
					"stdio_config": {
						"args": ["--help"]
					}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'command' in stdio_config to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_WebsocketConfig_MissingUrl(t *testing.T) {
	// Missing required field in websocket_config: url
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "websocket",
					"websocket_config": {}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'url' in websocket_config to fail validation")
	}
}

func TestValidateConfigSchema_MCPClientConfig_HttpConfig_MissingUrl(t *testing.T) {
	// Missing required field in http_config: url
	invalidConfig := `{
		"mcp": {
			"client_configs": [
				{
					"name": "my-mcp-client",
					"connection_type": "http",
					"http_config": {}
				}
			]
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'url' in http_config to fail validation")
	}
}

// =============================================================================
// Concurrency Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_ConcurrencyConfig_Valid(t *testing.T) {
	// Valid concurrency config with all required fields: concurrency, buffer_size
	validConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "my-key",
						"value": "sk-test-key",
						"weight": 1.0
					}
				],
				"concurrency_and_buffer_size": {
					"concurrency": 10,
					"buffer_size": 100
				}
			}
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid concurrency config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_ConcurrencyConfig_MissingConcurrency(t *testing.T) {
	// Missing required field: concurrency
	invalidConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "my-key",
						"value": "sk-test-key",
						"weight": 1.0
					}
				],
				"concurrency_and_buffer_size": {
					"buffer_size": 100
				}
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'concurrency' in concurrency config to fail validation")
	}
}

func TestValidateConfigSchema_ConcurrencyConfig_MissingBufferSize(t *testing.T) {
	// Missing required field: buffer_size
	invalidConfig := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"name": "my-key",
						"value": "sk-test-key",
						"weight": 1.0
					}
				],
				"concurrency_and_buffer_size": {
					"concurrency": 10
				}
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'buffer_size' in concurrency config to fail validation")
	}
}

// =============================================================================
// Plugin Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_Plugin_Valid(t *testing.T) {
	// Valid plugin with all required fields: enabled, name, config
	// Note: telemetry plugin requires config object
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "telemetry",
				"config": {}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid plugin config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_Plugin_MissingEnabled(t *testing.T) {
	// Missing required field: enabled
	invalidConfig := `{
		"plugins": [
			{
				"name": "telemetry"
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'enabled' in plugin to fail validation")
	}
}

func TestValidateConfigSchema_Plugin_MissingName(t *testing.T) {
	// Missing required field: name
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'name' in plugin to fail validation")
	}
}

// =============================================================================
// Semantic Cache Plugin Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_SemanticCachePlugin_Valid(t *testing.T) {
	// Valid semantic cache plugin with provider, embedding model, and dimension. Keys are injected at runtime.
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"provider": "openai",
					"embedding_model": "text-embedding-3-small",
					"dimension": 1536
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid semantic cache plugin config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_MissingProvider(t *testing.T) {
	// Missing required field: provider for semantic mode (dimension > 1)
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"dimension": 1536
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'provider' in semantic cache plugin to fail validation")
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_ProviderWithoutKeys(t *testing.T) {
	// Keys are not required at schema level for provider-backed config.
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"provider": "openai",
					"embedding_model": "text-embedding-3-small",
					"dimension": 1536
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected provider-backed semantic cache config without plugin keys to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_ProviderWithoutEmbeddingModel(t *testing.T) {
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"provider": "openai",
					"dimension": 1536
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected provider-backed semantic cache config without embedding_model to fail validation")
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_DirectModeValid(t *testing.T) {
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"dimension": 1
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected direct-only semantic cache config to pass validation, got error: %v", err)
	}
}

// The identity-scoping opt-out is a documented config.json field, so the schema must accept it in
// both modes; additionalProperties would otherwise reject a config that turns sharing back on.
func TestValidateConfigSchema_SemanticCachePlugin_DisableIdentityScopingValid(t *testing.T) {
	for name, config := range map[string]string{
		"direct":   `{"dimension": 1, "disable_identity_scoping": true}`,
		"semantic": `{"provider": "openai", "embedding_model": "text-embedding-3-small", "dimension": 1536, "disable_identity_scoping": false}`,
	} {
		t.Run(name, func(t *testing.T) {
			validConfig := `{"plugins": [{"enabled": true, "name": "semantic_cache", "config": ` + config + `}]}`
			if err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t)); err != nil {
				t.Errorf("expected semantic cache config with disable_identity_scoping to pass validation, got error: %v", err)
			}
		})
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_DirectModeWithEmbeddingModelInvalid(t *testing.T) {
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"dimension": 1,
					"embedding_model": "text-embedding-3-small"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected direct-only semantic cache config with embedding_model to fail validation")
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_DimensionOneWithProviderInvalid(t *testing.T) {
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"provider": "openai",
					"embedding_model": "text-embedding-3-small",
					"dimension": 1
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected dimension: 1 with provider in semantic cache plugin to fail validation")
	}
}

func TestValidateConfigSchema_SemanticCachePlugin_MissingDimension(t *testing.T) {
	// Missing required field: dimension
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "semantic_cache",
				"config": {
					"provider": "openai",
					"embedding_model": "text-embedding-3-small"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'dimension' in semantic cache plugin to fail validation")
	}
}

// =============================================================================
// OTEL Plugin Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_OtelPlugin_Valid(t *testing.T) {
	// Valid OTEL plugin with all required fields: collector_url, trace_type, protocol
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "otel",
				"config": {
					"collector_url": "http://localhost:4318",
					"trace_type": "genai_extension",
					"protocol": "http"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid OTEL plugin config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_OtelPlugin_GrpcAddress(t *testing.T) {
	// gRPC configs use bare host:port — previously failed because host:port satisfies both
	// format:uri (RFC 3986 opaque URI) and the host:port pattern, causing oneOf to reject it.
	grpcConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "otel",
				"config": {
					"collector_url": "something.somewhere.svc.cluster.local:1111",
					"trace_type": "open_inference",
					"protocol": "grpc",
					"metrics_enabled": true,
					"metrics_endpoint": "something.somewhere.svc.cluster.local:1111"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(grpcConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected gRPC OTel config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_OtelPlugin_MissingCollectorUrl(t *testing.T) {
	// Missing required field: collector_url
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "otel",
				"config": {
					"trace_type": "genai_extension",
					"protocol": "http"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'collector_url' in OTEL plugin to fail validation")
	}
}

func TestValidateConfigSchema_OtelPlugin_MissingTraceType(t *testing.T) {
	// Missing required field: trace_type
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "otel",
				"config": {
					"collector_url": "http://localhost:4318",
					"protocol": "http"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'trace_type' in OTEL plugin to fail validation")
	}
}

func TestValidateConfigSchema_OtelPlugin_MissingProtocol(t *testing.T) {
	// Missing required field: protocol
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "otel",
				"config": {
					"collector_url": "http://localhost:4318",
					"trace_type": "genai_extension"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'protocol' in OTEL plugin to fail validation")
	}
}

// =============================================================================
// Maxim Plugin Config Required Fields Tests
// =============================================================================

func TestValidateConfigSchema_MaximPlugin_Valid(t *testing.T) {
	// Valid Maxim plugin with required field: api_key
	validConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "maxim",
				"config": {
					"api_key": "maxim-api-key-12345"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected valid Maxim plugin config to pass validation, got error: %v", err)
	}
}

func TestValidateConfigSchema_MaximPlugin_MissingApiKey(t *testing.T) {
	// Missing required field: api_key
	invalidConfig := `{
		"plugins": [
			{
				"enabled": true,
				"name": "maxim",
				"config": {
					"log_repo_id": "my-log-repo"
				}
			}
		]
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'api_key' in Maxim plugin to fail validation")
	}
}

// =============================================================================
// Azure Key Config Required Fields Tests
// Note: Azure provider uses a special key schema that extends base_key
// The azure_key_config is only valid within the azure provider's keys array
// =============================================================================

func TestValidateConfigSchema_AzureKeyConfig_MissingEndpoint(t *testing.T) {
	// Missing required field: endpoint in azure_key_config
	// This test validates that when azure_key_config is present, endpoint is required
	invalidConfig := `{
		"providers": {
			"azure": {
				"keys": [
					{
						"name": "azure-key",
						"value": "azure-api-key",
						"weight": 1.0,
						"azure_key_config": {
							"api_version": "2024-02-15-preview"
						}
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'endpoint' in Azure key config to fail validation")
	}
}

func TestValidateConfigSchema_AzureKeyConfig_ApiVersionOptional(t *testing.T) {
	// api_version is optional; Azure uses the provider default when it is omitted.
	validConfig := `{
		"providers": {
			"azure": {
				"keys": [
					{
						"name": "azure-key",
						"value": "azure-api-key",
						"weight": 1.0,
						"azure_key_config": {
							"endpoint": "https://my-resource.openai.azure.com"
						}
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t))
	if err != nil {
		t.Errorf("expected config missing optional 'api_version' in Azure key config to pass validation, got: %v", err)
	}
}

// =============================================================================
// Vertex Key Config Required Fields Tests
// Note: Vertex provider uses a special key schema that extends base_key
// =============================================================================

func TestValidateConfigSchema_VertexKeyConfig_MissingProjectId(t *testing.T) {
	// Missing required field: project_id in vertex_key_config
	invalidConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-key",
						"value": "vertex-api-key",
						"weight": 1.0,
						"vertex_key_config": {
							"region": "us-central1"
						}
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'project_id' in Vertex key config to fail validation")
	}
}

func TestValidateConfigSchema_VertexKeyConfig_MissingRegion(t *testing.T) {
	// Missing required field: region in vertex_key_config
	invalidConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-key",
						"value": "vertex-api-key",
						"weight": 1.0,
						"vertex_key_config": {
							"project_id": "my-gcp-project"
						}
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'region' in Vertex key config to fail validation")
	}
}

func TestValidateConfigSchema_VertexKeyConfig_AWSWorkloadIdentity(t *testing.T) {
	// A federation block with only an audience is the minimal valid shape.
	validConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-eks-key",
						"value": "",
						"weight": 1.0,
						"vertex_key_config": {
							"project_id": "my-gcp-project",
							"region": "us-central1",
							"aws_workload_identity": {
								"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/eks/providers/aws",
								"service_account_email": "vertex@my-gcp-project.iam.gserviceaccount.com",
								"token_lifetime_seconds": 1800,
								"aws_region": "us-east-1",
								"aws_role_arn": "env.VERTEX_AWS_ROLE_ARN"
							}
						}
					}
				]
			}
		}
	}`

	if err := ValidateConfigSchema([]byte(validConfig), loadLocalSchema(t)); err != nil {
		t.Errorf("expected Vertex key with aws_workload_identity to pass validation, got: %v", err)
	}
}

// A Vertex key may list the Cloud Storage buckets it serves; each entry needs a bucket name.
func TestValidateConfigSchema_VertexKeyConfig_BatchGCSConfig(t *testing.T) {
	config := func(bucketEntry string) []byte {
		return []byte(`{
			"providers": {
				"vertex": {
					"keys": [
						{
							"name": "vertex-buckets-key",
							"value": "",
							"weight": 1.0,
							"vertex_key_config": {
								"project_id": "my-gcp-project",
								"region": "us-central1",
								"batch_gcs_config": {"buckets": [` + bucketEntry + `]}
							}
						}
					]
				}
			}
		}`)
	}

	if err := ValidateConfigSchema(config(`{"bucket_name": "team-batch", "prefix": "jobs/"}, {"bucket_name": "team-files"}`), loadLocalSchema(t)); err != nil {
		t.Errorf("expected Vertex key with batch_gcs_config to pass validation, got: %v", err)
	}
	if err := ValidateConfigSchema(config(`{"prefix": "jobs/"}`), loadLocalSchema(t)); err == nil {
		t.Error("expected a bucket entry without 'bucket_name' to fail validation")
	}
	if err := ValidateConfigSchema(config(`{"bucket_name": "team-batch", "is_default": true}`), loadLocalSchema(t)); err == nil {
		t.Error("expected an unknown field inside a bucket entry to fail validation")
	}
}

func TestValidateConfigSchema_VertexKeyConfig_AWSWorkloadIdentity_MissingAudience(t *testing.T) {
	invalidConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-eks-key",
						"value": "",
						"weight": 1.0,
						"vertex_key_config": {
							"project_id": "my-gcp-project",
							"region": "us-central1",
							"aws_workload_identity": {
								"service_account_email": "vertex@my-gcp-project.iam.gserviceaccount.com"
							}
						}
					}
				]
			}
		}
	}`

	if err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t)); err == nil {
		t.Error("expected aws_workload_identity without 'audience' to fail validation")
	}
}

func TestValidateConfigSchema_VertexKeyConfig_AWSWorkloadIdentity_UnknownField(t *testing.T) {
	invalidConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-eks-key",
						"value": "",
						"weight": 1.0,
						"vertex_key_config": {
							"project_id": "my-gcp-project",
							"region": "us-central1",
							"aws_workload_identity": {
								"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/eks/providers/aws",
								"pool_id": "eks"
							}
						}
					}
				]
			}
		}
	}`

	if err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t)); err == nil {
		t.Error("expected unknown field inside aws_workload_identity to fail validation")
	}
}

func TestValidateConfigSchema_VertexKeyConfig_AWSWorkloadIdentity_ExcludesAuthCredentials(t *testing.T) {
	// Federation and a credentials JSON are two different identities; the schema must refuse both at once.
	invalidConfig := `{
		"providers": {
			"vertex": {
				"keys": [
					{
						"name": "vertex-eks-key",
						"value": "",
						"weight": 1.0,
						"vertex_key_config": {
							"project_id": "my-gcp-project",
							"region": "us-central1",
							"auth_credentials": "{\"type\":\"service_account\"}",
							"aws_workload_identity": {
								"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/eks/providers/aws"
							}
						}
					}
				]
			}
		}
	}`

	if err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t)); err == nil {
		t.Error("expected auth_credentials alongside aws_workload_identity to fail validation")
	}

	// An empty auth_credentials string, as written by the UI when it clears the JSON tab, is fine.
	emptyCredentials := strings.Replace(invalidConfig, `"auth_credentials": "{\"type\":\"service_account\"}"`, `"auth_credentials": ""`, 1)
	if err := ValidateConfigSchema([]byte(emptyCredentials), loadLocalSchema(t)); err != nil {
		t.Errorf("expected empty auth_credentials alongside aws_workload_identity to pass validation, got: %v", err)
	}
}

// =============================================================================
// Bedrock Key Config Required Fields Tests
// Note: Bedrock provider uses a special key schema that extends base_key
// =============================================================================

func TestValidateConfigSchema_BedrockKeyConfig_MissingRegion(t *testing.T) {
	// Missing required field: region in bedrock_key_config
	invalidConfig := `{
		"providers": {
			"bedrock": {
				"keys": [
					{
						"name": "bedrock-key",
						"value": "bedrock-api-key",
						"weight": 1.0,
						"bedrock_key_config": {
							"access_key": "AKIAIOSFODNN7EXAMPLE"
						}
					}
				]
			}
		}
	}`

	err := ValidateConfigSchema([]byte(invalidConfig), loadLocalSchema(t))
	if err == nil {
		t.Error("expected config missing 'region' in Bedrock key config to fail validation")
	}
}

// =============================================================================
// Guardrails Config Tests
// Note: Guardrails is an enterprise feature. The guardrails_config schema
// validation is tested but the detailed rules/providers validation is only
// available in the enterprise version. The public schema validates that the
// guardrails_config exists but doesn't expose detailed structure.
// =============================================================================

// Guardrails tests are skipped for the public schema as guardrails_config
// is an enterprise feature with a different schema structure.
// Enterprise-specific tests should be added to the enterprise test suite.

func TestValidateConfigSchema_VirtualKeyDeleteAfterExpireRequiresExpiresAt(t *testing.T) {
	schema := loadLocalSchema(t)
	withoutExpiry := `{
		"governance": {
			"virtual_keys": [
				{"id": "vk-1", "name": "Test Key", "delete_after_expire": true}
			]
		}
	}`
	if err := ValidateConfigSchema([]byte(withoutExpiry), schema); err == nil {
		t.Error("expected delete_after_expire without expires_at to fail validation")
	}

	withExpiry := `{
		"governance": {
			"virtual_keys": [
				{"id": "vk-1", "name": "Test Key", "expires_at": "2027-01-01T00:00:00Z", "delete_after_expire": true}
			]
		}
	}`
	if err := ValidateConfigSchema([]byte(withExpiry), schema); err != nil {
		t.Errorf("expected delete_after_expire with expires_at to pass validation, got error: %v", err)
	}
}

// getSchemaPath returns the absolute path to config.schema.json.
func getSchemaPath(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get caller info")
	}
	schemaPath := filepath.Join(filepath.Dir(filename), "..", "..", "config.schema.json")
	if _, err := os.Stat(schemaPath); err != nil {
		t.Fatalf("config.schema.json not found at %s", schemaPath)
	}
	return schemaPath
}

// navigateJSON traverses a nested JSON structure using a sequence of keys.
// Supports string keys for objects and int keys for arrays.
func navigateJSON(data interface{}, keys ...interface{}) (interface{}, bool) {
	current := data
	for _, key := range keys {
		switch k := key.(type) {
		case string:
			m, ok := current.(map[string]interface{})
			if !ok {
				return nil, false
			}
			current, ok = m[k]
			if !ok {
				return nil, false
			}
		case int:
			arr, ok := current.([]interface{})
			if !ok || k >= len(arr) {
				return nil, false
			}
			current = arr[k]
		default:
			return nil, false
		}
	}
	return current, true
}

// findPostgresPortType finds the port type in a store's postgres config branch.
// It handles both anyOf and oneOf schema patterns used by config_store and logs_store.
func findPostgresPortType(schema map[string]interface{}, storeName string) (string, bool) {
	configBlock, ok := navigateJSON(schema, "properties", storeName, "properties", "config")
	if !ok {
		return "", false
	}
	configMap, ok := configBlock.(map[string]interface{})
	if !ok {
		return "", false
	}

	var branches []interface{}
	if anyOf, exists := configMap["anyOf"]; exists {
		branches, _ = anyOf.([]interface{})
	} else if oneOf, exists := configMap["oneOf"]; exists {
		branches, _ = oneOf.([]interface{})
	}

	for _, branch := range branches {
		thenBlock, ok := navigateJSON(branch, "then")
		if !ok {
			continue
		}
		portType, ok := navigateJSON(thenBlock, "properties", "port", "type")
		if !ok {
			continue
		}
		if typeStr, ok := portType.(string); ok {
			return typeStr, true
		}
	}
	return "", false
}

func TestSchemaLogsStorePortType(t *testing.T) {
	schemaPath := getSchemaPath(t)
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}

	var schema map[string]interface{}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("failed to parse schema: %v", err)
	}

	t.Run("logs_store port type is string", func(t *testing.T) {
		portType, found := findPostgresPortType(schema, "logs_store")
		if !found {
			t.Fatal("could not find logs_store postgres port type in schema")
		}
		if portType != "string" {
			t.Errorf("logs_store.config.port type = %q, want %q (Go code uses *schemas.SecretVar)", portType, "string")
		}
	})

	t.Run("config_store port type is string", func(t *testing.T) {
		portType, found := findPostgresPortType(schema, "config_store")
		if !found {
			t.Fatal("could not find config_store postgres port type in schema")
		}
		if portType != "string" {
			t.Errorf("config_store.config.port type = %q, want %q (Go code uses *schemas.SecretVar)", portType, "string")
		}
	})

	t.Run("both store port types are consistent", func(t *testing.T) {
		logsPortType, logsFound := findPostgresPortType(schema, "logs_store")
		configPortType, configFound := findPostgresPortType(schema, "config_store")
		if !logsFound || !configFound {
			t.Fatal("both store port types must be found in schema")
		}
		if logsPortType != configPortType {
			t.Errorf("port type mismatch: logs_store=%q, config_store=%q", logsPortType, configPortType)
		}
	})
}

func TestSchemaPostgresPasswordCommand(t *testing.T) {
	compiled := compileSchema(t)

	config := `{
		"config_store": {
			"enabled": true,
			"type": "postgres",
			"config": {
				"host": "db.example.com",
				"port": "5432",
				"user": "bifrost",
				"password_command": {
					"command": "aws",
					"args": ["rds", "generate-db-auth-token"],
					"timeout": "10s"
				},
				"db_name": "bifrost",
				"ssl_mode": "require",
				"conn_max_lifetime": "10m"
			}
		},
		"logs_store": {
			"enabled": true,
			"type": "postgres",
			"config": {
				"host": "db.example.com",
				"port": "5432",
				"user": "bifrost",
				"password_command": {
					"command": "aws",
					"args": ["rds", "generate-db-auth-token"],
					"timeout": "10s"
				},
				"db_name": "bifrost",
				"ssl_mode": "require",
				"conn_max_lifetime": "10m"
			}
		}
	}`

	if err := validateConfig(t, compiled, config); err != nil {
		t.Fatalf("postgres password_command config should be valid, got: %v", err)
	}
}

func TestSchemaPostgresPasswordCommandValidation(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name   string
		config string
	}{
		{
			name: "config_store rejects password and password_command together",
			config: postgresStoreConfig("config_store", `"password": "secret",
				"password_command": {"command": "aws"}`),
		},
		{
			name: "logs_store rejects password and password_command together",
			config: postgresStoreConfig("logs_store", `"password": "secret",
				"password_command": {"command": "aws"}`),
		},
		{
			name:   "config_store rejects empty password command",
			config: postgresStoreConfig("config_store", `"password_command": {"command": ""}`),
		},
		{
			name:   "config_store rejects inline args in password command",
			config: postgresStoreConfig("config_store", `"password_command": {"command": "aws rds"}`),
		},
		{
			name:   "config_store rejects zero password command timeout",
			config: postgresStoreConfig("config_store", `"password_command": {"command": "aws", "timeout": "0s"}`),
		},
		{
			name:   "logs_store rejects zero password command timeout",
			config: postgresStoreConfig("logs_store", `"password_command": {"command": "aws", "timeout": "0s"}`),
		},
		{
			name: "config_store rejects zero conn max lifetime",
			config: postgresStoreConfig("config_store", `"password_command": {"command": "aws"},
				"conn_max_lifetime": "0s"`),
		},
		{
			name: "logs_store rejects zero conn max lifetime",
			config: postgresStoreConfig("logs_store", `"password_command": {"command": "aws"},
				"conn_max_lifetime": "0s"`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateConfig(t, compiled, tt.config); err == nil {
				t.Fatal("config should be invalid")
			}
		})
	}
}

func TestSchemaLogsStoreWriterConfig(t *testing.T) {
	compiled := compileSchema(t)

	validConfig := `{
		"logs_store": {
			"enabled": true,
			"type": "sqlite",
			"config": {
				"path": "/tmp/logs.db"
			},
			"writer": {
				"max_batch_size": 500,
				"batch_interval": "2s",
				"max_batch_bytes": 1048576,
				"write_queue_capacity": 2000,
				"deferred_usage_concurrency": 3
			}
		}
	}`
	if err := validateConfig(t, compiled, validConfig); err != nil {
		t.Fatalf("logs_store.writer config should be valid, got: %v", err)
	}

	tests := []struct {
		name   string
		writer string
	}{
		{
			name:   "rejects zero max batch size",
			writer: `"max_batch_size": 0`,
		},
		{
			name:   "rejects zero batch interval",
			writer: `"batch_interval": "0s"`,
		},
		{
			name:   "rejects zero max batch bytes",
			writer: `"max_batch_bytes": 0`,
		},
		{
			name:   "rejects zero write queue capacity",
			writer: `"write_queue_capacity": 0`,
		},
		{
			name:   "rejects zero deferred usage concurrency",
			writer: `"deferred_usage_concurrency": 0`,
		},
		{
			name:   "rejects unknown writer field",
			writer: `"unknown": 1`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := fmt.Sprintf(`{
				"logs_store": {
					"enabled": true,
					"type": "sqlite",
					"config": {
						"path": "/tmp/logs.db"
					},
					"writer": {
						%s
					}
				}
			}`, tt.writer)
			if err := validateConfig(t, compiled, config); err == nil {
				t.Fatal("config should be invalid")
			}
		})
	}
}

// TestSchemaPostgresSessionTimeouts pins that both Postgres stores accept the
// runtime-pool session timeouts postgresconn.Config reads (statement_timeout,
// idle_in_transaction_session_timeout) with every value time.ParseDuration takes
// there, including the documented "0" and negative values that keep the server
// default, and still reject values it would refuse at startup.
func TestSchemaPostgresSessionTimeouts(t *testing.T) {
	compiled := compileSchema(t)
	for _, store := range []string{"config_store", "logs_store"} {
		for _, field := range []string{"statement_timeout", "idle_in_transaction_session_timeout"} {
			for _, value := range []string{"30s", "60s", "1m30s", "1.5s", "0", "-1s", "+1s"} {
				config := postgresStoreConfig(store, fmt.Sprintf(`"password": "secret", %q: %q`, field, value))
				if err := validateConfig(t, compiled, config); err != nil {
					t.Errorf("%s.config.%s = %q should be valid, got: %v", store, field, value, err)
				}
			}
			for _, value := range []string{"30", "abc", "", "5 s"} {
				config := postgresStoreConfig(store, fmt.Sprintf(`"password": "secret", %q: %q`, field, value))
				if err := validateConfig(t, compiled, config); err == nil {
					t.Errorf("%s.config.%s = %q should be rejected", store, field, value)
				}
			}
		}
	}
}

func postgresStoreConfig(storeName string, passwordFields string) string {
	return fmt.Sprintf(`{
		"%s": {
			"enabled": true,
			"type": "postgres",
			"config": {
				"host": "db.example.com",
				"port": "5432",
				"user": "bifrost",
				%s,
				"db_name": "bifrost",
				"ssl_mode": "require"
			}
		}
	}`, storeName, passwordFields)
}

func TestSchemaObjectStorageAzure(t *testing.T) {
	compiled := compileSchema(t)
	tests := []struct {
		name      string
		storage   string
		wantError bool
	}{
		{name: "identity", storage: `{"type":"azure","bucket":"logs","endpoint":"https://example.blob.core.windows.net"}`},
		{name: "connection string", storage: `{"type":"azure","bucket":"logs","connection_string":"UseDevelopmentStorage=true"}`},
		{name: "environment references", storage: `{"type":"azure","bucket":"env.AZURE_CONTAINER","connection_string":"env.AZURE_STORAGE_CONNECTION_STRING"}`},
		{name: "structured secrets", storage: `{"type":"azure","bucket":{"value":"","ref":"env.AZURE_CONTAINER","type":"env"},"endpoint":{"value":"","ref":"env.AZURE_BLOB_ENDPOINT","type":"env"}}`},
		{name: "structured connection string", storage: `{"type":"azure","bucket":"logs","connection_string":{"value":"","ref":"env.AZURE_STORAGE_CONNECTION_STRING","type":"env"}}`},
		{name: "inferred structured env reference", storage: `{"type":"azure","bucket":"logs","endpoint":{"value":"","ref":"env.AZURE_BLOB_ENDPOINT"}}`},
		{name: "structured vault references", storage: `{"type":"azure","bucket":{"value":"","ref":"vault.azure/container","type":"vault"},"connection_string":{"value":"","ref":"vault.azure/connection-string","type":"vault"}}`},
		{name: "structured vault endpoint", storage: `{"type":"azure","bucket":"logs","endpoint":{"value":"","ref":"vault.azure/endpoint","type":"vault"}}`},
		{name: "legacy env references", storage: `{"type":"azure","bucket":{"value":"","env_var":"AZURE_CONTAINER","from_env":true},"endpoint":{"value":"","env_var":"AZURE_BLOB_ENDPOINT","from_env":true}}`},
		{name: "legacy connection string reference", storage: `{"type":"azure","bucket":"logs","connection_string":{"value":"","env_var":"AZURE_STORAGE_CONNECTION_STRING","from_env":true}}`},
		{name: "reference-only env identity", storage: `{"type":"azure","bucket":{"ref":"env.AZURE_CONTAINER","type":"env"},"endpoint":{"ref":"env.AZURE_BLOB_ENDPOINT","type":"env"}}`},
		{name: "reference-only env connection string", storage: `{"type":"azure","bucket":"logs","connection_string":{"ref":"env.AZURE_STORAGE_CONNECTION_STRING","type":"env"}}`},
		{name: "reference-only vault identity", storage: `{"type":"azure","bucket":{"ref":"vault.azure/container","type":"vault"},"endpoint":{"ref":"vault.azure/endpoint","type":"vault"}}`},
		{name: "reference-only vault connection string", storage: `{"type":"azure","bucket":"logs","connection_string":{"ref":"vault.azure/connection-string","type":"vault"}}`},
		{name: "reference-only legacy identity", storage: `{"type":"azure","bucket":{"env_var":"AZURE_CONTAINER","from_env":true},"endpoint":{"env_var":"AZURE_BLOB_ENDPOINT","from_env":true}}`},
		{name: "reference-only legacy connection string", storage: `{"type":"azure","bucket":"logs","connection_string":{"env_var":"AZURE_STORAGE_CONNECTION_STRING","from_env":true}}`},
		{name: "gzip", storage: `{"type":"azure","bucket":"logs","connection_string":"UseDevelopmentStorage=true","compress":true}`},
		{name: "missing container", storage: `{"type":"azure","endpoint":"https://example.blob.core.windows.net"}`, wantError: true},
		{name: "empty container", storage: `{"type":"azure","bucket":"","endpoint":"https://example.blob.core.windows.net"}`, wantError: true},
		{name: "empty structured container", storage: `{"type":"azure","bucket":{"value":""},"endpoint":"https://example.blob.core.windows.net"}`, wantError: true},
		{name: "missing authentication", storage: `{"type":"azure","bucket":"logs"}`, wantError: true},
		{name: "conflicting authentication", storage: `{"type":"azure","bucket":"logs","endpoint":"https://example.blob.core.windows.net","connection_string":"UseDevelopmentStorage=true"}`, wantError: true},
		{name: "empty endpoint", storage: `{"type":"azure","bucket":"logs","endpoint":""}`, wantError: true},
		{name: "empty connection string", storage: `{"type":"azure","bucket":"logs","connection_string":""}`, wantError: true},
		{name: "empty structured endpoint", storage: `{"type":"azure","bucket":"logs","endpoint":{"value":""}}`, wantError: true},
		{name: "empty structured connection string", storage: `{"type":"azure","bucket":"logs","connection_string":{"value":""}}`, wantError: true},
		{name: "empty reference rejected", storage: `{"type":"azure","bucket":"logs","connection_string":{"value":"","ref":"","type":"env"}}`, wantError: true},
		{name: "empty legacy env name rejected", storage: `{"type":"azure","bucket":"logs","endpoint":{"value":"","env_var":"","from_env":true}}`, wantError: true},
		{name: "inactive legacy env reference rejected", storage: `{"type":"azure","bucket":"logs","endpoint":{"value":"","env_var":"AZURE_BLOB_ENDPOINT","from_env":false}}`, wantError: true},
		{name: "legacy name without flag rejected", storage: `{"type":"azure","bucket":"logs","connection_string":{"value":"","env_var":"AZURE_STORAGE_CONNECTION_STRING"}}`, wantError: true},
		{name: "empty container object", storage: `{"type":"azure","bucket":{},"endpoint":"https://example.blob.core.windows.net"}`, wantError: true},
		{name: "empty endpoint object", storage: `{"type":"azure","bucket":"logs","endpoint":{}}`, wantError: true},
		{name: "empty connection string object", storage: `{"type":"azure","bucket":"logs","connection_string":{}}`, wantError: true},
		{name: "reference without type or value", storage: `{"type":"azure","bucket":"logs","connection_string":{"ref":"env.AZURE_STORAGE_CONNECTION_STRING"}}`, wantError: true},
		{name: "reference-only empty reference", storage: `{"type":"azure","bucket":"logs","connection_string":{"ref":"","type":"env"}}`, wantError: true},
		{name: "reference-only inactive legacy reference", storage: `{"type":"azure","bucket":"logs","endpoint":{"env_var":"AZURE_BLOB_ENDPOINT","from_env":false}}`, wantError: true},
		{name: "null endpoint", storage: `{"type":"azure","bucket":"logs","endpoint":null}`, wantError: true},
		{name: "S3 field rejected", storage: `{"type":"azure","bucket":"logs","endpoint":"https://example.blob.core.windows.net","access_key_id":"key"}`, wantError: true},
		{name: "GCS field rejected", storage: `{"type":"azure","bucket":"logs","endpoint":"https://example.blob.core.windows.net","credentials_json":"{}"}`, wantError: true},
		{name: "unknown field rejected", storage: `{"type":"azure","bucket":"logs","endpoint":"https://example.blob.core.windows.net","unknown":true}`, wantError: true},
		{name: "S3 unchanged", storage: `{"type":"s3","bucket":"logs","region":"us-east-1","endpoint":"https://minio.example","access_key_id":"key","secret_access_key":"secret"}`},
		{name: "GCS unchanged", storage: `{"type":"gcs","bucket":"logs","project_id":"project","credentials_json":{"value":"GCS_CREDENTIALS","type":"env"}}`},
		{name: "S3 rejects Azure connection string", storage: `{"type":"s3","bucket":"logs","connection_string":"UseDevelopmentStorage=true"}`, wantError: true},
		{name: "GCS rejects Azure endpoint", storage: `{"type":"gcs","bucket":"logs","endpoint":"https://example.blob.core.windows.net"}`, wantError: true},
		{name: "S3 reference-only bucket unchanged", storage: `{"type":"s3","bucket":{"ref":"env.S3_BUCKET","type":"env"}}`, wantError: true},
		{name: "GCS reference-only bucket unchanged", storage: `{"type":"gcs","bucket":{"ref":"env.GCS_BUCKET","type":"env"}}`, wantError: true},
	}
	for _, target := range []struct {
		name   string
		config string
	}{
		{name: "logs", config: `{"logs_store":{"enabled":true,"type":"sqlite","config":{"path":"/tmp/logs.db"},"object_storage":%s}}`},
		{name: "audit", config: `{"audit_logs":{"object_storage":%s}}`},
	} {
		t.Run(target.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					err := validateConfig(t, compiled, fmt.Sprintf(target.config, tt.storage))
					if tt.wantError && err == nil {
						t.Fatal("expected schema validation to fail")
					}
					if !tt.wantError && err != nil {
						t.Fatalf("expected schema validation to pass: %v", err)
					}
				})
			}
		})
	}
}

func TestSchemaObjectStorageAzureFormats(t *testing.T) {
	compiled := compileSchema(t)
	for _, tt := range []struct {
		name      string
		target    string
		fields    string
		wantError bool
	}{
		{name: "Parquet snappy", target: "logs_store", fields: `"format":"parquet","compression":"snappy"`},
		{name: "Parquet zstd", target: "logs_store", fields: `"format":"parquet","compression":"zstd"`},
		{name: "JSON gzip", target: "logs_store", fields: `"format":"json","compression":"gzip"`},
		{name: "JSON rejects snappy", target: "logs_store", fields: `"format":"json","compression":"snappy"`, wantError: true},
		{name: "default JSON rejects zstd", target: "logs_store", fields: `"compression":"zstd"`, wantError: true},
		{name: "audit keeps JSONL format contract", target: "audit_logs", fields: `"format":"parquet"`, wantError: true},
		{name: "audit keeps gzip switch contract", target: "audit_logs", fields: `"compression":"zstd"`, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storage := `{"type":"azure","bucket":"logs","connection_string":"UseDevelopmentStorage=true",` + tt.fields + `}`
			config := `{"audit_logs":{"object_storage":` + storage + `}}`
			if tt.target == "logs_store" {
				config = `{"logs_store":{"enabled":true,"type":"sqlite","config":{"path":"/tmp/logs.db"},"object_storage":` + storage + `}}`
			}
			err := validateConfig(t, compiled, config)
			if tt.wantError && err == nil {
				t.Fatal("expected schema validation to fail")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected schema validation to pass: %v", err)
			}
		})
	}
}

// compileSchema loads and compiles the config.schema.json for validation tests.
func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	schemaPath := getSchemaPath(t)
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("failed to parse schema JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("config.schema.json", schemaDoc); err != nil {
		t.Fatalf("failed to add schema resource: %v", err)
	}
	compiled, err := c.Compile("config.schema.json")
	if err != nil {
		t.Fatalf("failed to compile schema: %v", err)
	}
	return compiled
}

// validateConfig unmarshals a JSON config string and validates it against the schema.
func validateConfig(t *testing.T, schema *jsonschema.Schema, configJSON string) error {
	t.Helper()
	var v interface{}
	if err := json.Unmarshal([]byte(configJSON), &v); err != nil {
		t.Fatalf("invalid test JSON: %v", err)
	}
	return schema.Validate(v)
}

// TestSchemaComplexityAnalyzerDependencies checks the classifier settings' dependencies on a
// classifier model router, which carries them.
func TestSchemaComplexityAnalyzerDependencies(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		analyzer  string
		wantError bool
	}{
		{
			name:     "base analyzer remains valid",
			analyzer: complexityAnalyzerSchemaConfig(),
		},
		{
			name:     "disabled session does not require semantic config",
			analyzer: complexityAnalyzerSchemaConfig(`,"session":{"enabled":false}`),
		},
		{
			name:      "enabled session requires semantic config",
			analyzer:  complexityAnalyzerSchemaConfig(`,"session":{"enabled":true}`),
			wantError: true,
		},
		{
			name:     "enabled session accepts semantic config",
			analyzer: complexityAnalyzerSchemaConfig(`,"session":{"enabled":true}`, `,"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"}`),
		},
		{
			name:     "enabled suggestions accept their own model without an llm block",
			analyzer: complexityAnalyzerSchemaConfig(semanticSchemaBlock, `,"suggestions":{"enabled":true,"provider":"openai","model":"gpt-5"}`),
		},
		{
			name:      "enabled suggestions require a model",
			analyzer:  complexityAnalyzerSchemaConfig(semanticSchemaBlock, `,"suggestions":{"enabled":true}`),
			wantError: true,
		},
		{
			name:      "enabled suggestions are not satisfied by a model without its provider",
			analyzer:  complexityAnalyzerSchemaConfig(semanticSchemaBlock, `,"suggestions":{"enabled":true,"model":"gpt-5"}`),
			wantError: true,
		},
		{
			name:      "enabled suggestions require a semantic block",
			analyzer:  complexityAnalyzerSchemaConfig(`,"suggestions":{"enabled":true,"provider":"openai","model":"gpt-5"}`),
			wantError: true,
		},
		{
			name:      "enabled suggestions reject a decision primary classifier",
			analyzer:  complexityAnalyzerSchemaConfig(semanticSchemaBlock, `,"classifier":"decision","suggestions":{"enabled":true,"provider":"openai","model":"gpt-5"}`),
			wantError: true,
		},
		{
			name:     "disabled suggestions need neither semantic nor a model",
			analyzer: complexityAnalyzerSchemaConfig(`,"suggestions":{"enabled":false}`),
		},
		{
			name:     "suggestions accept sample rate and lookback",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"sample_rate":0.25,"lookback_days":14}`),
		},
		{
			name:      "suggestions require enabled",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"sample_rate":0.25}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a zero sample rate",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"sample_rate":0}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a lookback past 90 days",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"lookback_days":91}`),
			wantError: true,
		},
		{
			name:      "suggestions reject unknown fields",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"samplerate":0.5}`),
			wantError: true,
		},
		{
			name: "suggestions accept run settings",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"every":"1w","start_at":"2026-11-06T04:30:00Z"},`+
				`"max_clustered_requests":5000,"min_cluster_requests":10,"provider":"openai","model":"gpt-5","instructions":"be brief"}`),
		},
		{
			name: "suggestions accept a decision tier step",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":"openai","model":"gpt-5",`+
				`"tier":{"classifier":"decision","provider":"typesafe","model":"jev-latest","instructions":"judge the work"}}`),
		},
		{
			name:     "suggestions accept an llm tier step without a model",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm"}}`),
		},
		{
			name: "suggestions accept an edited tier prompt and per-tier criteria",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"decision","prompt":"Refunds are SIMPLE.",`+
				`"instructions":"Which tier?","criteria":{"SIMPLE":{"definition":"One short answer.","signals":[],"examples":["where is my refund"]}}}}`),
		},
		{
			name:     "suggestions accept a tier prompt without a classifier, which defaults to llm",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"prompt":"Refunds are SIMPLE."}}`),
		},
		{
			name:      "suggestions reject tier criteria for an unknown tier",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"decision","criteria":{"HARD":{"definition":"x"}}}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject tier criteria without a definition",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"decision","criteria":{"SIMPLE":{"examples":["hi"]}}}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject an unknown tier classifier",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"lexical"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a tier provider without a model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":"openai"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a blank tier provider",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":"  ","model":"gpt-4o-mini"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a blank tier model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":"openai","model":"\t"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a blank tier provider and model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":" ","model":" "}}`),
			wantError: true,
		},
		{
			// As for the phrase model: Go's regexp \S is ASCII-only, so a
			// non-breaking space passed it, then strings.TrimSpace emptied the
			// tier provider and the config failed to load.
			name:      "suggestions reject a Unicode-whitespace-only tier provider",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":" ","model":"gpt-4o-mini"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a Unicode-whitespace-only tier model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":"openai","model":"\u0085"}}`),
			wantError: true,
		},
		{
			name:     "suggestions accept a tier provider and model",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"classifier":"llm","provider":"openai","model":"gpt-4o-mini"}}`),
		},
		{
			name:      "suggestions reject unknown tier fields",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"tier":{"mode":"llm"}}`),
			wantError: true,
		},
		{
			name:     "suggestions accept an hourly schedule",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"every":"6h"}}`),
		},
		{
			name:      "suggestions reject hours of a day or more",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"every":"24h"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a malformed first run",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"every":"1d","start_at":"tomorrow at 3"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject the old wall-clock fields",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"every":"1d","at":"03:00","timezone":"UTC"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject unknown schedule fields",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"cron":"0 3 * * *"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a provider without a model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":"openai"}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a whitespace-only provider and model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":"  ","model":"\t"}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a whitespace-only provider",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":" ","model":"gpt-5"}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a whitespace-only model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":"openai","model":"  "}`),
			wantError: true,
		},
		{
			// Go's regexp \S is ASCII-only, so a non-breaking space passed it,
			// then strings.TrimSpace emptied the model and the config failed
			// to load.
			name:      "suggestions reject a Unicode-whitespace-only model",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"provider":"openai","model":"\u00a0"}`),
			wantError: true,
		},
		{
			name:     "suggestions accept a first run with fractional seconds and an offset",
			analyzer: complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"start_at":"2028-02-29T23:59:59.5+05:30"}}`),
		},
		{
			name:      "suggestions reject a first run on an impossible date",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"start_at":"2026-99-99T03:00:00Z"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a first run past the end of its month",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"start_at":"2026-04-31T03:00:00Z"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a first run at an impossible time",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"schedule":{"start_at":"2026-11-06T24:00:00Z"}}`),
			wantError: true,
		},
		{
			name:      "suggestions reject a cluster budget below 1000",
			analyzer:  complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":{"enabled":true,"max_clustered_requests":10}`),
			wantError: true,
		},
		{
			name:     "semantic fallback none does not require llm config",
			analyzer: complexityAnalyzerSchemaConfig(`,"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small","fallback":"none"}`),
		},
		{
			name:      "semantic fallback llm requires llm config",
			analyzer:  complexityAnalyzerSchemaConfig(`,"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small","fallback":"llm"}`),
			wantError: true,
		},
		{
			name: "semantic fallback llm accepts llm config",
			analyzer: complexityAnalyzerSchemaConfig(
				`,"llm":{"provider":"openai","model":"gpt-4o-mini"}`,
				`,"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small","fallback":"llm"}`,
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := fmt.Sprintf(`{"model_routers":[%s]}`, modelRouterSchemaConfig(tt.analyzer))
			// Suggestions are a model router's; their rules are checked there.
			if strings.Contains(tt.analyzer, `"suggestions"`) {
				config = fmt.Sprintf(`{"model_routers":[%s]}`, modelRouterSchemaConfig(tt.analyzer))
			}
			err := validateConfig(t, compiled, config)
			if tt.wantError && err == nil {
				t.Fatal("expected schema validation to fail")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected schema validation to pass: %v", err)
			}
		})
	}
}

// TestSchemaSuggestionsModelMatchesGoTrimming pins the suggestions provider
// and model patterns to strings.TrimSpace: every rune Go trims away is
// rejected on its own, so a value the schema accepts is never emptied by
// normalization, while real content padded with those runes still passes.
func TestSchemaSuggestionsModelMatchesGoTrimming(t *testing.T) {
	compiled := compileSchema(t)
	validate := func(provider, model string) error {
		block, err := json.Marshal(map[string]any{"enabled": true, "provider": provider, "model": model})
		if err != nil {
			t.Fatal(err)
		}
		return validateConfig(t, compiled, fmt.Sprintf(`{"model_routers":[%s]}`,
			modelRouterSchemaConfig(complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":`+string(block)))))
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.IsSpace(r) {
			continue
		}
		if validate("openai", string(r)) == nil {
			t.Errorf("model %U alone is trimmed to nothing, yet the schema accepted it", r)
		}
		if validate(string(r), "gpt-5") == nil {
			t.Errorf("provider %U alone is trimmed to nothing, yet the schema accepted it", r)
		}
		if err := validate("openai", string(r)+"gpt-5"+string(r)); err != nil {
			t.Errorf("model with %U around it keeps its content, yet the schema refused it: %v", r, err)
		}
	}
}

// semanticSchemaBlock and suggestionsSchemaPrereqs satisfy what enabled
// suggestions require, so a suggestions case fails only on what it tests.
const (
	semanticSchemaBlock      = `,"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"}`
	suggestionsSchemaPrereqs = semanticSchemaBlock + `,"llm":{"provider":"openai","model":"gpt-4.1-mini"}`
)

func complexityAnalyzerSchemaConfig(fields ...string) string {
	return `{"keywords":{"simple_keywords":["simple"],"medium_keywords":["medium"],"complex_keywords":["complex"]}` + strings.Join(fields, "") + `}`
}

// modelRouterSchemaConfig turns a complexityAnalyzerSchemaConfig into a
// model_routers entry with the same classifier settings.
func modelRouterSchemaConfig(analyzer string) string {
	return `{"id":"router","name":"Router",` + strings.TrimPrefix(analyzer, "{")
}

// A classifier model router carries its own phrase suggestions block, enabled or not.
func TestSchemaModelRouterTakesSuggestions(t *testing.T) {
	compiled := compileSchema(t)
	for _, block := range []string{`{"enabled":true,"provider":"openai","model":"gpt-5"}`, `{"enabled":false}`} {
		analyzer := complexityAnalyzerSchemaConfig(suggestionsSchemaPrereqs, `,"suggestions":`+block)
		if err := validateConfig(t, compiled, fmt.Sprintf(`{"model_routers":[%s]}`, modelRouterSchemaConfig(analyzer))); err != nil {
			t.Fatalf("a model router must take suggestions %s: %v", block, err)
		}
	}
}

// A classifier model router takes its three tier phrase lists only: the schema declares no tier
// score thresholds, which no classifier reads, and no other keyword lists. Each refused config is
// a router the schema takes with one retired field added, so it is refused for that field alone.
func TestSchemaModelRouterRefusesRetiredClassifierFields(t *testing.T) {
	compiled := compileSchema(t)
	router := func(analyzer string) string {
		return fmt.Sprintf(`{"model_routers":[%s]}`, modelRouterSchemaConfig(analyzer))
	}
	base := complexityAnalyzerSchemaConfig()
	if err := validateConfig(t, compiled, router(base)); err != nil {
		t.Fatalf("the schema must take a model router with the three tier phrase lists: %v", err)
	}
	configs := map[string]string{
		"tier_boundaries": router(complexityAnalyzerSchemaConfig(`,"tier_boundaries":{"simple_medium":0.15,"medium_complex":0.35}`)),
	}
	for _, list := range []string{"code_keywords", "reasoning_keywords", "technical_keywords"} {
		configs[list] = router(strings.Replace(base, `"keywords":{`, `"keywords":{"`+list+`":["func"],`, 1))
	}
	for name, config := range configs {
		if err := validateConfig(t, compiled, config); err == nil {
			t.Errorf("the schema must refuse a model router with %s", name)
		}
	}
}

// A conditional router classifies nothing, and the loader drops any classifier settings it writes
// (fileModelRouter), so the rules that tie classifier settings together apply to classifier
// routers only. Each setting below is taken on a conditional router and refused on a classifier
// router with the same settings.
func TestSchemaClassifierRulesApplyToClassifierRoutersOnly(t *testing.T) {
	compiled := compileSchema(t)
	const semantic = `"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"}`
	settings := map[string]string{
		"the llm classifier without an llm block":    `"classifier":"llm"`,
		"session retention without a semantic block": `"session":{"enabled":true}`,
		"the llm fallback without an llm block":      `"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small","fallback":"llm"}`,
		"suggestions without a semantic block":       `"suggestions":{"enabled":true,"provider":"openai","model":"gpt-5"}`,
		"suggestions with no model and no llm block": semantic + `,"suggestions":{"enabled":true}`,
	}
	for name, setting := range settings {
		conditional := `{"model_routers":[{"id":"router","name":"Router","mode":"conditional","targets":[{"provider":"openai","weight":1}],` + setting + `}]}`
		if err := validateConfig(t, compiled, conditional); err != nil {
			t.Errorf("a conditional router must be taken with %s, which the loader drops: %v", name, err)
		}
		classifier := `{"model_routers":[{"id":"router","name":"Router","keywords":{"simple_keywords":["hi"],"medium_keywords":["build"],"complex_keywords":["design a system"]},` + setting + `}]}`
		if err := validateConfig(t, compiled, classifier); err == nil {
			t.Errorf("a classifier router must be refused with %s", name)
		}
	}
}

// The schema accepts governance.routing_rules and governance.complexity_analyzer_config, as
// deprecated and ignored, so a file written for an earlier release still validates: the loader
// drops both with a warning (ignoreRemovedRoutingConfig), as it does other removed keys.
func TestSchemaAcceptsRemovedRoutingKeysAsDeprecated(t *testing.T) {
	compiled := compileSchema(t)
	configs := map[string]string{
		"routing_rules":              `{"governance":{"routing_rules":[{"id":"r1","name":"Rule","cel_expression":"true","targets":[{"provider":"openai","model":"gpt-4o-mini","weight":1}]}]}}`,
		"complexity_analyzer_config": fmt.Sprintf(`{"governance":{"complexity_analyzer_config":%s}}`, complexityAnalyzerSchemaConfig()),
	}
	for key, config := range configs {
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("the schema must accept governance.%s: %v", key, err)
		}
	}

	data, err := os.ReadFile(getSchemaPath(t))
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("failed to parse schema JSON: %v", err)
	}
	governance := schema["properties"].(map[string]any)["governance"].(map[string]any)["properties"].(map[string]any)
	for key := range configs {
		property, ok := governance[key].(map[string]any)
		if !ok {
			t.Errorf("governance.%s is not declared", key)
			continue
		}
		if property["deprecated"] != true {
			t.Errorf("governance.%s is not marked deprecated", key)
		}
		if description, _ := property["description"].(string); !strings.HasPrefix(description, "Deprecated and ignored") {
			t.Errorf("governance.%s does not say it is ignored: %q", key, description)
		}
	}
}

// TestSchemaGuardrailRuleTarget verifies explicit MCP targets without breaking legacy LLM rules.
func TestSchemaGuardrailRuleTarget(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		target    string
		wantError bool
	}{
		{name: "explicit MCP target is valid", target: `,"target":"mcp"`},
		{name: "omitted target remains valid", target: ""},
		{name: "unknown target is rejected", target: `,"target":"agent"`, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := fmt.Sprintf(`{
				"guardrails_config": {
					"guardrail_rules": [{
						"id": 1,
						"name": "MCP rule",
						"enabled": true,
						"cel_expression": "true",
						"apply_to": "input"%s
					}]
				}
			}`, tt.target)

			err := validateConfig(t, compiled, config)
			if tt.wantError && err == nil {
				t.Fatal("config should be invalid")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("config should be valid, got: %v", err)
			}
		})
	}
}

// TestSchemaGuardrailRuleConversationWindow verifies config accepts the explicit
// history switch and rejects non-boolean values before Enterprise reconciliation.
func TestSchemaGuardrailRuleConversationWindow(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		window    string
		wantError bool
	}{
		{name: "current input only is valid", window: `,"send_all_conversation_turns":false,"max_turns_to_send":0`},
		{name: "all history is valid", window: `,"send_all_conversation_turns":true`},
		{name: "non boolean switch is rejected", window: `,"send_all_conversation_turns":"false"`, wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := fmt.Sprintf(`{
				"guardrails_config": {
					"guardrail_rules": [{
						"id": 1,
						"name": "Conversation rule",
						"enabled": true,
						"cel_expression": "true",
						"apply_to": "input"%s
					}]
				}
			}`, test.window)

			err := validateConfig(t, compiled, config)
			if test.wantError && err == nil {
				t.Fatal("config should be invalid")
			}
			if !test.wantError && err != nil {
				t.Fatalf("config should be valid, got: %v", err)
			}
		})
	}
}

func TestSchemaSCIMConfigValidation(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		config    string
		wantError bool
	}{
		{
			name:   "disabled okta with empty config is valid",
			config: `{"scim_config":{"enabled":false,"provider":"okta","config":{}}}`,
		},
		{
			name:   "disabled entra with empty config is valid",
			config: `{"scim_config":{"enabled":false,"provider":"entra","config":{}}}`,
		},
		{
			name:   "disabled keycloak with empty config is valid",
			config: `{"scim_config":{"enabled":false,"provider":"keycloak","config":{}}}`,
		},
		{
			name:      "enabled okta with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"okta","config":{}}}`,
			wantError: true,
		},
		{
			name:      "enabled entra with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"entra","config":{}}}`,
			wantError: true,
		},
		{
			name:      "enabled keycloak with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"keycloak","config":{}}}`,
			wantError: true,
		},
		{
			name: "enabled keycloak with required config is valid",
			config: `{
				"scim_config": {
					"enabled": true,
					"provider": "keycloak",
					"config": {
						"serverUrl": "https://keycloak.company.com",
						"realm": "bifrost-prod",
						"clientId": "bifrost",
						"clientSecret": "env.KEYCLOAK_CLIENT_SECRET"
					}
				}
			}`,
		},
		{
			name:      "enabled generic with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"generic","config":{}}}`,
			wantError: true,
		},
		{
			name:      "enabled zitadel with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"zitadel","config":{}}}`,
			wantError: true,
		},
		{
			name:   "enabled zitadel with required config is valid",
			config: `{"scim_config":{"enabled":true,"provider":"zitadel","config":{"domain":"acme.zitadel.cloud","clientId":"bifrost"}}}`,
		},
		{
			name:      "enabled google with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"google","config":{}}}`,
			wantError: true,
		},
		{
			name:   "enabled google with required config is valid",
			config: `{"scim_config":{"enabled":true,"provider":"google","config":{"domain":"company.com","clientId":"bifrost"}}}`,
		},
		{
			name:      "enabled google with credentialMode env but no serviceAccountEnvVar is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"google","config":{"domain":"company.com","clientId":"bifrost","credentialMode":"env"}}}`,
			wantError: true,
		},
		{
			name:      "enabled sailpoint with empty config is invalid",
			config:    `{"scim_config":{"enabled":true,"provider":"sailpoint","config":{}}}`,
			wantError: true,
		},
		{
			name:   "enabled sailpoint with required config is valid",
			config: `{"scim_config":{"enabled":true,"provider":"sailpoint","config":{"product":"isc","tenant":"acme"}}}`,
		},
		{
			name:      "unknown provider is rejected",
			config:    `{"scim_config":{"enabled":true,"provider":"pingfederate","config":{}}}`,
			wantError: true,
		},
		{
			name: "enabled generic with required config is valid",
			config: `{
				"scim_config": {
					"enabled": true,
					"provider": "generic",
					"config": {
						"issuerUrl": "https://idp.company.com",
						"clientId": "bifrost"
					}
				}
			}`,
		},
		{
			name: "enabled generic with claim SCIM attributes is valid",
			config: `{
				"scim_config": {
					"enabled": true,
					"provider": "generic",
					"config": {
						"issuerUrl": "https://idp.company.com",
						"clientId": "bifrost",
						"claimScimAttributes": {
							"department": {"attributeType": "user", "attributeValue": "department"}
						}
					}
				}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConfig(t, compiled, tt.config)
			if tt.wantError && err == nil {
				t.Fatal("expected validation error")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected config to validate, got: %v", err)
			}
		})
	}
}

// workloadIssuer returns the provider config suffix holding one trusted issuer at
// https://idp.example for audience a, with fields added to it.
func workloadIssuer(fields string) string {
	return `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"IdP","issuerUrl":"https://idp.example","audiences":["a"],` + fields + `}]}`
}

// TestSchemaSCIMSharedProvisioningFields pins the fields every identity provider inherits from
// the enterprise mapping.ProvisioningConfig: Cross App Access (crossAppAccess), workload
// identity (workloadIdentity), the token exchange host allowlist (tokenExchangeHosts),
// accessProfileResolutionStrategy and the minimum session lifetime (minSessionDuration). Each
// provider's config refuses unknown keys, so a provider missing one of them rejects a config
// the loader accepts.
func TestSchemaSCIMSharedProvisioningFields(t *testing.T) {
	compiled := compileSchema(t)

	providers := map[string]string{
		"okta":      `"issuerUrl":"https://acme.okta.com/oauth2/default","clientId":"bifrost","clientSecret":"env.OKTA_CLIENT_SECRET"`,
		"entra":     `"tenantId":"00000000-0000-0000-0000-000000000000","clientId":"bifrost"`,
		"keycloak":  `"serverUrl":"https://keycloak.company.com","realm":"bifrost-prod","clientId":"bifrost","clientSecret":"env.KEYCLOAK_CLIENT_SECRET"`,
		"zitadel":   `"domain":"acme.zitadel.cloud","clientId":"bifrost"`,
		"google":    `"domain":"company.com","clientId":"bifrost"`,
		"sailpoint": `"product":"isc","tenant":"acme"`,
		"generic":   `"issuerUrl":"https://idp.company.com","clientId":"bifrost"`,
	}
	scimConfig := func(provider, extra string) string {
		return `{"scim_config":{"enabled":true,"provider":"` + provider + `","config":{` + providers[provider] + extra + `}}}`
	}

	for provider := range providers {
		t.Run(provider+" accepts the shared provisioning fields", func(t *testing.T) {
			extra := `,"crossAppAccess":{"enabled":true,"accessTokenTtl":3600,"provisionUsers":false},` +
				`"workloadIdentity":{"additionalTrustedIssuers":[{"name":"AWS prod","kind":"aws","issuerUrl":"https://abc.tokens.sts.global.api.aws","audiences":["https://bifrost.example"]}]},` +
				`"tokenExchangeHosts":["auth.example.com","login.example.com:8443"],` +
				`"accessProfileResolutionStrategy":"order",` +
				`"minSessionDuration":"8h"`
			if err := validateConfig(t, compiled, scimConfig(provider, extra)); err != nil {
				t.Fatalf("expected config to validate, got: %v", err)
			}
		})
	}

	tests := []struct {
		name      string
		extra     string
		wantError bool
	}{
		{name: "okta syncAllUsers false is valid", extra: `,"syncAllUsers":false`},
		{name: "crossAppAccess accessTokenTtl 0 means the default", extra: `,"crossAppAccess":{"enabled":true,"accessTokenTtl":0}`},
		{name: "crossAppAccess accessTokenTtl at the 60 second floor", extra: `,"crossAppAccess":{"enabled":true,"accessTokenTtl":60}`},
		{name: "crossAppAccess accessTokenTtl below the floor", extra: `,"crossAppAccess":{"enabled":true,"accessTokenTtl":59}`, wantError: true},
		{name: "crossAppAccess accessTokenTtl above one day", extra: `,"crossAppAccess":{"enabled":true,"accessTokenTtl":86401}`, wantError: true},
		{name: "crossAppAccess rejects unknown keys", extra: `,"crossAppAccess":{"enabled":true,"trustedIssuer":"https://acme.okta.com"}`, wantError: true},
		{name: "generic trusted issuer with its claims", extra: workloadIssuer(`"kind":"generic","identityClaim":"client_id","machineCheck":{"kind":"sub_equals_claim","claim":"client_id"},"maxLifetimeSeconds":3600,"disabled":true`)},
		{name: "generic trusted issuer taking only mapped IDs", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"any"}`)},
		{name: "generic trusted issuer with a prefix rule", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"claim_prefix","claim":"preferred_username","value":"service-account-"}`)},
		{name: "trusted issuer on localhost over http", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"Local","kind":"aws","issuerUrl":"http://localhost:8381/realms/acme","audiences":["a"]}]}`},
		{name: "trusted issuer over plain http", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"aws","issuerUrl":"http://idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer URL with a query", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"aws","issuerUrl":"https://idp.example/?","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer URL with a fragment", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"aws","issuerUrl":"https://idp.example#","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer URL with user info", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"aws","issuerUrl":"https://u:p@idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer without an audience", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"aws","issuerUrl":"https://idp.example","audiences":[]}]}`, wantError: true},
		{name: "trusted issuer of an unknown kind", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"X","kind":"okta","issuerUrl":"https://idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer without a name", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"kind":"aws","issuerUrl":"https://idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer with a blank name", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"name":"  ","kind":"aws","issuerUrl":"https://idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "trusted issuer with an id", extra: `,"workloadIdentity":{"additionalTrustedIssuers":[{"id":"x","name":"X","kind":"aws","issuerUrl":"https://idp.example","audiences":["a"]}]}`, wantError: true},
		{name: "generic trusted issuer without an identity claim", extra: workloadIssuer(`"kind":"generic","machineCheck":{"kind":"any"}`), wantError: true},
		{name: "generic trusted issuer without a machine check", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp"`), wantError: true},
		{name: "machine check prefix that is empty", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"claim_prefix","claim":"preferred_username","value":""}`), wantError: true},
		{name: "machine check prefix without a value", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"claim_prefix","claim":"preferred_username"}`), wantError: true},
		{name: "machine check equals without a claim", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"claim_equals","value":"client-credentials"}`), wantError: true},
		{name: "machine check sub_equals_claim without a claim", extra: workloadIssuer(`"kind":"generic","identityClaim":"azp","machineCheck":{"kind":"sub_equals_claim"}`), wantError: true},
		{name: "tokenExchangeHosts rejects a URL", extra: `,"tokenExchangeHosts":["https://auth.example.com"]`, wantError: true},
		{name: "tokenExchangeHosts rejects a path", extra: `,"tokenExchangeHosts":["auth.example.com/oauth2"]`, wantError: true},
		{name: "accessProfileResolutionStrategy rejects unknown values", extra: `,"accessProfileResolutionStrategy":"first"`, wantError: true},
		{name: "minSessionDuration accepts whole days", extra: `,"minSessionDuration":"1d"`},
		{name: "minSessionDuration accepts compound h/m/s pairs", extra: `,"minSessionDuration":"1h30m"`},
		{name: "minSessionDuration rejects a number", extra: `,"minSessionDuration":1800`, wantError: true},
		{name: "minSessionDuration rejects free text", extra: `,"minSessionDuration":"soon"`, wantError: true},
		{name: "minSessionDuration rejects a signed duration", extra: `,"minSessionDuration":"+1h"`, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConfig(t, compiled, scimConfig("okta", tt.extra))
			if tt.wantError && err == nil {
				t.Fatal("expected validation error")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected config to validate, got: %v", err)
			}
		})
	}
}

func TestSchemaKeyAliases(t *testing.T) {
	schema := loadSchema(t)

	t.Run("base_key $def includes aliases field", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "base_key", "properties", "aliases")
		if !found {
			t.Error("$defs/base_key is missing 'aliases' property — aliases replaced per-provider deployments maps")
		}
	})

	t.Run("vertex_key $def includes project_number field", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "vertex_key", "allOf", 1, "properties", "vertex_key_config", "properties", "project_number")
		if !found {
			t.Error("$defs/vertex_key is missing 'project_number' property — VertexKeyConfig Go struct defines this field")
		}
	})

	t.Run("vertex_key_config does not include deployments field", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "vertex_key", "allOf", 1, "properties", "vertex_key_config", "properties", "deployments")
		if found {
			t.Error("$defs/vertex_key still has 'deployments' in vertex_key_config — deployments were moved to top-level key aliases")
		}
	})

	t.Run("key with aliases validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"vertex": {
					"keys": [{
						"name": "test",
						"value": "",
						"weight": 1,
						"models": ["gemini-2.0-flash"],
						"aliases": {"gemini-2.0-flash": "gemini-2.0-flash-001"},
						"vertex_key_config": {
							"project_id": "my-project",
							"region": "us-central1",
							"auth_credentials": "",
							"project_number": "123456"
						}
					}]
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("key with aliases should be valid, got: %v", err)
		}
	})

	t.Run("azure key with aliases validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"azure": {
					"keys": [{
						"name": "test",
						"value": "my-api-key",
						"weight": 1,
						"models": ["gpt-4o"],
						"aliases": {"gpt-4o": "gpt-4o-deployment"},
						"azure_key_config": {
							"endpoint": "https://my-resource.openai.azure.com",
							"api_version": "2024-02-01"
						}
					}]
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("azure key with aliases should be valid, got: %v", err)
		}
	})
}

func TestSchemaGovernanceModelConfigs(t *testing.T) {
	schemaPath := getSchemaPath(t)
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}
	var schema map[string]interface{}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("failed to parse schema: %v", err)
	}

	t.Run("governance includes model_configs property", func(t *testing.T) {
		_, found := navigateJSON(schema, "properties", "governance", "properties", "model_configs")
		if !found {
			t.Error("governance is missing 'model_configs' property — GovernanceData struct and per-model rate limiting depend on it")
		}
	})

	t.Run("governance with model_configs validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"governance": {
				"rate_limits": [{"id": "rl-1", "token_max_limit": 1000000, "token_reset_duration": "1m"}],
				"model_configs": [{"id": "mc-1", "model_name": "gemini-2.0-flash", "provider": "vertex", "rate_limit_id": "rl-1"}]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("governance with model_configs should be valid, got: %v", err)
		}
	})
}

// loadSchema reads and parses config.schema.json into a generic map.
func loadSchema(t *testing.T) map[string]interface{} {
	t.Helper()
	data, err := os.ReadFile(getSchemaPath(t))
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}
	var schema map[string]interface{}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("failed to parse schema: %v", err)
	}
	return schema
}

func TestSchemaClientMCPFields(t *testing.T) {
	schema := loadSchema(t)
	fields := []string{
		"allowed_headers",
		"mcp_agent_depth",
		"mcp_tool_execution_timeout",
		"mcp_code_mode_binding_level",
		"mcp_tool_sync_interval",
		"mcp_disable_auto_tool_inject",
		"mcp_enable_temp_token_auth",
	}
	for _, field := range fields {
		t.Run("client has "+field, func(t *testing.T) {
			_, found := navigateJSON(schema, "properties", "client", "properties", field)
			if !found {
				t.Errorf("client is missing '%s' property — ClientConfig Go struct defines this field", field)
			}
		})
	}

	t.Run("client MCP fields validate successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"client": {
				"allowed_headers": ["X-Custom-Header"],
				"mcp_agent_depth": 5,
				"mcp_tool_execution_timeout": 60,
				"mcp_code_mode_binding_level": "server",
				"mcp_tool_sync_interval": 10,
				"mcp_disable_auto_tool_inject": false,
				"mcp_enable_temp_token_auth": true
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("client with MCP fields should be valid, got: %v", err)
		}
	})
}

func TestSchemaProviderRawRequest(t *testing.T) {
	schema := loadSchema(t)

	for _, def := range []string{"provider", "provider_with_bedrock_config", "provider_with_vllm_config", "provider_with_azure_config", "provider_with_vertex_config"} {
		t.Run(def+" has send_back_raw_request", func(t *testing.T) {
			_, found := navigateJSON(schema, "$defs", def, "properties", "send_back_raw_request")
			if !found {
				t.Errorf("$defs/%s is missing 'send_back_raw_request' property — ProviderConfig Go struct defines this field", def)
			}
		})
		t.Run(def+" has custom_provider_config", func(t *testing.T) {
			_, found := navigateJSON(schema, "$defs", def, "properties", "custom_provider_config")
			if !found {
				t.Errorf("$defs/%s is missing 'custom_provider_config' property — ProviderConfig Go struct defines this field", def)
			}
		})
	}

	t.Run("provider with send_back_raw_request validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"openai": {
					"keys": [{"name": "test", "value": "sk-test", "weight": 1, "models": ["gpt-4"]}],
					"send_back_raw_request": true,
					"send_back_raw_response": true
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("provider with send_back_raw_request should be valid, got: %v", err)
		}
	})

	t.Run("provider with custom_provider_config validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"openai": {
					"keys": [{"name": "test", "value": "sk-test", "weight": 1, "models": ["gpt-4"]}],
					"custom_provider_config": {
						"base_provider_type": "openai",
						"is_key_less": false,
						"allowed_requests": {
							"chat_completion": true,
							"chat_completion_stream": true
						}
					}
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("provider with custom_provider_config should be valid, got: %v", err)
		}
	})
}

func TestSchemaGovernanceProviders(t *testing.T) {
	schema := loadSchema(t)

	t.Run("governance includes providers property", func(t *testing.T) {
		_, found := navigateJSON(schema, "properties", "governance", "properties", "providers")
		if !found {
			t.Error("governance is missing 'providers' property — GovernanceConfig Go struct defines this field")
		}
	})

	t.Run("governance with providers validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"governance": {
				"providers": [
					{"name": "openai", "budget_id": "b-1", "send_back_raw_request": true}
				]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("governance with providers should be valid, got: %v", err)
		}
	})
}

func TestSchemaMCPToolSyncInterval(t *testing.T) {
	schema := loadSchema(t)

	t.Run("mcp includes tool_sync_interval property", func(t *testing.T) {
		_, found := navigateJSON(schema, "properties", "mcp", "properties", "tool_sync_interval")
		if !found {
			t.Error("mcp is missing 'tool_sync_interval' property — MCPConfig Go struct defines this field")
		}
	})

	t.Run("mcp with tool_sync_interval validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"client_configs": [],
				"tool_sync_interval": "10m"
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("mcp with tool_sync_interval should be valid, got: %v", err)
		}
	})
}

// max_protocol_version is accepted globally (mcp) and per client, limited to the supported values.
func TestSchemaMCPMaxProtocolVersion(t *testing.T) {
	compiled := compileSchema(t)
	config := func(global, client string) string {
		return fmt.Sprintf(`{
			"mcp": {
				"max_protocol_version": %s,
				"client_configs": [
					{"name": "example", "connection_type": "http", "connection_string": "https://example.com/mcp", "max_protocol_version": %s}
				]
			}
		}`, global, client)
	}
	for _, v := range []string{`"auto"`, `"2026-07-28"`, `"2025-11-25"`, `"2025-06-18"`} {
		if err := validateConfig(t, compiled, config(v, v)); err != nil {
			t.Errorf("max_protocol_version %s should be valid, got: %v", v, err)
		}
	}
	if err := validateConfig(t, compiled, config(`"2024-11-05"`, `"auto"`)); err == nil {
		t.Error("an unsupported global max_protocol_version must be rejected")
	}
	if err := validateConfig(t, compiled, config(`"auto"`, `"latest"`)); err == nil {
		t.Error("an unsupported per-client max_protocol_version must be rejected")
	}
}

func TestSchemaMCPClientEndpointSlug(t *testing.T) {
	schema := loadSchema(t)

	t.Run("mcp_client_config includes endpoint_slug property", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "mcp_client_config", "properties", "endpoint_slug")
		if !found {
			t.Error("$defs/mcp_client_config is missing 'endpoint_slug' — MCPClientConfig Go struct serializes this field")
		}
	})

	clientConfig := func(slug string) string {
		return fmt.Sprintf(`{
			"mcp": {
				"client_configs": [
					{"name": "example", "connection_type": "http", "connection_string": "https://example.com/mcp", "endpoint_slug": %s}
				]
			}
		}`, slug)
	}

	t.Run("client config with valid endpoint_slug validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		if err := validateConfig(t, compiled, clientConfig(`"my-server-1"`)); err != nil {
			t.Errorf("client config with endpoint_slug should be valid, got: %v", err)
		}
	})

	t.Run("client config with non-url-safe endpoint_slug rejected", func(t *testing.T) {
		compiled := compileSchema(t)
		if err := validateConfig(t, compiled, clientConfig(`"My Server"`)); err == nil {
			t.Error("non-url-safe endpoint_slug must be rejected by the schema")
		}
	})
}

func TestSchemaMCPVirtualMCPs(t *testing.T) {
	schema := loadSchema(t)

	t.Run("mcp includes virtual_mcps property", func(t *testing.T) {
		_, found := navigateJSON(schema, "properties", "mcp", "properties", "virtual_mcps")
		if !found {
			t.Error("mcp is missing 'virtual_mcps' property — MCPConfig Go struct defines this field")
		}
	})

	t.Run("virtual_mcp_config def includes endpoint_slug property", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "virtual_mcp_config", "properties", "endpoint_slug")
		if !found {
			t.Error("$defs/virtual_mcp_config is missing 'endpoint_slug' — VirtualMCPConfig Go struct serializes this field")
		}
	})

	t.Run("virtual_mcps entry with explicit endpoint_slug validates", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"virtual_mcps": [
					{
						"name": "Platform Tools",
						"endpoint_slug": "platform-tools",
						"enabled": true,
						"tools": [
							{"mcp_client_name": "github", "tool_names": ["create_pull_request"]}
						],
						"virtual_key_ids": ["vk-1"]
					}
				]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("virtual_mcps entry should be valid, got: %v", err)
		}
	})

	t.Run("virtual_mcps entry with non-url-safe endpoint_slug rejected", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"virtual_mcps": [
					{"name": "Bad Slug", "endpoint_slug": "Not A Slug", "tools": [{"mcp_client_id": "c1"}]}
				]
			}
		}`
		if err := validateConfig(t, compiled, config); err == nil {
			t.Error("non-url-safe endpoint_slug must be rejected by the schema")
		}
	})

	t.Run("virtual_mcps entry missing required name/tools rejected", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{"mcp": {"virtual_mcps": [{"endpoint_slug": "x"}]}}`
		if err := validateConfig(t, compiled, config); err == nil {
			t.Error("virtual_mcps entry without name and tools must be rejected")
		}
	})

	t.Run("deprecated tool_groups still validates for backward compatibility", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"tool_groups": [
					{"name": "Legacy", "tools": [{"mcp_client_name": "github"}], "team_ids": ["t-1"]}
				]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("deprecated tool_groups should still validate, got: %v", err)
		}
	})
}

func TestSchemaVKRotationCooldownBounds(t *testing.T) {
	compiled := compileSchema(t)

	cooldownConfig := func(value string) string {
		return fmt.Sprintf(`{"client": {"vk_rotation_cooldown": %s}}`, value)
	}

	t.Run("valid duration string accepted", func(t *testing.T) {
		if err := validateConfig(t, compiled, cooldownConfig(`"5m"`)); err != nil {
			t.Errorf("duration string cooldown should be valid, got: %v", err)
		}
	})

	t.Run("zero accepted", func(t *testing.T) {
		if err := validateConfig(t, compiled, cooldownConfig(`0`)); err != nil {
			t.Errorf("zero cooldown should be valid, got: %v", err)
		}
	})

	t.Run("30 days in nanoseconds accepted", func(t *testing.T) {
		if err := validateConfig(t, compiled, cooldownConfig(`2592000000000000`)); err != nil {
			t.Errorf("30-day cooldown should be valid, got: %v", err)
		}
	})

	t.Run("negative integer rejected", func(t *testing.T) {
		if err := validateConfig(t, compiled, cooldownConfig(`-1`)); err == nil {
			t.Error("negative cooldown must be rejected by the schema")
		}
	})

	t.Run("integer above 30 days rejected", func(t *testing.T) {
		if err := validateConfig(t, compiled, cooldownConfig(`2592000000000001`)); err == nil {
			t.Error("cooldown above 30 days must be rejected by the schema")
		}
	})
}

func TestSchemaMCPToolManagerCodeMode(t *testing.T) {
	schema := loadSchema(t)

	t.Run("mcp_tool_manager_config includes code_mode_binding_level", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "mcp_tool_manager_config", "properties", "code_mode_binding_level")
		if !found {
			t.Error("$defs/mcp_tool_manager_config is missing 'code_mode_binding_level' — MCPToolManagerConfig Go struct defines this field")
		}
	})

	t.Run("tool_manager_config with code_mode_binding_level validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"client_configs": [],
				"tool_manager_config": {
					"tool_execution_timeout": 30,
					"max_agent_depth": 10,
					"code_mode_binding_level": "tool"
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("tool_manager_config with code_mode_binding_level should be valid, got: %v", err)
		}
		var root struct {
			MCP schemas.MCPConfig `json:"mcp"`
		}
		if err := json.Unmarshal([]byte(config), &root); err != nil {
			t.Errorf("failed to unmarshal mcp config: %v", err)
		}
		if root.MCP.ToolManagerConfig == nil {
			t.Fatal("tool_manager_config missing after unmarshal")
		}
		if root.MCP.ToolManagerConfig.ToolExecutionTimeout.D() != 30*time.Second {
			t.Errorf("tool_execution_timeout should be 30 seconds, got: %v", root.MCP.ToolManagerConfig.ToolExecutionTimeout.D())
		}
	})
}

func TestSchemaMCPClientConfigFields(t *testing.T) {
	schema := loadSchema(t)

	fields := []string{
		"client_id",
		"is_code_mode_client",
		"connection_string",
		"auth_type",
		// config.json declares OAuth inline via `oauth_config`; the
		// `oauth_config_id` FK is assigned server-side and is not settable here.
		"oauth_config",
		"headers",
		"tools_to_execute",
		"tools_to_auto_execute",
		"tool_sync_interval",
	}
	for _, field := range fields {
		t.Run("mcp_client_config has "+field, func(t *testing.T) {
			_, found := navigateJSON(schema, "$defs", "mcp_client_config", "properties", field)
			if !found {
				t.Errorf("$defs/mcp_client_config is missing '%s' property — MCPClientConfig Go struct defines this field", field)
			}
		})
	}

	t.Run("mcp_client_config with new fields validates (stdio)", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"client_configs": [{
					"client_id": "mcp-1",
					"name": "test-mcp",
					"is_code_mode_client": false,
					"connection_type": "stdio",
					"auth_type": "none",
					"tools_to_execute": ["*"],
					"tools_to_auto_execute": [],
					"stdio_config": {
						"command": "npx",
						"args": ["-y", "@modelcontextprotocol/server-filesystem"]
					}
				}]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("mcp_client_config with new fields (stdio) should be valid, got: %v", err)
		}
	})

	t.Run("mcp_client_config with SSE connection validates", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"mcp": {
				"client_configs": [{
					"name": "sse-client",
					"connection_type": "sse",
					"connection_string": "http://localhost:8080/sse",
					"auth_type": "headers",
					"headers": {"Authorization": "Bearer token123"}
				}]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("mcp_client_config with SSE connection should be valid, got: %v", err)
		}
	})
}

func TestSchemaMCPConnectionTypeSSE(t *testing.T) {
	schema := loadSchema(t)

	t.Run("connection_type enum includes sse", func(t *testing.T) {
		enumVal, found := navigateJSON(schema, "$defs", "mcp_client_config", "properties", "connection_type", "enum")
		if !found {
			t.Fatal("could not find connection_type enum in mcp_client_config")
		}
		enumArr, ok := enumVal.([]interface{})
		if !ok {
			t.Fatal("connection_type enum is not an array")
		}
		hasSSE := false
		for _, v := range enumArr {
			if s, ok := v.(string); ok && s == "sse" {
				hasSSE = true
				break
			}
		}
		if !hasSSE {
			t.Error("connection_type enum does not include 'sse' — MCPConnectionType supports SSE")
		}
	})
}

func TestSchemaAllowedOriginsWildcard(t *testing.T) {
	schemaPath := getSchemaPath(t)
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema: %v", err)
	}
	var schema map[string]interface{}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("failed to parse schema: %v", err)
	}

	t.Run("allowed_origins uses anyOf not oneOf", func(t *testing.T) {
		items, found := navigateJSON(schema, "properties", "client", "properties", "allowed_origins", "items")
		if !found {
			t.Fatal("could not find allowed_origins.items in schema")
		}
		itemsMap, ok := items.(map[string]interface{})
		if !ok {
			t.Fatal("allowed_origins.items is not an object")
		}
		if _, hasOneOf := itemsMap["oneOf"]; hasOneOf {
			t.Error("allowed_origins.items uses 'oneOf' — should use 'anyOf' because '*' matches both const and format:uri subschemas")
		}
		if _, hasAnyOf := itemsMap["anyOf"]; !hasAnyOf {
			t.Error("allowed_origins.items should use 'anyOf'")
		}
	})

	t.Run("allowed_origins wildcard validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"client": {
				"allowed_origins": ["*"]
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("allowed_origins with '*' should be valid, got: %v", err)
		}
	})
}

func TestSchemaBedrockKeyConfigSTSFields(t *testing.T) {
	schema := loadSchema(t)

	stsFields := []string{"role_arn", "external_id", "session_name"}
	for _, field := range stsFields {
		t.Run("$defs/bedrock_key has "+field, func(t *testing.T) {
			_, found := navigateJSON(schema, "$defs", "bedrock_key", "allOf", 1, "properties", "bedrock_key_config", "properties", field)
			if !found {
				t.Errorf("$defs/bedrock_key bedrock_key_config is missing '%s' — BedrockKeyConfig Go struct defines this field for STS AssumeRole", field)
			}
		})
	}

	t.Run("$defs/bedrock_key has batch_s3_config", func(t *testing.T) {
		_, found := navigateJSON(schema, "$defs", "bedrock_key", "allOf", 1, "properties", "bedrock_key_config", "properties", "batch_s3_config")
		if !found {
			t.Error("$defs/bedrock_key bedrock_key_config is missing 'batch_s3_config' — BedrockKeyConfig Go struct defines this field for batch operations")
		}
	})

	t.Run("bedrock config with STS fields validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"bedrock": {
					"keys": [
						{
							"name": "cross-account",
							"weight": 1,
							"models": ["us.anthropic.claude-sonnet-4-20250514-v1:0"],
							"bedrock_key_config": {
								"region": "us-west-2",
								"role_arn": "arn:aws:iam::123456789012:role/BedrockAccessRole",
								"session_name": "bifrost-cross-account",
								"external_id": "my-external-id"
							}
						}
					]
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("bedrock config with STS AssumeRole fields should be valid, got: %v", err)
		}
	})

	t.Run("bedrock config with batch_s3_config validates successfully", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"bedrock": {
					"keys": [
						{
							"name": "batch-key",
							"weight": 1,
							"models": ["us.anthropic.claude-sonnet-4-20250514-v1:0"],
							"bedrock_key_config": {
								"region": "us-east-1",
								"batch_s3_config": {
									"buckets": [
										{"bucket_name": "my-batch-bucket", "prefix": "bifrost/", "is_default": true},
										{"bucket_name": "my-secondary-bucket"}
									]
								}
							}
						}
					]
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err != nil {
			t.Errorf("bedrock config with batch_s3_config should be valid, got: %v", err)
		}
	})

	// allow_any_bucket lets a key with no bucket list keep serving the buckets virtual-key callers
	// name. It sits beside the list, alone or with it, and must be a boolean.
	t.Run("bedrock batch_s3_config accepts allow_any_bucket", func(t *testing.T) {
		compiled := compileSchema(t)
		for name, batch := range map[string]string{
			"alone":             `{"allow_any_bucket": true}`,
			"false":             `{"allow_any_bucket": false}`,
			"beside a list":     `{"buckets": [{"bucket_name": "team-files", "prefix": "uploads/"}], "allow_any_bucket": true}`,
			"empty bucket list": `{"buckets": [], "allow_any_bucket": true}`,
		} {
			config := `{"providers": {"bedrock": {"keys": [{"name": "batch-key", "weight": 1, "models": ["*"],
				"bedrock_key_config": {"region": "us-east-1", "batch_s3_config": ` + batch + `}}]}}}`
			if err := validateConfig(t, compiled, config); err != nil {
				t.Errorf("%s: batch_s3_config %s should be valid, got: %v", name, batch, err)
			}
		}
		config := `{"providers": {"bedrock": {"keys": [{"name": "batch-key", "weight": 1, "models": ["*"],
			"bedrock_key_config": {"region": "us-east-1", "batch_s3_config": {"allow_any_bucket": "yes"}}}]}}}`
		if err := validateConfig(t, compiled, config); err == nil {
			t.Error("a non-boolean allow_any_bucket should fail schema validation")
		}
	})

	t.Run("bedrock config with unknown fields is rejected", func(t *testing.T) {
		compiled := compileSchema(t)
		config := `{
			"providers": {
				"bedrock": {
					"keys": [
						{
							"name": "bad-key",
							"weight": 1,
							"models": ["us.anthropic.claude-sonnet-4-20250514-v1:0"],
							"bedrock_key_config": {
								"region": "us-east-1",
								"unknown_field": "should-fail"
							}
						}
					]
				}
			}
		}`
		if err := validateConfig(t, compiled, config); err == nil {
			t.Error("bedrock config with unknown fields should fail schema validation (additionalProperties: false)")
		}
	})
}

// TestSchemaLiveModelsSyncInterval pins the 0-or->=60 contract on
// framework.pricing.live_models_sync_interval. This schema is the source of
// truth users author against, so it has to reject the same values the config
// API rejects (ConfigHandler.updateConfig) and the file resolver silently
// clamps (ResolveFrameworkPricingConfig). A bare "minimum": 0 accepted 1-59
// and left the user with a config that validated and then behaved as 60.
func TestSchemaLiveModelsSyncInterval(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		value     string
		wantError bool
	}{
		{name: "zero disables the background refresh", value: "0"},
		{name: "the minimum enabled interval is accepted", value: "60"},
		{name: "the default is accepted", value: "3600"},
		{name: "below the minimum but above zero is rejected", value: "59", wantError: true},
		{name: "one second is rejected", value: "1", wantError: true},
		{name: "negative is rejected", value: "-1", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := `{"framework":{"pricing":{"live_models_sync_interval":` + tt.value + `}}}`
			err := validateConfig(t, compiled, config)
			if tt.wantError && err == nil {
				t.Errorf("live_models_sync_interval=%s should be rejected, got no error", tt.value)
			}
			if !tt.wantError && err != nil {
				t.Errorf("live_models_sync_interval=%s should be valid, got: %v", tt.value, err)
			}
		})
	}
}

// TestSchemaComplexitySemanticTimeout pins the timeout schema to what
// ComplexitySemanticConfig.UnmarshalJSON actually accepts. The two forms are one
// setting: the decoder takes a duration string or a number of milliseconds,
// rejects only negatives ("must be non-negative"), and normalized() then reads
// zero as "unset" and substitutes DefaultComplexitySemanticTimeout. A schema that
// accepted "0s" but rejected 0 flagged a config the gateway runs happily.
func TestSchemaComplexitySemanticTimeout(t *testing.T) {
	compiled := compileSchema(t)
	semantic := func(timeout string) string {
		return `{"model_routers": [{"id": "router", "name": "Router",
			"keywords": {"simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"]},
			"semantic": {"provider": "openai", "embedding_model": "text-embedding-3-small", "timeout": ` + timeout + `}
		}]}`
	}

	for name, timeout := range map[string]string{
		"zero as a number": "0",
		"zero as duration": `"0s"`,
		"number":           "1500",
		"fractional":       "1.5",
		"duration string":  `"1.5s"`,
	} {
		if err := validateConfig(t, compiled, semantic(timeout)); err != nil {
			t.Errorf("semantic timeout (%s) must be valid — the decoder accepts it, got: %v", name, err)
		}
	}

	for name, timeout := range map[string]string{
		"negative number":   "-1",
		"negative duration": `"-1s"`,
		"unitless string":   `"1500"`,
	} {
		if err := validateConfig(t, compiled, semantic(timeout)); err == nil {
			t.Errorf("semantic timeout (%s) must be rejected", name)
		}
	}
}

// TestSchemaComplexityLLMTimeout is the llm-block half of
// TestSchemaComplexitySemanticTimeout. Both blocks decode timeout the same way —
// a time.Duration with no empty-string sentinel, so absent, null, and zero all
// arrive as 0 and normalized() substitutes the default — which is why zero has to
// be accepted in both forms here too. Fields whose Go type is a string spell
// "unset" as "" and do reject an explicit zero; those carry a ^[1-9] pattern
// instead.
func TestSchemaComplexityLLMTimeout(t *testing.T) {
	compiled := compileSchema(t)
	llm := func(timeout string) string {
		return `{"model_routers": [{"id": "router", "name": "Router",
			"keywords": {"simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"]},
			"semantic": {"provider": "openai", "embedding_model": "text-embedding-3-small", "fallback": "llm"},
			"llm": {"provider": "openai", "model": "gpt-4.1-mini", "timeout": ` + timeout + `}
		}]}`
	}

	for name, timeout := range map[string]string{
		"zero as a number": "0",
		"zero as duration": `"0s"`,
		"number":           "4000",
		"fractional":       "2.5",
		"duration string":  `"2s"`,
	} {
		if err := validateConfig(t, compiled, llm(timeout)); err != nil {
			t.Errorf("llm timeout (%s) must be valid — the decoder accepts it and normalized() defaults zero, got: %v", name, err)
		}
	}

	for name, timeout := range map[string]string{
		"negative number":   "-1",
		"negative duration": `"-1s"`,
		"unitless string":   `"4000"`,
	} {
		if err := validateConfig(t, compiled, llm(timeout)); err == nil {
			t.Errorf("llm timeout (%s) must be rejected", name)
		}
	}
}

// TestSchemaComplexityLLMFallbackRequiresLLMBlock pins the schema to
// ComplexityAnalyzerConfig.Validate, which rejects a semantic block selecting the
// "llm" fallback with no llm block to run it. The conditional has to read the
// nested semantic.fallback and require both keys: an `if` that merely names a
// property passes vacuously when the property is absent, which would demand an
// llm block from every analyzer config that never mentioned a fallback.
func TestSchemaComplexityLLMFallbackRequiresLLMBlock(t *testing.T) {
	compiled := compileSchema(t)
	analyzer := func(body string) string {
		fields := `"keywords": {"simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"]}`
		if body != "" {
			fields += ", " + body
		}
		return `{"model_routers": [{"id": "router", "name": "Router", ` + fields + `}]}`
	}
	const semanticBase = `"provider": "openai", "embedding_model": "text-embedding-3-small"`
	const llmBlock = `"llm": {"provider": "openai", "model": "gpt-4.1-mini"}`

	valid := map[string]string{
		"llm fallback with its classifier":   `"semantic": {` + semanticBase + `, "fallback": "llm"}, ` + llmBlock,
		"fallback none without an llm block": `"semantic": {` + semanticBase + `, "fallback": "none"}`,
		// Validate() lets an llm block sit dormant so toggling the fallback back on
		// does not lose it.
		"dormant llm block under fallback none": `"semantic": {` + semanticBase + `, "fallback": "none"}, ` + llmBlock,
		// The vacuous-truth guards: neither of these names a fallback, so the
		// conditional must not fire.
		"semantic block with no fallback key": `"semantic": {` + semanticBase + `}`,
		"no semantic block at all":            `"llm": {"provider": "openai", "model": "gpt-4.1-mini"}`,
		"keywords only":                       "",
	}
	for name, body := range valid {
		if err := validateConfig(t, compiled, analyzer(body)); err != nil {
			t.Errorf("%s must be valid — the loader accepts it, got: %v", name, err)
		}
	}

	missing := analyzer(`"semantic": {` + semanticBase + `, "fallback": "llm"}`)
	if err := validateConfig(t, compiled, missing); err == nil {
		t.Error("an llm fallback with no llm block must be rejected: Validate reports \"requires an llm config block\"")
	}
}

// TestSchemaBudgetQuarterStartMonth pins the schema to the value range the Go
// layer actually accepts. BudgetResetConfig.QuarterStartMonth is a plain int, so
// an omitted quarter_start_month and an explicit 0 are indistinguishable after
// unmarshal - validateBudget therefore has to treat 0 as "unset", and the schema
// has to let that value through or config.json rejects a value the runtime
// documents as valid and handles correctly.
func TestSchemaBudgetQuarterStartMonth(t *testing.T) {
	compiled := compileSchema(t)

	budgetConfig := func(resetConfig string) string {
		return `{
			"governance": {
				"budgets": [{
					"id": "b-1",
					"max_limit": 100,
					"reset_duration": "1Q",
					"reset_config": ` + resetConfig + `
				}]
			}
		}`
	}

	t.Run("explicit zero is accepted as the unset value", func(t *testing.T) {
		if err := validateConfig(t, compiled, budgetConfig(`{"quarter_start_month": 0}`)); err != nil {
			t.Errorf("quarter_start_month 0 is documented as January and accepted by validateBudget, so the schema must accept it, got: %v", err)
		}
	})

	t.Run("an omitted quarter start is accepted", func(t *testing.T) {
		if err := validateConfig(t, compiled, budgetConfig(`{}`)); err != nil {
			t.Errorf("an empty reset_config should be valid, got: %v", err)
		}
	})

	t.Run("the 1-12 range still validates", func(t *testing.T) {
		for _, month := range []int{1, 4, 7, 10, 12} {
			cfg := budgetConfig(fmt.Sprintf(`{"quarter_start_month": %d}`, month))
			if err := validateConfig(t, compiled, cfg); err != nil {
				t.Errorf("quarter_start_month %d should be valid, got: %v", month, err)
			}
		}
	})

	t.Run("out of range months are still rejected", func(t *testing.T) {
		for _, month := range []int{-1, 13} {
			cfg := budgetConfig(fmt.Sprintf(`{"quarter_start_month": %d}`, month))
			if err := validateConfig(t, compiled, cfg); err == nil {
				t.Errorf("quarter_start_month %d is outside 1-12 and must be rejected", month)
			}
		}
	})

	// $defs/budget_line is a second copy of the same shape, reached through
	// customers, access profiles and provider configs. A budget written there
	// deserializes into the same Go struct, so the two copies have to agree on
	// which values they accept.
	t.Run("the budget_line copy accepts the same range", func(t *testing.T) {
		lineConfig := func(month string) string {
			return `{
				"governance": {
					"customers": [{
						"id": "c-1",
						"name": "Acme",
						"budgets": [{
							"id": "b-1",
							"max_limit": 100,
							"reset_duration": "1Q",
							"reset_config": {"quarter_start_month": ` + month + `}
						}]
					}]
				}
			}`
		}

		if err := validateConfig(t, compiled, lineConfig("0")); err != nil {
			t.Errorf("quarter_start_month 0 must be accepted here exactly as it is under governance.budgets, got: %v", err)
		}
		if err := validateConfig(t, compiled, lineConfig("4")); err != nil {
			t.Errorf("quarter_start_month 4 should be valid, got: %v", err)
		}
		if err := validateConfig(t, compiled, lineConfig("13")); err == nil {
			t.Error("quarter_start_month 13 is outside 1-12 and must be rejected")
		}
	})
}

// TestSchemaResetConfigRequiresQuarterlyDuration pins the quarterly-only rule the
// reset_config description already states. validateResetConfig rejects a quarter
// definition on any non-quarterly duration, so without this constraint a
// config.json passes schema validation and only fails later at reconciliation -
// the slowest possible place to learn the file is wrong.
func TestSchemaResetConfigRequiresQuarterlyDuration(t *testing.T) {
	compiled := compileSchema(t)

	// governance.budgets and $defs/budget_line are separate copies of the same
	// shape, so both need the constraint and both are checked here.
	scopes := map[string]func(string) string{
		"governance.budgets": func(budget string) string {
			return `{"governance": {"budgets": [` + budget + `]}}`
		},
		"$defs/budget_line via customers": func(budget string) string {
			return `{"governance": {"customers": [{"id": "c-1", "name": "Acme", "budgets": [` + budget + `]}]}}`
		},
	}

	for name, wrap := range scopes {
		t.Run(name, func(t *testing.T) {
			quarterly := `{"id": "b-1", "max_limit": 100, "reset_duration": "1Q", "reset_config": {"quarter_start_month": 4}}`
			if err := validateConfig(t, compiled, wrap(quarterly)); err != nil {
				t.Errorf("reset_config on a 1Q budget must stay valid, got: %v", err)
			}

			for _, duration := range []string{"1M", "1h", "1Y"} {
				cfg := wrap(`{"id": "b-1", "max_limit": 100, "reset_duration": "` + duration + `", "reset_config": {"quarter_start_month": 4}}`)
				if err := validateConfig(t, compiled, cfg); err == nil {
					t.Errorf("reset_config with reset_duration %q must be rejected: validateResetConfig refuses it at reconciliation", duration)
				}
			}

			// A quarter definition with no duration at all is the same mistake with
			// the evidence missing, so it has to be rejected too.
			orphan := wrap(`{"id": "b-1", "max_limit": 100, "reset_config": {"quarter_start_month": 4}}`)
			if err := validateConfig(t, compiled, orphan); err == nil {
				t.Error("reset_config with no reset_duration must be rejected")
			}

			// Budgets without a quarter definition are unaffected by the constraint.
			plain := wrap(`{"id": "b-1", "max_limit": 100, "reset_duration": "1M"}`)
			if err := validateConfig(t, compiled, plain); err != nil {
				t.Errorf("a budget with no reset_config must stay valid on any duration, got: %v", err)
			}
		})
	}
}

// TestSchemaVectorStoreTypes pins the schema's store list to what NewVectorStore
// can actually construct. The two drifted once already: chromem became a
// selectable store type in the framework while the schema still listed four,
// so a config the loader accepts read as invalid to every editor pointed at the
// published schema.
func TestSchemaVectorStoreTypes(t *testing.T) {
	// Each supported type and the $defs section that describes its config block.
	wantTypes := map[vectorstore.VectorStoreType]string{
		vectorstore.VectorStoreTypeWeaviate: "weaviate_config",
		vectorstore.VectorStoreTypeRedis:    "redis_config",
		vectorstore.VectorStoreTypeQdrant:   "qdrant_config",
		vectorstore.VectorStoreTypePinecone: "pinecone_config",
		vectorstore.VectorStoreTypeChromem:  "chromem_config",
		vectorstore.VectorStoreTypePgVector: "pgvector_config",
	}

	schema := loadSchema(t)
	rawEnum, found := navigateJSON(schema, "properties", "vector_store", "properties", "type", "enum")
	if !found {
		t.Fatal("vector_store.type is missing its enum")
	}
	enum, ok := rawEnum.([]interface{})
	if !ok {
		t.Fatalf("vector_store.type enum is not a list, got %T", rawEnum)
	}
	listed := make(map[string]bool, len(enum))
	for _, entry := range enum {
		value, ok := entry.(string)
		if !ok {
			t.Fatalf("vector_store.type enum holds a non-string entry %v", entry)
		}
		listed[value] = true
	}

	for storeType, configDef := range wantTypes {
		t.Run(string(storeType), func(t *testing.T) {
			if !listed[string(storeType)] {
				t.Errorf("vector_store.type enum is missing %q — NewVectorStore constructs this type", storeType)
			}
			if _, found := navigateJSON(schema, "$defs", configDef); !found {
				t.Errorf("$defs is missing %q — %q has no config schema", configDef, storeType)
			}
		})
	}

	// The reverse direction: a type the schema offers but the loader rejects
	// sends operators down a path that fails at boot.
	for value := range listed {
		if _, ok := wantTypes[vectorstore.VectorStoreType(value)]; !ok {
			t.Errorf("vector_store.type enum offers %q, which NewVectorStore cannot construct", value)
		}
	}

	// The backend config block is only meaningful next to the type that owns it.
	// Accepting a mismatched pair means the schema validates a config the loader
	// will reject at boot, which is the failure mode a schema exists to prevent.
	t.Run("config block must match the declared type", func(t *testing.T) {
		compiled := compileSchema(t)

		valid := map[string]string{
			"weaviate": `{"vector_store": {"enabled": true, "type": "weaviate", "config": {"scheme": "http", "host": "localhost:8080"}}}`,
			"redis":    `{"vector_store": {"enabled": true, "type": "redis", "config": {"addr": "localhost:6379"}}}`,
			"qdrant":   `{"vector_store": {"enabled": true, "type": "qdrant", "config": {"host": "localhost"}}}`,
			"pinecone": `{"vector_store": {"enabled": true, "type": "pinecone", "config": {"api_key": "k", "index_host": "h"}}}`,
			"chromem":  `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "/app/data/chromem"}}}`,
			"pgvector": `{"vector_store": {"enabled": true, "type": "pgvector", "config": {"host": "localhost", "port": "5432", "user": "bifrost", "password": "p", "db_name": "bifrost", "ssl_mode": "disable"}}}`,
		}
		for name, config := range valid {
			if err := validateConfig(t, compiled, config); err != nil {
				t.Errorf("%s paired with its own config must be valid, got: %v", name, err)
			}
		}

		mismatched := map[string]string{
			// chromem_config requires nothing, so an empty object satisfies it. A
			// type-blind branch lets that stand in for every other backend and
			// waves through a redis store with no addr to dial.
			"redis with an empty config":    `{"vector_store": {"enabled": true, "type": "redis", "config": {}}}`,
			"redis with a chromem config":   `{"vector_store": {"enabled": true, "type": "redis", "config": {"path": "/app/data/chromem"}}}`,
			"weaviate with a redis config":  `{"vector_store": {"enabled": true, "type": "weaviate", "config": {"addr": "localhost:6379"}}}`,
			"qdrant with a pinecone config": `{"vector_store": {"enabled": true, "type": "qdrant", "config": {"api_key": "k", "index_host": "h"}}}`,
			"pinecone with a qdrant config": `{"vector_store": {"enabled": true, "type": "pinecone", "config": {"host": "localhost"}}}`,
			"chromem with a redis config":   `{"vector_store": {"enabled": true, "type": "chromem", "config": {"addr": "localhost:6379"}}}`,
			"weaviate with an empty config": `{"vector_store": {"enabled": true, "type": "weaviate", "config": {}}}`,
			"pinecone with an empty config": `{"vector_store": {"enabled": true, "type": "pinecone", "config": {}}}`,
			// pgvector_config takes the connection fields the stores share, but
			// not the logs store's materialized-view and migration settings.
			"pgvector with a redis config":    `{"vector_store": {"enabled": true, "type": "pgvector", "config": {"addr": "localhost:6379"}}}`,
			"pgvector with an empty config":   `{"vector_store": {"enabled": true, "type": "pgvector", "config": {}}}`,
			"pgvector with a logs-only field": `{"vector_store": {"enabled": true, "type": "pgvector", "config": {"host": "localhost", "port": "5432", "user": "bifrost", "password": "p", "db_name": "bifrost", "ssl_mode": "disable", "matview_refresh_interval": "1m"}}}`,
			"redis with a pgvector config":    `{"vector_store": {"enabled": true, "type": "redis", "config": {"host": "localhost", "port": "5432", "user": "bifrost", "password": "p", "db_name": "bifrost", "ssl_mode": "disable"}}}`,
		}
		for name, config := range mismatched {
			if err := validateConfig(t, compiled, config); err == nil {
				t.Errorf("%s must be rejected: the config block belongs to a different backend", name)
			}
		}
	})

	// NewVectorStore rejects a nil config for every service-backed type
	// ("<type> config is required"), because each needs an endpoint to dial.
	// Chromem is the sole exception: a nil config there means memory-only mode.
	t.Run("service-backed types require a config block", func(t *testing.T) {
		compiled := compileSchema(t)

		for _, storeType := range []string{"weaviate", "redis", "qdrant", "pinecone", "pgvector"} {
			omitted := `{"vector_store": {"enabled": true, "type": "` + storeType + `"}}`
			if err := validateConfig(t, compiled, omitted); err == nil {
				t.Errorf("%s with no config block must be rejected: it has no endpoint to dial", storeType)
			}
		}

		// The negative control lives in "chromem config validates" below, which
		// pins the memory-only form as valid.
	})

	t.Run("chromem config validates", func(t *testing.T) {
		compiled := compileSchema(t)
		persistent := `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "/app/data/chromem", "compress": false}}}`
		if err := validateConfig(t, compiled, persistent); err != nil {
			t.Errorf("a persistent chromem store must be valid, got: %v", err)
		}
		// Path is optional: an empty config is chromem's memory-only mode.
		memoryOnly := `{"vector_store": {"enabled": true, "type": "chromem"}}`
		if err := validateConfig(t, compiled, memoryOnly); err != nil {
			t.Errorf("a memory-only chromem store must be valid, got: %v", err)
		}
		unknownField := `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "/app/data/chromem", "collection": "x"}}}`
		if err := validateConfig(t, compiled, unknownField); err == nil {
			t.Error("an unknown chromem config field must be rejected: ChromemConfig defines only path and compress")
		}
		// compress only reaches chromem.NewPersistentDB, so enabling it without a
		// path silently does nothing — reject it rather than let an operator
		// believe their memory-only store is compressed.
		compressNoPath := `{"vector_store": {"enabled": true, "type": "chromem", "config": {"compress": true}}}`
		if err := validateConfig(t, compiled, compressNoPath); err == nil {
			t.Error("compress without path must be rejected: compression only applies to a persistent store")
		}
		compressEmptyPath := `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "", "compress": true}}}`
		if err := validateConfig(t, compiled, compressEmptyPath); err == nil {
			t.Error("compress with an empty path must be rejected: an empty path is memory-only mode")
		}
		compressWithPath := `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "/app/data/chromem", "compress": true}}}`
		if err := validateConfig(t, compiled, compressWithPath); err != nil {
			t.Errorf("compress alongside a path must be valid, got: %v", err)
		}
		// newChromemStore trims the path before deciding between the persistent
		// and memory-only db, so a blank path is memory-only however it is
		// spelled. Both compression settings must reject it: writing one reads
		// as a persistent store that silently never persists.
		blankPaths := map[string]string{
			"empty, no compress":          `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": ""}}}`,
			"whitespace, no compress":     `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "   "}}}`,
			"empty, compress false":       `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "", "compress": false}}}`,
			"whitespace, compress false":  `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": " \t ", "compress": false}}}`,
			"whitespace, compress true":   `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "   ", "compress": true}}}`,
			"newline only, compress true": `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "\n", "compress": true}}}`,
		}
		for name, config := range blankPaths {
			if err := validateConfig(t, compiled, config); err == nil {
				t.Errorf("a blank chromem path (%s) must be rejected: omit path for memory-only mode", name)
			}
		}
		// The rejection must not spill onto real paths under either setting.
		for name, config := range map[string]string{
			"compress false": `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "/app/data/chromem", "compress": false}}}`,
			"compress true":  `{"vector_store": {"enabled": true, "type": "chromem", "config": {"path": "./relative path/chromem", "compress": true}}}`,
		} {
			if err := validateConfig(t, compiled, config); err != nil {
				t.Errorf("a non-blank chromem path (%s) must stay valid, got: %v", name, err)
			}
		}
	})
}

// TestSchemaGovernanceProjectsValidation pins the constraints a governance.projects declaration
// has to satisfy before the reconciler sees it: the two policies that cannot combine, the model
// tier the provider's own budget already covers, a rate limit that would enforce nothing, negative
// caps, and a members list the file cannot declare.
func TestSchemaGovernanceProjectsValidation(t *testing.T) {
	compiled := compileSchema(t)

	tests := []struct {
		name      string
		project   string
		wantError bool
	}{
		{
			name: "a full declaration is valid",
			project: `{
				"name": "atlas", "access_rule": "union", "split_policy": "equal",
				"budgets": [{"max_limit": 100, "reset_duration": "1M"}],
				"rate_limit": {"request_max_limit": 10, "request_reset_duration": "1m"},
				"provider_configs": [{"provider_name": "openai", "allowed_models": ["gpt-4o"],
					"budgets": [{"max_limit": 40, "reset_duration": "1d"}],
					"model_budgets": [{"model_name": "gpt-4o", "budgets": [{"max_limit": 5, "reset_duration": "1d"}]}]}],
				"mcp_configs": [{"mcp_client_name": "github", "tools_to_execute": ["*"]}]
			}`,
		},
		{name: "an open project cannot split equally", project: `{"name": "p", "access_rule": "union", "membership_mode": "open", "split_policy": "equal"}`, wantError: true},
		{name: "an open project with no split is valid", project: `{"name": "p", "access_rule": "union", "membership_mode": "open", "split_policy": "none"}`},
		{name: "an open project with the default split is valid", project: `{"name": "p", "access_rule": "union", "membership_mode": "open"}`},
		{name: "the wildcard model tier is rejected", project: `{"name": "p", "access_rule": "union", "provider_configs": [{"provider_name": "openai", "model_budgets": [{"model_name": "*"}]}]}`, wantError: true},
		{name: "an empty rate limit is rejected", project: `{"name": "p", "access_rule": "union", "rate_limit": {}}`, wantError: true},
		{name: "a token cap without its window is rejected", project: `{"name": "p", "access_rule": "union", "rate_limit": {"token_max_limit": 1000}}`, wantError: true},
		{name: "a request cap without its window is rejected", project: `{"name": "p", "access_rule": "union", "rate_limit": {"request_max_limit": 10, "token_reset_duration": "1h"}}`, wantError: true},
		{name: "one complete pair is a valid rate limit", project: `{"name": "p", "access_rule": "union", "rate_limit": {"token_max_limit": 1000, "token_reset_duration": "1h"}}`},
		{name: "a negative budget cap is rejected", project: `{"name": "p", "access_rule": "union", "budgets": [{"max_limit": -1, "reset_duration": "1M"}]}`, wantError: true},
		{name: "a negative token cap is rejected", project: `{"name": "p", "access_rule": "union", "rate_limit": {"token_max_limit": -1, "token_reset_duration": "1h"}}`, wantError: true},
		{name: "a negative request cap is rejected", project: `{"name": "p", "access_rule": "union", "rate_limit": {"request_max_limit": -1, "request_reset_duration": "1m"}}`, wantError: true},
		{name: "a members list cannot be declared", project: `{"name": "p", "access_rule": "union", "members": [{"user_id": "u-1"}]}`, wantError: true},
		{name: "content logging can be turned off for a project", project: `{"name": "p", "access_rule": "union", "disable_content_logging": true}`},
		{name: "content logging can be turned on for a project", project: `{"name": "p", "access_rule": "union", "disable_content_logging": false}`},
		{name: "content logging must be a boolean", project: `{"name": "p", "access_rule": "union", "disable_content_logging": "off"}`, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := fmt.Sprintf(`{"governance": {"projects": [%s]}}`, tt.project)
			err := validateConfig(t, compiled, config)
			if tt.wantError && err == nil {
				t.Fatal("config should be invalid")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("config should be valid, got: %v", err)
			}
		})
	}
}

// TestSchemaContentLoggingLayersAcceptNull pins that every content-logging layer config.json can
// carry (team, virtual key, provider key) takes null as inherit, the way the API and the Go *bool
// fields do, alongside both explicit decisions, and still refuses anything else.
func TestSchemaContentLoggingLayersAcceptNull(t *testing.T) {
	compiled := compileSchema(t)
	layers := map[string]func(value string) string{
		"team": func(value string) string {
			return fmt.Sprintf(`{"governance": {"teams": [{"id": "t1", "name": "t1", "disable_content_logging": %s}]}}`, value)
		},
		"virtual key": func(value string) string {
			return fmt.Sprintf(`{"governance": {"virtual_keys": [{"id": "vk1", "name": "vk1", "disable_content_logging": %s}]}}`, value)
		},
		"provider key": func(value string) string {
			return fmt.Sprintf(`{"providers": {"openai": {"keys": [{"name": "k1", "value": "sk-test", "weight": 1, "disable_content_logging": %s}]}}}`, value)
		},
	}
	for layer, config := range layers {
		for value, wantError := range map[string]bool{"null": false, "true": false, "false": false, `"off"`: true} {
			t.Run(layer+" "+value, func(t *testing.T) {
				err := validateConfig(t, compiled, config(value))
				if wantError && err == nil {
					t.Fatal("config should be invalid")
				}
				if !wantError && err != nil {
					t.Fatalf("config should be valid, got: %v", err)
				}
			})
		}
	}
}

// copilotKeyConfig builds a github-copilot provider config with the given key body.
func copilotKeyConfig(keyBody string) string {
	return fmt.Sprintf(`{
		"providers": {
			"github-copilot": {
				"keys": [{%s}]
			}
		}
	}`, keyBody)
}

// TestSchemaOAuthKeyConfig pins that oauth_key_config is accepted on any key (the base key
// definition carries it) and that the schema enforces the per-grant required fields, so a
// half-configured block is refused by the schema rather than at boot.
func TestSchemaOAuthKeyConfig(t *testing.T) {
	compiled := compileSchema(t)

	customProvider := func(keyBody string) string {
		return fmt.Sprintf(`{
		"providers": {
			"openai": {
				"keys": [{%s}]
			},
			"acme": {
				"keys": [{%s}],
				"custom_provider_config": {"base_provider_type": "openai"},
				"network_config": {"base_url": "https://llm.acme.example/v1"}
			}
		}
	}`, keyBody, keyBody)
	}

	const cc = `"oauth_key_config": {
		"grant_type": "client_credentials",
		"token_url": "https://idp.acme.example/oauth2/token",
		"client_id": "env.ACME_CLIENT_ID",
		"client_secret": "env.ACME_CLIENT_SECRET",
		"scopes": ["inference"],
		"auth_style": "body"
	}`
	const jb = `"oauth_key_config": {
		"grant_type": "jwt_bearer",
		"token_url": "https://idp.acme.example/oauth2/token",
		"private_key": "env.ACME_PRIVATE_KEY",
		"issuer": "svc-bifrost",
		"audience": "https://idp.acme.example/oauth2/token",
		"signing_algorithm": "ES256",
		"assertion_lifetime_seconds": 120
	}`

	valid := []struct {
		name   string
		config string
	}{
		{"client_credentials", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, ` + cc)},
		{"jwt_bearer", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, ` + jb)},
		{"alongside a value", customProvider(`"name": "k", "value": "sk", "models": ["*"], "weight": 1.0, ` + cc)},
		// OAuthKeyConfig.Validate treats 0 as "use the default lifetime", so the schema must too.
		{"zero assertion lifetime means the default", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "issuer": "i", "audience": "a", "assertion_lifetime_seconds": 0}`)},
	}
	for _, tt := range valid {
		t.Run("valid "+tt.name, func(t *testing.T) {
			if err := validateConfig(t, compiled, tt.config); err != nil {
				t.Fatalf("config should be valid: %v", err)
			}
		})
	}

	invalid := []struct {
		name   string
		config string
	}{
		{"client_credentials without secret", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "client_credentials", "token_url": "https://idp/token", "client_id": "id"}`)},
		{"jwt_bearer without issuer", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "audience": "a"}`)},
		{"unknown grant", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "password", "token_url": "https://idp/token"}`)},
		{"symmetric algorithm", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "issuer": "i", "audience": "a", "signing_algorithm": "HS256"}`)},
		{"unknown field", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "client_credentials", "token_url": "https://idp/token", "client_id": "id", "client_secret": "s", "refresh_token": "x"}`)},
		// Validate rejects a blank literal for every per-grant credential, so presence alone is
		// not enough: an empty string must fail the schema the same way a missing field does.
		{"blank client_id", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "client_credentials", "token_url": "https://idp/token", "client_id": "", "client_secret": "s"}`)},
		{"blank client_secret", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "client_credentials", "token_url": "https://idp/token", "client_id": "id", "client_secret": ""}`)},
		{"blank private_key", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "", "issuer": "i", "audience": "a"}`)},
		{"blank issuer", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "issuer": "", "audience": "a"}`)},
		{"blank audience", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "issuer": "i", "audience": ""}`)},
		{"negative assertion lifetime", customProvider(`"name": "k", "models": ["*"], "weight": 1.0, "oauth_key_config": {"grant_type": "jwt_bearer", "token_url": "https://idp/token", "private_key": "pem", "issuer": "i", "audience": "a", "assertion_lifetime_seconds": -1}`)},
	}
	for _, tt := range invalid {
		t.Run("invalid "+tt.name, func(t *testing.T) {
			if err := validateConfig(t, compiled, tt.config); err == nil {
				t.Fatal("config should be invalid")
			}
		})
	}
}

// TestSchemaAnthropicKeyConfig pins that anthropic_key_config.workload_identity is accepted on
// anthropic and anthropic-based custom provider keys, and that the schema demands the same
// shape as AnthropicWorkloadIdentityConfig.Validate: the three IDs and exactly one token source.
func TestSchemaAnthropicKeyConfig(t *testing.T) {
	compiled := compileSchema(t)

	providers := func(keyBody string) string {
		return fmt.Sprintf(`{
		"providers": {
			"anthropic": {
				"keys": [{%s}]
			},
			"acme": {
				"keys": [{%s}],
				"custom_provider_config": {"base_provider_type": "anthropic"},
				"network_config": {"base_url": "https://llm.acme.example"}
			}
		}
	}`, keyBody, keyBody)
	}
	const key = `"name": "k", "models": ["*"], "weight": 1.0, `
	const ids = `"federation_rule_id": "fdrl_01abc", "organization_id": "env.ANTHROPIC_ORG_ID", "service_account_id": "svac_01def"`

	valid := []struct {
		name   string
		config string
	}{
		{"token file", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "file", "path": "/var/run/secrets/anthropic/token"}}}`)},
		{"env token with workspace", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "workspace_id": "wrkspc_01ghi", "identity_source": {"type": "inline", "token": "env.ANTHROPIC_IDENTITY_TOKEN"}}}`)},
		{"alongside a value", providers(key + `"value": "sk-ant", "anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "file", "path": "/f"}}}`)},
		{"empty section", providers(key + `"value": "sk-ant", "anthropic_key_config": {}`)},
	}
	for _, tt := range valid {
		t.Run("valid "+tt.name, func(t *testing.T) {
			if err := validateConfig(t, compiled, tt.config); err != nil {
				t.Fatalf("config should be valid: %v", err)
			}
		})
	}

	invalid := []struct {
		name   string
		config string
	}{
		{"a file source carrying a token", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "file", "path": "/f", "token": "t"}}}`)},
		{"an inline source carrying a path", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "inline", "token": "t", "path": "/f"}}}`)},
		{"a file source without a path", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "file"}}}`)},
		{"an unknown source type", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "gcp_metadata"}}}`)},
		{"no identity source", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `}}`)},
		{"the flat identity_token_file field", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_token_file": "/f"}}`)},
		{"missing service account", providers(key + `"anthropic_key_config": {"workload_identity": {"federation_rule_id": "fdrl_01abc", "organization_id": "org", "identity_source": {"type": "file", "path": "/f"}}}`)},
		{"blank federation rule", providers(key + `"anthropic_key_config": {"workload_identity": {"federation_rule_id": "", "organization_id": "org", "service_account_id": "svac_01def", "identity_source": {"type": "file", "path": "/f"}}}`)},
		{"unknown field", providers(key + `"anthropic_key_config": {"workload_identity": {` + ids + `, "identity_source": {"type": "file", "path": "/f"}, "token_path": "/g"}}`)},
		{"unknown section field", providers(key + `"anthropic_key_config": {"workload_identity_federation": {}}`)},
	}
	for _, tt := range invalid {
		t.Run("invalid "+tt.name, func(t *testing.T) {
			if err := validateConfig(t, compiled, tt.config); err == nil {
				t.Fatal("config should be invalid")
			}
		})
	}
}

// TestSchemaGithubCopilotCredentialRequired pins that the schema demands a token, as
// core/utils.go does: every way to authenticate, including Sign in with GitHub, ends with one.
func TestSchemaGithubCopilotCredentialRequired(t *testing.T) {
	compiled := compileSchema(t)

	if err := validateConfig(t, compiled, copilotKeyConfig(`"name": "k", "value": "github_pat_abc", "models": ["*"], "weight": 1.0`)); err != nil {
		t.Fatalf("a token alone should be valid: %v", err)
	}
	for name, key := range map[string]string{
		"no token":       `"name": "k", "models": ["*"], "weight": 1.0`,
		"an empty token": `"name": "k", "value": "", "models": ["*"], "weight": 1.0`,
	} {
		if err := validateConfig(t, compiled, copilotKeyConfig(key)); err == nil {
			t.Errorf("%s should be invalid", name)
		}
	}
}

// TestSchemaAccessProfileMCPGrants covers the access-profile MCP keys. The
// schema drifted from the Go struct once already: the profile grant model was
// renamed to virtual_mcps / mcp_configs while the schema still declared only the
// retired spellings under additionalProperties:false, so every GitOps file that
// used the current keys failed validation.
func TestSchemaAccessProfileMCPGrants(t *testing.T) {
	profileConfig := func(body string) string {
		return fmt.Sprintf(`{"access_profiles": [{"name": "platform-default", %s}]}`, body)
	}

	t.Run("access_profile def declares virtual_mcps and mcp_configs", func(t *testing.T) {
		schema := loadSchema(t)
		for _, key := range []string{"virtual_mcps", "mcp_configs"} {
			if _, found := navigateJSON(schema, "$defs", "access_profile", "properties", key); !found {
				t.Errorf("$defs/access_profile is missing %q — TableAccessProfile serializes this field", key)
			}
		}
	})

	t.Run("virtual_mcps assignment validates", func(t *testing.T) {
		compiled := compileSchema(t)
		if err := validateConfig(t, compiled, profileConfig(`"virtual_mcps": [{"virtual_mcp_id": 1}]`)); err != nil {
			t.Errorf("virtual_mcps assignment should be valid, got: %v", err)
		}
	})

	t.Run("mcp_configs allowlist validates", func(t *testing.T) {
		compiled := compileSchema(t)
		body := `"mcp_configs": [{"mcp_client_id": "github", "tools_to_execute": ["create_pull_request"]}]`
		if err := validateConfig(t, compiled, profileConfig(body)); err != nil {
			t.Errorf("mcp_configs allowlist should be valid, got: %v", err)
		}
	})

	t.Run("mcp_configs allow-all and deny-all allowlists validate", func(t *testing.T) {
		compiled := compileSchema(t)
		for _, tools := range []string{`["*"]`, `[]`} {
			body := fmt.Sprintf(`"mcp_configs": [{"mcp_client_id": "github", "tools_to_execute": %s}]`, tools)
			if err := validateConfig(t, compiled, profileConfig(body)); err != nil {
				t.Errorf("tools_to_execute %s should be valid, got: %v", tools, err)
			}
		}
	})

	t.Run("virtual_mcps entry missing virtual_mcp_id rejected", func(t *testing.T) {
		compiled := compileSchema(t)
		if err := validateConfig(t, compiled, profileConfig(`"virtual_mcps": [{}]`)); err == nil {
			t.Error("virtual_mcps entry without virtual_mcp_id must be rejected")
		}
	})

	t.Run("virtual_mcps entry still rejects the retired tool_group_id key", func(t *testing.T) {
		compiled := compileSchema(t)
		if err := validateConfig(t, compiled, profileConfig(`"virtual_mcps": [{"tool_group_id": 1}]`)); err == nil {
			t.Error("virtual_mcps entry must not accept the retired tool_group_id spelling")
		}
	})

	t.Run("deprecated grant keys still validate for backward compatibility", func(t *testing.T) {
		compiled := compileSchema(t)
		body := `"mcp_tool_groups": [{"tool_group_id": 1}],
			"mcp_servers": [{"mcp_server_id": "github"}],
			"mcp_tool_overrides": [{"mcp_client_id": "github", "tool_name": "create_pull_request", "action": "include"}]`
		if err := validateConfig(t, compiled, profileConfig(body)); err != nil {
			t.Errorf("deprecated access-profile grant keys should still validate, got: %v", err)
		}
	})
}

func TestSchemaVirtualMCPByName(t *testing.T) {
	compiled := compileSchema(t)

	profile := func(body string) string {
		return fmt.Sprintf(`{"access_profiles": [{"name": "p", "virtual_mcps": [%s]}]}`, body)
	}
	project := func(body string) string {
		return fmt.Sprintf(`{"governance": {"projects": [{"name": "proj", "access_rule": "union", "virtual_mcps": [%s]}]}}`, body)
	}

	for _, tc := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"name only", `{"virtual_mcp_name": "Platform Tools"}`, true},
		{"id only still valid", `{"virtual_mcp_id": 1}`, true},
		{"both accepted, id wins at load", `{"virtual_mcp_name": "Platform Tools", "virtual_mcp_id": 1}`, true},
		{"neither rejected", `{}`, false},
		{"unknown key rejected", `{"virtual_mcp_slug": "x"}`, false},
		{"id zero rejected", `{"virtual_mcp_id": 0}`, false},
	} {
		t.Run("access_profile/"+tc.name, func(t *testing.T) {
			err := validateConfig(t, compiled, profile(tc.body))
			if tc.valid && err != nil {
				t.Errorf("expected valid, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Error("expected rejection")
			}
		})
		t.Run("project/"+tc.name, func(t *testing.T) {
			err := validateConfig(t, compiled, project(tc.body))
			if tc.valid && err != nil {
				t.Errorf("expected valid, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Error("expected rejection")
			}
		})
	}
}

// TestValidateConfigSchema_IssuerURLRequiredForDiscovery pins the schema's own
// statement of the load-time invariant: enabling OAuth discovery without a
// pinned issuer_url is rejected by the schema, not only by validateClientConfig.
func TestValidateConfigSchema_IssuerURLRequiredForDiscovery(t *testing.T) {
	schemaPath := filepath.Join(t.TempDir(), "config.schema.json")
	if err := os.WriteFile(schemaPath, loadLocalSchema(t), 0644); err != nil {
		t.Fatalf("failed to write temp schema: %v", err)
	}
	t.Setenv(ConfigSchemaURLEnv, schemaPath)

	for _, tc := range []struct {
		name    string
		config  string
		wantErr bool
	}{
		{"oauth without issuer_url", `{"client":{"mcp_server_auth_mode":"oauth"}}`, true},
		{"both without issuer_url", `{"client":{"mcp_server_auth_mode":"both","oauth2_server_config":{}}}`, true},
		{"oauth with issuer_url", `{"client":{"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"https://issuer.example.com"}}}`, false},
		{"headers without issuer_url", `{"client":{"mcp_server_auth_mode":"headers"}}`, false},
		{"oauth with additional_issuer_urls", `{"client":{"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"https://corp.example.com","additional_issuer_urls":["https://tunnel.example.com",{"value":"env.BIFROST_TUNNEL_ISSUER","env_var":"BIFROST_TUNNEL_ISSUER","from_env":true}]}}}`, false},
		{"additional_issuer_urls as a string", `{"client":{"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"https://corp.example.com","additional_issuer_urls":"https://tunnel.example.com"}}}`, true},
		{"oauth with browser_base_url", `{"client":{"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"https://tunnel.example.com","browser_base_url":"https://bifrost.corp.example.com"}}}`, false},
		{"browser_base_url as an env reference", `{"client":{"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"https://tunnel.example.com","browser_base_url":{"value":"env.BIFROST_BROWSER_URL","env_var":"BIFROST_BROWSER_URL","from_env":true}}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(tc.config))
			if tc.wantErr && err == nil {
				t.Fatal("expected schema validation to reject discovery without issuer_url")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected config to pass schema validation, got: %v", err)
			}
		})
	}
}

// TestSchemaCodeModeLimitsValueBytes keeps config.schema.json aligned with the server:
// max_value_bytes is 0 (the default) or at least 1024, in both places the limits live.
func TestSchemaCodeModeLimitsValueBytes(t *testing.T) {
	wrap := map[string]func(string) string{
		"client.mcp_code_mode_limits": func(limits string) string {
			return `{"client": {"mcp_code_mode_limits": ` + limits + `}}`
		},
		"mcp.tool_manager_config.code_mode_limits": func(limits string) string {
			return `{"mcp": {"tool_manager_config": {"code_mode_limits": ` + limits + `}}}`
		},
	}
	for where, config := range wrap {
		for _, tc := range []struct {
			limits  string
			wantErr bool
		}{
			{`{}`, false},
			{`{"max_value_bytes": 0}`, false},
			{`{"max_value_bytes": 1024}`, false},
			{`{"max_value_bytes": 1048576}`, false},
			{`{"max_value_bytes": 10}`, true},
			{`{"max_value_bytes": 1023}`, true},
		} {
			err := ValidateConfigSchema([]byte(config(tc.limits)), loadLocalSchema(t))
			if (err != nil) != tc.wantErr {
				t.Errorf("%s %s: err=%v, wantErr=%v", where, tc.limits, err, tc.wantErr)
			}
		}
	}
}

// TestValidateConfigSchema_VirtualKeyMetadata checks that config.schema.json enforces the same
// metadata rules as the configstore validator, including the reserved keys.
func TestValidateConfigSchema_VirtualKeyMetadata(t *testing.T) {
	tests := []struct {
		name     string
		metadata string
		wantErr  bool
	}{
		{name: "string values", metadata: `{"cost_center": "cc-42", "owner.email": "a@example.com", "env-name": ""}`},
		{name: "empty object", metadata: `{}`},
		{name: "non-string value", metadata: `{"cost_center": 42}`, wantErr: true},
		{name: "key with space", metadata: `{"cost center": "cc-42"}`, wantErr: true},
		{name: "empty key", metadata: `{"": "cc-42"}`, wantErr: true},
		{name: "value too long", metadata: `{"k": "` + strings.Repeat("v", 513) + `"}`, wantErr: true},
		{name: "not an object", metadata: `["cc-42"]`, wantErr: true},
		{name: "reserved key", metadata: `{"isAsyncRequest": "true"}`, wantErr: true},
		{name: "load balancer prefix", metadata: `{"bifrost_alb_provider": "x"}`, wantErr: true},
		{name: "reserved name as a substring", metadata: `{"my_bifrost_alb_x": "v", "isAsyncRequestCount": "1"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := `{"governance": {"virtual_keys": [{"id": "vk-1", "name": "Test Virtual Key", "value": "vk_test_123456", "metadata": ` + tt.metadata + `}]}}`
			err := ValidateConfigSchema([]byte(config), loadLocalSchema(t))
			if tt.wantErr && err == nil {
				t.Errorf("expected metadata %s to fail validation", tt.metadata)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("expected metadata %s to pass validation, got error: %v", tt.metadata, err)
			}
		})
	}
}

// TestValidateConfigSchema_InjectedTools pins injected_tools on every provider shape.
// The provider_with_*_config variants set additionalProperties:false, so a field listed
// only on the generic provider def is rejected for Bedrock, Azure, Vertex and the rest.
func TestValidateConfigSchema_InjectedTools(t *testing.T) {
	schema := loadLocalSchema(t)
	const injected = `"injected_tools": [{"name": "web_search", "mcp_client_name": "tavily", "tool_name": "search"}, {"name": "read_page", "mcp_client_name": "fetcher", "tool_name": "fetch"}]`
	// Each base config must pass on its own. A base that fails for an unrelated reason
	// fails identically with injected_tools added, which would hide a rejection.
	keyConfigs := map[string]string{
		"azure":      `, "azure_key_config": {"endpoint": "https://example.openai.azure.com"}`,
		"vertex":     `, "vertex_key_config": {"project_id": "p", "region": "us-central1"}`,
		"ollama":     `, "ollama_key_config": {"url": "http://localhost:11434"}`,
		"sgl":        `, "sgl_key_config": {"url": "http://localhost:30000"}`,
		"vllm":       `, "vllm_key_config": {"url": "http://localhost:8000", "model_name": "m"}`,
		"databricks": `, "databricks_key_config": {"workspace_url": "https://dbc-1234abcd-5678.cloud.databricks.com"}`,
	}
	for _, provider := range []string{"openai", "anthropic", "bedrock", "bedrock_mantle", "azure", "vertex", "ollama", "sgl", "vllm", "replicate", "databricks", "deepseek", "fireworks", "github_copilot"} {
		key := fmt.Sprintf(`{"name": "k", "value": "v", "weight": 1.0%s}`, keyConfigs[provider])
		base := fmt.Sprintf(`{"providers": {%q: {"keys": [%s]}}}`, provider, key)
		if err := ValidateConfigSchema([]byte(base), schema); err != nil {
			t.Errorf("%s: base config must pass before injected_tools is checked: %v", provider, err)
			continue
		}
		with := fmt.Sprintf(`{"providers": {%q: {"keys": [%s], %s}}}`, provider, key, injected)
		if err := ValidateConfigSchema([]byte(with), schema); err != nil {
			t.Errorf("%s: injected_tools rejected: %v", provider, err)
		}
	}

	// governance.providers is loaded for governance settings only (budget, rate limit), so
	// an injected_tools block there would be silently ignored. The schema must not
	// advertise it there.
	var doc struct {
		Properties struct {
			Governance struct {
				Properties struct {
					Providers struct {
						Items struct {
							Properties map[string]json.RawMessage `json:"properties"`
						} `json:"items"`
					} `json:"providers"`
				} `json:"properties"`
			} `json:"governance"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schema, &doc); err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	for _, field := range []string{"injected_tools", "safeguards_classifier"} {
		if _, ok := doc.Properties.Governance.Properties.Providers.Items.Properties[field]; ok {
			t.Errorf("governance.providers must not declare %s: its loader never reads it", field)
		}
	}

	openaiBase := `{"providers": {"openai": {"keys": [{"name": "k", "value": "v", "weight": 1.0}]}}}`
	if err := ValidateConfigSchema([]byte(openaiBase), schema); err != nil {
		t.Fatalf("openai base config must pass before the rejection cases mean anything: %v", err)
	}
	for _, block := range []string{`[]`, `[{"name": "read_page", "mcp_client_name": "fetcher", "tool_name": "fetch"}]`} {
		config := fmt.Sprintf(`{"providers": {"openai": {"keys": [{"name": "k", "value": "v", "weight": 1.0}], "injected_tools": %s}}}`, block)
		if err := ValidateConfigSchema([]byte(config), schema); err != nil {
			t.Errorf("%s: injected_tools rejected: %v", block, err)
		}
	}
	for name, block := range map[string]string{
		"old object shape":  `{"web_search": {"mcp_client_name": "tavily", "tool_name": "search"}}`,
		"missing name":      `[{"mcp_client_name": "tavily", "tool_name": "search"}]`,
		"name with a space": `[{"name": "web search", "mcp_client_name": "tavily", "tool_name": "search"}]`,
		"missing tool_name": `[{"name": "web_search", "mcp_client_name": "tavily"}]`,
		"empty client name": `[{"name": "web_search", "mcp_client_name": "", "tool_name": "search"}]`,
		"unknown field":     `[{"name": "web_search", "mcp_client_name": "tavily", "tool_name": "run", "max_results": 3}]`,
		"null entry":        `[null]`,
	} {
		config := fmt.Sprintf(`{"providers": {"openai": {"keys": [{"name": "k", "value": "v", "weight": 1.0}], "injected_tools": %s}}}`, block)
		if err := ValidateConfigSchema([]byte(config), schema); err == nil {
			t.Errorf("%s: expected injected_tools to fail validation", name)
		}
	}
}

// TestValidateConfigSchema_Passthrough pins passthrough on every provider shape, including a
// custom provider, and mirrors the rule checks PassthroughPolicy.Validate makes at write time.
func TestValidateConfigSchema_Passthrough(t *testing.T) {
	schema := loadLocalSchema(t)
	const passthrough = `"passthrough": {"allowed_routes": [{"methods": ["POST"], "path": "/v1/chat/completions"}, {"methods": ["GET", "DELETE"], "path": "/v1/files/*"}, {"path": "/v1beta/models/*:generateContent"}, {"path": "/v1/batches/**"}]}`
	keyConfigs := map[string]string{
		"azure":      `, "azure_key_config": {"endpoint": "https://example.openai.azure.com"}`,
		"vertex":     `, "vertex_key_config": {"project_id": "p", "region": "us-central1"}`,
		"ollama":     `, "ollama_key_config": {"url": "http://localhost:11434"}`,
		"sgl":        `, "sgl_key_config": {"url": "http://localhost:30000"}`,
		"vllm":       `, "vllm_key_config": {"url": "http://localhost:8000", "model_name": "m"}`,
		"databricks": `, "databricks_key_config": {"workspace_url": "https://dbc-1234abcd-5678.cloud.databricks.com"}`,
	}
	for _, provider := range []string{"openai", "anthropic", "bedrock", "bedrock_mantle", "azure", "vertex", "ollama", "sgl", "vllm", "replicate", "databricks", "deepseek", "fireworks", "github_copilot"} {
		key := fmt.Sprintf(`{"name": "k", "value": "v", "weight": 1.0%s}`, keyConfigs[provider])
		base := fmt.Sprintf(`{"providers": {%q: {"keys": [%s]}}}`, provider, key)
		if err := ValidateConfigSchema([]byte(base), schema); err != nil {
			t.Errorf("%s: base config must pass before passthrough is checked: %v", provider, err)
			continue
		}
		with := fmt.Sprintf(`{"providers": {%q: {"keys": [%s], %s}}}`, provider, key, passthrough)
		if err := ValidateConfigSchema([]byte(with), schema); err != nil {
			t.Errorf("%s: passthrough rejected: %v", provider, err)
		}
	}
	custom := `{"providers": {"baseten-sidecar": {"keys": [{"name": "k", "value": "v", "weight": 1.0}], "custom_provider_config": {"base_provider_type": "openai"}, ` + passthrough + `}}}`
	if err := ValidateConfigSchema([]byte(custom), schema); err != nil {
		t.Errorf("custom provider: passthrough rejected: %v", err)
	}

	config := func(block string) string {
		return `{"providers": {"openai": {"keys": [{"name": "k", "value": "v", "weight": 1.0}], "passthrough": ` + block + `}}}`
	}
	for _, block := range []string{`{"allowed_routes": []}`, `{"allowed_routes": [{"path": "/**"}]}`, `{"allowed_routes": [{"path": "/"}]}`, `{"allowed_routes": [{"path": "/v1/models/*/predict"}]}`, `{"allowed_routes": [{"path": "/v1/.well-known/**"}]}`} {
		if err := ValidateConfigSchema([]byte(config(block)), schema); err != nil {
			t.Errorf("%s: passthrough rejected: %v", block, err)
		}
	}
	for name, block := range map[string]string{
		"missing allowed_routes":  `{}`,
		"unknown field":           `{"allowed_routes": [], "deny": []}`,
		"rule without a path set": `{"allowed_routes": [{"methods": ["GET"]}]}`,
		"lowercase method":        `{"allowed_routes": [{"methods": ["get"], "path": "/v1/files"}]}`,
		"relative path":           `{"allowed_routes": [{"path": "v1/files"}]}`,
		"query in path":           `{"allowed_routes": [{"path": "/v1/files?purpose=batch"}]}`,
		"encoded path":            `{"allowed_routes": [{"path": "/v1/%66iles"}]}`,
		"empty segment":           `{"allowed_routes": [{"path": "/v1//files"}]}`,
		"trailing slash":          `{"allowed_routes": [{"path": "/v1/files/"}]}`,
		"dot segment":             `{"allowed_routes": [{"path": "/v1/./files"}]}`,
		"dot-dot segment":         `{"allowed_routes": [{"path": "/v1/../admin"}]}`,
		"inner double star":       `{"allowed_routes": [{"path": "/v1/**/content"}]}`,
		"double star in segment":  `{"allowed_routes": [{"path": "/v1/files**"}]}`,
		"unknown rule field":      `{"allowed_routes": [{"path": "/v1/files", "method": "GET"}]}`,
		"null rule":               `{"allowed_routes": [null]}`,
	} {
		if err := ValidateConfigSchema([]byte(config(block)), schema); err == nil {
			t.Errorf("%s: expected passthrough to fail validation", name)
		}
	}
}

// TestValidateConfigSchema_MCPOpenAPIClient pins the config.schema.json rules
// for connection_type "openapi": openapi_config is required there and only
// there, it must name a spec source, and only header-shaped auth types apply.
func TestValidateConfigSchema_MCPOpenAPIClient(t *testing.T) {
	schema := loadLocalSchema(t)
	mcpConfig := func(client string) string {
		return `{"mcp": {"client_configs": [` + client + `]}}`
	}
	for _, tc := range []struct {
		name    string
		client  string
		wantErr bool
	}{
		{"inline spec", `{"name":"petstore","connection_type":"openapi","openapi_config":{"spec":"openapi: 3.0.3\npaths: {}"}}`, false},
		{"spec_file with credentials and options", `{"name":"petstore","connection_type":"openapi","auth_type":"headers","headers":{"X-Tenant":"acme"},"openapi_config":{"spec_file":"specs/petstore.yaml","base_url":"https://api.example.com","security_credentials":{"ApiKeyAuth":{"value":"env.PETSTORE_KEY"},"Basic":{"username":"u","password":"env.P"}},"include_deprecated":true,"max_response_bytes":4096}}`, false},
		{"spec_url with per-user headers", `{"name":"petstore","connection_type":"openapi","auth_type":"per_user_headers","per_user_header_keys":["X-User-Token"],"openapi_config":{"spec_url":"https://api.example.com/openapi.json"}}`, false},
		{"spec with spec_url provenance", `{"name":"petstore","connection_type":"openapi","openapi_config":{"spec":"x","spec_url":"https://api.example.com/openapi.json"}}`, false},
		{"file spec_url refused", `{"name":"petstore","connection_type":"openapi","openapi_config":{"spec_url":"file:///etc/openapi.json"}}`, true},
		{"ftp base_url refused", `{"name":"petstore","connection_type":"openapi","openapi_config":{"spec":"x","base_url":"ftp://api.example.com/"}}`, true},
		{"missing openapi_config", `{"name":"petstore","connection_type":"openapi"}`, true},
		{"no spec source", `{"name":"petstore","connection_type":"openapi","openapi_config":{"base_url":"https://api.example.com"}}`, true},
		{"unknown openapi_config field", `{"name":"petstore","connection_type":"openapi","openapi_config":{"spec":"x","spec_path":"y"}}`, true},
		{"oauth auth refused", `{"name":"petstore","connection_type":"openapi","auth_type":"oauth","openapi_config":{"spec":"x"}}`, true},
		{"token exchange refused", `{"name":"petstore","connection_type":"openapi","auth_type":"token_exchange","token_exchange":{"audience":"a"},"openapi_config":{"spec":"x"}}`, true},
		{"openapi_config on http client", `{"name":"remote","connection_type":"http","connection_string":"https://mcp.example.com","openapi_config":{"spec":"x"}}`, true},
		{"http client unaffected", `{"name":"remote","connection_type":"http","connection_string":"https://mcp.example.com"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(mcpConfig(tc.client)), schema)
			if tc.wantErr && err == nil {
				t.Fatalf("expected %s to fail schema validation", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected %s to pass schema validation, got: %v", tc.name, err)
			}
		})
	}
}

// TestValidateConfigSchema_MCPPerUserAuthTypeNeedsHTTP pins the config.schema.json
// rule matching the boot check: the per-user auth types are refused on SSE and STDIO
// clients, and the shared auth types stay allowed there.
func TestValidateConfigSchema_MCPPerUserAuthTypeNeedsHTTP(t *testing.T) {
	schema := loadLocalSchema(t)
	mcpConfig := func(client string) string {
		return `{"mcp": {"client_configs": [` + client + `]}}`
	}
	for _, tc := range []struct {
		name    string
		client  string
		wantErr bool
	}{
		{"per_user_headers on http", `{"name":"remote","connection_type":"http","connection_string":"https://mcp.example.com","auth_type":"per_user_headers","per_user_header_keys":["x-key"]}`, false},
		{"per_user_headers on sse", `{"name":"remote","connection_type":"sse","connection_string":"https://mcp.example.com/sse","auth_type":"per_user_headers","per_user_header_keys":["x-key"]}`, true},
		{"per_user_oauth on sse", `{"name":"remote","connection_type":"sse","connection_string":"https://mcp.example.com/sse","auth_type":"per_user_oauth"}`, true},
		{"token_exchange on http", `{"name":"remote","connection_type":"http","connection_string":"https://mcp.example.com","auth_type":"token_exchange","token_exchange":{"audience":"a","use_idp_credentials":true}}`, false},
		{"token_exchange on sse", `{"name":"remote","connection_type":"sse","connection_string":"https://mcp.example.com/sse","auth_type":"token_exchange","token_exchange":{"audience":"a","use_idp_credentials":true}}`, true},
		{"per_user_headers on stdio", `{"name":"local","connection_type":"stdio","stdio_config":{"command":"npx"},"auth_type":"per_user_headers","per_user_header_keys":["x-key"]}`, true},
		{"oauth on sse", `{"name":"remote","connection_type":"sse","connection_string":"https://mcp.example.com/sse","auth_type":"oauth"}`, false},
		{"headers on stdio", `{"name":"local","connection_type":"stdio","stdio_config":{"command":"npx"},"auth_type":"headers"}`, false},
		{"sse without auth_type", `{"name":"remote","connection_type":"sse","connection_string":"https://mcp.example.com/sse"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(mcpConfig(tc.client)), schema)
			if tc.wantErr && err == nil {
				t.Fatalf("expected %s to fail schema validation", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected %s to pass schema validation, got: %v", tc.name, err)
			}
		})
	}
}

// TestSchemaAuditLogsSigningKeys pins the audit signing-key rules the gateway
// enforces at startup: a literal key needs 32 characters (an env. reference
// is resolved later), and several keys need active_key_id, where hmac_key
// counts as the key "default".
func TestSchemaAuditLogsSigningKeys(t *testing.T) {
	compiled := compileSchema(t)
	key := `"` + strings.Repeat("k", 32) + `"`

	tests := []struct {
		name      string
		auditLogs string
		wantError bool
	}{
		{name: "one named key", auditLogs: `{"hmac_keys":[{"id":"a","key":` + key + `}]}`},
		{name: "env reference key", auditLogs: `{"hmac_key":"env.AUDIT_KEY"}`},
		{name: "short literal hmac_key", auditLogs: `{"hmac_key":"short"}`, wantError: true},
		{name: "short literal named key", auditLogs: `{"hmac_keys":[{"id":"a","key":"short"}]}`, wantError: true},
		{name: "two named keys without active_key_id", auditLogs: `{"hmac_keys":[{"id":"a","key":` + key + `},{"id":"b","key":` + key + `}]}`, wantError: true},
		{name: "two named keys with active_key_id", auditLogs: `{"hmac_keys":[{"id":"a","key":` + key + `},{"id":"b","key":` + key + `}],"active_key_id":"b"}`},
		{name: "hmac_key plus a named key without active_key_id", auditLogs: `{"hmac_key":` + key + `,"hmac_keys":[{"id":"a","key":` + key + `}]}`, wantError: true},
		{name: "hmac_key plus a named key with active_key_id", auditLogs: `{"hmac_key":` + key + `,"hmac_keys":[{"id":"a","key":` + key + `}],"active_key_id":"a"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConfig(t, compiled, `{"audit_logs":`+tt.auditLogs+`}`)
			if tt.wantError && err == nil {
				t.Fatal("expected schema validation to fail")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("expected schema validation to pass, got: %v", err)
			}
		})
	}
}

func TestValidateConfigSchema_DatasheetOverrideConstraints(t *testing.T) {
	schema := loadLocalSchema(t)
	for _, tc := range []struct {
		name    string
		fields  string
		wantErr bool
	}{
		{"provider patch", `"params_patch":{"provider":"anthropic"}`, true},
		{"null provider patch", `"params_patch":{"provider":null}`, true},
		{"provider patch with pricing", `"params_patch":{"provider":"anthropic"},"pricing_patch":{"input_cost_per_token":1}`, true},
		{"custom missing mode", `"is_custom":true`, true},
		{"custom empty mode", `"is_custom":true,"mode":""`, true},
		{"custom whitespace mode", `"is_custom":true,"mode":" \t\n"`, true},
		{"custom valid mode", `"is_custom":true,"mode":"chat"`, false},
		{"custom padded mode", `"is_custom":true,"mode":" chat "`, false},
		{"mode wide pricing", `"pricing_patch":{"context_length":64000}`, false},
		{"empty noncustom mode", `"mode":"","pricing_patch":{"input_cost_per_token":1}`, false},
		{"other parameters", `"params_patch":{"supports_mcp":true,"max_output_tokens":1024,"custom_parameter":null},"pricing_patch":{"input_cost_per_token":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"datasheet_overrides":[{"provider":"openai","model":"m",` + tc.fields + `}]}`
			err := ValidateConfigSchema([]byte(config), schema)
			if (err != nil) != tc.wantErr {
				t.Errorf("validation error = %v, want error = %v", err, tc.wantErr)
			}
		})
	}

	// The loader trims provider and model and skips an entry whose identity
	// is then empty, so the schema must reject a whitespace-only value.
	for _, tc := range []struct {
		name     string
		identity string
		wantErr  bool
	}{
		{"empty provider", `"provider":"","model":"m"`, true},
		{"whitespace provider", `"provider":" \t\n","model":"m"`, true},
		{"empty model", `"provider":"openai","model":""`, true},
		{"whitespace model", `"provider":"openai","model":"  "`, true},
		{"padded identity", `"provider":" openai ","model":" m "`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"datasheet_overrides":[{` + tc.identity + `,"pricing_patch":{"input_cost_per_token":1}}]}`
			err := ValidateConfigSchema([]byte(config), schema)
			if (err != nil) != tc.wantErr {
				t.Errorf("validation error = %v, want error = %v", err, tc.wantErr)
			}
		})
	}
}

// The schema's schedule patterns must accept exactly what the Go schedule
// parser accepts, or config.json passes schema validation and then fails to
// load (or the reverse).
func TestConfigSchemaSuggestionsScheduleMatchesParser(t *testing.T) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(loadLocalSchema(t)))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("config.schema.json", doc); err != nil {
		t.Fatalf("add schema: %v", err)
	}
	schedule, err := c.Compile("config.schema.json#/$defs/complexity_suggestions_schedule")
	if err != nil {
		t.Fatalf("compile schedule schema: %v", err)
	}
	for _, unit := range []string{"h", "d", "w"} {
		for n := 1; n <= 40; n++ {
			every := fmt.Sprintf("%d%s", n, unit)
			goErr := (&configstore.ComplexitySuggestionsSchedule{Every: every}).Validate()
			schemaErr := schedule.Validate(map[string]any{"every": every})
			if (goErr == nil) != (schemaErr == nil) {
				t.Errorf("%s: parser error %v, schema error %v", every, goErr, schemaErr)
			}
		}
	}
	// start_at: the schema's pattern accepts exactly the RFC 3339 times the Go
	// decoder does.
	for _, start := range []string{"2026-11-12T03:00:00Z", "2026-11-12T08:30:00+05:30", "2026-11-12T03:00:00.5Z",
		"2026-11-12T03:00Z", "2026-11-12 03:00:00Z", "2026-11-12", "tomorrow"} {
		var decoded configstore.ComplexitySuggestionsSchedule
		goErr := json.Unmarshal([]byte(`{"start_at":"`+start+`"}`), &decoded)
		schemaErr := schedule.Validate(map[string]any{"start_at": start})
		if (goErr == nil) != (schemaErr == nil) {
			t.Errorf("start_at %s: decoder error %v, schema error %v", start, goErr, schemaErr)
		}
	}
}

// TestValidateConfigSchema_RelayJob pins that a route's job block loads from config.json, and that
// a malformed one is refused when the file loads.
func TestValidateConfigSchema_RelayJob(t *testing.T) {
	relay := func(job string) string {
		return `{"relays": [{"name": "textract", "base_url": "https://textract.us-east-1.amazonaws.com", "auth": {"type": "aws_sigv4", "aws": {"service": "textract"}},
			"credential": {"aws": {"region": "us-east-1"}}, "routes": [{"method": "POST", "path": "/", "headers": {"X-Amz-Target": "Textract.Start*"}, "job": ` + job + `}]}]}`
	}
	textract := `{"id_path": "JobId", "poll": {"method": "POST", "path": "/", "headers": {"X-Amz-Target": "Textract.GetDocumentAnalysis"}, "body": "{\"JobId\":\"{{job.id}}\"}", "content_type": "application/x-amz-json-1.1"},
		"status_path": "JobStatus", "succeeded": ["SUCCEEDED", "PARTIAL_SUCCESS"], "failed": ["FAILED"], "interval_seconds": 15, "timeout_seconds": 21600,
		"usage": {"units_path": "DocumentMetadata.Pages", "cost_per_unit": 0.0015}}`
	for _, tc := range []struct {
		name  string
		job   string
		valid bool
	}{
		{"textract job", textract, true},
		{"no succeeded status", `{"id_path": "JobId", "poll": {"path": "/"}, "status_path": "s", "succeeded": []}`, false},
		{"unknown poll field", `{"id_path": "JobId", "poll": {"path": "/", "url": "https://x"}, "status_path": "s", "succeeded": ["x"]}`, false},
		{"timeout over 7 days", `{"id_path": "JobId", "poll": {"path": "/"}, "status_path": "s", "succeeded": ["x"], "timeout_seconds": 604801}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(relay(tc.job)), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Fatalf("expected the job to pass validation: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected the job to fail validation")
			}
		})
	}
}

// TestValidateConfigSchema_RelayInheritBodyOverrides pins the route switch that turns the relay's
// body_overrides off.
func TestValidateConfigSchema_RelayInheritBodyOverrides(t *testing.T) {
	cfg := func(v string) []byte {
		return []byte(`{"relays": [{"name": "tavily", "base_url": "https://api.tavily.com", "auth": {"type": "bearer"}, "credential": {"value": "tvly-x"},
			"body_overrides": {"include_usage": true}, "routes": [{"method": "POST", "path": "/usage", "inherit_body_overrides": ` + v + `}]}]}`)
	}
	if err := ValidateConfigSchema(cfg("false"), loadLocalSchema(t)); err != nil {
		t.Fatalf("expected inherit_body_overrides: false to pass validation: %v", err)
	}
	if err := ValidateConfigSchema(cfg(`"no"`), loadLocalSchema(t)); err == nil {
		t.Fatal("expected a non-boolean inherit_body_overrides to fail validation")
	}
}

// TestValidateConfigSchema_AuditLogConnectors pins the audit_logs.connectors
// shapes: each destination type with its own fields, secrets as literals, env
// references or secret objects, required fields when enabled, and https unless
// a Splunk entry opts into plain http.
func TestValidateConfigSchema_AuditLogConnectors(t *testing.T) {
	t.Run("null connectors", func(t *testing.T) {
		// Like every other array section of the file, connectors must be an array.
		if err := ValidateConfigSchema([]byte(`{"audit_logs": {"connectors": null}}`), loadLocalSchema(t)); err == nil {
			t.Fatal("expected null connectors to fail validation")
		}
	})

	const lake = `"location": "s3://aws-security-data-lake-us-east-1-abc/ext/bifrost/", "region": "us-east-1", "account_id": "123456789012", "role_arn": "arn:aws:iam::123456789012:role/sl-provider", "external_id": "env.SL_EXTERNAL_ID"`
	for _, tc := range []struct {
		name  string
		entry string
		valid bool
	}{
		{"splunk https", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec.example.com:8088", "token": "env.HEC_TOKEN", "index": "audit", "ca_cert": {"value": "-----BEGIN CERTIFICATE-----"}, "high_severity_only": true}}`, true},
		{"splunk http with allow_http", `{"type": "splunk", "enabled": true, "config": {"endpoint": "http://10.0.0.5:8088", "token": "t", "allow_http": true}}`, true},
		{"splunk http without allow_http", `{"type": "splunk", "enabled": true, "config": {"endpoint": "http://10.0.0.5:8088", "token": "t"}}`, false},
		{"splunk enabled without token", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec:8088"}}`, false},
		{"splunk disabled may be incomplete", `{"type": "splunk", "enabled": false, "config": {"endpoint": "https://hec:8088"}}`, true},
		{"splunk with a sumo field", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec:8088", "token": "t", "url": "https://x"}}`, false},
		{"sumologic https", `{"type": "sumologic", "enabled": true, "config": {"url": "https://collectors.sumologic.com/receiver/v1/http/abc", "source_category": "sec/bifrost"}}`, true},
		{"sumologic env reference", `{"type": "sumologic", "enabled": true, "config": {"url": {"env_var": "SUMO_URL", "from_env": true}}}`, true},
		{"sumologic http string", `{"type": "sumologic", "enabled": true, "config": {"url": "http://collectors.sumologic.com/receiver/v1/http/abc"}}`, false},
		{"sumologic http object", `{"type": "sumologic", "enabled": true, "config": {"url": {"value": "http://collectors.sumologic.com/receiver/v1/http/abc"}}}`, false},
		{"securitylake", `{"type": "securitylake", "enabled": true, "config": {` + lake + `, "flush_interval_seconds": 300}}`, true},
		{"securitylake bad account", `{"type": "securitylake", "enabled": true, "config": {` + strings.Replace(lake, "123456789012\"", "1234\"", 1) + `}}`, false},
		{"securitylake half a key pair", `{"type": "securitylake", "enabled": true, "config": {` + lake + `, "access_key_id": "AKIA"}}`, false},
		{"securitylake flush too short", `{"type": "securitylake", "enabled": true, "config": {` + lake + `, "flush_interval_seconds": 10}}`, false},
		{"unknown type", `{"type": "datadog", "enabled": true, "config": {}}`, false},
		{"splunk indexer_ack", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec:8088", "token": "t", "indexer_ack": true}}`, true},
		{"splunk relative endpoint", `{"type": "splunk", "enabled": true, "config": {"endpoint": "hec.example.com:8088", "token": "t"}}`, false},
		{"splunk endpoint without host", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https:///services/collector", "token": "t"}}`, false},
		{"splunk token reference object", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec:8088", "token": {"ref": "env.HEC_TOKEN", "type": "env"}}}`, true},
		{"splunk token without a usable value", `{"type": "splunk", "enabled": true, "config": {"endpoint": "https://hec:8088", "token": {"ref": "hec-token", "type": "plain_text"}}}`, false},
		{"splunk disabled http without allow_http", `{"type": "splunk", "enabled": false, "config": {"endpoint": "http://10.0.0.5:8088", "token": "t"}}`, true},
		{"sumologic relative string", `{"type": "sumologic", "enabled": true, "config": {"url": "collectors.sumologic.com/receiver/v1/http/abc"}}`, false},
		{"sumologic non-https object", `{"type": "sumologic", "enabled": true, "config": {"url": {"value": "ftp://collectors.sumologic.com/receiver/v1/http/abc"}}}`, false},
		{"sumologic env string", `{"type": "sumologic", "enabled": true, "config": {"url": "env.SUMO_URL"}}`, true},
		{"sumologic vault object", `{"type": "sumologic", "enabled": true, "config": {"url": {"ref": "vault.audit/sumo", "type": "vault"}}}`, true},
		{"sumologic disabled http", `{"type": "sumologic", "enabled": false, "config": {"url": "http://collectors.sumologic.com/receiver/v1/http/abc"}}`, true},
		{"securitylake default flush", `{"type": "securitylake", "enabled": true, "config": {` + lake + `, "flush_interval_seconds": 0}}`, true},
		{"securitylake disabled with half a key pair", `{"type": "securitylake", "enabled": false, "config": {"account_id": "1234", "access_key_id": "AKIA", "flush_interval_seconds": 10}}`, true},
		{"securitylake disabled with a wrong field type", `{"type": "securitylake", "enabled": false, "config": {"flush_interval_seconds": "300"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"audit_logs": {"connectors": [` + tc.entry + `]}}`
			err := ValidateConfigSchema([]byte(config), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Fatalf("expected the entry to pass validation: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected the entry to fail validation")
			}
		})
	}
}

// TestValidateConfigSchema_MCPClientDescription: the file takes a one-line MCP client description
// and refuses one longer than 200 characters or spanning several lines, counted after the
// surrounding whitespace the loader trims, as the API does.
func TestValidateConfigSchema_MCPClientDescription(t *testing.T) {
	for _, tc := range []struct {
		name, description string
		valid             bool
	}{
		{"one line", "Dashboards, alerts, Prometheus and Loki queries", true},
		{"too long", strings.Repeat("a", 201), false},
		{"newline", "Dashboards\nalerts", false},
		{"line separator", "Dashboards alerts", false},
		{"200 characters between spaces", " " + strings.Repeat("a", 200) + " ", true},
		{"200 characters between newlines", "\n" + strings.Repeat("a", 200) + "\r\n", true},
		{"201 characters between spaces", " " + strings.Repeat("a", 201) + " ", false},
		{"whitespace only", " \n\t ", true},
		{"next line around text", "\u0085Dashboards and alerts\u0085", true},
		{"200 characters between no-break spaces", "\u00a0" + strings.Repeat("a", 200) + "\u00a0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The schema and the loader's normalization must agree on every case.
			if _, err := NormalizeMCPClientDescription(tc.description); (err == nil) != tc.valid {
				t.Fatalf("NormalizeMCPClientDescription(%q) error = %v, want valid %v", tc.description, err, tc.valid)
			}
			client, err := json.Marshal(map[string]any{"name": "grafana", "connection_type": "http", "connection_string": "https://example.com/mcp", "description": tc.description})
			if err != nil {
				t.Fatal(err)
			}
			config := `{"mcp": {"client_configs": [` + string(client) + `]}}`
			err = ValidateConfigSchema([]byte(config), loadLocalSchema(t))
			if tc.valid && err != nil {
				t.Fatalf("expected description %q to pass validation: %v", tc.description, err)
			}
			if !tc.valid && err == nil {
				t.Fatalf("expected description %q to fail validation", tc.description)
			}
		})
	}
}

// tokenExchangeBlockCases are token_exchange blocks and whether config.schema.json
// accepts them, wherever the block appears.
var tokenExchangeBlockCases = []struct {
	name  string
	block string
	valid bool
}{
	{"direct exchange", `{"audience":"api://a","client_id":"exchange-app"}`, true},
	{"SSO application credentials", `{"audience":"api://a","use_idp_credentials":true}`, true},
	{"every direct field", `{"audience":"api://a","client_id":"env.EXCHANGE_ID","client_secret":"vault.exchange-secret","scopes":["read"],"authorization_server_url":"https://as.example","profile":""}`, true},
	{"id_jag with a client secret", `{"audience":"https://as.example","profile":"id_jag","resource":"urn:r","resource_token_endpoint":"https://as.example/token","resource_client_id":"resource-app","resource_client_secret":"s","resource_client_auth_method":"client_secret_post"}`, true},
	{"id_jag with a private key", `{"audience":"https://as.example","profile":"id_jag","resource_client_id":"resource-app","resource_private_key":"env.KEY","resource_key_id":"kid","resource_signing_algorithm":"ES256","resource_assertion_audience":"https://as.example"}`, true},
	{"missing audience", `{"client_id":"exchange-app"}`, false},
	{"empty audience", `{"audience":"","client_id":"exchange-app"}`, false},
	{"missing client_id", `{"audience":"api://a"}`, false},
	{"empty client_id", `{"audience":"api://a","client_id":""}`, false},
	{"id_jag without resource_client_id", `{"audience":"https://as.example","profile":"id_jag"}`, false},
	{"resource secret and key together", `{"audience":"https://as.example","profile":"id_jag","resource_client_id":"r","resource_client_secret":"s","resource_private_key":"k"}`, false},
	{"unknown profile", `{"audience":"api://a","client_id":"c","profile":"saml"}`, false},
	{"unknown signing algorithm", `{"audience":"https://as.example","profile":"id_jag","resource_client_id":"r","resource_private_key":"k","resource_signing_algorithm":"HS256"}`, false},
	{"unknown field", `{"audience":"api://a","client_id":"c","client_secert":"s"}`, false},
}

// TestValidateConfigSchema_MCPTokenExchangeBlock pins what an MCP client's
// token_exchange block accepts.
func TestValidateConfigSchema_MCPTokenExchangeBlock(t *testing.T) {
	schema := loadLocalSchema(t)
	for _, tc := range tokenExchangeBlockCases {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"mcp": {"client_configs": [{"name": "notes", "connection_type": "http", "connection_string": "https://mcp.example.com", "auth_type": "token_exchange", "token_exchange": ` + tc.block + `}]}}`
			err := ValidateConfigSchema([]byte(config), schema)
			if tc.valid && err != nil {
				t.Fatalf("expected the block to be accepted, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected the block to be rejected")
			}
		})
	}
}

// TestValidateConfigSchema_AgentPerUserOAuth pins per_user_oauth agent auth:
// every field of the block is optional, the block is refused on any other
// type, the type is refused for discovery, and the forwarded caller credential
// cannot replace the signed-in token.
func TestValidateConfigSchema_AgentPerUserOAuth(t *testing.T) {
	schema := loadLocalSchema(t)
	agentConfig := func(fields string) string {
		return `{"agents": [{"name": "signin", "agent_card_url": "https://agent.example/card", ` + fields + `}]}`
	}
	const block = `{"client_id": "env.AGENT_CLIENT_ID", "client_secret": "vault.agent-secret", "authorize_url": "https://as.example/authorize", "token_url": "https://as.example/token", "registration_url": "https://as.example/register", "scopes": ["tasks.read"], "resource": "https://agent.example", "authorization_server_metadata_url": "https://as.example/.well-known/oauth-authorization-server"}`
	for _, tc := range []struct {
		name   string
		fields string
		reason string // a part of the refusal naming the rule, empty when accepted
	}{
		{"every field", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": ` + block + `}`, ""},
		{"no block", `"runtime_auth": {"type": "per_user_oauth"}`, ""},
		{"empty block", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {}}`, ""},
		{"unknown field", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"server_url": "https://agent.example"}}`, "server_url"},
		{"relative token URL", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"token_url": "/token"}}`, "token_url"},
		{"token URL with a fragment", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"token_url": "https://as.example/token#x"}}`, "token_url"},
		{"resource that is not HTTP", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"resource": "urn:agent"}}`, "resource"},
		{"empty client ID", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"client_id": ""}}`, "client_id"},
		{"secret without a client ID", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"client_secret": "env.SECRET"}}`, "client_id"},
		{"client document", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"use_client_metadata_document": true}}`, ""},
		{"client document with a client ID", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"client_id": "env.AGENT_CLIENT_ID", "use_client_metadata_document": true}}`, "per_user_oauth"},
		{"scope with a space", `"runtime_auth": {"type": "per_user_oauth", "per_user_oauth": {"scopes": ["a b"]}}`, "scopes"},
		{"block on another type", `"runtime_auth": {"type": "none", "per_user_oauth": {}}`, "agent_upstream_auth/allOf"},
		{"discovery", `"discovery_auth": {"type": "per_user_oauth"}`, "discovery_auth"},
		{"forwarding alongside", `"forward_accepted_credential": true, "runtime_auth": {"type": "per_user_oauth"}`, ""},
		{"overridden by the caller credential", `"forward_accepted_credential": true, "forward_accepted_credential_overrides_auth": true, "runtime_auth": {"type": "per_user_oauth"}`, "agents/items/allOf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(agentConfig(tc.fields)), schema)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("expected the agent to be accepted, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected a refusal naming %q, got: %v", tc.reason, err)
			}
		})
	}
}

// TestValidateConfigSchema_AgentTokenExchange pins token_exchange agent auth:
// the block validates as it does on MCP clients, is required by the type and
// refused on any other, is refused for discovery, and cannot be replaced by
// the forwarded caller credential.
func TestValidateConfigSchema_AgentTokenExchange(t *testing.T) {
	schema := loadLocalSchema(t)
	agentConfig := func(fields string) string {
		return `{"agents": [{"name": "exchange", "agent_card_url": "https://agent.example/card", ` + fields + `}]}`
	}
	for _, tc := range tokenExchangeBlockCases {
		t.Run("block/"+tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(agentConfig(`"runtime_auth": {"type": "token_exchange", "token_exchange": `+tc.block+`}`)), schema)
			if tc.valid && err != nil {
				t.Fatalf("expected the block to be accepted, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected the block to be rejected")
			}
		})
	}
	const block = `{"audience": "api://agent", "client_id": "exchange-app"}`
	for _, tc := range []struct {
		name   string
		fields string
		valid  bool
	}{
		{"forwarding alongside", `"forward_accepted_credential": true, "runtime_auth": {"type": "token_exchange", "token_exchange": ` + block + `}`, true},
		{"missing block", `"runtime_auth": {"type": "token_exchange"}`, false},
		{"block on another type", `"runtime_auth": {"type": "none", "token_exchange": ` + block + `}`, false},
		{"discovery", `"discovery_auth": {"type": "token_exchange", "token_exchange": ` + block + `}`, false},
		{"overridden by the caller credential", `"forward_accepted_credential": true, "forward_accepted_credential_overrides_auth": true, "runtime_auth": {"type": "token_exchange", "token_exchange": ` + block + `}`, false},
		{"override with other auth", `"forward_accepted_credential": true, "forward_accepted_credential_overrides_auth": true, "runtime_auth": {"type": "headers", "headers": {"X-Key": "k"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfigSchema([]byte(agentConfig(tc.fields)), schema)
			if tc.valid && err != nil {
				t.Fatalf("expected the agent to be accepted, got: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected the agent to be rejected")
			}
		})
	}
}
