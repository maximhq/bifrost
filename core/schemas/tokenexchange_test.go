package schemas

import (
	"reflect"
	"testing"
)

// fullTokenExchangeConfig sets every field, so a test that walks the struct
// sees each one.
func fullTokenExchangeConfig() *TokenExchangeConfig {
	server, endpoint := "https://idp.example.com/oauth2/aus1", "https://as.example.com/token"
	return &TokenExchangeConfig{
		Audience:                  "https://as.example.com",
		ClientID:                  NewSecretVar("exchange-client"),
		ClientSecret:              NewSecretVar("exchange-secret"),
		UseIdPCredentials:         true,
		Scopes:                    []string{"read", "write"},
		AuthorizationServerURL:    &server,
		Profile:                   TokenExchangeProfileIDJAG,
		Resource:                  "https://as.example.com/api",
		ResourceTokenEndpoint:     &endpoint,
		ResourceClientID:          NewSecretVar("resource-client"),
		ResourceClientSecret:      NewSecretVar("resource-secret"),
		ResourcePrivateKey:        NewSecretVar("resource-key"),
		ResourceKeyID:             "kid-1",
		ResourceSigningAlgorithm:  "RS256",
		ResourceAssertionAudience: "https://as.example.com",
		ResourceClientAuthMethod:  ClientSecretPost,
	}
}

// A clone shares no pointer or slice with the original: every field that
// holds one is checked by reflection, so a new one cannot be missed.
func TestTokenExchangeConfigClone(t *testing.T) {
	original := fullTokenExchangeConfig()
	clone := original.Clone()
	if !reflect.DeepEqual(original, clone) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, original)
	}
	ov, cv := reflect.ValueOf(original).Elem(), reflect.ValueOf(clone).Elem()
	for i := range ov.NumField() {
		field := ov.Type().Field(i)
		switch field.Type.Kind() {
		case reflect.Pointer, reflect.Slice:
			if ov.Field(i).Pointer() == cv.Field(i).Pointer() {
				t.Errorf("%s is shared between the original and the clone", field.Name)
			}
		}
	}
	if (*TokenExchangeConfig)(nil).Clone() != nil {
		t.Fatal("a nil config clones to nil")
	}
}

func TestTokenExchangeConfigHasMaskedSecrets(t *testing.T) {
	if fullTokenExchangeConfig().HasMaskedSecrets() || (*TokenExchangeConfig)(nil).HasMaskedSecrets() {
		t.Fatal("plain values and a nil config hold no masked secret")
	}
	masked := NewSecretVar("a-long-secret-value-here").Redacted()
	for name, set := range map[string]func(*TokenExchangeConfig){
		"client_id":              func(c *TokenExchangeConfig) { c.ClientID = masked },
		"client_secret":          func(c *TokenExchangeConfig) { c.ClientSecret = masked },
		"resource_client_id":     func(c *TokenExchangeConfig) { c.ResourceClientID = masked },
		"resource_client_secret": func(c *TokenExchangeConfig) { c.ResourceClientSecret = masked },
		"resource_private_key":   func(c *TokenExchangeConfig) { c.ResourcePrivateKey = masked },
	} {
		cfg := fullTokenExchangeConfig()
		set(cfg)
		if !cfg.HasMaskedSecrets() {
			t.Errorf("a masked %s is not reported", name)
		}
	}
	reference := fullTokenExchangeConfig()
	reference.ClientSecret = &SecretVar{SecretType: SecretTypeEnv, ref: "env.EXCHANGE_SECRET"}
	if reference.HasMaskedSecrets() {
		t.Fatal("a secret reference is an intentional value, not a masked one")
	}
}

// Every secret field, found by walking the struct, is restored from the stored
// config when sent back masked, and kept when sent as a new value.
func TestTokenExchangeConfigRestoreMaskedSecretsFrom(t *testing.T) {
	stored := fullTokenExchangeConfig()
	submitted := fullTokenExchangeConfig()
	secretType := reflect.TypeOf(&SecretVar{})
	value := reflect.ValueOf(submitted).Elem()
	var secrets []string
	for i := 0; i < value.NumField(); i++ {
		if value.Field(i).Type() == secretType {
			secrets = append(secrets, value.Type().Field(i).Name)
			value.Field(i).Set(reflect.ValueOf(value.Field(i).Interface().(*SecretVar).Redacted()))
		}
	}
	if len(secrets) != 5 {
		t.Fatalf("walked secret fields %v, want 5", secrets)
	}
	submitted.ClientSecret = NewSecretVar("new-exchange-secret")
	submitted.RestoreMaskedSecretsFrom(stored)
	for _, name := range secrets {
		got := value.FieldByName(name).Interface().(*SecretVar).GetValue()
		want := reflect.ValueOf(stored).Elem().FieldByName(name).Interface().(*SecretVar).GetValue()
		if name == "ClientSecret" {
			want = "new-exchange-secret"
		}
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestTokenExchangeConfigResourceTargetChangedFrom(t *testing.T) {
	other := "https://other.example.com/token"
	for _, test := range []struct {
		name   string
		change func(*TokenExchangeConfig)
		want   bool
	}{
		{name: "unchanged", change: func(*TokenExchangeConfig) {}},
		{name: "audience", change: func(c *TokenExchangeConfig) { c.Audience = "https://other.example.com" }, want: true},
		{name: "resource_token_endpoint", change: func(c *TokenExchangeConfig) { c.ResourceTokenEndpoint = &other }, want: true},
		{name: "resource_token_endpoint cleared", change: func(c *TokenExchangeConfig) { c.ResourceTokenEndpoint = nil }, want: true},
		{name: "resource_assertion_audience", change: func(c *TokenExchangeConfig) { c.ResourceAssertionAudience = other }, want: true},
		{name: "surrounding spaces", change: func(c *TokenExchangeConfig) { c.Audience = " " + c.Audience + " " }},
		{name: "scopes", change: func(c *TokenExchangeConfig) { c.Scopes = []string{"admin"} }},
		{name: "resource client", change: func(c *TokenExchangeConfig) { c.ResourceClientID = NewSecretVar("another") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			updated := fullTokenExchangeConfig()
			test.change(updated)
			if got := updated.ResourceTargetChangedFrom(fullTokenExchangeConfig()); got != test.want {
				t.Fatalf("ResourceTargetChangedFrom = %v, want %v", got, test.want)
			}
		})
	}
	if fullTokenExchangeConfig().ResourceTargetChangedFrom(nil) || (*TokenExchangeConfig)(nil).ResourceTargetChangedFrom(fullTokenExchangeConfig()) {
		t.Fatal("nothing changes against a missing config")
	}
}

func TestTokenExchangeConfigValidate(t *testing.T) {
	for _, test := range []struct {
		name   string
		config *TokenExchangeConfig
		want   string
	}{
		{name: "nil", want: "token_exchange.audience is required"},
		{name: "blank audience", config: &TokenExchangeConfig{Audience: " ", ClientID: NewSecretVar("c")}, want: "token_exchange.audience is required"},
		{name: "no client", config: &TokenExchangeConfig{Audience: "api://x"}, want: "token_exchange.client_id is required unless use_idp_credentials is set"},
		{name: "profile", config: &TokenExchangeConfig{Audience: "api://x", Profile: "other", UseIdPCredentials: true}, want: `token_exchange.profile must be empty or "id_jag"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.config.Validate(); err == nil || err.Error() != test.want {
				t.Fatalf("Validate() = %v, want %q", err, test.want)
			}
		})
	}
	for _, valid := range []*TokenExchangeConfig{
		{Audience: "api://x", ClientID: NewSecretVar("c")},
		{Audience: "api://x", ClientID: &SecretVar{SecretType: SecretTypeEnv, ref: "env.EXCHANGE_CLIENT"}},
		{Audience: "api://x", UseIdPCredentials: true},
		{Audience: "https://as.example.com", Profile: TokenExchangeProfileIDJAG, ResourceClientID: NewSecretVar("r")},
	} {
		if err := valid.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", valid, err)
		}
	}
}

func TestTokenExchangeTargets(t *testing.T) {
	if got := TokenExchangeTargetMCPClient.Label("Jira"); got != "MCP client Jira" {
		t.Fatalf("label = %q", got)
	}
	if got := TokenExchangeTargetAgent.Label("planner"); got != "agent planner" {
		t.Fatalf("label = %q", got)
	}
	config := &MCPClientConfig{ID: "client-1", Name: "Jira", TokenExchange: fullTokenExchangeConfig(), RequirePublicTarget: true}
	want := TokenExchangeTarget{Kind: TokenExchangeTargetMCPClient, ID: "client-1", Name: "Jira", Config: config.TokenExchange, RequirePublicTarget: true}
	if got := config.TokenExchangeTarget(); got != want {
		t.Fatalf("TokenExchangeTarget() = %+v, want %+v", got, want)
	}
}
