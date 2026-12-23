package registry

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// recordStruct returns the struct a field of type typ holds when that struct is declared in a
// live-store registry package, through a pointer or a slice; such a struct is part of the record,
// so its fields are held to the same rule as the record's own.
func recordStruct(typ reflect.Type) (reflect.Type, bool) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	return typ, typ.Kind() == reflect.Struct && strings.HasSuffix(typ.PkgPath(), "/livestore/registry")
}

// recordFieldPaths lists the dotted paths of typ's exported fields, and of the fields of every
// record struct (recordStruct) under them. The fields of an embedded struct, such as the table row
// a record embeds, are the record's own: they are listed in its place, at the same level.
func recordFieldPaths(typ reflect.Type, prefix string) []string {
	var out []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			out = append(out, recordFieldPaths(f.Type, prefix)...)
			continue
		}
		if !f.IsExported() {
			continue
		}
		path := prefix + f.Name
		out = append(out, path)
		if nested, ok := recordStruct(f.Type); ok {
			out = append(out, recordFieldPaths(nested, path+".")...)
		}
	}
	return out
}

// markFilledFields adds the dotted path of every exported field that is not zero on v to filled,
// descending into record structs and embedded structs as recordFieldPaths does; a field under a
// slice is filled when any element fills it.
func markFilledFields(v reflect.Value, prefix string, filled map[string]bool) {
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			markFilledFields(v.Field(i), prefix, filled)
			continue
		}
		if !f.IsExported() {
			continue
		}
		path, field := prefix+f.Name, v.Field(i)
		isSet := !field.IsZero()
		if field.Kind() == reflect.Slice || field.Kind() == reflect.Map {
			isSet = field.Len() > 0
		}
		if isSet {
			filled[path] = true
		}
		if _, ok := recordStruct(f.Type); !ok {
			continue
		}
		for field.Kind() == reflect.Pointer && !field.IsNil() {
			field = field.Elem()
		}
		switch field.Kind() {
		case reflect.Struct:
			markFilledFields(field, path+".", filled)
		case reflect.Slice:
			for j := 0; j < field.Len(); j++ {
				elem := field.Index(j)
				for elem.Kind() == reflect.Pointer && !elem.IsNil() {
					elem = elem.Elem()
				}
				if elem.Kind() == reflect.Struct {
					markFilledFields(elem, path+".", filled)
				}
			}
		}
	}
}

// requireLoaderFillsEveryField fails for each field of the records' type that no record fills,
// unless leftEmpty names it with the reason its loader leaves it empty, and for each leftEmpty
// entry that is not a field of the type or that a record fills. An empty slice or map counts as
// not filled.
func requireLoaderFillsEveryField[T any](t *testing.T, kind string, records []T, leftEmpty map[string]string) {
	t.Helper()
	require.NotEmpty(t, records, "%s: the loader read no records", kind)
	typ := reflect.TypeOf((*T)(nil)).Elem()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	filled := make(map[string]bool)
	for _, rec := range records {
		v := reflect.ValueOf(rec)
		for v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		markFilledFields(v, "", filled)
	}
	paths := recordFieldPaths(typ, "")
	known := make(map[string]bool, len(paths))
	for _, path := range paths {
		known[path] = true
		if _, allowed := leftEmpty[path]; !filled[path] && !allowed {
			t.Errorf("%s: no record fills %s; fill it in the loader, or drop the field from the record", kind, path)
		}
	}
	allowed := make([]string, 0, len(leftEmpty))
	for path := range leftEmpty {
		allowed = append(allowed, path)
	}
	sort.Strings(allowed)
	for _, path := range allowed {
		switch {
		case !known[path]:
			t.Errorf("%s: %s is listed as left empty but is not a field of the record", kind, path)
		case filled[path]:
			t.Errorf("%s: %s is listed as left empty but the loader fills it; drop it from the list", kind, path)
		}
	}
}

// TestRecordsHoldOnlyWhatTheirLoaderFills writes rows that together set every column the virtual
// key, team, customer, model config and MCP client records are read from, reads them through each
// kind's loader, and fails for a record field (or a field of a record struct under it, such as a
// grant set) that no record fills, unless the kind's list names it with the reason its loader
// leaves it empty. A field a record type gains without its loader filling it fails here, and so
// does a listed field the loader starts to fill. TestEveryOtherRecordKindHoldsOnlyWhatItsLoaderFills
// holds every other collection kind to the same rule.
func TestRecordsHoldOnlyWhatTheirLoaderFills(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {key("k1")}})
	db := store.DB()
	future := time.Now().Add(time.Hour).Truncate(time.Millisecond)

	insert(t, db,
		&tables.TableOauthConfig{ID: "oauth-1", RedirectURI: "https://gateway.example/callback", Status: "authorized"},
	)
	insert(t, db, &tables.TableMCPClient{
		ClientID: "mcp-full", Name: "mcp_full", EndpointSlug: "mcp-full", IsCodeModeClient: true,
		ServerTypeOnSlug: schemas.MCPServerTypeOnSlugEnabled, ConnectionType: string(schemas.MCPConnectionTypeHTTP),
		ConnectionString: schemas.NewSecretVar("https://mcp.example/mcp"),
		StdioConfig:      &schemas.MCPStdioConfig{Command: "server", Args: []string{"--stdio"}},
		TLSConfig:        &schemas.MCPTLSConfig{InsecureSkipVerify: true},
		OpenAPIConfig:    &schemas.MCPOpenAPIConfig{BaseURL: ptr("https://api.example")},
		AuthType:         string(schemas.MCPAuthTypeOauth), OauthConfigID: ptr("oauth-1"),
		ToolsToExecute: schemas.WhiteList{"search"}, ToolsToAutoExecute: schemas.WhiteList{"search"},
		PromptsToExpose: schemas.WhiteList{"review"}, ResourcesToExpose: schemas.WhiteList{"file:///handbook.md"},
		Headers:             map[string]schemas.SecretVar{"X-Api-Key": *schemas.NewSecretVar("secret")},
		AllowedExtraHeaders: schemas.WhiteList{"x-trace-id"}, IsPingAvailable: ptr(false), NeedsSessionStickiness: ptr(true),
		RequirePublicTarget: true, PerUserDiscovery: ptr(true), PendingVerification: true, ToolSyncInterval: 600,
		MaxProtocolVersion: "auto", ToolExecutionTimeout: 30, MaxInstructionsLength: 2048, AllowByDefault: true, Disabled: true,
		ToolPricing: map[string]float64{"search": 0.5}, PerUserHeaderKeys: []string{"X-User-Token"},
		TokenExchange:      &schemas.MCPTokenExchangeConfig{Audience: "mcp"},
		ClientCredentials:  &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("gateway-client")},
		AWSSigV4:           &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-east-1")},
		PendingOAuthConfig: &schemas.OAuth2Config{ID: "pending", RedirectURI: "https://gateway.example/callback", ServerURL: "https://mcp.example"},
		ConfigHash:         "stored-config-hash",
	})
	var client tables.TableMCPClient
	require.NoError(t, db.Where("client_id = ?", "mcp-full").First(&client).Error)

	insert(t, db,
		rateLimitRow("rl-vk", 1), rateLimitRow("rl-pc", 2), rateLimitRow("rl-team", 3), rateLimitRow("rl-cust", 4), rateLimitRow("rl-mc", 5),
		budgetRow("b-mc-legacy", 5),
		&tables.TableCustomer{ID: "cust-1", Name: "Acme", RateLimitID: ptr("rl-cust"), CalendarAligned: true},
		&tables.TableTeam{ID: "team-1", Name: "Platform", CustomerID: ptr("cust-1"), RateLimitID: ptr("rl-team"), CalendarAligned: true, DisableContentLogging: ptr(true)},
		&tables.TableAgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true},
		&tables.TableRelay{Name: "stripe", ConfigJSON: "{}"},
	)
	virtualMCP := &tables.TableVirtualMCP{Name: "tools", EndpointSlug: "tools", Enabled: true}
	insert(t, db, virtualMCP)
	// A key belongs to at most one of a team, a customer or a business unit, so three keys between
	// them set every column.
	full := func(id string) *tables.TableVirtualKey {
		return &tables.TableVirtualKey{
			ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), PreviousValue: *schemas.NewSecretVar("sk-" + id + "-old"),
			PreviousValueExpiresAt: &future, ExpiresAt: &future, CalendarAligned: true, AllowAllProviders: true,
			DisableContentLogging: ptr(true), Metadata: map[string]string{"env": "prod"}, CreatedByUserID: ptr("user-1"), RateLimitID: ptr("rl-vk"),
		}
	}
	inTeam, inCustomer, inBusinessUnit := full("vk-team"), full("vk-customer"), full("vk-business-unit")
	inTeam.TeamID, inCustomer.CustomerID, inBusinessUnit.BusinessUnitID = ptr("team-1"), ptr("cust-1"), ptr("bu-1")
	insert(t, db, inTeam, inCustomer, inBusinessUnit)
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-team", Provider: "openai", Weight: ptr(1.0), AllowedModels: schemas.WhiteList{"gpt-4o"},
		BlacklistedModels: schemas.BlackList{"gpt-3.5"}, AllowAllKeys: true, RateLimitID: ptr("rl-pc"),
	}
	insert(t, db, pc)
	insert(t, db,
		&tables.TableVirtualKeyMCPConfig{VirtualKeyID: "vk-team", MCPClientID: client.ID, ToolsToExecute: schemas.WhiteList{"search"}},
		&tables.TableVirtualKeyAgentGrant{VirtualKeyID: "vk-team", AgentName: "planner"},
		&tables.TableVirtualKeyRelayGrant{VirtualKeyID: "vk-team", RelayName: "stripe"},
		&tables.TableVirtualKeyVirtualMCP{VirtualKeyID: "vk-team", VirtualMCPID: virtualMCP.ID},
		&tables.TableModelConfig{
			ID: "mc-1", ModelName: "gpt-4o", Provider: ptr("openai"), Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-team"),
			RateLimitID: ptr("rl-mc"), BudgetID: ptr("b-mc-legacy"), CalendarAligned: true,
		},
	)
	keyBudget, pcBudget, teamBudget, custBudget, mcBudget := budgetRow("b-vk", 1), budgetRow("b-pc", 2), budgetRow("b-team", 3), budgetRow("b-cust", 4), budgetRow("b-mc", 5)
	keyBudget.VirtualKeyID, pcBudget.ProviderConfigID = ptr("vk-team"), ptr(pc.ID)
	teamBudget.TeamID, custBudget.CustomerID, mcBudget.ModelConfigID = ptr("team-1"), ptr("cust-1"), ptr("mc-1")
	insert(t, db, keyBudget, pcBudget, teamBudget, custBudget, mcBudget)

	keys, err := VirtualKeysByID(ctx, db, []string{"vk-team", "vk-customer", "vk-business-unit"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "virtual key", keys, nil)

	teams, err := TeamsByID(ctx, db, []string{"team-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "team", teams, nil)

	customers, err := CustomersByID(ctx, db, []string{"cust-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "customer", customers, nil)

	configs, err := ModelConfigsByID(ctx, db, []string{"mc-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "model config", configs, nil)

	clients, err := MCPClientsByID(ctx, db, []string{"mcp-full"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "MCP client", clients, nil)
	mcpConfigs := make([]schemas.MCPClientConfig, 0, len(clients))
	for _, c := range clients {
		mcpConfigs = append(mcpConfigs, c.Config)
	}
	// The MCP client record holds the client's configuration type, declared outside the registry,
	// so its fields are checked apart. That type also carries what the API answers and what the
	// runtime holds; the row stores none of these.
	oauthAnswer := "filled on an API answer from the client's OAuth config, not stored on the row"
	requireLoaderFillsEveryField(t, "MCP client config", mcpConfigs, map[string]string{
		"OauthClientID":        oauthAnswer,
		"OauthClientSecret":    oauthAnswer,
		"OauthAuthorizeURL":    oauthAnswer,
		"OauthTokenURL":        oauthAnswer,
		"OauthRegistrationURL": oauthAnswer,
		"OauthScopes":          oauthAnswer,
		"OauthResource":        oauthAnswer,
		"State":                "the runtime connection state, which the MCP manager reports",
		"InProcessServer":      "an in-process server a Go SDK caller hands the client; it cannot be stored",
	})
}

// TestEveryOtherRecordKindHoldsOnlyWhatItsLoaderFills holds the kinds
// TestRecordsHoldOnlyWhatTheirLoaderFills does not write to the same rule: for providers, provider
// keys, budgets, rate limits, limits, agents, folders, prompts, prompt versions, model routers, routing
// rules, pricing overrides, virtual MCPs, webhook endpoints, relays, relay routes, plugins and MCP
// user discoveries it writes rows that together set every column the records are read from, through the
// store's own writes where it has one, reads them through each kind's loader, and fails for a
// record field no record fills unless the kind's list names it with the reason its loader leaves it
// empty. A record that holds a configuration type declared outside the registry (a provider's
// config, a key, a relay, a limit's windows) has that type's fields checked apart, as the MCP client's are; a model
// router's settings are held to the rule by configstore's round trip, and the targets, routing and
// hashes its loader reads with it here.
func TestEveryOtherRecordKindHoldsOnlyWhatItsLoaderFills(t *testing.T) {
	ctx := context.Background()
	secret := func(v string) *schemas.SecretVar { return schemas.NewSecretVar(v) }
	withKey := func(id string, edit func(*schemas.Key)) schemas.Key {
		k := key(id)
		edit(&k)
		return k
	}
	store := newProviderDB(t, nil)
	db := store.DB()
	now := time.Now().UTC().Truncate(time.Second)

	custom := schemas.ModelProvider("acme-llm")
	providers := map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {
			NetworkConfig:            &schemas.NetworkConfig{BaseURL: "https://api.openai.example"},
			ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 2, BufferSize: 4},
			ProxyConfig:              &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: secret("http://proxy.example:8080")},
			SendBackRawRequest:       true, SendBackRawResponse: true, StoreRawRequestResponse: true, IgnoreProviderCost: true,
			RawRequestResponseMode: schemas.RawRequestResponseModeErrorsOnly,
			OpenAIConfig:           &schemas.OpenAIConfig{DisableStore: true},
			SafeguardsClassifier: &schemas.SafeguardsClassifier{
				Classifier: schemas.ProviderModel{Provider: schemas.Anthropic, Model: "claude-haiku-4-5"},
				Reviewer:   schemas.ProviderModel{Provider: schemas.Anthropic, Model: "claude-sonnet-4-5"},
			},
			PromptCache:   &schemas.PromptCacheConfig{AutoInject: true},
			InjectedTools: []schemas.InjectedTool{{Name: "search", MCPClientName: "wiki", ToolName: "search"}},
			Passthrough:   &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{{Methods: []string{"GET"}, Path: "/v1/models"}}},
			ConfigHash:    "provider-hash", Status: "active", Description: "primary",
		},
		custom: {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI}},
	}
	keys := map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {withKey("k-openai", func(k *schemas.Key) {
			k.BlacklistedModels = schemas.BlackList{"gpt-3.5"}
			k.Aliases = schemas.KeyAliases{"fast": {ModelID: "gpt-4o-mini"}}
			k.Enabled, k.UseForBatchAPI, k.UseAnthropicEndpoints, k.UseOpenAIEndpoints, k.DisableContentLogging = ptr(true), ptr(true), ptr(true), ptr(true), ptr(true)
			k.ServiceTier = ptr(schemas.BifrostServiceTierPriority)
			k.ConfigHash, k.Status, k.Description = "key-hash", schemas.KeyStatusSuccess, "primary key"
			k.OAuthKeyConfig = &schemas.OAuthKeyConfig{GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *secret("https://auth.example/token")}
		})},
		custom: {key("k-custom")},
		schemas.Azure: {withKey("k-azure", func(k *schemas.Key) {
			k.AzureKeyConfig = &schemas.AzureKeyConfig{Endpoint: *secret("https://azure.example")}
		})},
		schemas.Vertex: {withKey("k-vertex", func(k *schemas.Key) {
			k.VertexKeyConfig = &schemas.VertexKeyConfig{ProjectID: *secret("project"), Region: *secret("us-central1")}
		})},
		schemas.Bedrock: {withKey("k-bedrock", func(k *schemas.Key) {
			k.BedrockKeyConfig = &schemas.BedrockKeyConfig{AccessKey: *secret("access"), SecretKey: *secret("secret"), Region: secret("us-east-1")}
		})},
		schemas.BedrockMantle: {withKey("k-mantle", func(k *schemas.Key) {
			k.BedrockMantleKeyConfig = &schemas.BedrockMantleKeyConfig{AccessKey: *secret("access"), SecretKey: *secret("secret"), Region: secret("us-east-1")}
		})},
		schemas.SageMaker: {withKey("k-sagemaker", func(k *schemas.Key) {
			k.SageMakerKeyConfig = &schemas.SageMakerKeyConfig{AccessKey: *secret("access"), SecretKey: *secret("secret"), Region: secret("us-east-1")}
		})},
		schemas.VLLM: {withKey("k-vllm", func(k *schemas.Key) {
			k.VLLMKeyConfig = &schemas.VLLMKeyConfig{URL: *secret("http://vllm.example"), ModelName: "llama"}
		})},
		schemas.Replicate: {withKey("k-replicate", func(k *schemas.Key) {
			k.ReplicateKeyConfig = &schemas.ReplicateKeyConfig{UseDeploymentsEndpoint: true}
		})},
		schemas.Ollama: {withKey("k-ollama", func(k *schemas.Key) {
			k.OllamaKeyConfig = &schemas.OllamaKeyConfig{URL: *secret("http://ollama.example:11434")}
		})},
		schemas.SGL: {withKey("k-sgl", func(k *schemas.Key) {
			k.SGLKeyConfig = &schemas.SGLKeyConfig{URL: *secret("http://sgl.example")}
		})},
		schemas.Databricks: {withKey("k-databricks", func(k *schemas.Key) {
			k.DatabricksKeyConfig = &schemas.DatabricksKeyConfig{WorkspaceURL: *secret("https://workspace.example"), APIFormat: schemas.DatabricksAPIFormatAuto}
		})},
		schemas.Cloudflare: {withKey("k-cloudflare", func(k *schemas.Key) {
			k.CloudflareKeyConfig = &schemas.CloudflareKeyConfig{AccountID: *secret("account")}
		})},
		schemas.CoreWeaveForge: {withKey("k-coreweave-forge", func(k *schemas.Key) {
			k.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{Project: "team/project"}
		})},
		schemas.Anthropic: {withKey("k-anthropic", func(k *schemas.Key) {
			k.AnthropicKeyConfig = &schemas.AnthropicKeyConfig{WorkloadIdentity: &schemas.AnthropicWorkloadIdentityConfig{
				FederationRuleID: *secret("fdrl_1"), OrganizationID: *secret("org"), ServiceAccountID: *secret("svac_1"),
				IdentitySource: &schemas.IdentitySource{Type: schemas.IdentitySourceFile, Path: secret("/var/run/token")},
			}}
		})},
	}
	for provider := range keys {
		if _, ok := providers[provider]; !ok {
			providers[provider] = configstore.ProviderConfig{}
		}
	}
	require.NoError(t, store.UpdateProvidersConfig(ctx, providers, keys))
	insert(t, db, rateLimitRow("rl-provider", 1), budgetRow("b-provider", 1))
	require.NoError(t, db.Model(&tables.TableProvider{}).Where("name = ?", string(schemas.OpenAI)).
		Updates(map[string]any{"budget_id": "b-provider", "rate_limit_id": "rl-provider"}).Error)

	names := make([]string, 0, len(providers))
	for provider := range providers {
		names = append(names, string(provider))
	}
	provs, err := ProvidersByName(ctx, db, names)
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "provider", provs, nil)
	configs := make([]configstore.ProviderConfig, 0, len(provs))
	for _, p := range provs {
		configs = append(configs, p.Config)
	}
	requireLoaderFillsEveryField(t, "provider config", configs, map[string]string{
		"Keys": "a provider's keys are records of their own (ProviderKey)",
	})

	providerKeys, err := ProviderKeysByProviders(ctx, db, names)
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "provider key", providerKeys, nil)
	schemaKeys := make([]schemas.Key, 0, len(providerKeys))
	for _, k := range providerKeys {
		schemaKeys = append(schemaKeys, k.Key)
	}
	requireLoaderFillsEveryField(t, "provider key config", schemaKeys, nil)

	// A budget and a rate limit name one holder each: a key, its provider config, a team, a customer, a
	// model config or a provider, so one of each holder between them fills every holder field.
	fullRateLimit := func(id string) *tables.TableRateLimit {
		r := rateLimitRow(id, 5)
		r.TokenMaxLimit, r.TokenResetDuration, r.TokenCurrentUsage, r.TokenLastReset, r.TokenUsageResetEpoch = ptr(int64(1000)), ptr("1h"), 10, now, 1
		r.RequestCurrentUsage, r.RequestLastReset, r.RequestUsageResetEpoch, r.ConfigHash = 2, now, 1, "rate-limit-hash"
		r.ExcludeCachedReadTokens = true
		return r
	}
	insert(t, db,
		fullRateLimit("rl-vk"), fullRateLimit("rl-pc"), fullRateLimit("rl-team"), fullRateLimit("rl-cust"), fullRateLimit("rl-mc"),
		&tables.TableCustomer{ID: "cust-1", Name: "Acme", RateLimitID: ptr("rl-cust"), CalendarAligned: true},
		&tables.TableTeam{ID: "team-1", Name: "Platform", CustomerID: ptr("cust-1"), RateLimitID: ptr("rl-team"), CalendarAligned: true},
		&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *secret("sk-vk-1"), TeamID: ptr("team-1"), RateLimitID: ptr("rl-vk"), CalendarAligned: true},
	)
	pc := &tables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-1", Provider: "openai", RateLimitID: ptr("rl-pc")}
	insert(t, db, pc,
		&tables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-1"), RateLimitID: ptr("rl-mc"), CalendarAligned: true},
	)
	full := func(id string) *tables.TableBudget {
		b := budgetRow(id, 10)
		b.ResetDuration, b.ResetConfig, b.LastReset, b.CurrentUsage, b.UsageResetEpoch = "1Q", &tables.BudgetResetConfig{QuarterStartMonth: 4}, now, 2.5, 3
		b.OverrideAmount, b.OverrideMode, b.OverrideCyclesRemaining, b.OverrideCyclesTotal, b.OverrideAnchorReset = 20, tables.BudgetOverrideModeCycles, 1, 2, &now
		b.ConfigHash = "budget-hash"
		return b
	}
	vkBudget, pcBudget, teamBudget, custBudget, mcBudget, unitBudget := full("b-vk"), full("b-pc"), full("b-team"), full("b-cust"), full("b-mc"), full("b-unit")
	vkBudget.VirtualKeyID, pcBudget.ProviderConfigID = ptr("vk-1"), ptr(pc.ID)
	teamBudget.TeamID, custBudget.CustomerID, mcBudget.ModelConfigID, unitBudget.BusinessUnitID = ptr("team-1"), ptr("cust-1"), ptr("mc-1"), ptr("unit-1")
	insert(t, db, vkBudget, pcBudget, teamBudget, custBudget, mcBudget, unitBudget)

	limitInput := map[string]string{"CalendarAlignedInput": "a request's calendar setting, which the write moves onto its holder; no column holds it"}
	rateLimitInput := map[string]string{
		"CalendarAlignedInput":              limitInput["CalendarAlignedInput"],
		"KeepStoredExcludeCachedReadTokens": "an update's ask to keep the stored flag under its row lock; no column holds it",
	}
	budgets, err := LimitReads{}.BudgetsByID(ctx, db, []string{"b-vk", "b-pc", "b-team", "b-cust", "b-mc", "b-unit", "b-provider"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "budget", budgets, limitInput)
	rateLimits, err := LimitReads{}.RateLimitsByID(ctx, db, []string{"rl-vk", "rl-pc", "rl-team", "rl-cust", "rl-mc", "rl-provider"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "rate limit", rateLimits, rateLimitInput)

	// A limit with every column set, and a window with every column set; the window is a record
	// struct of the limit's, so its fields are checked under Windows.
	insert(t, db, &tables.TableLimit{
		ID: "limit-1", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-1"), Provider: ptr("openai"), Model: "gpt-4o",
		CalendarAligned: true, ExcludeCachedReadTokens: true,
	})
	insert(t, db, &tables.TableLimitWindow{
		ID: "window-1", LimitID: "limit-1", ResetPeriod: "1Q", MaxCost: ptr(10.0), MaxTokens: ptr(int64(1000)), MaxRequests: ptr(int64(5)),
		ResetConfig: &tables.BudgetResetConfig{QuarterStartMonth: 4}, UsageResetAt: &now, CalendarAlignedAt: &now, AlignedFromPeriod: ptr("1M"),
	})
	insert(t, db, &tables.TableLimitOverride{
		WindowID: "window-1", Amount: 5, Mode: tables.BudgetOverrideModeCycles, CyclesRemaining: 1, CyclesTotal: 2, AnchorReset: &now,
	})
	limits, err := LimitsByID(ctx, db, []string{"limit-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "limit", limits, map[string]string{
		"Windows.Limit": "declares the window's foreign key to its limit; the window's limit is the record holding it",
	})

	upstreamAuth := func(token string) *schemas.UpstreamAuth {
		return &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"Authorization": *secret("Bearer " + token)}}
	}
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{
		Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true, AllowByDefault: true,
		ForwardAcceptedCredential: true, ForwardAcceptedCredentialOverridesAuth: true,
		DiscoveryAuth: upstreamAuth("discovery"), RuntimeAuth: upstreamAuth("runtime"),
		CredentialOrigins: []string{"https://app.example"}, VirtualKeyIDs: []string{"vk-1"}, RequirePublicTarget: true,
		ConfigHash: "agent-hash",
	}))
	agents, err := AgentsByName(ctx, db, []string{"planner"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "agent", agents, map[string]string{
		"VirtualKeyIDs": "the agent's grants, which governance reads from each virtual key",
	})

	require.NoError(t, store.CreateFolder(ctx, &tables.TableFolder{ID: "folder-1", Name: "Support"}))
	folders, err := FoldersByID(ctx, db, []string{"folder-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "folder", folders, nil)
	require.NoError(t, store.CreatePrompt(ctx, &tables.TablePrompt{ID: "prompt-1", Name: "triage", FolderID: ptr("folder-1")}))
	prompts, err := PromptsByID(ctx, db, []string{"prompt-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "prompt", prompts, nil)
	version := &tables.TablePromptVersion{
		PromptID: "prompt-1", CommitMessage: "first", Provider: "openai", Model: "gpt-4o", IsLatest: true,
		ModelParams: tables.ModelParams{"temperature": 0.2}, Variables: tables.PromptVariables{"customer": "Acme"},
		Messages: []tables.TablePromptVersionMessage{{Message: tables.PromptMessage(`{"role":"system","content":"Triage the ticket."}`)}},
	}
	require.NoError(t, store.CreatePromptVersion(ctx, version))
	versions, err := PromptVersionsByPrompts(ctx, db, []string{"prompt-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "prompt version", versions, map[string]string{
		"Prompt": "the version's prompt is a record of its own (Prompt), found by PromptID",
	})

	require.NoError(t, store.CreatePricingOverride(ctx, &tables.TablePricingOverride{
		ID: "po-1", Name: "discount", ScopeKind: "virtual_key_provider_key", VirtualKeyID: ptr("vk-1"), ProviderID: ptr("openai"), ProviderKeyID: ptr("k-openai"),
		MatchType: "exact", Pattern: "gpt-4o", RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000001}`, ConfigHash: "po-hash",
	}))
	require.NoError(t, store.CreatePricingOverride(ctx, &tables.TablePricingOverride{
		ID: "po-2", Name: "user discount", ScopeKind: "user", UserID: ptr("user-1"),
		MatchType: "exact", Pattern: "gpt-4o", PricingPatchJSON: `{"input_cost_per_token":0.000001}`,
	}))
	overrides, err := PricingOverridesByID(ctx, db, []string{"po-1", "po-2"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "pricing override", overrides, map[string]string{
		"ProviderKeyName": "config.json's name for the key, which its load resolves to ProviderKeyID; no column holds it",
	})

	virtualMCP := &tables.TableVirtualMCP{
		Name: "tools", EndpointSlug: "tools", Description: ptr("support tools"), Enabled: true,
		ParsedTools: []tables.MCPToolSpec{{MCPClientID: "wiki", ToolNames: []string{"search"}}}, ConfigHash: "vmcp-hash", CreatedByUserID: ptr("user-1"),
	}
	require.NoError(t, store.CreateVirtualMCP(ctx, virtualMCP))
	require.NoError(t, store.SetVirtualMCPConfigIssues(ctx, virtualMCP.ID, ptr("tool wiki/search not found")))
	virtualMCPs, err := VirtualMCPsByID(ctx, db, []string{VirtualMCPID(&VirtualMCP{TableVirtualMCP: *virtualMCP})})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "virtual MCP", virtualMCPs, nil)

	require.NoError(t, store.CreateWebhookEndpoint(ctx, &tables.TableWebhookEndpoint{
		ID: "wh-1", Name: "alerts", URL: "https://hooks.example/bifrost", Secret: secret("whsec_1"),
		Events: []tables.WebhookEvent{tables.WebhookEventAsyncJobCompleted}, Headers: map[string]schemas.SecretVar{"X-Token": *secret("token")},
		IncludeResponse: true, AllowPrivateNetwork: true, MaxRetries: 4, RetryBackoffInitialSeconds: 30, RetryBackoffMaxSeconds: 1800,
		AttemptTimeoutSeconds: 10, MaxResponsePayloadKBs: 256, MaxConcurrentDeliveries: 10, Disabled: true,
		ConsecutiveFailures: 2, LastSuccessAt: &now, LastFailureAt: &now, ConfigHash: "wh-hash",
	}))
	endpoints, err := WebhookEndpointsByID(ctx, db, []string{"wh-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "webhook endpoint", endpoints, nil)

	require.NoError(t, store.UpsertFeatureFlag(ctx, "flag-1", true, 5))
	flags, err := FeatureFlagsByID(ctx, db, []string{"flag-1"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "feature flag", flags, nil)

	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{
		Name: "search", Description: "search upstream", BaseURL: "https://search.example/api",
		Auth:           schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential:     &schemas.RelayCredential{Value: secret("sk-search")},
		ExtraHeaders:   map[string]schemas.SecretVar{"X-Tenant": *secret("tenant")},
		Network:        &schemas.RelayNetworkConfig{TimeoutSeconds: 30},
		ProxyConfig:    &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: secret("http://proxy.example:8080")},
		Usage:          &schemas.RelayUsageConfig{ModelPath: "model"},
		Streaming:      &schemas.RelayStreamingConfig{Paths: []string{"/v1/stream"}},
		Routes:         []schemas.RelayRouteConfig{{Method: "POST", Path: "/v1/search"}},
		SkipRouteCheck: true, IgnoreUpstreamCost: true,
		BodyOverrides: map[string]json.RawMessage{"metadata.source": json.RawMessage(`"gateway"`)},
	}, "relay-hash"))
	relays, err := RelaysByName(ctx, db, []string{"search"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "relay", relays, nil)
	relayConfigs := make([]schemas.RelayConfig, 0, len(relays))
	for _, r := range relays {
		relayConfigs = append(relayConfigs, r.Config)
	}
	requireLoaderFillsEveryField(t, "relay config", relayConfigs, nil)
	require.Len(t, relays, 1)
	require.Len(t, relays[0].Config.Routes, 1)
	routes, err := RelayRoutesByID(ctx, db, []string{RelayRouteKey("search", relays[0].Config.Routes[0].ID)})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "relay route", routes, nil)

	pluginPath := "/plugins/custom.so"
	pluginPlacement := schemas.PluginPlacementPostBuiltin
	pluginOrder := 2
	require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{
		Name: "custom", Enabled: true, Path: &pluginPath, Config: map[string]any{"endpoint": "https://collector.example"},
		Placement: &pluginPlacement, Order: &pluginOrder,
	}))
	plugins, err := PluginsByName(ctx, db, []string{"custom"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "plugin", plugins, nil)

	router := &configstore.ModelRouter{ID: "support", Name: "Support", Description: "support traffic", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"api"}, ComplexKeywords: []string{"tradeoffs"}},
	}}
	router.ConfigHashes, err = configstore.GenerateComplexityAnalyzerConfigHashes(&router.ComplexityAnalyzerConfig)
	require.NoError(t, err)
	router.ConfigHash = configstore.GenerateModelRouterHash(*router)
	require.NoError(t, store.CreateModelRouter(ctx, router))
	require.NoError(t, store.SetModelRouterTargets(ctx, "support", []tables.TableModelRouterTarget{{RouterID: "support", Tier: "simple", Provider: ptr("openai"), Model: ptr("gpt-4o-mini"), Weight: 1}}))
	require.NoError(t, store.SetModelRouterRouting(ctx, "support", configstore.ModelRouterRouting{Enabled: true, Scope: "team", ScopeID: ptr("team-1"), Priority: 1}))
	routers, err := ModelRoutersByID(ctx, db, []string{"support"})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "model router", routers, nil)
	// configstore's TestModelRouterTableRoundTripCoversEveryField holds the router's own settings to
	// the same rule; what it leaves out, and the loader reads with the router, is checked here.
	held := routers[0].Router
	require.NotEmpty(t, held.Targets, "the model router loader reads the router's targets")
	require.NotNil(t, held.Routing, "the model router loader reads the router's routing")
	require.Equal(t, router.ConfigHashes, held.ConfigHashes, "the model router loader reads the router's section hashes")
	require.Equal(t, router.ConfigHash, held.ConfigHash, "the model router loader reads the router's config hash")

	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: secret("http://upstream.invalid/mcp"), PerUserDiscovery: ptr(true),
	}, nil))
	identity := "alice"
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, &tables.TableMCPPerUserDiscovery{
		MCPClientID: "client-wiki", AuthMode: string(schemas.MCPAuthModeUser), UserID: &identity,
		Tools:             map[string]schemas.ChatTool{"search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "search"}}},
		Instructions:      "Search the wiki before answering.",
		Resources:         []mcp.Resource{{URI: "wiki://home", Name: "home"}},
		ResourceTemplates: []mcp.ResourceTemplate{{Name: "page"}},
		Prompts:           []mcp.Prompt{{Name: "summarize"}},
		DiscoveryHash:     strings.Repeat("a", 64), DiscoveredAt: now,
	}))
	discoveries, err := MCPUserDiscoveriesByID(ctx, db, []string{MCPUserDiscoveryKey(string(schemas.MCPAuthModeUser), identity, "client-wiki")})
	require.NoError(t, err)
	requireLoaderFillsEveryField(t, "MCP user discovery", discoveries, nil)
}
