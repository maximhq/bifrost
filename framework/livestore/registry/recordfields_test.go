package registry

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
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
// record struct (recordStruct) under them.
func recordFieldPaths(typ reflect.Type, prefix string) []string {
	var out []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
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
// descending into record structs as recordFieldPaths does; a field under a slice is filled when
// any element fills it.
func markFilledFields(v reflect.Value, prefix string, filled map[string]bool) {
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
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
// does a listed field the loader starts to fill. Kinds not covered yet: providers, provider keys,
// budgets, rate limits, virtual MCPs, agents, routing rules, model routers, pricing overrides,
// webhook endpoints, prompts, prompt versions and MCP user discoveries.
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
	mcpConfigs := make([]schemas.MCPClientConfig, 0, len(clients))
	for _, c := range clients {
		mcpConfigs = append(mcpConfigs, c.Config)
	}
	// The MCP client record is the client's configuration type, which also carries what the API
	// answers and what the runtime holds; the row stores none of these.
	oauthAnswer := "filled on an API answer from the client's OAuth config, not stored on the row"
	requireLoaderFillsEveryField(t, "MCP client", mcpConfigs, map[string]string{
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
