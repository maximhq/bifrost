package schemas

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestVertexEndpointAliasRoundTrip(t *testing.T) {
	for _, method := range []string{"raw_predict", "chat_completions"} {
		t.Run(method, func(t *testing.T) {
			input := `{"vllm":{"model_id":"custom-model-version","vertex_endpoint":{"endpoint_id":"2222222222","format":"openai_chat","method":"` + method + `"}}}`
			var aliases KeyAliases
			if err := json.Unmarshal([]byte(input), &aliases); err != nil {
				t.Fatal(err)
			}
			if err := aliases.Validate(Vertex); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(aliases)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), `"vertex_endpoint"`) || !strings.Contains(string(encoded), `"format":"openai_chat"`) {
				t.Fatalf("custom endpoint configuration lost on round trip: %s", encoded)
			}
			if err := aliases.Validate(OpenAI); err == nil {
				t.Fatal("Vertex endpoint must be rejected on an OpenAI key")
			}
		})
	}
}

func TestVertexEndpointValidation(t *testing.T) {
	for _, id := range []string{"", " a", "a ", "../a", "a/b", "a?key=x", "a#x", "a:predict", "a%2fb", "モデル"} {
		endpoint := &VertexEndpoint{EndpointID: id, Format: VertexEndpointOpenAIChat}
		if endpoint.Validate() == nil {
			t.Errorf("accepted endpoint ID %q", id)
		}
	}
	if err := (&VertexEndpoint{EndpointID: "2222", Format: VertexEndpointOpenAIChat}).Validate(); err != nil {
		t.Fatalf("omitted method must default to raw_predict: %v", err)
	}
	if err := (&VertexEndpoint{EndpointID: "2222", Format: VertexEndpointOpenAIChat, Method: "predict"}).Validate(); err == nil {
		t.Fatal("accepted unsupported method")
	}
	for _, format := range []VertexEndpointFormat{"", "openai", "gemini", "predict"} {
		if (&VertexEndpoint{EndpointID: "2222", Format: format}).Validate() == nil {
			t.Errorf("accepted format %q; the body shape must be explicit and implemented", format)
		}
	}
}

func TestAliasConfigRedactedPreservesShape(t *testing.T) {
	for name, original := range map[string]AliasConfig{
		"empty":  {},
		"legacy": {ModelID: "model"},
		"metadata": {
			ModelID: "model", ModelName: Ptr("canonical"), ModelFamily: Ptr(ModelFamilyAnthropic),
			Description: "alias description", UseAnthropicEndpoints: Ptr(true), UseOpenAIEndpoints: Ptr(false),
			ForceFixedBudgetThinking: Ptr(true),
			AzureAliasCfg:            &AzureAliasCfg{APIVersion: Ptr("api-version"), AnthropicVersion: Ptr("anthropic-version"), UseSpeechEndpoints: Ptr(true)},
			VertexAliasCfg:           &VertexAliasCfg{ForceSingleRegion: Ptr(true)},
			BedrockAliasCfg:          &BedrockAliasCfg{},
			ReplicateAliasCfg:        &ReplicateAliasCfg{UseDeploymentsEndpoint: Ptr(true)},
			BasetenAliasCfg:          &BasetenAliasCfg{DeploymentURL: NewSecretVar("https://model-abc.api.baseten.co/environments/production/sync/v1")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			redacted := original.Redacted()
			if !reflect.DeepEqual(original, redacted) {
				t.Fatalf("redaction changed non-secret fields: got %+v, want %+v", redacted, original)
			}
			before, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(redacted)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("redaction changed wire shape: got %s, want %s", after, before)
			}
		})
	}
}

// TestBasetenAliasRoundTripAndRedaction pins the deployment_url wire key (distinct from
// Azure's "endpoint", so the embedded sub-configs never share a JSON name) and that an
// env-backed deployment URL is masked on read while a literal one stays readable.
func TestBasetenAliasRoundTripAndRedaction(t *testing.T) {
	raw := `{"dedicated":{"model_id":"not-required","deployment_url":"https://model-abc.api.baseten.co/environments/production/sync/v1"}}`
	var ka KeyAliases
	if err := json.Unmarshal([]byte(raw), &ka); err != nil {
		t.Fatal(err)
	}
	ac := ka["dedicated"]
	if ac.BasetenAliasCfg == nil || ac.BasetenAliasCfg.DeploymentURL.GetValue() != "https://model-abc.api.baseten.co/environments/production/sync/v1" {
		t.Fatalf("deployment_url not decoded into BasetenAliasCfg: %+v", ac)
	}
	if ac.AzureAliasCfg != nil {
		t.Fatalf("deployment_url must not populate the Azure sub-config: %+v", ac.AzureAliasCfg)
	}
	out, err := json.Marshal(ka)
	if err != nil {
		t.Fatal(err)
	}
	var back KeyAliases
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if got := back["dedicated"].BasetenAliasCfg; got == nil || got.DeploymentURL.GetValue() != "https://model-abc.api.baseten.co/environments/production/sync/v1" {
		t.Fatalf("deployment_url lost on round trip: %s", out)
	}

	t.Setenv("BASETEN_DEPLOYMENT_URL_REDACT_TEST", "https://model-secret.api.baseten.co/sync/v1")
	fromEnv := AliasConfig{ModelID: "m", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("env.BASETEN_DEPLOYMENT_URL_REDACT_TEST")}}
	redacted := fromEnv.Redacted()
	if got := redacted.BasetenAliasCfg.DeploymentURL.GetValue(); strings.Contains(got, "model-secret") {
		t.Fatalf("an env-backed deployment_url must be masked, got %q", got)
	}
	if fromEnv.BasetenAliasCfg.DeploymentURL.GetValue() != "https://model-secret.api.baseten.co/sync/v1" {
		t.Fatal("redaction mutated the live config")
	}
}

func TestBedrockEndpointsRedactedPreservesUnsetFields(t *testing.T) {
	var unset *BedrockEndpoints
	if unset.Redacted() != nil {
		t.Fatal("nil endpoints must remain nil")
	}
	original := &BedrockEndpoints{Runtime: NewSecretVar("runtime.example.com")}
	redacted := original.Redacted()
	if !reflect.DeepEqual(original, redacted) {
		t.Fatalf("literal endpoints or nil fields changed: got %+v, want %+v", redacted, original)
	}
	redacted.Runtime.Val = "changed.example.com"
	if original.Runtime.GetValue() != "runtime.example.com" {
		t.Fatal("redacted endpoints share secrets with live config")
	}
}

func TestAnthropicKeyConfigRedacted(t *testing.T) {
	var unset *AnthropicKeyConfig
	if unset.Redacted() != nil || unset.HasWorkloadIdentity() {
		t.Fatal("a nil config must stay nil and carry no workload identity")
	}
	if (&AnthropicKeyConfig{}).HasWorkloadIdentity() {
		t.Fatal("an empty config carries no workload identity")
	}
	original := &AnthropicKeyConfig{WorkloadIdentity: &AnthropicWorkloadIdentityConfig{
		FederationRuleID: *NewSecretVar("fdrl_rule"),
		OrganizationID:   *NewSecretVar("00000000-0000-0000-0000-000000000000"),
		ServiceAccountID: *NewSecretVar("svac_account"),
		WorkspaceID:      NewSecretVar("wrkspc_workspace"),
		IdentitySource:   &IdentitySource{Type: IdentitySourceFile, Path: NewSecretVar("/var/run/secrets/anthropic.com/token")},
	}}
	redacted := original.Redacted().WorkloadIdentity
	if redacted.FederationRuleID.GetValue() != "fdrl_rule" || redacted.ServiceAccountID.GetValue() != "svac_account" ||
		redacted.WorkspaceID.GetValue() != "wrkspc_workspace" || redacted.IdentitySource.Path.GetValue() != "/var/run/secrets/anthropic.com/token" {
		t.Fatalf("literal identifiers must stay readable: %+v", redacted)
	}
	inline := (&IdentitySource{Type: IdentitySourceInline, Token: NewSecretVar("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.signature")}).Redacted()
	if inline.Type != IdentitySourceInline || !inline.Token.IsRedacted() || strings.Contains(inline.Token.GetValue(), "eyJzdWIiOiJ4In0") {
		t.Fatalf("the identity token is a credential and must be masked: %+v", inline)
	}
	redacted.WorkspaceID.Val = "changed"
	if original.WorkloadIdentity.WorkspaceID.GetValue() != "wrkspc_workspace" {
		t.Fatal("redacted config shares pointers with live config")
	}

	t.Setenv("ANTHROPIC_FEDERATION_RULE_ID_REDACT_TEST", "fdrl_from_env")
	fromEnv := &AnthropicKeyConfig{WorkloadIdentity: &AnthropicWorkloadIdentityConfig{FederationRuleID: *NewSecretVar("env.ANTHROPIC_FEDERATION_RULE_ID_REDACT_TEST")}}
	if got := fromEnv.Redacted().WorkloadIdentity.FederationRuleID.GetValue(); got == "fdrl_from_env" {
		t.Fatal("an env-backed identifier must be masked")
	}
}

func TestKeyAliasesUnmarshalLegacyStringShape(t *testing.T) {
	in := []byte(`{"best-model": "gpt-4o-deployment"}`)
	var ka KeyAliases
	if err := json.Unmarshal(in, &ka); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := KeyAliases{"best-model": AliasConfig{ModelID: "gpt-4o-deployment"}}
	if !reflect.DeepEqual(ka, want) {
		t.Fatalf("legacy shape mismatch: got %+v, want %+v", ka, want)
	}
}

func TestKeyAliasesUnmarshalRichShape(t *testing.T) {
	// Provider sub-configs are embedded, so their fields appear at the top level of the JSON.
	in := []byte(`{
        "best-model": {
            "model_id": "azure-deployment-xyz",
            "model_name": "claude-3-5-sonnet",
            "model_family": "anthropic",
            "description": "prod",
            "api_version": "2024-08-01-preview",
            "use_speech_endpoints": true
        }
    }`)
	var ka KeyAliases
	if err := json.Unmarshal(in, &ka); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := ka["best-model"]
	if got.ModelID != "azure-deployment-xyz" {
		t.Fatalf("ModelID mismatch: %q", got.ModelID)
	}
	if got.ModelName == nil || *got.ModelName != "claude-3-5-sonnet" {
		t.Fatalf("ModelName mismatch: %+v", got.ModelName)
	}
	if got.ModelFamily == nil || *got.ModelFamily != ModelFamilyAnthropic {
		t.Fatalf("ModelFamily mismatch: %+v", got.ModelFamily)
	}
	if got.Description != "prod" {
		t.Fatalf("Description mismatch: %q", got.Description)
	}
	if got.AzureAliasCfg == nil || got.APIVersion == nil || *got.APIVersion != "2024-08-01-preview" {
		t.Fatalf("AzureAliasCfg.APIVersion mismatch: %+v", got.AzureAliasCfg)
	}
	if got.UseSpeechEndpoints == nil || !*got.UseSpeechEndpoints {
		t.Fatalf("AzureAliasCfg.UseSpeechEndpoints mismatch: %+v", got.AzureAliasCfg)
	}
}

// TestKeyAliasesProjectIDFlatRoundTrip verifies the per-alias project_id override is a single
// top-level field: it deserializes from the flat {"model_id":..., "project_id":{...}} shape,
// round-trips byte-stably, and (critically) is NOT dropped by an embedded-field name collision.
// project_id lives on AliasConfig itself (like region) rather than inside each provider sub-config
// precisely so multiple same-depth promoted fields don't silently cancel each other out.
func TestKeyAliasesProjectIDFlatRoundTrip(t *testing.T) {
	in := []byte(`{"chirp-alias":{"model_id":"chirp","project_id":{"value":"proj_elvsngya7ixv4dkb26xe","type":"plain_text"}}}`)
	var ka KeyAliases
	if err := json.Unmarshal(in, &ka); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := ka["chirp-alias"]
	if got.ModelID != "chirp" {
		t.Fatalf("ModelID mismatch: %q", got.ModelID)
	}
	if got.ProjectID == nil {
		t.Fatalf("ProjectID was dropped on unmarshal (embedded field collision regression?)")
	}
	if v := got.ProjectID.GetValue(); v != "proj_elvsngya7ixv4dkb26xe" {
		t.Fatalf("ProjectID value mismatch: %q", v)
	}
	out, err := json.Marshal(ka)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Re-unmarshal and compare structurally (map key order in the SecretVar object is not stable).
	var back KeyAliases
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if bp := back["chirp-alias"].ProjectID; bp == nil || bp.GetValue() != "proj_elvsngya7ixv4dkb26xe" {
		t.Fatalf("ProjectID did not survive marshal round-trip: %s", out)
	}
	// project_id alone (besides model_id) must force the rich object shape, not the legacy string.
	if len(out) == 0 || !strings.Contains(string(out), `"project_id"`) {
		t.Fatalf("expected project_id in serialized output, got %s", out)
	}
}

// TestKeyAliasesLegacyVertexProjectIDPromotedOnMarshal guards the back-compat
// shim: a Go-constructed alias that sets only the deprecated VertexAliasCfg.ProjectID
// (json:"-") must not lose its project on a marshal/unmarshal round-trip. MarshalJSON
// promotes it to the top-level project_id so it survives persistence and the config hash.
func TestKeyAliasesLegacyVertexProjectIDPromotedOnMarshal(t *testing.T) {
	ka := KeyAliases{"vtx-alias": {
		ModelID:        "gemini-2.0-flash-001",
		VertexAliasCfg: &VertexAliasCfg{ProjectID: NewSecretVar("legacy-gcp-project")},
	}}
	out, err := json.Marshal(ka)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"project_id"`) {
		t.Fatalf("expected legacy VertexAliasCfg.ProjectID promoted to top-level project_id, got %s", out)
	}
	var back KeyAliases
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	bp := back["vtx-alias"].ProjectID
	if bp == nil || bp.GetValue() != "legacy-gcp-project" {
		t.Fatalf("legacy Vertex project did not survive round-trip: %s", out)
	}
}

func TestKeyAliasesUnmarshalMixedShape(t *testing.T) {
	in := []byte(`{
        "legacy":  "gpt-4-deployment",
        "rich":    {"model_id": "azure-xyz", "model_family": "openai"}
    }`)
	var ka KeyAliases
	if err := json.Unmarshal(in, &ka); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := ka["legacy"]; got.ModelID != "gpt-4-deployment" || got.ModelFamily != nil {
		t.Fatalf("legacy entry wrong: %+v", got)
	}
	got := ka["rich"]
	if got.ModelID != "azure-xyz" || got.ModelFamily == nil || *got.ModelFamily != ModelFamilyOpenAI {
		t.Fatalf("rich entry wrong: %+v", got)
	}
}

func TestKeyAliasesUnmarshalEmptyAndNull(t *testing.T) {
	cases := map[string]string{
		"empty-obj": `{}`,
		"null":      `null`,
	}
	for name, in := range cases {
		var ka KeyAliases
		if err := json.Unmarshal([]byte(in), &ka); err != nil {
			t.Fatalf("%s: unmarshal: %v", name, err)
		}
		if len(ka) != 0 {
			t.Fatalf("%s: want empty/nil, got %+v", name, ka)
		}
	}
}

func TestKeyAliasesUnmarshalRoundTrip(t *testing.T) {
	orig := KeyAliases{
		"best-model": AliasConfig{
			ModelID:     "azure-xyz",
			ModelName:   Ptr("claude-3-5-sonnet"),
			ModelFamily: Ptr(ModelFamilyAnthropic),
			AzureAliasCfg: &AzureAliasCfg{
				APIVersion: Ptr("2024-08-01-preview"),
			},
		},
		"simple": AliasConfig{ModelID: "gpt-4"},
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back KeyAliases
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(orig, back) {
		t.Fatalf("round-trip mismatch:\nwant: %+v\ngot:  %+v", orig, back)
	}
}

func TestKeyAliasesMarshalLegacyShapeWhenOnlyModelIDSet(t *testing.T) {
	// Only ModelID populated — should serialize to the legacy string-valued shape.
	ka := KeyAliases{"best-model": AliasConfig{ModelID: "gpt-4o-deployment"}}
	data, err := json.Marshal(ka)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(data) != `{"best-model":"gpt-4o-deployment"}` {
		t.Fatalf("legacy shape mismatch: got %s", data)
	}
}

func TestKeyAliasesMarshalRichShapeWhenAnyExtraFieldSet(t *testing.T) {
	cases := map[string]struct {
		ac        AliasConfig
		wantKey   string
		wantValue any
	}{
		"with_model_name":                  {AliasConfig{ModelID: "x", ModelName: Ptr("canonical")}, "model_name", "canonical"},
		"with_model_family":                {AliasConfig{ModelID: "x", ModelFamily: Ptr(ModelFamilyAnthropic)}, "model_family", "anthropic"},
		"with_description":                 {AliasConfig{ModelID: "x", Description: "prod"}, "description", "prod"},
		"with_azure_subcfg":                {AliasConfig{ModelID: "x", AzureAliasCfg: &AzureAliasCfg{APIVersion: Ptr("2024-08-01-preview")}}, "api_version", "2024-08-01-preview"},
		"with_azure_speech":                {AliasConfig{ModelID: "x", AzureAliasCfg: &AzureAliasCfg{UseSpeechEndpoints: Ptr(true)}}, "use_speech_endpoints", true},
		"with_force_fixed_budget_thinking": {AliasConfig{ModelID: "x", ForceFixedBudgetThinking: Ptr(true)}, "force_fixed_budget_thinking", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(c.ac)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			// Rich shape should be a JSON object, not a string.
			if len(data) == 0 || data[0] != '{' {
				t.Fatalf("want object shape, got %s", data)
			}
			var out map[string]any
			if err := json.Unmarshal(data, &out); err != nil {
				t.Fatalf("re-unmarshal: %v", err)
			}
			got, ok := out[c.wantKey]
			if !ok {
				t.Fatalf("expected key %q in serialized output, got %s", c.wantKey, data)
			}
			if got != c.wantValue {
				t.Fatalf("field %q: want %v, got %v (raw: %s)", c.wantKey, c.wantValue, got, data)
			}
		})
	}
}

func TestKeyAliasesMarshalUnmarshalLegacyRoundTrip(t *testing.T) {
	// Legacy in → legacy out: byte-for-byte stable for the unenriched case.
	in := []byte(`{"best-model":"gpt-4o-deployment"}`)
	var ka KeyAliases
	if err := json.Unmarshal(in, &ka); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, err := json.Marshal(ka)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != string(in) {
		t.Fatalf("round-trip drift:\n in: %s\nout: %s", in, out)
	}
}

func TestKeyAliasesUnmarshalInvalidValueType(t *testing.T) {
	for _, in := range []string{
		`{"k": 123}`,
		`{"k": [1,2]}`,
		`{"k": true}`,
	} {
		var ka KeyAliases
		if err := json.Unmarshal([]byte(in), &ka); err == nil {
			t.Fatalf("expected error for %q, got nil", in)
		}
	}
}

func TestKeyAliasesResolveBackwardCompat(t *testing.T) {
	ka := KeyAliases{
		"best-model": AliasConfig{ModelID: "gpt-4o-deployment"},
	}
	if got := ka.Resolve("best-model"); got != "gpt-4o-deployment" {
		t.Fatalf("Resolve mismatch: %q", got)
	}
	if got := ka.Resolve("BEST-MODEL"); got != "gpt-4o-deployment" {
		t.Fatalf("Resolve case-insensitive fallback failed: %q", got)
	}
	if got := ka.Resolve("unmapped"); got != "unmapped" {
		t.Fatalf("Resolve unmatched mismatch: %q", got)
	}
	var nilKA KeyAliases
	if got := nilKA.Resolve("x"); got != "x" {
		t.Fatalf("nil Resolve mismatch: %q", got)
	}
}

func TestKeyAliasesResolveConfig(t *testing.T) {
	ka := KeyAliases{
		"best-model": AliasConfig{ModelID: "azure-xyz", ModelFamily: Ptr(ModelFamilyAnthropic)},
	}
	got := ka.ResolveConfig("best-model")
	if got == nil || got.ModelID != "azure-xyz" || got.ModelFamily == nil || *got.ModelFamily != ModelFamilyAnthropic {
		t.Fatalf("ResolveConfig mismatch: %+v", got)
	}
	if ka.ResolveConfig("unmapped") != nil {
		t.Fatalf("ResolveConfig should return nil for unmapped")
	}
}

func TestKeyAliasesValidate(t *testing.T) {
	madeUp := ModelFamily("made-up")
	azureCfg := &AzureAliasCfg{APIVersion: Ptr("2024-08-01-preview")}
	bedrockCfg := &BedrockAliasCfg{InferenceProfileARN: NewSecretVar("arn:aws:bedrock:...")}
	vertexCfg := &VertexAliasCfg{ProjectID: NewSecretVar("my-gcp-project")}
	replicateCfg := &ReplicateAliasCfg{UseDeploymentsEndpoint: Ptr(true)}
	cases := []struct {
		name     string
		provider ModelProvider
		ka       KeyAliases
		wantErr  string
	}{
		{
			name:     "ok",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: "v"}},
		},
		{
			name:     "empty source",
			provider: OpenAI,
			ka:       KeyAliases{"": {ModelID: "v"}},
			wantErr:  "alias source cannot be empty",
		},
		{
			name:     "empty model id",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: ""}},
			wantErr:  "model_id cannot be empty",
		},
		{
			name:     "whitespace source",
			provider: OpenAI,
			ka:       KeyAliases{" k ": {ModelID: "v"}},
			wantErr:  "leading or trailing whitespace",
		},
		{
			name:    "whitespace model_id",
			ka:      KeyAliases{"k": {ModelID: "v "}},
			wantErr: "model_id cannot have leading or trailing whitespace",
		},
		{
			name:    "whitespace model_name",
			ka:      KeyAliases{"k": {ModelID: "v", ModelName: Ptr(" canonical ")}},
			wantErr: "model_name cannot have leading or trailing whitespace",
		},
		{
			name:    "duplicate source case-insensitive",
			ka:      KeyAliases{"Key": {ModelID: "v"}, "key": {ModelID: "v"}},
			wantErr: "duplicate alias source",
		},
		{
			name:     "invalid family",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: "v", ModelFamily: &madeUp}},
			wantErr:  "invalid model_family",
		},
		{
			name:     "unknown service_tier",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: "v", ServiceTier: Ptr(BifrostServiceTier("prioroty"))}},
			wantErr:  `service_tier "prioroty" is not supported for openai keys`,
		},
		{
			name:     "service_tier the provider does not offer",
			provider: Anthropic,
			ka:       KeyAliases{"k": {ModelID: "v", ServiceTier: Ptr(BifrostServiceTierFlex)}},
			wantErr:  `service_tier "flex" is not supported for anthropic keys`,
		},
		{
			name:     "service_tier on a provider without key tiers",
			provider: Bedrock,
			ka:       KeyAliases{"k": {ModelID: "v", ServiceTier: Ptr(BifrostServiceTierPriority)}},
			wantErr:  `service_tier "priority" is not supported for bedrock keys`,
		},
		{
			name:     "supported service_tier",
			provider: Vertex,
			ka:       KeyAliases{"k": {ModelID: "v", ServiceTier: Ptr(BifrostServiceTierPriority)}},
		},
		{
			name:     "azure sub-config on azure key — ok",
			provider: Azure,
			ka:       KeyAliases{"k": {ModelID: "v", AzureAliasCfg: azureCfg}},
		},
		{
			name:     "azure sub-config on non-azure key — error",
			provider: Bedrock,
			ka:       KeyAliases{"k": {ModelID: "v", AzureAliasCfg: azureCfg}},
			wantErr:  "azure sub-config is only valid on Azure keys",
		},
		{
			name:     "bedrock sub-config on bedrock key — ok",
			provider: Bedrock,
			ka:       KeyAliases{"k": {ModelID: "v", BedrockAliasCfg: bedrockCfg}},
		},
		{
			name:     "bedrock sub-config on azure key — error",
			provider: Azure,
			ka:       KeyAliases{"k": {ModelID: "v", BedrockAliasCfg: bedrockCfg}},
			wantErr:  "bedrock sub-config is only valid on Bedrock keys",
		},
		{
			name:     "vertex sub-config on vertex key — ok",
			provider: Vertex,
			ka:       KeyAliases{"k": {ModelID: "v", VertexAliasCfg: vertexCfg}},
		},
		{
			name:     "vertex sub-config on openai key — error",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: "v", VertexAliasCfg: vertexCfg}},
			wantErr:  "vertex sub-config is only valid on Vertex keys",
		},
		{
			name:     "replicate sub-config on replicate key — ok",
			provider: Replicate,
			ka:       KeyAliases{"k": {ModelID: "v", ReplicateAliasCfg: replicateCfg}},
		},
		{
			name:     "replicate sub-config on bedrock key — error",
			provider: Bedrock,
			ka:       KeyAliases{"k": {ModelID: "v", ReplicateAliasCfg: replicateCfg}},
			wantErr:  "replicate sub-config is only valid on Replicate keys",
		},
		{
			name:     "baseten deployment_url on baseten key — ok",
			provider: Baseten,
			ka:       KeyAliases{"k": {ModelID: "not-required", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("https://model-abc.api.baseten.co/environments/production/sync/v1")}}},
		},
		{
			name:     "baseten deployment_url from env — ok without resolving",
			provider: Baseten,
			ka:       KeyAliases{"k": {ModelID: "not-required", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("env.BASETEN_DEPLOYMENT_URL_UNSET_IN_TEST")}}},
		},
		{
			name:     "baseten deployment_url over http — error",
			provider: Baseten,
			ka:       KeyAliases{"k": {ModelID: "not-required", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("http://model-abc.api.baseten.co/sync/v1")}}},
			wantErr:  "baseten deployment_url must be an absolute https URL",
		},
		{
			name:     "baseten deployment_url without host — error",
			provider: Baseten,
			ka:       KeyAliases{"k": {ModelID: "not-required", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("model-abc/sync/v1")}}},
			wantErr:  "baseten deployment_url must be an absolute https URL",
		},
		{
			name:     "baseten deployment_url with a port but no hostname — error",
			provider: Baseten,
			ka:       KeyAliases{"k": {ModelID: "not-required", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("https://:443/sync/v1")}}},
			wantErr:  "baseten deployment_url must be an absolute https URL",
		},
		{
			name:     "baseten sub-config on openai key — error",
			provider: OpenAI,
			ka:       KeyAliases{"k": {ModelID: "v", BasetenAliasCfg: &BasetenAliasCfg{DeploymentURL: NewSecretVar("https://model-abc.api.baseten.co/sync/v1")}}},
			wantErr:  "baseten sub-config is only valid on Baseten keys",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.ka.Validate(c.provider)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}

func TestResolveFamilyPrecedence(t *testing.T) {
	familyOpenAI := ModelFamilyOpenAI

	// Helper to build a BifrostContext carrying a ResolvedAlias.
	withAlias := func(ra *ResolvedAlias) *BifrostContext {
		bc := NewBifrostContext(nil, NoDeadline)
		if ra != nil {
			bc.SetValue(BifrostContextKeyResolvedAlias, ra)
		}
		return bc
	}

	cases := []struct {
		name     string
		ra       *ResolvedAlias
		fallback string
		want     ModelFamily
	}{
		{
			name: "tier 1: explicit ModelFamily wins over everything",
			ra: &ResolvedAlias{
				Key: "some-claude-name",
				Config: &AliasConfig{
					ModelID:     "opaque-id",
					ModelFamily: &familyOpenAI, // wins despite name/key smelling like Claude
				},
			},
			fallback: "claude-3-5-sonnet",
			want:     ModelFamilyOpenAI,
		},
		{
			name: "tier 2: ModelName substring when no explicit family",
			ra: &ResolvedAlias{
				Key: "best-model",
				Config: &AliasConfig{
					ModelID:   "opaque-id",
					ModelName: Ptr("claude-3-5-sonnet"),
				},
			},
			fallback: "opaque-id",
			want:     ModelFamilyAnthropic,
		},
		{
			name: "tier 3: ModelID substring when name absent",
			ra: &ResolvedAlias{
				Key: "best-model",
				Config: &AliasConfig{
					ModelID: "us.anthropic.claude-3-5-sonnet-20241022-v2:0",
				},
			},
			fallback: "best-model",
			want:     ModelFamilyAnthropic,
		},
		{
			name: "tier 4: alias key substring when nothing else hits — the legacy 'best-claude→opaque-deployment-id' case the refactor is specifically meant to fix",
			ra: &ResolvedAlias{
				Key: "best-claude",
				Config: &AliasConfig{
					ModelID: "12345-azure-deployment",
				},
			},
			fallback: "12345-azure-deployment",
			want:     ModelFamilyAnthropic,
		},
		{
			name:     "no alias matched: fall back to substring on fallbackModel — preserves pre-refactor behavior",
			ra:       nil,
			fallback: "claude-3-5-sonnet",
			want:     ModelFamilyAnthropic,
		},
		{
			name:     "no alias and no substring hit anywhere",
			ra:       nil,
			fallback: "totally-unknown-model",
			want:     "",
		},
		{
			name: "explicit empty ModelFamily pointer is treated as absent (falls through to name)",
			ra: &ResolvedAlias{
				Key: "x",
				Config: &AliasConfig{
					ModelID:     "opaque-id",
					ModelName:   Ptr("claude-3-5-sonnet"),
					ModelFamily: Ptr(ModelFamily("")),
				},
			},
			fallback: "x",
			want:     ModelFamilyAnthropic,
		},
		{
			name: "first matching candidate wins (ModelName matches Anthropic before ModelID could match anything else)",
			ra: &ResolvedAlias{
				Key: "x",
				Config: &AliasConfig{
					ModelID:   "mistral-large-2407", // would match Mistral but ModelName is checked first
					ModelName: Ptr("claude-3-5-sonnet"),
				},
			},
			fallback: "x",
			want:     ModelFamilyAnthropic,
		},
		{
			name: "uses fallback when ResolvedAlias.Config is nil (defensive)",
			ra:   &ResolvedAlias{Key: "x", Config: nil},
			// With Config==nil the candidates list is empty for the alias branch,
			// so we drop to fallback substring matching.
			fallback: "claude-3-haiku",
			want:     ModelFamilyAnthropic,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveFamily(withAlias(c.ra), c.fallback)
			if got != c.want {
				t.Fatalf("ResolveFamily: got %q, want %q", got, c.want)
			}
		})
	}
}

func TestIsOpenAIModel(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		// gpt / embeddings (pre-existing behavior)
		{"gpt-4o", true},
		{"gpt-5", true},
		{"text-embedding-3-large", true},
		// o-series reasoning families
		{"o1", true},
		{"o1-preview", true},
		{"o1-mini", true},
		{"o3", true},
		{"o3-mini", true},
		{"o4-mini", true},
		{"openai/o3", true},
		{"openai:o4-mini", true},
		// non-OpenAI / false-positive guards
		{"claude-3-5-sonnet", false},
		{"mistral-large-2407", false},
		{"co1", false},      // must not match "o1" mid-word
		{"o3x", false},      // version digit must be terminal or followed by "-"
		{"model-o3", false}, // "o3" not at the start of the (post-prefix) name
		{"", false},
		{"o", false},
	}
	for _, c := range cases {
		t.Run(c.model, func(t *testing.T) {
			if got := IsOpenAIModel(c.model); got != c.want {
				t.Fatalf("IsOpenAIModel(%q): got %v, want %v", c.model, got, c.want)
			}
		})
	}
}

func TestResolveCanonicalModelPrecedence(t *testing.T) {
	// Helper to build a BifrostContext carrying a ResolvedAlias.
	withAlias := func(ra *ResolvedAlias) *BifrostContext {
		bc := NewBifrostContext(nil, NoDeadline)
		if ra != nil {
			bc.SetValue(BifrostContextKeyResolvedAlias, ra)
		}
		return bc
	}

	cases := []struct {
		name     string
		ra       *ResolvedAlias
		fallback string
		want     string
	}{
		{
			name: "tier 1: explicit ModelName wins over ModelID",
			ra: &ResolvedAlias{
				Key: "best-claude",
				Config: &AliasConfig{
					ModelID:   "12345-azure-deployment",
					ModelName: Ptr("claude-opus-4-8"),
				},
			},
			fallback: "12345-azure-deployment",
			want:     "claude-opus-4-8",
		},
		{
			name: "tier 2: ModelID used when ModelName absent",
			ra: &ResolvedAlias{
				Key: "best-claude",
				Config: &AliasConfig{
					ModelID: "claude-opus-4-8-20251101",
				},
			},
			fallback: "best-claude",
			want:     "claude-opus-4-8-20251101",
		},
		{
			name: "opaque ModelID is returned as-is when ModelName absent (legacy/passthrough alias)",
			ra: &ResolvedAlias{
				Key: "best-claude",
				Config: &AliasConfig{
					ModelID: "12345-azure-deployment",
				},
			},
			fallback: "best-claude",
			want:     "12345-azure-deployment",
		},
		{
			name: "alias Key is NOT consulted — a Key that smells like a version must not leak into gating",
			ra: &ResolvedAlias{
				Key: "opus-4-8-fast", // intentionally version-looking; must be ignored
				Config: &AliasConfig{
					ModelID: "12345-azure-deployment",
				},
			},
			fallback: "12345-azure-deployment",
			want:     "12345-azure-deployment", // ModelID, never the Key
		},
		{
			name: "ModelFamily is NOT consulted — present family must not change the resolved string",
			ra: &ResolvedAlias{
				Key: "x",
				Config: &AliasConfig{
					ModelID:     "claude-opus-4-8",
					ModelFamily: Ptr(ModelFamilyAnthropic),
				},
			},
			fallback: "x",
			want:     "claude-opus-4-8",
		},
		{
			name: "empty ModelName pointer is treated as absent (falls through to ModelID)",
			ra: &ResolvedAlias{
				Key: "x",
				Config: &AliasConfig{
					ModelID:   "claude-opus-4-8",
					ModelName: Ptr(""),
				},
			},
			fallback: "x",
			want:     "claude-opus-4-8",
		},
		{
			name:     "nil Config falls back to fallbackModel (defensive)",
			ra:       &ResolvedAlias{Key: "x", Config: nil},
			fallback: "claude-opus-4-8",
			want:     "claude-opus-4-8",
		},
		{
			name:     "no alias matched: fallbackModel returned verbatim — byte-identical to pre-refactor gating input",
			ra:       nil,
			fallback: "claude-opus-4-8",
			want:     "claude-opus-4-8",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveCanonicalModel(withAlias(c.ra), c.fallback)
			if got != c.want {
				t.Fatalf("ResolveCanonicalModel: got %q, want %q", got, c.want)
			}
		})
	}
}

func TestShouldUseAdaptiveThinking(t *testing.T) {
	// Helper to build a BifrostContext carrying a ResolvedAlias (nil ra => no alias).
	withAlias := func(ra *ResolvedAlias) *BifrostContext {
		bc := NewBifrostContext(nil, NoDeadline)
		if ra != nil {
			bc.SetValue(BifrostContextKeyResolvedAlias, ra)
		}
		return bc
	}
	forced := func(v bool) *ResolvedAlias {
		return &ResolvedAlias{Key: "best-claude", Config: &AliasConfig{
			ModelID:                  "claude-sonnet-4-6",
			ForceFixedBudgetThinking: Ptr(v),
		}}
	}

	cases := []struct {
		name             string
		ra               *ResolvedAlias
		supportsAdaptive bool
		adaptiveOnly     bool
		want             bool
	}{
		{
			name:             "adaptive-capable, no override: adaptive used (regression baseline)",
			ra:               nil,
			supportsAdaptive: true,
			adaptiveOnly:     false,
			want:             true,
		},
		{
			name:             "adaptive-capable, override nil: adaptive used",
			ra:               &ResolvedAlias{Key: "best-claude", Config: &AliasConfig{ModelID: "claude-sonnet-4-6"}},
			supportsAdaptive: true,
			adaptiveOnly:     false,
			want:             true,
		},
		{
			name:             "adaptive-capable, override false: adaptive used",
			ra:               forced(false),
			supportsAdaptive: true,
			adaptiveOnly:     false,
			want:             true,
		},
		{
			name:             "adaptive-capable NOT adaptive-only, override true: budget_tokens (new behavior)",
			ra:               forced(true),
			supportsAdaptive: true,
			adaptiveOnly:     false,
			want:             false,
		},
		{
			name:             "adaptive-ONLY, override true: override ignored, adaptive used",
			ra:               forced(true),
			supportsAdaptive: true,
			adaptiveOnly:     true,
			want:             true,
		},
		{
			name:             "does not support adaptive, override true: budget_tokens (unaffected, no panic)",
			ra:               forced(true),
			supportsAdaptive: false,
			adaptiveOnly:     false,
			want:             false,
		},
		{
			name:             "override true but nil Config: defensive, adaptive used",
			ra:               &ResolvedAlias{Key: "best-claude", Config: nil},
			supportsAdaptive: true,
			adaptiveOnly:     false,
			want:             true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ShouldUseAdaptiveThinking(withAlias(c.ra), c.supportsAdaptive, c.adaptiveOnly)
			if got != c.want {
				t.Fatalf("ShouldUseAdaptiveThinking: got %v, want %v", got, c.want)
			}
		})
	}
}

// BenchmarkShouldUseAdaptiveThinking measures the per-request gate that the
// Anthropic and Bedrock converters call when a reasoning request reaches an
// adaptive-capable model. The common case (no alias, or an alias without the
// override) must stay a context lookup and a nil check with zero allocations.
//
// Run:
//
//	go test ./core/schemas/ -run '^$' -bench ShouldUseAdaptiveThinking -benchmem
func BenchmarkShouldUseAdaptiveThinking(b *testing.B) {
	withAlias := func(ra *ResolvedAlias) *BifrostContext {
		bc := NewBifrostContext(nil, NoDeadline)
		if ra != nil {
			bc.SetValue(BifrostContextKeyResolvedAlias, ra)
		}
		return bc
	}
	cases := []struct {
		name         string
		ctx          *BifrostContext
		adaptiveOnly bool
	}{
		{"no_alias", withAlias(nil), false},
		{"alias_override_unset", withAlias(&ResolvedAlias{Key: "best-claude", Config: &AliasConfig{ModelID: "claude-sonnet-4-6"}}), false},
		{"alias_override_true", withAlias(&ResolvedAlias{Key: "best-claude", Config: &AliasConfig{ModelID: "claude-sonnet-4-6", ForceFixedBudgetThinking: Ptr(true)}}), false},
		{"adaptive_only_model", withAlias(&ResolvedAlias{Key: "best-claude", Config: &AliasConfig{ModelID: "claude-sonnet-5", ForceFixedBudgetThinking: Ptr(true)}}), true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = ShouldUseAdaptiveThinking(c.ctx, true, c.adaptiveOnly)
			}
		})
	}
}

func TestModelFamilyIsValid(t *testing.T) {
	valid := []ModelFamily{
		ModelFamilyAnthropic, ModelFamilyOpenAI, ModelFamilyMistral,
		ModelFamilyCohere, ModelFamilyGemini, ModelFamilyNova, ModelFamilyTitan,
	}
	for _, mf := range valid {
		v := mf
		if !v.IsValid() {
			t.Fatalf("%q should be valid", mf)
		}
	}
	for _, mf := range []ModelFamily{"", "unknown", "claude"} {
		v := mf
		if v.IsValid() {
			t.Fatalf("%q should be invalid", mf)
		}
	}
	// nil receiver is invalid.
	var nilMF *ModelFamily
	if nilMF.IsValid() {
		t.Fatal("nil ModelFamily should be invalid")
	}
}

func TestIsMoonshotModel(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		// Every id Moonshot publishes starts with "kimi-"; Bedrock and Groq wrap it
		// in a "moonshotai" namespace.
		{"kimi-k3", true},
		{"kimi-k2.7-code", true},
		{"KIMI-K3", true},
		{"moonshotai.kimi-k3", true},
		{"global.moonshotai.kimi-k3", true},
		{"us.moonshotai.kimi-k2.5", true},
		{"moonshotai/kimi-k2-instruct", true},

		// Near misses that a substring match would wrongly claim. The predicate
		// gates a lossy tool-schema rewrite, so these must stay false.
		{"kimina-prover", false},
		{"mykimi", false},
		{"kimi", false},
		{"akimi-k3", false},
		{"deepseek-chat", false},
		{"gpt-4o-mini", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			if got := IsMoonshotModel(tc.model); got != tc.want {
				t.Fatalf("IsMoonshotModel(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestApplyRequestRouting pins that RoutingInfo picks up the caller's route core stamped on the
// context, and that a context without one (an SDK caller, or a nil context) leaves it empty.
func TestApplyRequestRouting(t *testing.T) {
	ctx := NewBifrostContext(context.Background(), NoDeadline)
	ctx.SetValue(BifrostContextKeyRequestedProvider, OpenAI)
	ctx.SetValue(BifrostContextKeyRequestedModel, "gpt-4o-mini")

	info := BuildRoutingInfo(ctx, OpenAI, "gpt-4o", Key{Name: "openai-key"})
	if info.RequestedProvider != OpenAI || info.RequestedModel != "gpt-4o-mini" {
		t.Fatalf("requested route = (%q, %q), want (openai, gpt-4o-mini)", info.RequestedProvider, info.RequestedModel)
	}
	if info.Model != "gpt-4o" {
		t.Fatalf("Model = %q, want the attempt's gpt-4o", info.Model)
	}

	empty := BuildRoutingInfo(NewBifrostContext(context.Background(), NoDeadline), OpenAI, "gpt-4o", Key{})
	if empty.RequestedProvider != "" || empty.RequestedModel != "" {
		t.Fatalf("requested route without a stamp = (%q, %q), want empty", empty.RequestedProvider, empty.RequestedModel)
	}

	var nilInfo *RoutingInfo
	nilInfo.ApplyRequestRouting(ctx)
	(&RoutingInfo{}).ApplyRequestRouting(nil)
}

// TestBasetenAliasValidateRejectsUserinfoQueryFragment pins that a literal deployment_url
// carries no credential (it is read back in plain text) and no query or fragment (the
// provider appends the endpoint path, which would land inside them).
func TestBasetenAliasValidateRejectsUserinfoQueryFragment(t *testing.T) {
	for _, raw := range []string{
		"https://user:pass@model-abc.api.baseten.co/environments/production/sync/v1",
		"https://model-abc.api.baseten.co/environments/production/sync/v1?x=1",
		"https://model-abc.api.baseten.co/environments/production/sync/v1#frag",
	} {
		if err := (&BasetenAliasCfg{DeploymentURL: NewSecretVar(raw)}).Validate(); err == nil {
			t.Errorf("Validate(%q) = nil, want an error", raw)
		}
	}
	if err := (&BasetenAliasCfg{DeploymentURL: NewSecretVar("https://model-abc.api.baseten.co/environments/production/sync/v1")}).Validate(); err != nil {
		t.Fatalf("valid deployment_url rejected: %v", err)
	}
}

func TestKeyAliasesResolvePatternAlias(t *testing.T) {
	name := "canon-$1"
	aliases := KeyAliases{
		"claude-opus-4-8":         AliasConfig{ModelID: "us.anthropic.claude-opus-4-8"},
		"regex:(claude-.*)":       AliasConfig{ModelID: "global.anthropic.$1"},
		"regex:(claude-haiku-.*)": AliasConfig{ModelID: "us.anthropic.$1", ModelName: &name},
		"regex:(?P<m>gpt-.*)":     AliasConfig{ModelID: "openai.${m}"},
	}
	cases := []struct {
		model, wantID, wantName string
	}{
		{"claude-opus-4-8", "us.anthropic.claude-opus-4-8", ""},
		{"CLAUDE-OPUS-4-8", "us.anthropic.claude-opus-4-8", ""},
		{"claude-fable-5", "global.anthropic.claude-fable-5", ""},
		{"Claude-Fable-5", "global.anthropic.Claude-Fable-5", ""},
		{"claude-haiku-4-5", "us.anthropic.claude-haiku-4-5", "canon-claude-haiku-4-5"},
		{"gpt-5.4", "openai.gpt-5.4", ""},
	}
	for _, c := range cases {
		ac := aliases.ResolveConfig(c.model)
		if ac == nil {
			t.Fatalf("ResolveConfig(%q) = nil", c.model)
		}
		if ac.ModelID != c.wantID {
			t.Errorf("ResolveConfig(%q).ModelID = %q, want %q", c.model, ac.ModelID, c.wantID)
		}
		gotName := ""
		if ac.ModelName != nil {
			gotName = *ac.ModelName
		}
		if gotName != c.wantName {
			t.Errorf("ResolveConfig(%q).ModelName = %q, want %q", c.model, gotName, c.wantName)
		}
	}
	for _, model := range []string{"mistral-large", "regex:(claude-.*)", "xclaude-1"} {
		if ac := aliases.ResolveConfig(model); ac != nil {
			t.Errorf("ResolveConfig(%q) = %+v, want nil", model, *ac)
		}
	}
	if aliases["regex:(claude-.*)"].ModelID != "global.anthropic.$1" || *aliases["regex:(claude-haiku-.*)"].ModelName != "canon-$1" {
		t.Error("resolving a pattern alias mutated the stored template")
	}
}

func TestKeyAliasesValidatePatternAlias(t *testing.T) {
	name := "$2"
	cases := map[string]KeyAliases{
		"no compile":     {"regex:(claude-": AliasConfig{ModelID: "x"}},
		"bare wildcard":  {"regex:*": AliasConfig{ModelID: "x"}},
		"empty pattern":  {"regex:": AliasConfig{ModelID: "x"}},
		"missing group":  {"regex:(claude-.*)": AliasConfig{ModelID: "global.anthropic.$2"}},
		"missing named":  {"regex:(claude-.*)": AliasConfig{ModelID: "global.anthropic.${m}"}},
		"ambiguous name": {"regex:(claude-.*)": AliasConfig{ModelID: "$1x"}},
		"bad model_name": {"regex:(claude-.*)": AliasConfig{ModelID: "$1", ModelName: &name}},
	}
	for label, aliases := range cases {
		if err := aliases.Validate(Bedrock); err == nil {
			t.Errorf("%s: Validate accepted %v", label, aliases)
		}
	}
	ok := KeyAliases{
		"regex:(claude-.*)":   AliasConfig{ModelID: "global.anthropic.${1}"},
		"regex:(?P<m>gpt-.*)": AliasConfig{ModelID: "openai.$m"},
		"regex:mistral-.*":    AliasConfig{ModelID: "mistral.fixed-$$"},
		"claude-sonnet-5-pin": AliasConfig{ModelID: "2d8tchjis5cl"},
	}
	if err := ok.Validate(Bedrock); err != nil {
		t.Errorf("Validate rejected valid pattern aliases: %v", err)
	}
}

// TestKeyAliasesPatternEmptyExpansionIsNoMatch pins that a template expanding to an empty model id does not resolve.
func TestKeyAliasesPatternEmptyExpansionIsNoMatch(t *testing.T) {
	only := KeyAliases{"regex:(foo)?bar": AliasConfig{ModelID: "$1"}}
	if ac := only.ResolveConfig("bar"); ac != nil {
		t.Errorf("ResolveConfig(bar) = %+v, want nil for an empty expansion", *ac)
	}
	if got := only.Resolve("foobar"); got != "foo" {
		t.Errorf("Resolve(foobar) = %q, want foo", got)
	}
	// The next matching pattern serves the name the first one expanded to nothing.
	next := KeyAliases{"regex:(foo)?bar": AliasConfig{ModelID: "$1"}, "regex:(b.*)": AliasConfig{ModelID: "next.$1"}}
	if got := next.Resolve("bar"); got != "next.bar" {
		t.Errorf("Resolve(bar) = %q, want next.bar", got)
	}
}

func TestKeyAliasesPatternOrder(t *testing.T) {
	aliases := KeyAliases{
		"regex:claude-.*":      AliasConfig{ModelID: "short"},
		"regex:claude-opus-.*": AliasConfig{ModelID: "long"},
		"regex:claude-sonn.*":  AliasConfig{ModelID: "b"},
		"regex:claude-sona.*":  AliasConfig{ModelID: "a"},
		"exact":                AliasConfig{ModelID: "e"},
	}
	if got := strings.Join(aliases.PatternKeys(), ","); got != "regex:claude-opus-.*,regex:claude-sona.*,regex:claude-sonn.*,regex:claude-.*" {
		t.Errorf("PatternKeys() = %s", got)
	}
	if got := aliases.Resolve("claude-opus-5"); got != "long" {
		t.Errorf("Resolve(claude-opus-5) = %q, want long", got)
	}
}

// TestKeyAliasesPatternTieIsLexical pins that equal-length patterns that both match resolve to the alphabetically first.
func TestKeyAliasesPatternTieIsLexical(t *testing.T) {
	aliases := KeyAliases{
		"regex:claude-op.*": AliasConfig{ModelID: "second"},
		"regex:cl.*-opus-5": AliasConfig{ModelID: "first"},
	}
	for i := 0; i < 20; i++ {
		if got := aliases.Resolve("claude-opus-5"); got != "first" {
			t.Fatalf("Resolve(claude-opus-5) = %q, want first", got)
		}
	}
}

// TestKeyAliasesExactBeatsLongerPattern pins that an exact alias wins in any casing, however long the matching pattern is.
func TestKeyAliasesExactBeatsLongerPattern(t *testing.T) {
	aliases := KeyAliases{
		"claude-opus-5":                      AliasConfig{ModelID: "exact"},
		"regex:(claude-(?:opus|sonnet)-\\d)": AliasConfig{ModelID: "long.$1"},
		"regex:(claude-.*)":                  AliasConfig{ModelID: "short.$1"},
	}
	for model, want := range map[string]string{
		"claude-opus-5":   "exact",
		"Claude-OPUS-5":   "exact",
		"claude-sonnet-5": "long.claude-sonnet-5",
		"claude-haiku-5":  "short.claude-haiku-5",
	} {
		if got := aliases.Resolve(model); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", model, got, want)
		}
	}
}

// TestKeyAliasesResolveConfigConcurrent runs first-use pattern lookups in parallel so the race detector covers the regex cache.
func TestKeyAliasesResolveConfigConcurrent(t *testing.T) {
	aliases := KeyAliases{"pinned": AliasConfig{ModelID: "exact"}}
	for i := 0; i < 8; i++ {
		aliases[fmt.Sprintf("regex:(race%d-.*)", i)] = AliasConfig{ModelID: fmt.Sprintf("t%d.$1", i)}
	}
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				n := (w + i) % 8
				model := fmt.Sprintf("race%d-%d-%d", n, w, i)
				if got, want := aliases.Resolve(model), fmt.Sprintf("t%d.%s", n, model); got != want {
					t.Errorf("Resolve(%q) = %q, want %q", model, got, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

func BenchmarkKeyAliasesResolveConfig(b *testing.B) {
	exact := KeyAliases{
		"claude-opus-4-8": {ModelID: "us.anthropic.claude-opus-4-8"},
		"claude-sonnet-5": {ModelID: "global.anthropic.claude-sonnet-5"},
		"gpt-5.4":         {ModelID: "openai.gpt-5.4"},
	}
	withPattern := KeyAliases{
		"claude-opus-4-8":   {ModelID: "us.anthropic.claude-opus-4-8"},
		"regex:(claude-.*)": {ModelID: "global.anthropic.$1"},
		"regex:(gpt-.*)":    {ModelID: "openai.$1"},
	}
	for _, c := range []struct {
		name    string
		aliases KeyAliases
		model   string
	}{
		{"exact-hit", exact, "claude-sonnet-5"},
		{"exact-miss", exact, "mistral-large"},
		{"pattern-hit", withPattern, "claude-fable-5"},
		{"pattern-miss", withPattern, "mistral-large"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = c.aliases.ResolveConfig(c.model)
			}
		})
	}
}

// TestValidateKeyServiceTier pins which service_tier values a key or alias may set on each
// provider: only the ones that provider's converter sends or maps, and none elsewhere.
func TestValidateKeyServiceTier(t *testing.T) {
	allowed := map[ModelProvider][]BifrostServiceTier{
		OpenAI:    {"auto", "default", "flex", "priority", "fast", "ultrafast"},
		Azure:     {"auto", "default", "flex", "priority"},
		Anthropic: {"auto", "default"},
		Vertex:    {"default", "flex", "priority"},
		Gemini:    {"default", "flex", "priority"},
	}
	all := []BifrostServiceTier{"auto", "default", "flex", "priority", "fast", "ultrafast", "provisioned", "prioroty"}
	providers := []ModelProvider{OpenAI, Azure, Anthropic, Vertex, Gemini, Bedrock, BedrockMantle, OpenRouter, Groq, Mistral}
	for _, p := range providers {
		for _, tier := range all {
			want := slices.Contains(allowed[p], tier)
			err := ValidateKeyServiceTier(p, &tier)
			if (err == nil) != want {
				t.Errorf("ValidateKeyServiceTier(%s, %q) err = %v, want allowed = %v", p, tier, err, want)
			}
		}
		if err := ValidateKeyServiceTier(p, nil); err != nil {
			t.Errorf("ValidateKeyServiceTier(%s, nil) = %v, want nil", p, err)
		}
	}
}
