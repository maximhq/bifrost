package governance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The permit model and the fold are the framework's, and tested there. What this file covers is
// this package's side: turning a virtual key into the permit it confers, what funds that permit,
// and resolving what permits a request carries at all.

// permitWithProviders builds a permit allowing each provider for all models.
func permitWithProviders(permitType grant.PermitType, id, name string, providers ...string) *grant.Permit {
	providerPermits := make([]schemas.ProviderPermit, 0, len(providers))
	for _, provider := range providers {
		providerPermits = append(providerPermits, schemas.ProviderPermit{
			Provider:      provider,
			AllowedModels: []string{"*"},
			KeyIDs:        []string{"*"},
		})
	}
	return grant.NewPermit(permitType, id, name, true, false, grant.WithProviderPermits(providerPermits))
}

// ---------------------------------------------------------------------------
// the built-in virtual key source
// ---------------------------------------------------------------------------

func vkMCPConfig(clientID, clientName string, tools ...string) configstoreTables.TableVirtualKeyMCPConfig {
	return configstoreTables.TableVirtualKeyMCPConfig{
		MCPClient: configstoreTables.TableMCPClient{
			ClientID: clientID,
			Name:     clientName,
		},
		ToolsToExecute: schemas.WhiteList(tools),
	}
}

// vkPermit builds the permit a key confers, with the given clients allowed by default. The builder
// belongs to the store that owns the key data, so tests reach it through one.
func vkPermit(t testing.TB, vk *configstoreTables.TableVirtualKey, openClients map[string]string) *grant.Permit {
	t.Helper()
	store := fixtureStore(t, &liveFixture{allowedByDefaultClients: openClients, clientNames: keyClientNames(vk, openClients)})
	return store.permitForVirtualKey(emptyCtx(), virtualKeyRecord(store.live, vk))
}

// keyClientNames names the MCP clients vk's configs grant, as the MCP clients collection holds
// them, leaving out the clients openClients holds already and any config with no client name: a
// key grants only configured clients, and a permit takes a client's name from that collection.
func keyClientNames(vk *configstoreTables.TableVirtualKey, openClients map[string]string) map[string]string {
	names := make(map[string]string)
	if vk == nil {
		return names
	}
	for _, c := range vk.MCPConfigs {
		if _, open := openClients[c.MCPClient.ClientID]; open || c.MCPClient.ClientID == "" || c.MCPClient.Name == "" {
			continue
		}
		names[c.MCPClient.ClientID] = c.MCPClient.Name
	}
	return names
}

// storedKeyPermit writes vk to a store of its own and returns the store and the permit it builds
// for the stored key, so the store can answer what funds that permit.
func storedKeyPermit(t testing.TB, vk *configstoreTables.TableVirtualKey) (*LocalGovernanceStore, *grant.Permit) {
	t.Helper()
	gs, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)
	rec, ok := gs.GetVirtualKeyByID(context.Background(), vk.ID)
	require.True(t, ok, "the key is stored")
	return gs, gs.permitForVirtualKey(emptyCtx(), rec)
}

// vkAccess is the access a request carrying only vk's permit has.
func vkAccess(t testing.TB, vk *configstoreTables.TableVirtualKey, openClients map[string]string) schemas.Access {
	t.Helper()
	return grant.NewAccess([]schemas.Permit{vkPermit(t, vk, openClients)}, "", nil, "", nil)
}

// A key also answers to where it sits in the organization, so its holder limits carry its team's
// and customer's alongside its own. The limits come from the store's team and customer records
// rather than the key's preloaded relations, which carry only enough to say which team it is.
func TestPermitForVirtualKey_OrganizationLimits(t *testing.T) {
	teamRateLimit, customerRateLimit := "rl-team", "rl-customer"
	customer := buildCustomer("cust-1", "Acme", &configstoreTables.TableBudget{ID: "budget-customer"})
	customer.RateLimit = &configstoreTables.TableRateLimit{ID: customerRateLimit}
	// The team belongs to the customer through its link: the store walks the entity graph to reach
	// the customer, not anything on the key.
	team := buildTeam("team-1", "Platform", &configstoreTables.TableBudget{ID: "budget-team"})
	team.RateLimit = &configstoreTables.TableRateLimit{ID: teamRateLimit}
	// orgConfig is the team and customer above every key here, with vk.
	orgConfig := func(vk *configstoreTables.TableVirtualKey) *configstore.GovernanceConfig {
		return &configstore.GovernanceConfig{
			Records:     []configstoreTables.TableEntity{*customer, *team},
			RecordLinks: []configstoreTables.TableEntityLink{teamInCustomer(team.ID, customer.ID)},
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		}
	}
	// holderLimitsOf asks the store holding the key for what funds it.
	holderLimitsOf := func(t *testing.T, gs *LocalGovernanceStore, vkID string) ([]schemas.Limit, []schemas.Limit) {
		t.Helper()
		ctx := emptyCtx()
		rec, ok := gs.GetVirtualKeyByID(ctx, vkID)
		require.True(t, ok, "the key is stored")
		return gs.HolderLimits(ctx, gs.permitForVirtualKey(ctx, rec))
	}

	// What funds a key across every provider is answered by HolderLimits, keyed by the permit's
	// identity: none of it can tell one provider from another, so load balancing has no use for it.
	storeWith := func(t *testing.T, vk *configstoreTables.TableVirtualKey) ([]schemas.Limit, []schemas.Limit) {
		t.Helper()
		gs, err := newTestGovernanceStore(t, NewMockLogger(), orgConfig(vk), nil, nil)
		require.NoError(t, err)
		return holderLimitsOf(t, gs, vk.ID)
	}

	t.Run("a customer reached through the key's team", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		vk.Budgets = []configstoreTables.TableBudget{{ID: "budget-key"}}
		ownedBy(vk, team)

		budgets, rateLimits := storeWith(t, vk)

		require.Len(t, budgets, 3, "the key's own, its team's, and the customer containing that team")
		assert.Equal(t, []string{"budget-key", "budget-team", "budget-customer"}, limitIDsOf(budgets))
		assert.Equal(t, []string{
			string(grant.LimitHolderVirtualKey), string(grant.LimitHolderTeam), string(grant.LimitHolderCustomer),
		}, holderKindsOf(budgets))
		assert.Equal(t, "Platform", budgets[1].HolderName, "a refusal has to be able to name the team")
		assert.Equal(t, []string{"rl-team", "rl-customer"}, limitIDsOf(rateLimits))

		// None of them name a provider: they govern every one, and answer for whichever serves.
		for _, budget := range budgets {
			assert.Empty(t, budget.Provider, budget.ID)
		}
	})

	t.Run("a key attached straight to a customer", func(t *testing.T) {
		vk := buildVirtualKey("vk-2", "sk-bf-direct", "Direct Key", true)
		ownedBy(vk, customer)

		budgets, rateLimits := storeWith(t, vk)

		assert.Equal(t, []string{"budget-customer"}, limitIDsOf(budgets), "no team in the chain")
		assert.Equal(t, []string{"rl-customer"}, limitIDsOf(rateLimits))
	})

	t.Run("no organization above the key", func(t *testing.T) {
		vk := buildVirtualKey("vk-4", "sk-bf-lonely", "Lonely Key", true)
		vk.Budgets = []configstoreTables.TableBudget{{ID: "budget-key"}}

		budgets, _ := storeWith(t, vk)

		assert.Equal(t, []string{"budget-key"}, limitIDsOf(budgets))
	})

	t.Run("a team the store has never heard of contributes nothing", func(t *testing.T) {
		missing := "team-gone"
		vk := buildVirtualKey("vk-5", "sk-bf-stale", "Stale Key", true)
		ownedByPair(vk, schemas.EntityTypeTeam, missing)

		// The key's row names a team the store does not hold: the team is written with its budget,
		// then its record alone is dropped from the live store.
		cfg := orgConfig(vk)
		cfg.Records = append(cfg.Records, *buildTeam(missing, "Gone", &configstoreTables.TableBudget{ID: "budget-gone"}))
		h := newLiveHarness(t, cfg, nil)
		h.refresh(entityRef(schemas.EntityTypeTeam, missing, true))
		gs := h.mustGovernanceStore(NewMockLogger(), nil)
		budgets, rateLimits := holderLimitsOf(t, gs, vk.ID)

		assert.Empty(t, budgets)
		assert.Empty(t, rateLimits)
	})

	t.Run("a permit that is not a key's is funded by nothing here", func(t *testing.T) {
		gs := fixtureStore(t, nil)
		budgets, rateLimits := gs.HolderLimits(emptyCtx(), permitWithProviders("other", "o1", "Other", "openai"))
		assert.Empty(t, budgets)
		assert.Empty(t, rateLimits)
	})
}

func holderKindsOf(limits []schemas.Limit) []string {
	kinds := make([]string, 0, len(limits))
	for _, limit := range limits {
		kinds = append(kinds, limit.HolderKind)
	}
	return kinds
}

// TestPermitForVirtualKey_Identity checks that a key's permit carries its type, ID, name and state, and that no key gives no permit.
func TestPermitForVirtualKey_Identity(t *testing.T) {
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Data Team Key", true)

	permit := vkPermit(t, vk, nil)

	require.NotNil(t, permit)
	assert.Equal(t, string(grant.PermitVirtualKey), permit.Type())
	assert.Equal(t, "vk-1", permit.ID())
	assert.Equal(t, "Data Team Key", permit.Name(), "the display name a denial quotes")
	assert.True(t, permit.IsActive())
	assert.False(t, permit.IsExpired())

	assert.Nil(t, vkPermit(t, nil, nil), "no key, no permit")
}

// TestPermitForVirtualKey_ProviderPermits checks that each provider config becomes a provider permit carrying its models, keys and weight.
func TestPermitForVirtualKey_ProviderPermits(t *testing.T) {
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		{
			Provider:          "openai",
			AllowedModels:     schemas.WhiteList{"gpt-4o"},
			BlacklistedModels: schemas.BlackList{"gpt-4o-mini"},
			AllowAllKeys:      true,
			Weight:            schemas.Ptr(0.7),
		},
		{
			Provider:      "anthropic",
			AllowedModels: schemas.WhiteList{"*"},
			Keys: []configstoreTables.TableKey{
				{KeyID: "key-a"},
				{KeyID: "key-b"},
			},
		},
		{
			// No allow-all flag and no keys: the key may use none of the provider's keys.
			Provider:      "bedrock",
			AllowedModels: schemas.WhiteList{"*"},
		},
	}

	permit := vkPermit(t, vk, nil)
	require.Len(t, permit.ProviderPermits(), 3)

	openai := permit.ProviderPermits()[0]
	assert.Equal(t, "openai", openai.Provider)
	assert.Equal(t, schemas.WhiteList{"gpt-4o"}, openai.AllowedModels)
	assert.Equal(t, schemas.BlackList{"gpt-4o-mini"}, openai.BlacklistedModels)
	assert.Equal(t, schemas.WhiteList{"*"}, openai.KeyIDs, "allow-all becomes the wildcard")
	assert.Equal(t, schemas.Ptr(0.7), openai.Weight)

	anthropic := permit.ProviderPermits()[1]
	assert.Equal(t, schemas.WhiteList{"key-a", "key-b"}, anthropic.KeyIDs)
	assert.Nil(t, anthropic.Weight, "no weight configured stays no weight")

	bedrock := permit.ProviderPermits()[2]
	assert.NotNil(t, bedrock.KeyIDs, "an empty restriction is not the absence of one")
	assert.Empty(t, bedrock.KeyIDs)
}

// A key is governed at two levels, and neither travels on the permit: each provider config's
// limits, spent by what that config serves, and the key's own, spent whichever provider serves.
// Both are read from the store by the permit's identity, the first per provider so load balancing
// can tell one provider from another, the second once the attempt's provider is settled.
func TestPermitForVirtualKey_Limits(t *testing.T) {
	keyRateLimitID := "rl-key"
	openaiRateLimitID := "rl-openai"
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
	vk.RateLimitID = &keyRateLimitID
	vk.Budgets = []configstoreTables.TableBudget{{ID: "budget-key-daily"}, {ID: "budget-key-monthly"}}
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		{
			ID:            7,
			Provider:      "openai",
			AllowedModels: schemas.WhiteList{"*"},
			RateLimitID:   &openaiRateLimitID,
			Budgets:       []configstoreTables.TableBudget{{ID: "budget-openai"}},
		},
		{
			// Governed by nothing of its own: the key's budget is what pays for it.
			ID:            8,
			Provider:      "anthropic",
			AllowedModels: schemas.WhiteList{"*"},
		},
	}

	gs, permit := storedKeyPermit(t, vk)
	ctx := emptyCtx()

	// Each config's limits are answered for that provider, so which provider they answer for is
	// what was asked rather than something to filter on.
	openaiBudgets, openaiRateLimits := gs.PermitProviderLimits(ctx, permit, schemas.OpenAI)
	require.Len(t, openaiBudgets, 1, "the openai config's own")
	assert.Equal(t, schemas.Limit{
		ID: "budget-openai", HolderKind: string(grant.LimitHolderVirtualKeyProviderConfig),
		HolderID: "7", HolderName: "Key", Provider: "openai",
	}, openaiBudgets[0])
	assert.Equal(t, []string{"rl-openai"}, limitIDsOf(openaiRateLimits))

	anthropicBudgets, anthropicRateLimits := gs.PermitProviderLimits(ctx, permit, schemas.Anthropic)
	assert.Empty(t, anthropicBudgets, "a config governed by nothing of its own")
	assert.Empty(t, anthropicRateLimits)

	noProviderBudgets, _ := gs.PermitProviderLimits(ctx, permit, "")
	assert.Empty(t, noProviderBudgets, "and there is no unscoped bucket to find the key's own in")

	// The key's own limits are HolderLimits' to answer.
	heldBudgets, heldRateLimits := gs.HolderLimits(ctx, permit)
	assert.Equal(t, []string{"budget-key-daily", "budget-key-monthly"}, limitIDsOf(heldBudgets))
	assert.Equal(t, []string{"rl-key"}, limitIDsOf(heldRateLimits))

	// A permit describes what may be reached and nothing else, so it carries no limit at all.
	for _, pp := range permit.ProviderPermits() {
		assert.Equal(t, schemas.ProviderPermit{
			Provider: pp.Provider, AllowedModels: pp.AllowedModels, BlacklistedModels: pp.BlacklistedModels,
			KeyIDs: pp.KeyIDs, Weight: pp.Weight,
		}, pp)
	}
}

// A key may hold two configs for one provider, governed separately: nothing makes a provider
// unique within a key. Asking about that provider answers for both, and what keeps them distinct
// is the holder each names.
func TestPermitForVirtualKey_LimitsOfTwoConfigsForOneProvider(t *testing.T) {
	firstRateLimit, secondRateLimit := "rl-first", "rl-second"
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		{
			ID: 1, Provider: "openai", AllowedModels: schemas.WhiteList{"gpt-4o"},
			RateLimitID: &firstRateLimit,
			Budgets:     []configstoreTables.TableBudget{{ID: "budget-first"}},
		},
		{
			ID: 2, Provider: "openai", AllowedModels: schemas.WhiteList{"o3"},
			RateLimitID: &secondRateLimit,
			Budgets:     []configstoreTables.TableBudget{{ID: "budget-second"}},
		},
	}

	gs, permit := storedKeyPermit(t, vk)
	ctx := emptyCtx()

	budgets, rateLimits := gs.PermitProviderLimits(ctx, permit, schemas.OpenAI)
	require.Len(t, budgets, 2, "both configs govern openai traffic")
	assert.Equal(t, []string{"budget-first", "budget-second"}, []string{budgets[0].ID, budgets[1].ID})
	assert.Equal(t, []string{"1", "2"}, []string{budgets[0].HolderID, budgets[1].HolderID},
		"the config each came from, which is what tells two limits on one provider apart")

	require.Len(t, rateLimits, 2)
	assert.Equal(t, []string{"rl-first", "rl-second"}, []string{rateLimits[0].ID, rateLimits[1].ID})
}

// TestPermitForVirtualKey_MCPPermits checks how a key's MCP configs and the clients open by default become its MCP permits.
func TestPermitForVirtualKey_MCPPermits(t *testing.T) {
	t.Run("the key's own configs are carried through", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		vk.MCPConfigs = []configstoreTables.TableVirtualKeyMCPConfig{
			vkMCPConfig("github-id", "github", "read_file"),
			vkMCPConfig("slack-id", "slack", "*"),
		}

		permit := vkPermit(t, vk, nil)

		require.Len(t, permit.MCPPermits(), 2)
		assert.Equal(t, schemas.MCPPermit{Client: "github-id", ClientName: "github", Tools: []string{"read_file"}}, permit.MCPPermits()[0])
		assert.Equal(t, schemas.MCPPermit{Client: "slack-id", ClientName: "slack", Tools: []string{"*"}}, permit.MCPPermits()[1])
	})

	t.Run("a client is named by its current name, not the one the key's grant was read with", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		vk.MCPConfigs = []configstoreTables.TableVirtualKeyMCPConfig{vkMCPConfig("github-id", "github", "read_file")}

		permit := permitFor(t, vk, nil, map[string]string{"github-id": "github-renamed"}, nil)

		require.Len(t, permit.MCPPermits(), 1)
		assert.Equal(t, schemas.MCPPermit{Client: "github-id", ClientName: "github-renamed", Tools: []string{"read_file"}}, permit.MCPPermits()[0])
	})

	t.Run("clients open to every key grant all their tools", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		open := map[string]string{"jira-id": "jira"}

		permit := vkPermit(t, vk, open)

		require.Len(t, permit.MCPPermits(), 1)
		assert.Equal(t, schemas.MCPPermit{Client: "jira-id", ClientName: "jira", Tools: []string{"*"}}, permit.MCPPermits()[0])
	})

	t.Run("a config with no tools owns its client: dropped, and not reopened by the default", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		vk.MCPConfigs = []configstoreTables.TableVirtualKeyMCPConfig{
			vkMCPConfig("github-id", "github", "read_file"),
			// Configured with no tool: no permit, but still the key's to decide, so the default must not reopen it.
			vkMCPConfig("jira-id", "jira"),
		}
		open := map[string]string{"github-id": "github", "jira-id": "jira", "slack-id": "slack"}

		permit := vkPermit(t, vk, open)

		require.Len(t, permit.MCPPermits(), 2)
		assert.Equal(t, schemas.WhiteList{"read_file"}, permit.MCPPermits()[0].Tools, "not widened to all tools")
		assert.Equal(t, "slack-id", permit.MCPPermits()[1].Client, "only the unconfigured client is added")
		for _, mp := range permit.MCPPermits() {
			assert.NotEqual(t, "jira-id", mp.Client, "a client configured with no tools is dropped, not reopened by the default")
		}
	})

	t.Run("open clients are ordered, so the permit is stable", func(t *testing.T) {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		open := map[string]string{"c-id": "c", "a-id": "a", "b-id": "b"}

		for range 8 {
			permit := vkPermit(t, vk, open)
			require.Len(t, permit.MCPPermits(), 3)
			assert.Equal(t, []string{"a-id", "b-id", "c-id"}, []string{
				permit.MCPPermits()[0].Client,
				permit.MCPPermits()[1].Client,
				permit.MCPPermits()[2].Client,
			}, "map iteration order must not leak into the permit")
		}
	})
}

// ---------------------------------------------------------------------------
// equivalence with the existing virtual-key walkers
// ---------------------------------------------------------------------------

// mcpScenarios covers the shapes the MCP permit rules distinguish (configured or not, unrestricted
// or specific, empty, and open-to-every-key with and without a config) with the include list and
// the per-tool answers each one must produce.
func mcpScenarios() []struct {
	name            string
	vk              *configstoreTables.TableVirtualKey
	open            map[string]string
	wantIncludeList []string
	wantTool        map[string]bool
} {
	withConfigs := func(configs ...configstoreTables.TableVirtualKeyMCPConfig) *configstoreTables.TableVirtualKey {
		vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
		vk.MCPConfigs = configs
		return vk
	}

	return []struct {
		name            string
		vk              *configstoreTables.TableVirtualKey
		open            map[string]string
		wantIncludeList []string
		wantTool        map[string]bool
	}{
		{
			name:            "nothing configured, nothing open",
			vk:              withConfigs(),
			wantIncludeList: []string{},
			wantTool:        map[string]bool{"github-read_file": false, "github-*": false},
		},
		{
			name:            "specific tools",
			vk:              withConfigs(vkMCPConfig("github-id", "github", "read_file", "list_issues")),
			wantIncludeList: []string{"github-read_file", "github-list_issues"},
			wantTool: map[string]bool{
				"github-read_file": true, "github-list_issues": true,
				"github-delete_repo": false, "github-*": true, "slack-post": false,
			},
		},
		{
			name:            "unrestricted client",
			vk:              withConfigs(vkMCPConfig("github-id", "github", "*")),
			wantIncludeList: []string{"github-*"},
			wantTool:        map[string]bool{"github-anything": true, "github-*": true, "slack-post": false},
		},
		{
			name:            "client configured with no tools",
			vk:              withConfigs(vkMCPConfig("github-id", "github")),
			wantIncludeList: []string{},
			wantTool:        map[string]bool{"github-read_file": false, "github-*": false},
		},
		{
			name:            "only an open client",
			vk:              withConfigs(),
			open:            map[string]string{"jira-id": "jira"},
			wantIncludeList: []string{"jira-*"},
			wantTool:        map[string]bool{"jira-create_issue": true, "jira-*": true, "github-read_file": false},
		},
		{
			name:            "open client also configured specifically",
			vk:              withConfigs(vkMCPConfig("jira-id", "jira", "create_issue")),
			open:            map[string]string{"jira-id": "jira"},
			wantIncludeList: []string{"jira-create_issue"},
			wantTool:        map[string]bool{"jira-create_issue": true, "jira-delete_issue": false, "jira-*": true},
		},
		{
			name:            "open client configured with no tools",
			vk:              withConfigs(vkMCPConfig("jira-id", "jira")),
			open:            map[string]string{"jira-id": "jira"},
			wantIncludeList: []string{},
			wantTool:        map[string]bool{"jira-create_issue": false, "jira-*": false},
		},
		{
			name:            "several clients, mixed",
			vk:              withConfigs(vkMCPConfig("github-id", "github", "read_file"), vkMCPConfig("slack-id", "slack", "*")),
			open:            map[string]string{"jira-id": "jira", "github-id": "github"},
			wantIncludeList: []string{"github-read_file", "slack-*", "jira-*"},
			wantTool: map[string]bool{
				"github-read_file": true, "github-delete_repo": false,
				"slack-post_message": true, "jira-create_issue": true, "unknown-tool": false,
			},
		},
	}
}

// TestPermitForVirtualKey_MCPToolIncludeList checks the include-tools list a key's access produces for each MCP permit shape.
func TestPermitForVirtualKey_MCPToolIncludeList(t *testing.T) {
	// The include-tools list a key produces, across the shapes the MCP permit rules distinguish.
	// The fold is the only implementation of those rules, so these are the expectations themselves
	// rather than a comparison against a second one.
	for _, scenario := range mcpScenarios() {
		t.Run(scenario.name, func(t *testing.T) {
			got := vkAccess(t, scenario.vk, scenario.open).MCPToolIncludeList()

			assert.ElementsMatch(t, scenario.wantIncludeList, got)
		})
	}
}

// TestPermitForVirtualKey_ToolChecks checks the per-tool decisions a key's access makes for each MCP permit shape.
func TestPermitForVirtualKey_ToolChecks(t *testing.T) {
	// Per-tool decisions over the same shapes: an explicit config owns its client and is never
	// widened by an open client, an unrestricted config grants every tool, an empty one grants
	// none, and a wildcard pattern asks whether the client is granted anything at all.
	for _, scenario := range mcpScenarios() {
		t.Run(scenario.name, func(t *testing.T) {
			access := vkAccess(t, scenario.vk, scenario.open)

			for pattern, want := range scenario.wantTool {
				assert.Equal(t, want, access.IsMCPToolAllowed(pattern), "pattern %q", pattern)
			}
			assert.False(t, access.IsMCPToolAllowed(""), "an empty pattern names no tool")
		})
	}
}

// TestPermitForVirtualKey_ProviderAndModelRules checks the provider and model rules a key's own permit keeps.
func TestPermitForVirtualKey_ProviderAndModelRules(t *testing.T) {
	// The rules the key's own permit must keep: a provider with no config is not permitted, a
	// configured provider is, a model must be in the allowlist, and a blacklisted model is refused
	// however permissive the allowlist.
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		{Provider: "openai", AllowedModels: schemas.WhiteList{"gpt-4o", "o3"}, BlacklistedModels: schemas.BlackList{"o3"}},
		{Provider: "anthropic", AllowedModels: schemas.WhiteList{"*"}},
		{Provider: "bedrock", AllowedModels: schemas.WhiteList{}},
	}
	access := vkAccess(t, vk, nil)

	assert.True(t, access.IsProviderAllowed("openai"))
	assert.True(t, access.IsProviderAllowed("anthropic"))
	assert.True(t, access.IsProviderAllowed("bedrock"), "configured, even with no model allowed")
	assert.False(t, access.IsProviderAllowed("cohere"), "not configured at all")

	assert.True(t, access.IsModelAllowed("openai", "gpt-4o"))
	assert.False(t, access.IsModelAllowed("openai", "o3"), "blacklisted wins over the allowlist")
	assert.False(t, access.IsModelAllowed("openai", "gpt-4o-mini"), "not in the allowlist")
	assert.True(t, access.IsModelAllowed("anthropic", "claude-sonnet-4"), "wildcard allows any model")
	assert.False(t, access.IsModelAllowed("bedrock", "anything"), "empty allowlist permits nothing")
	assert.False(t, access.IsModelAllowed("cohere", "command-r"))

	// A key with no provider config at all permits nothing: deny by default.
	bare := buildVirtualKey("vk-2", "sk-bf-bare", "Bare Key", true)
	bareAccess := vkAccess(t, bare, nil)
	assert.False(t, bareAccess.IsProviderAllowed("openai"))
	assert.False(t, bareAccess.IsModelAllowed("openai", "gpt-4o"))
}

// TestPermitForVirtualKey_KeysForModel checks that two configs for one provider are read as one when choosing provider keys.
func TestPermitForVirtualKey_KeysForModel(t *testing.T) {
	// Two configs for one provider are read as one: a request served by that provider may use any
	// key either config allows.
	vk := buildVirtualKey("vk-1", "sk-bf-test", "Key", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, Keys: []configstoreTables.TableKey{{KeyID: "key-us-1"}}},
		{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, Keys: []configstoreTables.TableKey{{KeyID: "key-us-2"}}},
		{Provider: "anthropic", AllowedModels: schemas.WhiteList{"*"}, AllowAllKeys: true},
	}
	access := vkAccess(t, vk, nil)

	keyIDs, restricted := access.KeysForModel("openai", "gpt-4o")
	assert.True(t, restricted)
	assert.Equal(t, []string{"key-us-1", "key-us-2"}, keyIDs, "every config for the provider has a say")

	keyIDs, restricted = access.KeysForModel("anthropic", "claude-sonnet-4")
	assert.False(t, restricted, "allow-all stamps no restriction")
	assert.Nil(t, keyIDs)
}

// ---------------------------------------------------------------------------
// per-request resolution
// ---------------------------------------------------------------------------

// permitStore stands in for a store that resolves permit holders beyond virtual keys. It records
// how often it was asked, and can replace the caller's side to stand for a caller whose permits do
// not come from a key.
type permitStore struct {
	GovernanceStore
	baseOverride schemas.Permit
	// bases replaces the caller's side with several permits at once, for a caller that holds more
	// than one. It wins over baseOverride when both are set.
	bases   []schemas.Permit
	scoping schemas.Permit
	mode    grant.CompositionMode
	// above is appended to the store's bases; levelMode is returned as is.
	above     []schemas.Permit
	levelMode grant.CompositionMode
	// resolvesNothing makes the store answer with no permit at all, as a store that resolves callers
	// beyond keys does when the caller it was asked about has no access configured.
	resolvesNothing bool
	calls           int
}

func (s *permitStore) ResolvePermits(ctx *schemas.BifrostContext) ([]schemas.Permit, grant.CompositionMode, schemas.Permit, grant.CompositionMode) {
	s.calls++
	if s.resolvesNothing {
		return nil, "", nil, ""
	}
	var bases []schemas.Permit
	switch {
	case len(s.bases) > 0:
		bases = s.bases
	case s.baseOverride != nil:
		bases = []schemas.Permit{s.baseOverride}
	default:
		bases, _, _, _ = s.GovernanceStore.ResolvePermits(ctx)
	}
	return append(bases, s.above...), s.levelMode, s.scoping, s.mode
}

// newAccessTestPlugin builds a plugin over a store that serves vk, optionally wrapped so the
// store composes further permits onto every request.
func newAccessTestPlugin(t testing.TB, vk *configstoreTables.TableVirtualKey, wrap *permitStore) *GovernancePlugin {
	t.Helper()
	return newAccessTestPluginWithFixture(t, vk, wrap, &liveFixture{})
}

// newAccessTestPluginWithFixture is newAccessTestPlugin over a gateway also configured with
// fixture's providers and MCP clients.
func newAccessTestPluginWithFixture(t testing.TB, vk *configstoreTables.TableVirtualKey, wrap *permitStore, fixture *liveFixture) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, fixture)
	require.NoError(t, err)

	var store GovernanceStore = local
	if wrap != nil {
		wrap.GovernanceStore = local
		store = wrap
	}

	plugin, err := InitFromStore(context.Background(), &Config{},
		logger, store, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

func TestResolveAccess(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})

	t.Run("a store that knows only keys answers with the key's own permit", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)

		access, err := plugin.ResolveAccess(newPreRequestCtx(nil, nil))

		require.NoError(t, err)
		require.NotNil(t, access)
		assert.False(t, access.IsScoped())
		assert.Equal(t, "", access.Mode())
		require.Len(t, access.Bases(), 1)
		assert.Equal(t, vk.ID, access.Bases()[0].ID())
		assert.Equal(t, string(grant.PermitVirtualKey), access.Bases()[0].Type())
		assert.True(t, access.IsModelAllowed("openai", "gpt-4o"))
		assert.True(t, access.IsMCPToolAllowed("sentry-read_file"))
	})

	t.Run("a permit the store scopes the request with is folded in", func(t *testing.T) {
		store := &permitStore{
			scoping: permitWithProviders("other", "o1", "Other", "anthropic"),
			mode:    grant.Union,
		}
		plugin := newAccessTestPlugin(t, vk, store)

		access, err := plugin.ResolveAccess(newPreRequestCtx(nil, nil))

		require.NoError(t, err)
		require.NotNil(t, access)
		assert.Equal(t, 1, store.calls, "asked once per resolution")
		assert.True(t, access.IsScoped())
		assert.Equal(t, string(grant.Union), access.Mode())
		assert.True(t, access.IsProviderAllowed("openai"), "the key's own provider")
		assert.True(t, access.IsProviderAllowed("anthropic"), "the permit scoping the request")
	})

	t.Run("a store answering with intersecting levels caps the caller's permits", func(t *testing.T) {
		// The key allows every openai model and the team only one, so only that one is left.
		team := grant.NewPermit(grant.PermitTeamAccessProfile, "t1", "Team", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
			Provider: "openai", AllowedModels: []string{"gpt-4o-mini"}, KeyIDs: []string{"*"},
		}}), grant.WithLevel(1))
		store := &permitStore{above: []schemas.Permit{team}, levelMode: grant.Intersect}
		plugin := newAccessTestPlugin(t, vk, store)

		access, err := plugin.ResolveAccess(newPreRequestCtx(nil, nil))

		require.NoError(t, err)
		require.NotNil(t, access)
		assert.Equal(t, string(grant.Intersect), access.LevelMode())
		require.Len(t, access.Bases(), 1, "the key grants; the team's profile only caps it")
		assert.True(t, access.IsModelAllowed("openai", "gpt-4o-mini"))
		assert.False(t, access.IsModelAllowed("openai", "gpt-4o"))
		denied := access.DeniedPermitsForModel("openai", "gpt-4o")
		require.Len(t, denied, 1)
		assert.Equal(t, "t1", denied[0].ID())
	})

	t.Run("the store may answer for a caller whose permits are not a key's", func(t *testing.T) {
		// The caller's side is the store's to decide: a caller can hold a permit without holding a
		// key, and such a request must still resolve to real access.
		store := &permitStore{baseOverride: permitWithProviders("other", "u1", "Someone", "bedrock")}
		plugin := newAccessTestPlugin(t, vk, store)

		// No key on the request at all: the store still answers for the caller.
		access, err := plugin.ResolveAccess(emptyCtx())

		require.NoError(t, err)
		require.NotNil(t, access)
		require.Len(t, access.Bases(), 1)
		assert.Equal(t, "u1", access.Bases()[0].ID())
		assert.True(t, access.IsProviderAllowed("bedrock"))
	})

	t.Run("a request presenting nothing resolves to no access", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := emptyCtx()

		// Nobody granted it anything, and it is restricted by nothing. That is no access at all,
		// which every consumer reads as unrestricted, rather than an access that permits everything.
		access, err := plugin.ResolveAccess(ctx)

		require.NoError(t, err)
		assert.Nil(t, access)
		assert.Nil(t, ctx.Grant().Access(), "and nothing is recorded")
	})

	t.Run("a context carrying no grant is a wiring fault", func(t *testing.T) {
		// The transport installs a grant on every request context. One without is not a request
		// nothing governs; it is a request nothing settled, and resolution says so instead of
		// installing a grant nobody settled an identity on.
		plugin := newAccessTestPlugin(t, vk, nil)

		access, err := plugin.ResolveAccess(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))

		assert.Error(t, err)
		assert.Nil(t, access)
	})
}

// Resolving happens once per request. A second caller finds the answer already recorded on the
// grant and gets the same object back, without the store being asked again, which is what lets
// every path that might be the first to see a request call this unconditionally.
func TestResolveAccessResolvesOnce(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	store := &permitStore{}
	plugin := newAccessTestPlugin(t, vk, store)
	ctx := newPreRequestCtx(nil, nil)

	first, err := plugin.ResolveAccess(ctx)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 1, store.calls)

	second, err := plugin.ResolveAccess(ctx)

	require.NoError(t, err)
	assert.Same(t, first, second, "the recorded answer, not a freshly folded one")
	assert.Equal(t, 1, store.calls, "the store is asked once per request")
	assert.Same(t, first, ctx.Grant().Access(), "and it is what everything downstream reads")
}

// Once per request, not once per attempt. What a request may reach is a fact about the caller, and
// a request that fails over changes its provider, not its caller: the next attempt reads the same
// access and settles only its own limits again (see TestResolveLimits).
func TestResolveAccessHoldsAcrossAttempts(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	store := &permitStore{}
	plugin := newAccessTestPlugin(t, vk, store)
	ctx := newPreRequestCtx(nil, nil)

	first, err := plugin.ResolveAccess(ctx)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.False(t, first.IsProviderAllowed("anthropic"))

	// A permit widened while the first attempt was in flight, and the next attempt starting.
	store.scoping = permitWithProviders("other", "o1", "Other", "anthropic")
	store.mode = grant.Union
	resolveLimits(ctx, store, schemas.Anthropic, "claude-sonnet-4")

	second, err := plugin.ResolveAccess(ctx)

	require.NoError(t, err)
	assert.Same(t, first, second, "the access the request was admitted under is what every attempt reads")
	assert.Equal(t, 1, store.calls)
	assert.False(t, second.IsProviderAllowed("anthropic"), "configuration that changed mid-request is picked up by the next request")
}

// A request whose presented credential resolves to nothing records nothing, so it stays
// indistinguishable from one nobody has resolved yet. Asking repeatedly re-asks the store, which is
// the price of not caching a negative.
func TestResolveAccessRecordsNothingForAnUnresolvableCredential(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	store := &permitStore{}
	plugin := newAccessTestPlugin(t, vk, store)
	ctx := presentCtx("sk-bf-unknown")

	access, err := plugin.ResolveAccess(ctx)
	require.NoError(t, err)
	assert.Nil(t, access)
	assert.Nil(t, ctx.Grant().Access(), "nothing resolved is not access permitting nothing")

	access, err = plugin.ResolveAccess(ctx)
	require.NoError(t, err)
	assert.Nil(t, access)
	assert.Equal(t, 2, store.calls)
}

// Resolving the access is what completes the request's identity: the key it presented resolves to
// a row, and the team and customer above it are recorded where everything downstream reads them.
func TestResolveAccessCompletesTheIdentity(t *testing.T) {
	customer := buildCustomer("cust-1", "Acme", nil)
	team := buildTeam("team-1", "Platform", nil)
	vk := buildVKForMCPStamping([]string{"read_file"})
	ownedBy(vk, team)

	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Records:     []configstoreTables.TableEntity{*team, *customer},
		RecordLinks: []configstoreTables.TableEntityLink{teamInCustomer(team.ID, customer.ID)},
	}, nil, &liveFixture{})
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	// As the transport leaves it: the credential settled, nothing resolved.
	ctx := emptyCtx()
	ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))

	_, err = plugin.ResolveAccess(ctx)
	require.NoError(t, err)

	identity := ctx.Grant().Identity()
	require.NotNil(t, identity)
	assert.Equal(t, grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), identity.Credential(), "what was presented is kept")
	require.NotNil(t, identity.VirtualKey())
	assert.Equal(t, vk.ID, identity.VirtualKey().ID)
	assert.Equal(t, vk.Name, identity.VirtualKey().Name)
	assert.Equal(t, []schemas.EntityRef{{ID: "team-1", Name: "Platform"}}, identity.Teams())
	assert.Equal(t, []schemas.EntityRef{{ID: "cust-1", Name: "Acme"}}, identity.Customers())

	// And the keys everything that predates the identity still reads.
	assert.Equal(t, vk.ID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID))
	assert.Equal(t, "team-1", ctx.Value(schemas.BifrostContextKeyGovernanceTeamID))
	assert.Equal(t, "cust-1", ctx.Value(schemas.BifrostContextKeyGovernanceCustomerID))
}

// Resolving access publishes the key's content-logging decision for the logging plugin to read:
// true and false are each stamped as said, and a key that never said anything stamps nothing, so
// the plugin falls through to the client setting rather than seeing a false it must treat as a
// decision.
func TestResolveAccessStampsContentLoggingDecision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision *bool
	}{
		{name: "inherit stamps nothing", decision: nil},
		{name: "off is stamped as true", decision: new(true)},
		{name: "on is stamped as false", decision: new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vk := buildVKForMCPStamping(nil)
			vk.DisableContentLogging = tc.decision

			logger := NewMockLogger()
			local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, &liveFixture{})
			require.NoError(t, err)
			plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, nil, nil, local.live)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

			ctx := emptyCtx()
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))

			_, err = plugin.ResolveAccess(ctx)
			require.NoError(t, err)
			require.Equal(t, vk.ID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID), "the key resolved")

			stamped := ctx.Value(schemas.BifrostContextKeyGovernanceDisableContentLogging)
			if tc.decision == nil {
				assert.Nil(t, stamped, "inherit must leave the key absent, not stamp false")
				return
			}
			assert.Equal(t, *tc.decision, stamped)
		})
	}
}

// Resolving access to a virtual key marks the request as one whose caller may not name storage
// locations a provider key does not list (the bucket rule providers apply before signing). Only
// the settled grant sets it: an unresolvable credential and a request with no key leave it unset.
func TestResolveAccessStampsCallerStorageRestriction(t *testing.T) {
	// Mirrors schemas.BifrostContextKeyRestrictCallerStorageLocations (same string value).
	restrictKey := schemas.BifrostContextKey("bifrost-restrict-caller-storage-locations")

	t.Run("a resolved virtual key is restricted", func(t *testing.T) {
		vk := buildVKForMCPStamping(nil)
		plugin := newAccessTestPlugin(t, vk, &permitStore{})
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))

		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		require.Equal(t, vk.ID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID), "the key resolved")
		assert.Equal(t, true, ctx.Value(restrictKey), "a virtual-key caller must carry the storage restriction")
	})
	// Core runs the pre-request hooks, where access is first resolved, with reserved writes
	// blocked, so the mark must land through that block.
	t.Run("a resolved virtual key is restricted while reserved writes are blocked", func(t *testing.T) {
		vk := buildVKForMCPStamping(nil)
		plugin := newAccessTestPlugin(t, vk, &permitStore{})
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))
		ctx.BlockRestrictedWrites()
		defer ctx.UnblockRestrictedWrites()

		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		assert.Equal(t, true, ctx.Value(restrictKey), "the storage restriction was dropped by the reserved-write block")
	})
	t.Run("an unresolvable credential is not marked", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, buildVKForMCPStamping(nil), &permitStore{})
		ctx := presentCtx("sk-bf-unknown")
		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		assert.Nil(t, ctx.Value(restrictKey))
	})
	t.Run("a request with no key is not marked", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, buildVKForMCPStamping(nil), &permitStore{})
		ctx := emptyCtx()
		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		assert.Nil(t, ctx.Value(restrictKey))
	})
}

// A key that turns content off also marks the request's root span, which is how connectors that
// never see the request context (they are handed the finished trace) learn to strip content. The
// mark is one-directional: a key that keeps content on, or inherits, leaves the span alone so it
// can never loosen a connector's own disable_content_logging.
func TestResolveAccessMarksTraceWhenContentLoggingOff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision *bool
		marked   bool
	}{
		{name: "off marks the root span", decision: new(true), marked: true},
		{name: "on leaves the root span alone", decision: new(false), marked: false},
		{name: "inherit leaves the root span alone", decision: nil, marked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vk := buildVKForMCPStamping(nil)
			vk.DisableContentLogging = tc.decision

			logger := NewMockLogger()
			local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, &liveFixture{})
			require.NoError(t, err)
			plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, nil, nil, local.live)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

			// A real tracer with a root span already open, as the HTTP tracing middleware leaves it
			// before any handler runs.
			traceStore := tracing.NewTraceStore(time.Minute, nil)
			t.Cleanup(traceStore.Stop)
			tracer := tracing.NewTracer(traceStore, nil, nil)
			t.Cleanup(tracer.Stop)
			traceID := tracer.CreateTrace("")
			ctx := emptyCtx()
			ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
			ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
			_, handle := tracer.StartSpanID(ctx, "request", schemas.SpanKindHTTPRequest)
			require.NotNil(t, handle, "root span must open for the trace")
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))

			_, err = plugin.ResolveAccess(ctx)
			require.NoError(t, err)
			require.Equal(t, vk.ID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID), "the key resolved")

			trace := traceStore.GetTrace(traceID)
			require.NotNil(t, trace)
			require.NotNil(t, trace.RootSpan)
			assert.Equal(t, tc.marked, schemas.ContentLoggingDisabledForTrace(trace))
			if !tc.marked {
				_, present := trace.RootSpan.Attributes[schemas.AttrBifrostContentLoggingDisabled]
				assert.False(t, present, "the mark is never written as false")
			}
		})
	}
}

// A key under a team carries the team's content-logging decision too. The team is read from its own
// record, so an edit to the team reaches the very next request once the team is refreshed; and the
// team outranks the key in both directions.
func TestResolveAccessStampsTeamContentLogging(t *testing.T) {
	type setup struct {
		team *bool
		vk   *bool
	}
	newPlugin := func(t *testing.T, s setup) (*GovernancePlugin, *liveHarness, configstoreTables.TableEntity) {
		t.Helper()
		team := configstoreTables.TableEntity{EntityType: schemas.EntityTypeTeam, ID: "team-dcl", Name: "team-dcl", DisableContentLogging: s.team}
		vk := buildVKForMCPStamping(nil)
		ownedBy(vk, &team)
		vk.DisableContentLogging = s.vk
		logger := NewMockLogger()
		h := newLiveHarness(t, &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			Records:     []configstoreTables.TableEntity{team},
		}, &liveFixture{})
		local := h.mustGovernanceStore(logger, nil)
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, nil, nil, local.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		return plugin, h, team
	}
	resolve := func(t *testing.T, plugin *GovernancePlugin) *schemas.BifrostContext {
		t.Helper()
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))
		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		require.Equal(t, "team-dcl", ctx.Value(schemas.BifrostContextKeyGovernanceTeamID), "precondition: the key resolved under its team")
		return ctx
	}

	t.Run("team off outranks a key that turns content on", func(t *testing.T) {
		plugin, _, _ := newPlugin(t, setup{team: new(true), vk: new(false)})
		ctx := resolve(t, plugin)
		assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeyTeamDisableContentLogging))
		disabled, decided := schemas.ResolveAdminContentLogging(ctx)
		assert.True(t, decided)
		assert.True(t, disabled)
	})

	t.Run("team on outranks a key that turns content off", func(t *testing.T) {
		plugin, _, _ := newPlugin(t, setup{team: new(false), vk: new(true)})
		ctx := resolve(t, plugin)
		disabled, decided := schemas.ResolveAdminContentLogging(ctx)
		assert.True(t, decided)
		assert.False(t, disabled)
	})

	t.Run("an inheriting team leaves the key to decide", func(t *testing.T) {
		plugin, _, _ := newPlugin(t, setup{team: nil, vk: new(true)})
		ctx := resolve(t, plugin)
		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyTeamDisableContentLogging), "inherit must leave the team layer absent")
		disabled, decided := schemas.ResolveAdminContentLogging(ctx)
		assert.True(t, decided)
		assert.True(t, disabled)
	})

	t.Run("a team edit reaches the next request", func(t *testing.T) {
		plugin, h, team := newPlugin(t, setup{team: nil})
		ctx := resolve(t, plugin)
		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyTeamDisableContentLogging))

		team.DisableContentLogging = new(true)
		h.putEntity(&team)
		ctx = resolve(t, plugin)
		assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeyTeamDisableContentLogging), "the edited team must be read from its refreshed record")
	})
}

// Resolving access is where every store stamps the caller's content-logging layers, so it marks them
// resolved once the store has answered, whatever it answered: a key that inherits, and a request that
// presented nothing at all, are resolved too. The logging plugin reads the mark to stop holding
// content back for a decision that is no longer coming.
func TestResolveAccessMarksCallerContentLoggingResolved(t *testing.T) {
	vk := buildVKForMCPStamping(nil)
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	t.Run("a resolved key", func(t *testing.T) {
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))
		require.False(t, schemas.CallerContentLoggingResolved(ctx), "precondition: nothing resolved yet")
		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		assert.True(t, schemas.CallerContentLoggingResolved(ctx))
	})

	t.Run("a request that presented nothing", func(t *testing.T) {
		ctx := emptyCtx()
		access, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		require.Nil(t, access, "precondition: nothing granted this request anything")
		assert.True(t, schemas.CallerContentLoggingResolved(ctx))
	})
}

// The key a request presented is read off the identity the transport settled, and only falls back
// to the context key for a context nothing settled an identity on.
func TestPresentedVirtualKey(t *testing.T) {
	t.Run("an identity that presented nothing presented no key", func(t *testing.T) {
		// Whatever the context carries under the key's own name, the transport settled that nothing
		// was presented, and that is what the request goes by.
		ctx := emptyCtx()
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-stamped")
		assert.Equal(t, "", PresentedVirtualKey(ctx))
	})

	t.Run("an identity that presented a key answers with it", func(t *testing.T) {
		ctx := emptyCtx()
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-stale")
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-settled"), nil, nil, nil, nil, nil, nil))
		assert.Equal(t, "sk-bf-settled", PresentedVirtualKey(ctx), "what the transport settled, not what else the context carries")
	})

	t.Run("a context with no grant answers with the key it carries", func(t *testing.T) {
		// MCP connects and the internal health-check and admin-verification probes build contexts
		// without a grant: nothing was settled, so the key under its own name is what was presented.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-ungranted")
		assert.Equal(t, "sk-bf-ungranted", PresentedVirtualKey(ctx))
	})

	t.Run("an identity that presented something else presented no key", func(t *testing.T) {
		ctx := emptyCtx()
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-stale")
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialSessionToken, "u1"), &schemas.UserRef{ID: "u1"}, nil, nil, nil, nil, nil))
		assert.Equal(t, "", PresentedVirtualKey(ctx))
	})
}

func TestPreRequestHookRecordsAccess(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	store := &permitStore{
		scoping: permitWithProviders("other", "o1", "Other", "anthropic"),
		mode:    grant.Union,
	}
	plugin := newAccessTestPlugin(t, vk, store)
	ctx := newPreRequestCtx(nil, nil)

	require.NoError(t, plugin.PreRequestHook(ctx, newChatRequest()))

	access := ctx.Grant().Access()
	require.NotNil(t, access, "the hook resolves access for every request carrying a key")
	require.Len(t, access.Bases(), 1)
	assert.Equal(t, vk.ID, access.Bases()[0].ID())
	assert.True(t, access.IsModelAllowed("openai", "gpt-4o"))
	assert.True(t, access.IsProviderAllowed("anthropic"), "the store's contribution reached the hook")
}

func TestPreRequestHookWithoutACredentialRecordsNothing(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	plugin := newAccessTestPlugin(t, vk, nil)
	ctx := emptyCtx()

	require.NoError(t, plugin.PreRequestHook(ctx, newChatRequest()))

	// Nothing granted it anything, so nothing restricts it: no access is recorded, and every
	// consumer reads that absence as unrestricted.
	assert.Nil(t, ctx.Grant().Access())

	// And nothing narrowed its tools to the empty set on the way through.
	assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
}

func TestPreRequestHookWithoutAGrantReportsTheFault(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	plugin := newAccessTestPlugin(t, vk, nil)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	err := plugin.PreRequestHook(ctx, newChatRequest())

	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// hot-path cost
// ---------------------------------------------------------------------------

// benchVK is a key of a realistic size: several providers, several MCP clients.
func benchVK() *configstoreTables.TableVirtualKey {
	vk := buildVirtualKey("vk-bench", "sk-bf-bench", "bench-key", true)
	for _, provider := range []string{"openai", "anthropic", "bedrock", "vertex", "groq"} {
		vk.ProviderConfigs = append(vk.ProviderConfigs, configstoreTables.TableVirtualKeyProviderConfig{
			Provider:      provider,
			AllowedModels: schemas.WhiteList{"gpt-4o", "claude-sonnet-4", "o3"},
			AllowAllKeys:  true,
			Weight:        schemas.Ptr(1.0),
		})
	}
	for _, client := range []string{"github", "slack", "jira"} {
		vk.MCPConfigs = append(vk.MCPConfigs, vkMCPConfig(client+"-id", client, "read", "write"))
	}
	return vk
}

// benchStore builds a store holding vk with two MCP clients open to every key, for the benchmarks.
func benchStore(b *testing.B, vk *configstoreTables.TableVirtualKey) *LocalGovernanceStore {
	b.Helper()
	store, err := newTestGovernanceStore(b, NewMockLogger(), &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{allowedByDefaultClients: map[string]string{"sentry-id": "sentry", "pager-id": "pager"}})
	if err != nil {
		b.Fatal(err)
	}
	return store
}

// benchPlugin builds a plugin over store for the benchmarks, cleaned up when the benchmark ends.
func benchPlugin(b *testing.B, store *LocalGovernanceStore) *GovernancePlugin {
	b.Helper()
	plugin, err := InitFromStore(context.Background(), &Config{},
		NewMockLogger(), store, nil, nil, nil, store.live)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := plugin.Cleanup(); err != nil {
			b.Fatal(err)
		}
	})
	return plugin
}

// benchCtx carries only the key on a grant nothing has resolved into: what resolution costs is
// exactly what these benchmarks measure, so the access must not already be on the context.
func benchCtx(_ *configstoreTables.TableVirtualKey) *schemas.BifrostContext {
	ctx := presentCtx("sk-bf-bench")
	return ctx
}

// BenchmarkResolveAccess is what a request pays once, up front, to resolve access.
func BenchmarkResolveAccess(b *testing.B) {
	vk := benchVK()
	plugin := benchPlugin(b, benchStore(b, vk))

	b.ReportAllocs()
	for b.Loop() {
		if access, err := plugin.ResolveAccess(benchCtx(vk)); err != nil || access == nil {
			b.Fatal("no access resolved")
		}
	}
}

// BenchmarkAccessChecks is the same questions answered off already-resolved access, which is what
// every call site pays per attempt once they read it instead of the key.
func BenchmarkAccessChecks(b *testing.B) {
	vk := benchVK()
	plugin := benchPlugin(b, benchStore(b, vk))
	access, err := plugin.ResolveAccess(benchCtx(vk))
	if err != nil || access == nil {
		b.Fatal("no access resolved")
	}

	b.ReportAllocs()
	for b.Loop() {
		_ = access.IsProviderAllowed("groq")
		_ = access.IsModelAllowed("groq", "o3")
		_ = access.MCPToolIncludeList()
		_ = access.IsMCPToolAllowed("github-read")
	}
}

// filterModelsForAccess is what a virtual-key caller sees in a models listing. It answers from
// the same access the request path enforces, so the listing cannot advertise a model the very
// next request would refuse.
func TestFilterModelsForAccess(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", []configstoreTables.TableVirtualKeyProviderConfig{
		{Provider: "openai", AllowedModels: schemas.WhiteList{"gpt-4o"}},
		{Provider: "anthropic", AllowedModels: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"claude-3-haiku"}},
	})
	plugin := newAccessTestPlugin(t, vk, nil)

	models := []schemas.Model{
		{ID: "openai/gpt-4o"},
		{ID: "openai/gpt-4o-mini"},
		{ID: "anthropic/claude-3-5-sonnet"},
		{ID: "anthropic/claude-3-haiku"},
		{ID: "bedrock/nova-pro"},
	}

	t.Run("keeps only what the request may use", func(t *testing.T) {
		ctx := presentCtx("sk-bf-test")

		access, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		filtered := plugin.filterModelsForAccess(access, models)

		ids := make([]string, 0, len(filtered))
		for _, model := range filtered {
			ids = append(ids, model.ID)
		}
		// gpt-4o-mini is outside the allowlist, claude-3-haiku is blacklisted, and bedrock is
		// not granted at all.
		assert.Equal(t, []string{"openai/gpt-4o", "anthropic/claude-3-5-sonnet"}, ids)
	})

	t.Run("a credential that resolves to nothing lists nothing", func(t *testing.T) {
		// Presenting a key that grants nothing is not the same as presenting none: the key was the
		// authority for the listing and it turned out to grant nothing, so nothing is listed.
		ctx := presentCtx("sk-bf-unknown")

		access, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		filtered := plugin.filterModelsForAccess(access, models)

		assert.NotNil(t, filtered)
		assert.Empty(t, filtered)
	})

	t.Run("presenting nothing lists nothing either", func(t *testing.T) {
		// A request nobody granted anything carries no access, and the listing is only narrowed for
		// a request that presented something; the caller gates on that before asking (see
		// PostLLMHook), so this is never reached for such a request. Reached anyway, it has no
		// access to list against.
		ctx := emptyCtx()

		access, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		filtered := plugin.filterModelsForAccess(access, models)

		assert.Empty(t, filtered)
	})
}

// Evaluation is the funnel every caller passes through, so the permits a request holds without a
// key are enforced there too, not only where a key is presented.
func TestEvaluateEnforcesPermitsHeldWithoutAKey(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	held := permitWithProviders("other", "h1", "Holder", "openai")

	t.Run("a provider the request does not hold is refused", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, &permitStore{baseOverride: held})
		ctx := emptyCtx()

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-3-5-sonnet",
		})

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionProviderBlocked, result.Decision)
		assert.Contains(t, result.Reason, "Holder", "the denial names the permit in the way")
	})

	t.Run("a provider it does hold is allowed", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, &permitStore{baseOverride: held})
		ctx := emptyCtx()

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
		})

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	// Unchanged for a deployment whose store answers only for keys: a request with no key resolves
	// no permits, so nothing gates it.
	t.Run("a request holding nothing is unaffected", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := emptyCtx()

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-3-5-sonnet",
		})

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	// A caller holding two permits is read as holding both: what either permits is allowed, and a
	// refusal names both when neither permits.
	t.Run("several permits are read as one", func(t *testing.T) {
		second := permitWithProviders("other", "h2", "Second", "bedrock")
		plugin := newAccessTestPlugin(t, vk, &permitStore{bases: []schemas.Permit{held, second}})

		result, bifrostErr := plugin.Evaluate(emptyCtx(), &EvaluationRequest{Provider: schemas.Bedrock, Model: "nova"})
		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision, "the second permit allows it")

		result, bifrostErr = plugin.Evaluate(emptyCtx(), &EvaluationRequest{Provider: schemas.Anthropic, Model: "claude"})
		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionProviderBlocked, result.Decision)
		assert.Contains(t, result.Reason, "'Holder', 'Second'", "both refused, both are named")
	})
}

// A credential the request presented that resolves to no permit is a failed authentication, not
// an anonymous request. The two are indistinguishable from the access alone (there is none either
// way), so the funnel separates them by asking whether anything was presented at all.
func TestEvaluateRefusesAPresentedCredentialThatGrantsNothing(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	plugin := newAccessTestPlugin(t, vk, nil)

	t.Run("a credential that resolves to nothing is refused", func(t *testing.T) {
		ctx := presentCtx("sk-bf-revoked")

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})

		require.NotNil(t, bifrostErr, "a revoked credential must not read as an anonymous request")
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 401, *bifrostErr.StatusCode, "authentication failed rather than permission denied")
	})

	t.Run("a credential the transport settled is read the same way", func(t *testing.T) {
		// What was presented is the identity's to say once the transport has settled one.
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-revoked"), nil, nil, nil, nil, nil, nil))

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
	})

	t.Run("an authenticated identity whose access is missing is refused too", func(t *testing.T) {
		// A caller can be granted access by something other than a key, and a store that resolves
		// such callers answers with nothing when the one it was asked about has none. That must
		// refuse: reading only the key would let the caller through as though they had presented
		// nothing, which is unrestricted, the moment whatever configures their access stopped
		// answering for them.
		identityPlugin := newAccessTestPlugin(t, vk, &permitStore{resolvesNothing: true})
		ctx := presentUserCtx("user-with-no-access")

		result, bifrostErr := identityPlugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})

		require.NotNil(t, bifrostErr, "an identity that resolves to nothing must not read as an anonymous request")
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
	})

	t.Run("presenting nothing is not a failed authentication", func(t *testing.T) {
		// Whether an anonymous request is allowed at all is the deployment's mandatory-auth
		// decision, made before this; it is not an access refusal.
		ctx := emptyCtx()

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	t.Run("a request with no grant cannot be evaluated", func(t *testing.T) {
		// Not refused as a caller, reported as a wiring fault: nothing settled who the request is.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessUnresolved, result.Decision)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 500, *bifrostErr.StatusCode)
	})
}

// Mandatory authentication asks what the request carried, and a deployment may authenticate a
// caller without issuing them a key. Refusing such a caller for holding no key would reject
// exactly the requests the setting exists to admit: its own message offers a user token as an
// alternative.
func TestMandatoryAuthAcceptsAnAuthenticatedIdentity(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, err)

	saveClientSettings(t, local.live, configstore.ClientConfig{EnforceAuthOnInference: true})
	plugin, err := InitFromStore(context.Background(), &Config{},
		logger, local, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	evaluate := func(t *testing.T, stamp func(ctx *schemas.BifrostContext)) *schemas.BifrostError {
		t.Helper()
		ctx := emptyCtx()
		stamp(ctx)
		_, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})
		return bifrostErr
	}

	t.Run("presenting nothing is refused", func(t *testing.T) {
		bifrostErr := evaluate(t, func(*schemas.BifrostContext) {})

		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 401, *bifrostErr.StatusCode)
	})

	t.Run("an identity that presented nothing is refused too", func(t *testing.T) {
		// The transport settles an identity on every request, including one that presented nothing.
		bifrostErr := evaluate(t, func(ctx *schemas.BifrostContext) {
			ctx.Grant().SetIdentity(grant.NewIdentity(schemas.Credential{}, nil, nil, nil, nil, nil, nil))
		})

		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 401, *bifrostErr.StatusCode)
	})

	t.Run("an authenticated identity satisfies it", func(t *testing.T) {
		// The contrast with the cases above is the whole assertion: the same request, refused for
		// presenting nothing and not refused for that once it presents an identity, is Step 1 reading
		// what was presented rather than what it resolved to. What such a caller may then do is the
		// store's answer, not this step's: this store resolves permits from keys alone, so an identity
		// it has no access for is refused as access not found, not as unauthenticated.
		bifrostErr := evaluate(t, func(ctx *schemas.BifrostContext) {
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialSessionToken, "user-1"), &schemas.UserRef{ID: "user-1"}, nil, nil, nil, nil, nil))
		})

		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.Type)
		assert.Equal(t, string(DecisionAccessNotFound), *bifrostErr.Type, "past mandatory auth, refused by the store instead")
	})
}

// A signed-in user nothing grants access to is refused as access not found - unless the caller asked
// for such a user to be admitted, which Warp does: reaching its chat route already proves the user's
// role allows it, and on a deployment without access profiles no user ever holds a permit. Admitted
// means served as a key-less request is, ungoverned; it never widens what a presented key resolves
// to, and it admits nobody who is not a user.
func TestEvaluateAdmitsAnUngrantedUserOnlyWhenAsked(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{},
		logger, local, nil, nil, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	user := &schemas.UserRef{ID: "user-1"}
	session := grant.NewCredential(grant.CredentialSessionToken, "user-1")
	evaluate := func(t *testing.T, admit bool, identity schemas.Identity) (*EvaluationResult, *schemas.BifrostError) {
		t.Helper()
		ctx := emptyCtx()
		ctx.Grant().SetIdentity(identity)
		if admit {
			ctx.SetValue(schemas.BifrostContextKeyAdmitUngrantedUser, true)
		}
		return plugin.Evaluate(ctx, &EvaluationRequest{
			RequestType: schemas.ChatCompletionRequest,
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
		})
	}

	t.Run("a user with no access is refused by default", func(t *testing.T) {
		result, bifrostErr := evaluate(t, false, grant.NewIdentity(session, user, nil, nil, nil, nil, nil))

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
	})

	t.Run("the same user is admitted when the caller asks", func(t *testing.T) {
		result, bifrostErr := evaluate(t, true, grant.NewIdentity(session, user, nil, nil, nil, nil, nil))

		require.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	t.Run("a presented key that resolves to nothing is still refused", func(t *testing.T) {
		// The key is what the request goes by, whoever the session names: a dead key is a dead key.
		result, bifrostErr := evaluate(t, true, grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-nobody"), user, nil, nil, nil, nil, nil))

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
	})

	t.Run("a credential naming no user is not a user", func(t *testing.T) {
		result, bifrostErr := evaluate(t, true, grant.NewIdentity(session, nil, nil, nil, nil, nil, nil))

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessNotFound, result.Decision)
	})
}

// Whether a credential may be used at all is settled when its permit is built, so the funnel reads
// it off the permit rather than resolving the credential again. Inactive and expired are reported
// distinctly, and inactive wins when a key is both: a key switched off is not a key that ran out.
func TestEvaluateRefusesAPermitThatMayNotBeUsed(t *testing.T) {
	newPlugin := func(t *testing.T, mutate func(vk *configstoreTables.TableVirtualKey)) (*GovernancePlugin, *schemas.BifrostContext) {
		vk := buildVKForMCPStamping([]string{"read_file"})
		mutate(vk)
		return newAccessTestPlugin(t, vk, nil), newPreRequestCtx(nil, nil)
	}
	request := &EvaluationRequest{
		RequestType: schemas.ChatCompletionRequest,
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
	}

	t.Run("an expired permit", func(t *testing.T) {
		past := time.Now().UTC().Add(-time.Second)
		plugin, ctx := newPlugin(t, func(vk *configstoreTables.TableVirtualKey) { vk.ExpiresAt = &past })

		result, bifrostErr := plugin.Evaluate(ctx, request)

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessBlocked, result.Decision)
		assert.Contains(t, result.Reason, "expired")
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 403, *bifrostErr.StatusCode)
	})

	t.Run("an inactive permit, even with a future expiry", func(t *testing.T) {
		future := time.Now().UTC().Add(time.Hour)
		plugin, ctx := newPlugin(t, func(vk *configstoreTables.TableVirtualKey) {
			inactive := false
			vk.IsActive = &inactive
			vk.ExpiresAt = &future
		})

		result, bifrostErr := plugin.Evaluate(ctx, request)

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessBlocked, result.Decision)
		assert.Contains(t, result.Reason, "inactive", "switched off is not the same as run out")
	})

	// The refusal names what kind of thing was refused, so a deployment granting access through
	// something other than a key does not report it as one.
	t.Run("the refusal names the permit's kind", func(t *testing.T) {
		past := time.Now().UTC().Add(-time.Second)
		plugin, ctx := newPlugin(t, func(vk *configstoreTables.TableVirtualKey) { vk.ExpiresAt = &past })

		result, _ := plugin.Evaluate(ctx, request)

		assert.Contains(t, result.Reason, "virtual key")
	})
}

// A holder's own model configs are stored under a scope name, and a permit names its holder by
// type. For virtual keys the two spell it differently, so the lookup has to translate rather than
// cast: a near-miss finds nothing and reads as "this key configured no model limits", which is
// indistinguishable from the truth until a budget that should have refused a request quietly never
// does.
//
// The test builds the permit the way production does, because a test that constructs a
// scope-shaped type of its own would agree with a broken lookup.
func TestPermitFindsItsOwnScopedModelConfigs(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-scoped", "Scoped VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}
	budget := buildBudget("b-vk-model", 100.0, "1h")
	modelConfig := buildVKScopedModelConfig("mc-vk", "gpt-4o", nil, vk.ID, budget, nil)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		ModelConfigs: []configstoreTables.TableModelConfig{*modelConfig},
		Budgets:      []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	ctx := resolverCtx(store, "sk-bf-scoped")
	bases, _, _, _ := store.ResolvePermits(ctx)
	require.Len(t, bases, 1)
	require.Equal(t, string(grant.PermitVirtualKey), bases[0].Type(), "the type production stamps, not a scope name")

	budgets, _ := store.PermitModelLimits(ctx, bases[0], schemas.OpenAI, "gpt-4o")

	assert.Contains(t, limitIDsOf(budgets), "b-vk-model",
		"a key's own model budget must be found through the permit production builds for it")
	for _, budget := range budgets {
		if budget.ID == "b-vk-model" {
			assert.Equal(t, string(grant.LimitHolderVirtualKeyModelConfig), budget.HolderKind, "attributed to the key's own model config")
		}
	}
}

// TestEvaluateJudgesEveryPermit covers the state check on the permit scoping a request, not just
// on the ones its caller holds.
//
// A scoping permit that has been deactivated or has expired grants nothing, exactly as a base permit
// in that state does. Nothing in the fold reads either flag (it answers what a permit enumerates,
// not whether the permit may still be used), so if this step asks only about the bases, a dead
// scoping permit goes on permitting everything it names, with nothing anywhere to catch it.
func TestEvaluateJudgesEveryPermit(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	base := permitWithProviders("other", "h1", "Holder", "openai")
	request := &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}

	scopingIn := func(isActive, isExpired bool) *permitStore {
		providers := permitWithProviders("scope", "s1", "Scope", "openai").ProviderPermits()
		scoping := grant.NewPermit("scope", "s1", "Scope", isActive, isExpired, grant.WithProviderPermits(providers))
		return &permitStore{baseOverride: base, scoping: scoping, mode: grant.Intersect}
	}

	for name, tc := range map[string]struct {
		isActive  bool
		isExpired bool
		want      string
	}{
		"deactivated": {isActive: false, isExpired: false, want: "scope is inactive"},
		"expired":     {isActive: true, isExpired: true, want: "scope has expired"},
	} {
		t.Run(name, func(t *testing.T) {
			plugin := newAccessTestPlugin(t, vk, scopingIn(tc.isActive, tc.isExpired))

			result, bifrostErr := plugin.Evaluate(emptyCtx(), request)

			require.NotNil(t, bifrostErr, "a scoping permit that can no longer be used still scoped the request")
			assert.Equal(t, DecisionAccessBlocked, result.Decision)
			assert.Equal(t, tc.want, result.Reason)
		})
	}

	t.Run("a scoping permit in good standing is left alone", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, scopingIn(true, false))

		result, bifrostErr := plugin.Evaluate(emptyCtx(), request)

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})
}

// TestEvaluateRefusesARequestNothingScoped is the mirror of the credential rule beside it: a
// request that named a project and ended up scoped by nothing is refused, not served.
//
// Dropping the project instead would serve the request against the caller's own access, which is
// more than they asked for and not what they asked for. The refusal does not say whether the project
// was missing or merely not theirs, for the same reason the credential one does not distinguish
// "does not exist" from "has been revoked".
func TestEvaluateRefusesARequestNothingScoped(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	base := permitWithProviders("other", "h1", "Holder", "openai")

	// A request names a project by header, and whatever resolves it stamps the resolved id once the
	// project has admitted the caller. Those two facts, and the gap between them, are the whole
	// mechanism, so the test supplies them the way a request does.
	newCtx := func(headers map[string]string, resolvedProjectID string) *schemas.BifrostContext {
		ctx := emptyCtx()
		if headers != nil {
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, headers)
		}
		if resolvedProjectID != "" {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceProjectID, resolvedProjectID)
		}
		return ctx
	}
	named := map[string]string{schemas.HeaderGovernanceProjectName: "Atlas"}
	chat := &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}

	t.Run("named a project and nothing scoped it", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, &permitStore{baseOverride: base})

		result, bifrostErr := plugin.Evaluate(newCtx(named, ""), chat)

		require.NotNil(t, bifrostErr, "a request whose project went missing was served against the caller's own access")
		assert.Equal(t, DecisionAccessBlocked, result.Decision)
		assert.Equal(t, `project "Atlas" not found. It does not exist or does not admit this request.`, result.Reason)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 403, *bifrostErr.StatusCode, "the caller authenticated fine; what they asked for is refused")
	})

	t.Run("named a project and it scoped the request", func(t *testing.T) {
		scoping := permitWithProviders(grant.PermitProject, "s1", "Atlas", "openai")
		plugin := newAccessTestPlugin(t, vk, &permitStore{
			baseOverride: base, scoping: scoping, mode: grant.Intersect,
		})

		result, bifrostErr := plugin.Evaluate(newCtx(named, "s1"), chat)

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	t.Run("named no project", func(t *testing.T) {
		// Every ordinary request carries no scoping permit, so the rule must key off having named one
		// rather than off the empty slot, or it refuses everything.
		plugin := newAccessTestPlugin(t, vk, &permitStore{baseOverride: base})

		result, bifrostErr := plugin.Evaluate(newCtx(nil, ""), chat)

		assert.Nil(t, bifrostErr)
		assert.Equal(t, DecisionAllow, result.Decision)
	})

	t.Run("named a project with an empty header", func(t *testing.T) {
		// It named no project, so none can be resolved from it. Treating that as not having asked
		// would serve the request against the caller's own access.
		plugin := newAccessTestPlugin(t, vk, &permitStore{baseOverride: base})

		result, bifrostErr := plugin.Evaluate(newCtx(map[string]string{schemas.HeaderGovernanceProjectID: ""}, ""), chat)

		require.NotNil(t, bifrostErr)
		assert.Equal(t, DecisionAccessBlocked, result.Decision)
	})
}

// A project fills the scoping slot, and limits are gathered for every permit a request carries, so a
// project's own per-model limits come off its permit the way any other holder's do. The scope name
// and the holder kind are the project's, so its per-model spend is looked up where it is stored and
// attributed to the project rather than to somebody else.
//
// The permit is only ever built once a project has been resolved and admitted, so a request that
// named one it may not use is refused before this ever runs.
func TestModelConfigScopesIncludeTheProjectScopingARequest(t *testing.T) {
	scopeNamed := func(scopes []limitScope, name string) (limitScope, bool) {
		for _, scope := range scopes {
			if scope.name == name {
				return scope, true
			}
		}
		return limitScope{}, false
	}

	t.Run("the project's permit", func(t *testing.T) {
		project := permitWithProviders(grant.PermitProject, "proj-1", "Atlas", "openai")

		scope, found := scopeNamed(modelConfigScopesFor(project), configstoreTables.ModelConfigScopeProject)

		require.True(t, found, "a request running inside a project answers to none of its per-model limits")
		assert.Equal(t, "proj-1", scope.id)
		assert.Equal(t, grant.LimitHolderProjectModelConfig, scope.kind,
			"a project's per-model spend would be attributed to somebody else")
	})

	t.Run("a permit that is not a project's", func(t *testing.T) {
		key := permitWithProviders(grant.PermitVirtualKey, "vk-1", "Key", "openai")

		_, found := scopeNamed(modelConfigScopesFor(key), configstoreTables.ModelConfigScopeProject)

		assert.False(t, found, "a request outside every project was held to a project's per-model limits")
	})
}

// settlingErrorStore wraps a real store so GatherLimits fails the way a store composing several
// possible payers can: the payers could not be settled at all, not a limit being exhausted.
type settlingErrorStore struct {
	GovernanceStore
	err error
}

func (s *settlingErrorStore) GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) ([]schemas.Limit, []schemas.Limit, error) {
	return nil, nil, s.err
}

// newSettlingErrorTestPlugin builds a plugin whose store fails to settle limits with err.
func newSettlingErrorTestPlugin(t *testing.T, err error) *GovernancePlugin {
	t.Helper()
	vk := buildVKForMCPStamping(nil)
	logger := NewMockLogger()
	local, localErr := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, localErr)

	plugin, initErr := InitFromStore(context.Background(), &Config{},
		logger, &settlingErrorStore{GovernanceStore: local, err: err}, nil, nil, nil, local.live)
	require.NoError(t, initErr)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

// TestEvaluateSkipsASettlingErrorWhenSpendingChecksAreSkipped covers the store.GatherLimits error
// path for a request that asked not to be checked against anything it answers to (e.g. a read-only
// list-models call). LocalGovernanceStore never returns one, but the interface allows a store
// composing several possible payers to fail this way, and such a request spends nothing, so an
// unsettled payer list is not something it depends on either.
func TestEvaluateSkipsASettlingErrorWhenSpendingChecksAreSkipped(t *testing.T) {
	request := &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}

	t.Run("a settling error still blocks a request that did not skip spending checks", func(t *testing.T) {
		plugin := newSettlingErrorTestPlugin(t, errors.New("payers unavailable"))

		result, bifrostErr := plugin.Evaluate(emptyCtx(), request)

		require.NotNil(t, bifrostErr, "a request whose payers could not be settled was served anyway")
		assert.Equal(t, DecisionAccessBlocked, result.Decision)
	})

	t.Run("a request that skipped spending checks is not blocked by it", func(t *testing.T) {
		plugin := newSettlingErrorTestPlugin(t, errors.New("payers unavailable"))
		ctx := emptyCtx()
		ctx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)

		result, bifrostErr := plugin.Evaluate(ctx, request)

		assert.Nil(t, bifrostErr, "a read-only request was blocked by a settling failure it does not depend on")
		assert.Equal(t, DecisionAllow, result.Decision)
	})
}

// TestDenialReasonNamesEachPermitByItsOwnKind checks a refusal by permits of several kinds.
func TestDenialReasonNamesEachPermitByItsOwnKind(t *testing.T) {
	permit := func(kind grant.PermitType, name string) schemas.Permit {
		return grant.NewPermit(kind, name, name, true, false)
	}
	key := permit(grant.PermitVirtualKey, "k")
	teamA := permit(grant.EntityVirtualMCPPermit("team"), "A")
	teamB := permit(grant.EntityVirtualMCPPermit("team"), "B")
	assert.Equal(t, "no for virtual key 'k'", denialReason("no", []schemas.Permit{key}))
	assert.Equal(t, "no for virtual key 'k' and teams 'A', 'B'", denialReason("no", []schemas.Permit{key, teamA, teamB}))
	assert.Equal(t, "no", denialReason("no", nil))
}

// A decision counts in the layer of its record's type: business units on their own, every other type
// that holds people together, and types that hold records nowhere.
func TestStampContentLoggingFollowsTheTypeOfTheRecord(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, &liveFixture{})
	for slug, attachment := range map[string]string{"squad": configstoreTables.EntityAttachmentUsers, "division": configstoreTables.EntityAttachmentEntities} {
		entityType := &configstoreTables.TableEntityType{Slug: slug, Name: slug, Attachment: attachment}
		if attachment == configstoreTables.EntityAttachmentEntities {
			entityType.ParsedMemberTypes = []string{schemas.EntityTypeTeam}
		}
		require.NoError(t, h.configStore.UpsertEntityType(h.ctx, entityType))
		h.refresh(livestore.Ref{Kind: livestore.KindEntityType, ID: slug})
	}
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	for entityType, layer := range map[string]schemas.BifrostContextKey{
		schemas.EntityTypeTeam:         schemas.BifrostContextKeyTeamDisableContentLogging,
		"squad":                        schemas.BifrostContextKeyTeamDisableContentLogging,
		schemas.EntityTypeBusinessUnit: schemas.BifrostContextKeyBusinessUnitDisableContentLogging,
		schemas.EntityTypeCustomer:     "",
		"division":                     "",
	} {
		ctx := emptyCtx()
		store.StampContentLoggingOfType(ctx, entityType, new(true))
		for _, key := range []schemas.BifrostContextKey{schemas.BifrostContextKeyTeamDisableContentLogging, schemas.BifrostContextKeyBusinessUnitDisableContentLogging} {
			if key == layer {
				assert.Equal(t, true, ctx.Value(key), entityType)
			} else {
				assert.Nil(t, ctx.Value(key), entityType)
			}
		}
	}

	ctx := emptyCtx()
	store.StampContentLoggingOfType(ctx, "squad", new(true))
	store.StampContentLoggingOfType(ctx, schemas.EntityTypeTeam, new(false))
	assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeyTeamDisableContentLogging), "off wins between records of one layer")
}
