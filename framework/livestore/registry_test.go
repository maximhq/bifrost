package livestore

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

// keyOrderStore returns a store from New loaded, without a database, with one provider per entry
// of providers and, under each, a key record per key ID with the Order given.
func keyOrderStore(t *testing.T, providers map[schemas.ModelProvider]map[string]int64) *Store {
	t.Helper()
	s, err := New()
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(s.Close)
	var recs []Record
	for name, keys := range providers {
		recs = append(recs, Rec(s.Collections.Providers, &registry.Provider{Name: name}))
		for id, order := range keys {
			recs = append(recs, Rec(s.Collections.ProviderKeys, &registry.ProviderKey{Provider: name, Order: order, Key: schemas.Key{ID: id, Name: id}}))
		}
	}
	if err := s.LoadRecords(context.Background(), recs); err != nil {
		t.Fatalf("load: %v", err)
	}
	return s
}

// keyListIDs lists the IDs in a provider's key list, in order; nil when it has no list.
func keyListIDs(s *Store, provider schemas.ModelProvider) []string {
	list, ok := s.Views.ProviderKeyLists.Get(string(provider))
	if !ok {
		return nil
	}
	out := make([]string, 0, len(*list))
	for _, k := range *list {
		out = append(out, k.ID)
	}
	return out
}

// TestProviderKeyListsHoldEachProvidersKeysInCreationOrder checks that a provider's key list holds
// its own keys sorted by Order, not by ID, and that reading it allocates nothing, since every
// request reads it.
func TestProviderKeyListsHoldEachProvidersKeysInCreationOrder(t *testing.T) {
	s := keyOrderStore(t, map[schemas.ModelProvider]map[string]int64{
		schemas.OpenAI:    {"k-a": 2, "k-b": 0, "k-c": 1},
		schemas.Anthropic: {"a-1": 0},
	})
	if got := keyListIDs(s, schemas.OpenAI); !slices.Equal(got, []string{"k-b", "k-c", "k-a"}) {
		t.Fatalf("openai keys %v, want creation order", got)
	}
	if got := keyListIDs(s, schemas.Anthropic); !slices.Equal(got, []string{"a-1"}) {
		t.Fatalf("anthropic keys %v", got)
	}
	if got := keyListIDs(s, schemas.Gemini); got != nil {
		t.Fatalf("a provider that is not configured has no list, got %v", got)
	}
	if allocs := testing.AllocsPerRun(100, func() { _, _ = s.Views.ProviderKeyLists.Get(string(schemas.OpenAI)) }); !raceEnabled && allocs != 0 {
		t.Fatalf("reading a key list allocates %v times", allocs)
	}
}

// TestProviderKeyListsFollowRemovals checks that removing keys in one refresh swaps the provider's
// list once, with every removal in it, without changing the slice a reader already holds, and that
// removing a provider removes its keys with it and drops its list.
func TestProviderKeyListsFollowRemovals(t *testing.T) {
	ctx := context.Background()
	s := keyOrderStore(t, map[schemas.ModelProvider]map[string]int64{
		schemas.OpenAI: {"k-1": 1, "k-2": 2, "k-3": 3},
	})
	before, ok := s.Views.ProviderKeyLists.Get(string(schemas.OpenAI))
	if !ok {
		t.Fatal("openai has no key list")
	}
	held := *before

	// A subscriber registered after New runs after the list was rebuilt: it sees the whole
	// publish, once.
	var seen [][]string
	cancel := s.Collections.ProviderKeys.Subscribe(func(context.Context, []Change[registry.ProviderKey]) {
		seen = append(seen, keyListIDs(s, schemas.OpenAI))
	})
	defer cancel()
	if err := s.Refresh(ctx, []Ref{
		{Kind: KindProviderKey, ID: "k-1", Remove: true},
		{Kind: KindProviderKey, ID: "k-3", Remove: true},
	}); err != nil {
		t.Fatalf("remove keys: %v", err)
	}
	if len(seen) != 1 || !slices.Equal(seen[0], []string{"k-2"}) {
		t.Fatalf("subscriber saw %v, want one swap with both removals", seen)
	}
	if got := keyListIDs(s, schemas.OpenAI); !slices.Equal(got, []string{"k-2"}) {
		t.Fatalf("openai keys %v", got)
	}
	if got := []string{held[0].ID, held[1].ID, held[2].ID}; !slices.Equal(got, []string{"k-1", "k-2", "k-3"}) {
		t.Fatalf("a reader's slice changed under it: %v", got)
	}

	if err := s.Refresh(ctx, []Ref{{Kind: KindProvider, ID: string(schemas.OpenAI), Remove: true}}); err != nil {
		t.Fatalf("remove provider: %v", err)
	}
	if got := keyListIDs(s, schemas.OpenAI); got != nil {
		t.Fatalf("a removed provider keeps its list: %v", got)
	}
	if _, ok := s.Collections.ProviderKeys.Get("k-2"); ok {
		t.Fatal("a provider's keys are removed with it")
	}
}

// settingsDB returns a SQLite config store with nothing stored.
func settingsDB(t *testing.T) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("config store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(ctx) })
	return store
}

// TestARefreshThatCannotReadTheStoredSettingsKeepsTheRecord checks the settings kinds whose load
// treats an unreadable value as none: a refresh that finds one fails and keeps the record it has.
func TestARefreshThatCannotReadTheStoredSettingsKeepsTheRecord(t *testing.T) {
	ctx := context.Background()
	db := settingsDB(t)
	if err := db.UpdateProxyConfig(ctx, &tables.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://10.0.0.5:3128"}); err != nil {
		t.Fatalf("proxy config: %v", err)
	}
	if err := db.UpdateComplexityAnalyzerConfig(ctx, &configstore.ComplexityAnalyzerConfig{
		TierBoundaries: configstore.DefaultComplexityTierBoundaries(),
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"summarize"}, ComplexKeywords: []string{"prove"},
		},
	}); err != nil {
		t.Fatalf("complexity config: %v", err)
	}
	s, err := New()
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(s.Close)
	if err := s.LoadAll(ctx, db.DB()); err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, c := range []struct {
		kind Kind
		key  string
		held func() (record any, ok bool)
	}{
		{KindProxySettings, tables.ConfigProxyKey, func() (any, bool) { r := s.Singletons.ProxySettings.Get(); return r, r != nil }},
		{KindComplexitySettings, tables.ConfigComplexityAnalyzerConfigKey, func() (any, bool) { r := s.Singletons.ComplexitySettings.Get(); return r, r != nil }},
	} {
		loaded, ok := c.held()
		if !ok {
			t.Fatalf("%s: no record after the load", c.kind)
		}
		if err := db.UpdateConfig(ctx, &tables.TableGovernanceConfig{Key: c.key, Value: "{not json"}); err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		if err := s.Refresh(ctx, []Ref{{Kind: c.kind, ID: SettingsID}}); !errors.Is(err, configstore.ErrConfigUnreadable) {
			t.Fatalf("%s: refresh of an unreadable value: %v", c.kind, err)
		}
		if kept, _ := c.held(); kept != loaded {
			t.Fatalf("%s: the refresh replaced or dropped the record", c.kind)
		}
	}
}

// TestSingletonsFollowTheLoadAndEveryRefresh checks that each singleton holds its kind's record once
// LoadAll has read it, the record a refresh re-reads once Refresh returns, and nothing once a refresh
// finds the rows gone, and that reading a singleton allocates nothing, since the request path reads it
// on every request.
func TestSingletonsFollowTheLoadAndEveryRefresh(t *testing.T) {
	ctx := context.Background()
	db := settingsDB(t)
	if err := db.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 3}); err != nil {
		t.Fatalf("client config: %v", err)
	}
	if err := db.UpdateAuthConfig(ctx, &configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("hash")}); err != nil {
		t.Fatalf("auth config: %v", err)
	}
	s, err := New()
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(s.Close)
	settings := s.Singletons
	if err := s.LoadAll(ctx, db.DB()); err != nil {
		t.Fatalf("load: %v", err)
	}
	if rec := settings.ClientSettings.Get(); rec == nil || rec.LogRetentionDays != 3 {
		t.Fatalf("client settings after the load: %+v", rec)
	}
	if rec := settings.AuthSettings.Get(); rec == nil || rec.AdminUserName.GetValue() != "admin" {
		t.Fatalf("auth settings after the load: %+v", rec)
	}
	if settings.ProxySettings.Get() != nil || settings.FrameworkSettings.Get() != nil || settings.ComplexitySettings.Get() != nil {
		t.Fatal("a settings kind with nothing stored has no record")
	}

	if err := db.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 9}); err != nil {
		t.Fatalf("client config: %v", err)
	}
	if err := s.Refresh(ctx, []Ref{{Kind: KindClientSettings, ID: SettingsID}}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if rec := settings.ClientSettings.Get(); rec == nil || rec.LogRetentionDays != 9 {
		t.Fatalf("client settings after the refresh: %+v", rec)
	}

	if err := db.DB().Where("key IN ?", []string{tables.ConfigAdminUsernameKey, tables.ConfigAdminPasswordKey}).Delete(&tables.TableGovernanceConfig{}).Error; err != nil {
		t.Fatalf("delete auth rows: %v", err)
	}
	if err := s.Refresh(ctx, []Ref{{Kind: KindAuthSettings, ID: SettingsID}}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if rec := settings.AuthSettings.Get(); rec != nil {
		t.Fatalf("auth settings after their rows went: %+v", rec)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = settings.ClientSettings.Get() }); !raceEnabled && allocs != 0 {
		t.Fatalf("reading the client settings allocates %v times", allocs)
	}
}

// TestAgentsByIdPClientIDFollowsRegistrationWrites checks that an agent is found by its
// identity-provider client ID once a refresh reads it, that agents without one are not indexed,
// and that a cleared or moved client ID follows the refresh of the agents that wrote it.
func TestAgentsByIdPClientIDFollowsRegistrationWrites(t *testing.T) {
	ctx := context.Background()
	cs := settingsDB(t)
	s, err := New()
	require.NoError(t, err)
	t.Cleanup(s.Close)
	require.NoError(t, s.LoadAll(ctx, cs.DB()))

	holder := &schemas.AgentRegistration{Name: "holder", AgentCardURL: "https://cards.example.com", IdPClientID: "client-a"}
	other := &schemas.AgentRegistration{Name: "other", AgentCardURL: "https://cards.example.com"}
	require.NoError(t, cs.CreateAgentRegistration(ctx, holder))
	require.NoError(t, cs.CreateAgentRegistration(ctx, other))
	refresh := func(names ...string) {
		t.Helper()
		refs := make([]Ref, 0, len(names))
		for _, name := range names {
			refs = append(refs, Ref{Kind: KindAgent, ID: name})
		}
		require.NoError(t, s.Refresh(ctx, refs))
	}
	refresh("holder", "other")
	found, ok := s.Collections.Agents.GetBy(registry.AgentsByIdPClientID, "client-a")
	require.True(t, ok)
	require.Equal(t, "holder", found.Name)
	_, ok = s.Collections.Agents.GetBy(registry.AgentsByIdPClientID, "")
	require.False(t, ok, "an agent without a client ID is not indexed")

	holder.IdPClientID = ""
	require.NoError(t, cs.UpdateAgentRegistration(ctx, holder))
	other.IdPClientID = "client-a"
	require.NoError(t, cs.UpdateAgentRegistration(ctx, other))
	refresh("holder", "other")
	found, ok = s.Collections.Agents.GetBy(registry.AgentsByIdPClientID, "client-a")
	require.True(t, ok)
	require.Equal(t, "other", found.Name)
}
