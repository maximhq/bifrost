package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// storedCap is a budget or rate limit in the database, at the place it limits and through the column that ties it there.
type storedCap struct {
	place tables.LimitPlace
	row   tables.TableLimitV2Row
}

// String names a cap as the cases of these tests write it.
func (c storedCap) String() string { return c.place.String() + ": " + c.row.V2ID }

// storedCaps lists the caps in the database that limit something.
func storedCaps(t *testing.T, governance *configstore.GovernanceConfig) []storedCap {
	t.Helper()
	var caps []storedCap
	add := func(place tables.LimitPlace, link string, rateLimitID *string, owns func(*tables.TableBudget) bool) {
		for i := range governance.Budgets {
			if b := &governance.Budgets[i]; owns(b) {
				caps = append(caps, storedCap{place, v2RowOf("budget", b.ID, link, "")})
			}
		}
		if rateLimitID != nil {
			caps = append(caps, storedCap{place, v2RowOf("rate_limit", *rateLimitID, link, "")})
		}
	}
	is := func(id *string, want string) bool { return id != nil && *id == want }
	for i := range governance.ModelConfigs {
		mc := &governance.ModelConfigs[i]
		add(modelConfigPlace(mc), tables.V2LinkModelConfig, mc.RateLimitID, func(b *tables.TableBudget) bool {
			return is(b.ModelConfigID, mc.ID) && !slices.ContainsFunc(governance.Providers, func(p tables.TableProvider) bool { return is(p.BudgetID, b.ID) })
		})
	}
	for i := range governance.Providers {
		p := &governance.Providers[i]
		place := tables.LimitPlace{Scope: tables.ModelConfigScopeGlobal, Provider: p.Name, Model: tables.ModelConfigAllModels}
		add(place, tables.V2LinkConfigProvider, p.RateLimitID, func(b *tables.TableBudget) bool { return is(p.BudgetID, b.ID) })
	}
	for i := range governance.Teams {
		team := &governance.Teams[i]
		add(ownerPlace(tables.LimitScopeTeam, team.ID), tables.V2LinkTeam, team.RateLimitID, func(b *tables.TableBudget) bool { return is(b.TeamID, team.ID) })
	}
	for i := range governance.Customers {
		c := &governance.Customers[i]
		add(ownerPlace(tables.LimitScopeCustomer, c.ID), tables.V2LinkCustomer, c.RateLimitID, func(b *tables.TableBudget) bool { return is(b.CustomerID, c.ID) || is(c.BudgetID, b.ID) })
	}
	return caps
}

// fileAgainst reads the governance section of a config.json as the sync has it once it compared the entries with stored.
func fileAgainst(t *testing.T, mode, governance string, stored *configstore.GovernanceConfig) *ConfigData {
	t.Helper()
	text, err := json.Marshal(map[string]any{"version": 2, "source_of_truth": mode, "governance": json.RawMessage(governance)})
	require.NoError(t, err)
	data := &ConfigData{}
	require.NoError(t, json.Unmarshal(text, data))
	prepareGovernance(data, func(string, ...any) {})
	compared := *stored // the comparison writes the file's entries into its rows
	compared.Budgets, compared.RateLimits, compared.ModelConfigs = slices.Clone(stored.Budgets), slices.Clone(stored.RateLimits), slices.Clone(stored.ModelConfigs)
	compared.VirtualKeys, compared.Providers = slices.Clone(stored.VirtualKeys), slices.Clone(stored.Providers)
	compared.Teams, compared.Customers = slices.Clone(stored.Teams), slices.Clone(stored.Customers)
	config := &Config{boot: &bootConfig{governance: &compared}}
	_, err = syncGovernanceConfig(context.Background(), config, data, &compared, nil, nil, nil)
	require.NoError(t, err)
	return data
}

// governanceOf reads the governance rows of a running gateway as the next start compares config.json with them.
func governanceOf(t *testing.T, config *Config) *configstore.GovernanceConfig {
	t.Helper()
	stored, err := config.ConfigStore.GetGovernanceConfig(context.Background())
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NoError(t, config.ConfigStore.ExecuteTransaction(context.Background(), func(tx *gorm.DB) error {
		_, err := newLimitSync(context.Background(), tx, stored, stored, true)
		return err
	}))
	return stored
}

// configuredProviders is a database that has no governance rows but the openai provider.
func configuredProviders() *configstore.GovernanceConfig {
	return &configstore.GovernanceConfig{Providers: []tables.TableProvider{{Name: "openai"}}}
}

// limitText writes a limit as "place = ID calendar cached | window ID period caps | ...", leaving
// out the switches that are off and writing a derived limit ID as "derived".
func limitText(l fileLimit) string {
	id := l.ID
	if id == l.DerivedLimitID() {
		id = "derived"
	}
	return l.LimitPlace.String() + " = " + id + configText(l.Config)
}

// configText writes the switches and windows of a limit for limitText.
func configText(c tables.LimitConfig) string {
	var s strings.Builder
	if c.CalendarAligned {
		s.WriteString(" calendar")
	}
	if c.ExcludeCachedReadTokens {
		s.WriteString(" cached")
	}
	for _, w := range c.Windows {
		fmt.Fprintf(&s, " | %s %s", w.ID, w.Reset)
		if w.ResetConfig != nil {
			fmt.Fprintf(&s, " from month %d", w.ResetConfig.QuarterStartMonth)
		}
		if w.Cost != nil {
			fmt.Fprintf(&s, " cost %v", *w.Cost)
		}
		if w.Tokens != nil {
			fmt.Fprintf(&s, " tokens %d", *w.Tokens)
		}
		if w.Requests != nil {
			fmt.Fprintf(&s, " requests %d", *w.Requests)
		}
	}
	return s.String()
}

// limitsInFiles are governance sections and the limits they declare, as limitText writes them. law is what they are when
// the file decides, nil when that is the same. warns and fails are parts of the warnings and of the errors
// for the log, in order.
var limitsInFiles = []struct {
	name, file   string
	want, law    []string
	warns, fails []string
}{
	{name: "a key's own budgets and rate limit, one window a period, and nothing from model_budgets",
		file: `{"rate_limits": [{"id": "r", "token_max_limit": 9, "token_reset_duration": "1d", "request_max_limit": 3, "request_reset_duration": "1h"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "calendar_aligned": true, "rate_limit_id": "r",
				"budgets": [{"id": "b1", "max_limit": 10, "reset_duration": "1d"}, {"id": "b0", "max_limit": 12, "reset_duration": "1d"}, {"max_limit": 5, "reset_duration": "1M"}],
				"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "budgets": [{"id": "p1", "max_limit": 4, "reset_duration": "1Q", "reset_config": {"quarter_start_month": 4}}],
					"model_budgets": [{"model_name": "gpt-4o", "budgets": [{"id": "mb", "max_limit": 1, "reset_duration": "1d"}]}]}]}]}`,
		want: []string{"virtual_key ci = derived calendar | b0 1d cost 10 tokens 9 |  1h requests 3", "virtual_key ci provider openai = derived calendar | p1 1Q from month 4 cost 4"}},
	{name: "budgets that name a key or its provider config",
		file: `{"budgets": [{"id": "b1", "max_limit": 10, "reset_duration": "1d", "virtual_key_id": "ci"}, {"id": "b2", "max_limit": 3, "reset_duration": "1d", "provider_config_id": 77}, {"id": "nobody", "max_limit": 3, "reset_duration": "1d"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [{"id": "b3", "max_limit": 20, "reset_duration": "1M"}], "provider_configs": [{"id": 77, "provider": "openai", "allowed_models": ["*"]}]}]}`,
		want: []string{"virtual_key ci = derived | b1 1d cost 10 | b3 1M cost 20", "virtual_key ci provider openai = derived | b2 1d cost 3"}},
	{name: "a budget both a key and the budgets section declare",
		file: `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d", "virtual_key_id": "ci"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [{"id": "b1", "max_limit": 7, "reset_duration": "1M"}]}]}`,
		want: []string{"virtual_key ci = derived | b1 1d cost 2"}, law: []string{"virtual_key ci = derived | b1 1M cost 7"}},
	{name: "a budget that names a key and a model config, whose key has it",
		file: `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d", "virtual_key_id": "ci", "model_config_id": "m"}], "model_configs": [{"id": "m", "model_name": "gpt-4o"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci"}]}`,
		want: []string{"virtual_key ci = derived | b1 1d cost 2"}},
	{name: "a budget one key declares and the budgets section gives to another",
		file: `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d", "virtual_key_id": "ci"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci"}, {"id": "zz", "name": "zz", "value": "sk-bf-zz", "budgets": [{"id": "b1", "max_limit": 7, "reset_duration": "1M"}]}]}`,
		want: []string{"virtual_key ci = derived | b1 1d cost 2"}, law: []string{"virtual_key zz = derived | b1 1M cost 7"}, fails: []string{"more than one owner"}},
	{name: "a key's model config, whose calendar and rate limit go before the key's",
		file: `{"budgets": [{"id": "b1", "max_limit": 10, "reset_duration": "1d"}],
			"rate_limits": [{"id": "r1", "token_max_limit": 9, "token_reset_duration": "1d"}, {"id": "r2", "token_max_limit": 5, "token_reset_duration": "1d"}],
			"model_configs": [{"id": "mc", "model_name": "*", "scope": "virtual_key", "scope_id": "ci", "budget_ids": ["b1"], "rate_limit_id": "r1"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "calendar_aligned": true, "budgets": [{"id": "b3", "max_limit": 20, "reset_duration": "1M"}], "rate_limit_id": "r2"}]}`,
		want: []string{"virtual_key ci = mc | b1 1d cost 10 tokens 9 | b3 1M cost 20"}},
	{name: "a key's rate limit where its model config has none, and a budget_id that limits nothing",
		file: `{"budgets": [{"id": "b1", "max_limit": 10, "reset_duration": "1d"}, {"id": "b2", "max_limit": 10, "reset_duration": "1d"}], "rate_limits": [{"id": "r2", "token_max_limit": 5, "token_reset_duration": "1d"}],
			"model_configs": [{"id": "mc", "model_name": "*", "scope": "virtual_key", "scope_id": "ci", "calendar_aligned": true, "budget_ids": ["b1"]},
				{"id": "one-model", "model_name": "gpt-4o", "provider": "openai", "scope": "virtual_key", "scope_id": "ci", "budget_id": "b2"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "rate_limit_id": "r2"}]}`,
		want: []string{"virtual_key ci = mc calendar | b1 1d cost 10 tokens 5"}},
	{name: "a provider and a model config on every model of it",
		file: `{"budgets": [{"id": "pb", "max_limit": 7, "reset_duration": "1d"}, {"id": "mb", "max_limit": 8, "reset_duration": "1d"}, {"id": "mb2", "max_limit": 80, "reset_duration": "1M"}],
			"rate_limits": [{"id": "pr", "token_max_limit": 9, "token_reset_duration": "1d", "exclude_cached_read_tokens": true}, {"id": "mr", "token_max_limit": 5, "token_reset_duration": "1h"}],
			"providers": [{"name": "openai", "budget_id": "pb", "rate_limit_id": "pr"}],
			"model_configs": [{"id": "mc", "model_name": "*", "provider": "openai", "calendar_aligned": true, "budget_ids": ["mb", "mb2"], "rate_limit_id": "mr"}]}`,
		want: []string{"global provider openai = mc calendar cached | mb 1d cost 7 tokens 9 | mb2 1M cost 80 |  1h tokens 5"}},
	{name: "a budget a key and its model config for every model both name",
		file: `{"budgets": [{"id": "b", "max_limit": 7, "reset_duration": "1d"}], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [{"id": "b", "max_limit": 7, "reset_duration": "1d"}]}],
			"model_configs": [{"id": "mc", "model_name": "*", "scope": "virtual_key", "scope_id": "ci", "budget_ids": ["b"]}]}`,
		want: []string{"virtual_key ci = mc | b 1d cost 7"}},
	{name: "a provider alone",
		file: `{"budgets": [{"id": "pb", "max_limit": 10, "reset_duration": "1d"}], "rate_limits": [{"id": "pr", "token_max_limit": 9, "token_reset_duration": "1h"}],
			"providers": [{"name": "openai", "budget_id": "pb", "rate_limit_id": "pr"}]}`,
		want: []string{"global provider openai = derived | pb 1d cost 10 |  1h tokens 9"}},
	{name: "a model config without a cap, and caps of zero",
		file: `{"budgets": [{"id": "b1", "max_limit": 0, "reset_duration": "1d"}], "model_configs": [{"id": "m", "model_name": "gpt-4o", "budget_ids": ["b1"]}, {"id": "none", "model_name": "gpt-4"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [{"id": "b0", "max_limit": 12, "reset_duration": "never"}]}]}`,
		want: []string{"global model gpt-4o = m | b1 1d cost 0", "virtual_key ci = derived | b0 never cost 12"}},
	{name: "a rate limit of several keys and a team",
		file: `{"rate_limits": [{"id": "r", "token_max_limit": 9, "token_reset_duration": "1h"}], "teams": [{"id": "ml", "name": "ml %[1]d", "rate_limit_id": "r"}],
			"virtual_keys": [{"id": "zz", "name": "zz", "value": "sk-bf-zz", "rate_limit_id": "r"},
				{"id": "ci", "name": "ci", "value": "sk-bf-ci", "rate_limit_id": "r", "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "rate_limit_id": "r"}]}]}`,
		want:  []string{"virtual_key ci = derived |  1h tokens 9"},
		warns: []string{"virtual_key ci has it, and virtual_key ci provider openai has no", "virtual_key ci has it, and virtual_key zz has no", "virtual_key ci has it, and team ml has no"}},
	{name: "a budget of two model configs, the last of which has it",
		file:  `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d"}], "model_configs": [{"id": "m2", "model_name": "gpt-4o", "budget_ids": ["b1"]}, {"id": "m1", "model_name": "gpt-4", "budget_ids": ["b1", " b1 ", ""]}]}`,
		want:  []string{"global model gpt-4 = m1 | b1 1d cost 2"},
		fails: []string{"global model gpt-4 has it, and global model gpt-4o has no"}},
	{name: "two model configs of one place, of which the higher ID counts",
		file: `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d"}, {"id": "b2", "max_limit": 3, "reset_duration": "1d"}],
			"model_configs": [{"id": "m2", "model_name": "*", "budget_ids": ["b1"]}, {"id": "m1", "model_name": "*", "budget_ids": ["b2"]}]}`,
		want: []string{"global = m2 | b1 1d cost 2"}, warns: []string{`"m1" limits nothing`}},
	{name: "a provider that is not configured",
		file: `{"budgets": [{"id": "b1", "max_limit": 2, "reset_duration": "1d"}], "model_configs": [{"id": "m2", "model_name": "gpt-4o", "provider": "gone", "budget_ids": ["b1"]}]}`,
		want: []string{}, warns: []string{"not configured"}},
	{name: "a team and a customer",
		file: `{"budgets": [{"id": "t2", "max_limit": 4, "reset_duration": "1M", "team_id": "ml"}, {"id": "c1", "max_limit": 5, "reset_duration": "1d"}, {"id": "c2", "max_limit": 6, "reset_duration": "1M", "customer_id": "cu"}],
			"rate_limits": [{"id": "tr", "token_max_limit": 9, "token_reset_duration": "1d"}, {"id": "cr", "request_max_limit": 8, "request_reset_duration": "1d"}],
			"teams": [{"id": "ml", "name": "ml", "calendar_aligned": true, "rate_limit_id": "tr", "budgets": [{"id": "t1", "max_limit": 3, "reset_duration": "1d"}]}],
			"customers": [{"id": "cu", "name": "cu", "budget_id": "c1", "rate_limit_id": "cr"}]}`,
		want: []string{"team ml = derived calendar | t1 1d cost 3 tokens 9 | t2 1M cost 4", "customer cu = derived | c1 1d cost 5 requests 8 | c2 1M cost 6"}},
	{name: "a rate limit of two teams and a customer, which has a budget too",
		file: `{"rate_limits": [{"id": "r", "token_max_limit": 9, "token_reset_duration": "1h"}], "budgets": [{"id": "c1", "max_limit": 5, "reset_duration": "1d", "customer_id": "cu"}],
			"customers": [{"id": "cu", "name": "cu", "rate_limit_id": "r"}], "teams": [{"id": "zz", "name": "zz", "rate_limit_id": "r"}, {"id": "ml", "name": "ml", "rate_limit_id": "r"}]}`,
		want:  []string{"team ml = derived |  1h tokens 9", "customer cu = derived | c1 1d cost 5"},
		warns: []string{"team ml has it, and team zz has no", "team ml has it, and customer cu has no"}},
}

// TestLimitsAFileDeclares checks the limit each file shape declares at each place, in both modes.
func TestLimitsAFileDeclares(t *testing.T) {
	initTestLogger()
	for _, c := range limitsInFiles {
		for _, mode := range []string{SourceOfTruthSplit, SourceOfTruthConfigJSON} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				var warns, fails []string
				into := func(lines *[]string) func(string, ...any) {
					return func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }
				}
				set, err := declaredLimits(fileAgainst(t, mode, c.file, configuredProviders()), configuredProviders(), nil, nil, nil, into(&warns), into(&fails))
				require.NoError(t, err)
				want := c.want
				if mode == SourceOfTruthConfigJSON && c.law != nil {
					want = c.law
				}
				got := []string{}
				for _, l := range set.Limits {
					got = append(got, limitText(l))
				}
				assert.Equal(t, want, got)
				require.Len(t, warns, len(c.warns), "%v", warns)
				for i := range warns {
					assert.Contains(t, warns[i], c.warns[i])
				}
				require.Len(t, fails, len(c.fails), "%v", fails)
				for i := range fails {
					assert.Contains(t, fails[i], c.fails[i])
				}
			})
		}
	}
}

// TestAFileLimitNamesTheEntriesItWasMadeFrom checks the record of the entries, with the hash the next start compares.
func TestAFileLimitNamesTheEntriesItWasMadeFrom(t *testing.T) {
	initTestLogger()
	data := fileAgainst(t, SourceOfTruthSplit, `{"budgets": [{"id": "pb", "max_limit": 7, "reset_duration": "1d"}, {"id": "mb", "max_limit": 8, "reset_duration": "1d"}],
		"rate_limits": [{"id": "pr", "token_max_limit": 9, "token_reset_duration": "1d"}], "providers": [{"name": "openai", "budget_id": "pb", "rate_limit_id": "pr"}],
		"model_configs": [{"id": "mc", "model_name": "*", "provider": "openai", "budget_ids": ["mb"]}]}`, configuredProviders())
	set, err := declaredLimits(data, configuredProviders(), nil, nil, nil, t.Logf, t.Logf)
	require.NoError(t, err)
	require.Len(t, set.Limits, 1)
	g := data.Governance
	require.NotEmpty(t, g.ModelConfigs[0].ConfigHash)
	assert.Equal(t, []tables.TableLimitV2Row{
		{Kind: "model_config", V2ID: "mc", Link: tables.V2LinkModelConfig, ConfigHash: &g.ModelConfigs[0].ConfigHash},
		{Kind: "budget", V2ID: "mb", Link: tables.V2LinkModelConfig, ConfigHash: &g.Budgets[1].ConfigHash},
		{Kind: "budget", V2ID: "pb", Link: tables.V2LinkConfigProvider, ConfigHash: &g.Budgets[0].ConfigHash},
		{Kind: "rate_limit", V2ID: "pr", Link: tables.V2LinkConfigProvider, ConfigHash: &g.RateLimits[0].ConfigHash},
	}, set.Limits[0].Rows)
}

// TestWhatAFileTakesFromTheDatabase checks an entry that names a stored row: the file has it as stored, unless the file
// decides and its section leaves the row out. An owner the start removes or an access profile limits gets no limit, and
// an entry that names an owner there is none of limits nothing.
func TestWhatAFileTakesFromTheDatabase(t *testing.T) {
	initTestLogger()
	key := func(id string) *string { return &id }
	stored := configuredProviders()
	stored.Budgets = []tables.TableBudget{{ID: "b1", MaxLimit: 10, ResetDuration: "1d"}}
	stored.RateLimits = []tables.TableRateLimit{{ID: "r1", TokenMaxLimit: bifrost.Ptr(int64(9)), TokenResetDuration: key("1d")}}
	stored.ModelConfigs = []tables.TableModelConfig{{ID: "m1", ModelName: "gpt-4o", Scope: "global", Provider: key("openai"), CalendarAligned: true}}
	stored.VirtualKeys = []tables.TableVirtualKey{{ID: "ci", Name: "ci", CalendarAligned: true, ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{ID: 5, Provider: "openai"}}}}
	stored.Teams = []tables.TableTeam{{ID: "ml", Name: "ml"}}
	const (
		namesStored = `{"model_configs": [{"id": "m2", "model_name": "gpt-4", "budget_ids": ["b1"], "rate_limit_id": "r1"}]%s}`
		ofStored    = `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "virtual_key_id": "ci"}, {"id": "b", "max_limit": 2, "reset_duration": "1d", "provider_config_id": 5},
			{"id": "c", "max_limit": 3, "reset_duration": "1d", "model_config_id": "m1"}, {"id": "d", "max_limit": 4, "reset_duration": "1d", "team_id": "ml"}]%s}`
	)
	all := []string{"global provider openai model gpt-4o = m1 calendar | c 1d cost 3", "virtual_key ci = derived calendar | a 1d cost 1", "virtual_key ci provider openai = derived calendar | b 1d cost 2", "team ml = derived | d 1d cost 4"}
	keyIs := func(scope, id string) bool { return scope == tables.ModelConfigScopeVirtualKey && id == "ci" }
	for _, c := range []struct {
		name, mode, file string
		protected        map[string]bool
		governed         func(scope, scopeID string) bool
		want             []string
		err              string   // what the start is refused for
		left             []string // what the ERROR lines say it leaves out, one each
	}{
		{name: "stored rows", mode: SourceOfTruthSplit, file: fmt.Sprintf(namesStored, `, "budgets": [], "rate_limits": []`), want: []string{"global model gpt-4 = m2 | b1 1d cost 10 tokens 9"}},
		{name: "stored rows of sections the file has not", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(namesStored, ""), want: []string{"global model gpt-4 = m2 | b1 1d cost 10 tokens 9"}},
		{name: "a stored budget the section leaves out", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(namesStored, `, "budgets": []`), want: []string{"global model gpt-4 = m2 |  1d tokens 9"}, left: []string{`model config "m2" (global model gpt-4) names budget "b1"`}},
		{name: "a stored rate limit the section leaves out", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(namesStored, `, "rate_limits": []`), want: []string{"global model gpt-4 = m2 | b1 1d cost 10"}, left: []string{`model config "m2" (global model gpt-4) names rate limit "r1"`}},
		{name: "a stored rate limit the section leaves out and a key names", mode: SourceOfTruthConfigJSON, file: `{"rate_limits": [], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "rate_limit_id": "r1"}]}`, want: []string{"virtual_key ci = derived |  1d tokens 9"}},
		{name: "budgets of stored owners", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(ofStored, ""), want: all},
		{name: "budgets of stored owners the file leaves out", mode: SourceOfTruthSplit, file: fmt.Sprintf(ofStored, `, "virtual_keys": [], "teams": []`), want: all},
		{name: "budgets of owners the start removes", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(ofStored, `, "virtual_keys": [], "teams": []`), want: all[:1], left: []string{`budget "a" names virtual key "ci"`, `budget "b" names virtual key "ci"`, `budget "d" names team "ml"`}},
		{name: "a protected key", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(ofStored, `, "virtual_keys": [], "teams": []`), protected: map[string]bool{"ci": true}, want: all[:3], left: []string{`budget "d" names team "ml"`}},
		{name: "a key with an access profile", mode: SourceOfTruthSplit, file: fmt.Sprintf(ofStored, ""), governed: keyIs, want: []string{all[0], all[3]}},
		{name: "a key that does not exist", mode: SourceOfTruthSplit, file: `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "virtual_key_id": "gone"}]}`, err: `virtual key "gone"`},
		{name: "a provider config that does not exist", mode: SourceOfTruthSplit, file: `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "provider_config_id": 9}]}`, left: []string{`budget "a" names provider config 9`}},
		{name: "a model config that does not exist", mode: SourceOfTruthSplit, file: `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "model_config_id": "gone"}]}`, err: `model config "gone"`},
		{name: "a stored model config the section leaves out", mode: SourceOfTruthConfigJSON, file: fmt.Sprintf(ofStored, `, "model_configs": []`), err: `model config "m1", which does not exist`},
		{name: "a team that does not exist", mode: SourceOfTruthSplit, file: `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "team_id": "gone"}]}`, err: `team "gone"`},
		{name: "a customer that does not exist", mode: SourceOfTruthSplit, file: `{"budgets": [{"id": "a", "max_limit": 1, "reset_duration": "1d", "customer_id": "gone"}]}`, err: `customer "gone"`},
		{name: "a model config of a key that does not exist", mode: SourceOfTruthSplit, file: `{"model_configs": [{"id": "m", "model_name": "*", "scope": "virtual_key", "scope_id": "gone"}]}`, left: []string{`model config "m" names virtual key "gone"`}},
	} {
		t.Run(c.mode+"/"+c.name, func(t *testing.T) {
			var fails []string
			set, err := declaredLimits(fileAgainst(t, c.mode, c.file, stored), stored, c.protected, c.governed, nil, t.Logf,
				func(format string, args ...any) { fails = append(fails, fmt.Sprintf(format, args...)) })
			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Len(t, fails, len(c.left))
			for i, left := range c.left {
				require.Contains(t, fails[i], left)
			}
			var got []string
			for _, l := range set.Limits {
				got = append(got, limitText(l))
			}
			assert.Equal(t, c.want, got)
		})
	}
	_, err := declaredLimits(&ConfigData{}, stored, nil, nil, nil, t.Logf, t.Logf)
	require.Error(t, err, "a file without a governance section")
}

// startWithEveryCap is a file with a cap of every kind of owner, stated in every way.
const startWithEveryCap = `{
	"budgets": [{"id": "provider-b", "max_limit": 10, "reset_duration": "1d"}, {"id": "model-b", "max_limit": 10, "reset_duration": "1d"}, {"id": "tier-b", "max_limit": 10, "reset_duration": "1d"},
		{"id": "key-b", "max_limit": 10, "reset_duration": "1M", "virtual_key_id": "ci"}, {"id": "team-b", "max_limit": 10, "reset_duration": "1d", "team_id": "ml"}, {"id": "customer-b", "max_limit": 10, "reset_duration": "1d"}],
	"rate_limits": [{"id": "provider-r", "token_max_limit": 9, "token_reset_duration": "1h"}, {"id": "model-r", "token_max_limit": 9, "token_reset_duration": "1h"}, {"id": "tier-r", "token_max_limit": 9, "token_reset_duration": "1h"},
		{"id": "key-r", "token_max_limit": 9, "token_reset_duration": "1h"}, {"id": "key-openai-r", "token_max_limit": 9, "token_reset_duration": "1h"}, {"id": "team-r", "token_max_limit": 9, "token_reset_duration": "1h"}, {"id": "customer-r", "token_max_limit": 9, "token_reset_duration": "1h"}],
	"providers": [{"name": "openai", "budget_id": "provider-b", "rate_limit_id": "provider-r"}],
	"model_configs": [{"id": "model", "model_name": "gpt-4o", "provider": "openai", "budget_ids": ["model-b"], "rate_limit_id": "model-r"}, {"id": "tier", "model_name": "*", "scope": "virtual_key", "scope_id": "cc", "budget_ids": ["tier-b"], "rate_limit_id": "tier-r"}],
	"teams": [{"id": "ml", "name": "ml %[1]d", "rate_limit_id": "team-r", "budgets": [{"id": "team-own", "max_limit": 10, "reset_duration": "1M"}]}],
	"customers": [{"id": "cu", "name": "cu", "budget_id": "customer-b", "rate_limit_id": "customer-r"}],
	"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "rate_limit_id": "key-r", "budgets": [{"id": "key-own", "max_limit": 10, "reset_duration": "1d"}],
			"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1, "rate_limit_id": "key-openai-r", "budgets": [{"id": "key-openai-own", "max_limit": 10, "reset_duration": "1d"}]}]},
		{"id": "cc", "name": "cc", "value": "sk-bf-cc"}]
}`

// addLimitsBesideTheFile gives a running gateway limits as the dashboard does: a budget on every model config, and a
// model config of its own with a budget.
func addLimitsBesideTheFile(t *testing.T, config *Config) {
	t.Helper()
	db := config.ConfigStore.DB()
	require.NoError(t, db.Create(&tables.TableLimit{ID: "added", Scope: tables.ModelConfigScopeGlobal, Model: "gpt-4o-mini"}).Error)
	for _, mc := range governanceOf(t, config).ModelConfigs {
		place := modelConfigPlace(&mc)
		id := strings.Join(strings.Fields("added "+place.ScopeID+" "+place.Provider+" "+strings.Trim(place.Model, "*")), "-")
		if place.Scope == tables.ModelConfigScopeGlobal && place.Model == tables.ModelConfigAllModels {
			continue
		}
		require.NoError(t, db.Omit("Limit").Create(&tables.TableLimitWindow{ID: id, LimitID: mc.ID, ResetPeriod: "1w", MaxCost: bifrost.Ptr(7.0)}).Error)
	}
}

// entriesEdited reports whether the start applies the entry of the owner of a place, and that of its model config,
// when it goes by what changed in the file.
func entriesEdited(t *testing.T, stored *configstore.GovernanceConfig, file *ConfigData, place tables.LimitPlace) (owner, modelConfig bool) {
	t.Helper()
	g := file.Governance
	for _, p := range g.Providers {
		for _, s := range stored.Providers {
			if place.Scope == tables.ModelConfigScopeGlobal && p.Name == place.Provider && s.Name == p.Name {
				now, err := configstore.GenerateProviderGovernanceHash(p)
				require.NoError(t, err)
				was, err := configstore.GenerateProviderGovernanceHash(s)
				require.NoError(t, err)
				owner = now != was
			}
		}
	}
	hashes := map[[2]string][2]string{} // by scope and ID, the stored entry's and the file's
	for _, s := range stored.VirtualKeys {
		for _, e := range g.VirtualKeys {
			if s.ID == e.ID {
				hashes[[2]string{tables.ModelConfigScopeVirtualKey, s.ID}] = [2]string{s.ConfigHash, e.ConfigHash}
			}
		}
	}
	for _, s := range stored.Teams {
		for _, e := range g.Teams {
			if s.ID == e.ID {
				hashes[[2]string{tables.LimitScopeTeam, s.ID}] = [2]string{s.ConfigHash, e.ConfigHash}
			}
		}
	}
	for _, s := range stored.Customers {
		for _, e := range g.Customers {
			if s.ID == e.ID {
				hashes[[2]string{tables.LimitScopeCustomer, s.ID}] = [2]string{s.ConfigHash, e.ConfigHash}
			}
		}
	}
	if h, ok := hashes[[2]string{place.Scope, place.ScopeID}]; ok {
		owner = h[0] != h[1]
	}
	for i := range g.ModelConfigs {
		if e := &g.ModelConfigs[i]; modelConfigPlace(e) == place {
			modelConfig = !slices.ContainsFunc(stored.ModelConfigs, func(s tables.TableModelConfig) bool {
				return modelConfigPlace(&s) == place && s.ConfigHash == e.ConfigHash
			})
		}
	}
	return owner, modelConfig
}

// TestCapsAFileLeavesOut checks which stored caps that a file does not state a start removes, and that a start on the file
// removes those and no others.
func TestCapsAFileLeavesOut(t *testing.T) {
	edit := func(replacements ...string) string {
		for i := 0; i < len(replacements); i += 2 {
			require.Contains(t, startWithEveryCap, replacements[i])
		}
		return strings.NewReplacer(replacements...).Replace(startWithEveryCap)
	}
	without := func(sections ...string) string {
		var file map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(startWithEveryCap), &file))
		for _, section := range sections {
			delete(file, section)
		}
		text, err := json.Marshal(file)
		require.NoError(t, err)
		return string(text)
	}
	added := []string{"global model gpt-4o-mini: added-gpt-4o-mini", "global provider openai model gpt-4o: added-openai-gpt-4o", "virtual_key cc: added-cc", "virtual_key ci provider openai: added-ci-openai", "virtual_key ci: added-ci"}
	for _, c := range []struct {
		name, file string
		// split and law are the caps gone after a start in each mode.
		split, law []string
	}{
		{name: "nothing left out", file: startWithEveryCap, law: added},
		{name: "every section left out", file: `{}`},
		{name: "no budgets section", file: without("budgets"),
			law: append([]string{"virtual_key ci: key-b"}, added...)},
		{name: "no rate_limits section", file: without("rate_limits"), law: added},
		{name: "no virtual_keys section", file: without("virtual_keys"),
			law: []string{"global model gpt-4o-mini: added-gpt-4o-mini", "global provider openai model gpt-4o: added-openai-gpt-4o", "virtual_key cc: added-cc"}},
		{name: "no model_configs section", file: without("model_configs"),
			law: append([]string{"virtual_key cc: tier-r"}, added...)},
		{name: "an empty model_configs section", file: edit(`"model_configs": [{"id": "model", "model_name": "gpt-4o", "provider": "openai", "budget_ids": ["model-b"], "rate_limit_id": "model-r"}, {"id": "tier", "model_name": "*", "scope": "virtual_key", "scope_id": "cc", "budget_ids": ["tier-b"], "rate_limit_id": "tier-r"}]`, `"model_configs": []`),
			law: append([]string{"global provider openai model gpt-4o: model-b", "global provider openai model gpt-4o: model-r", "virtual_key cc: tier-b", "virtual_key cc: tier-r"}, added...)},
		{name: "a provider without its caps", file: edit(`, "budget_id": "provider-b", "rate_limit_id": "provider-r"`, ``),
			split: []string{"global provider openai: provider-b", "global provider openai: provider-r"},
			law:   append([]string{"global provider openai: provider-b", "global provider openai: provider-r"}, added...)},
		{name: "a model config without its lists", file: edit(`, "budget_ids": ["model-b"], "rate_limit_id": "model-r"`, ``),
			split: []string{"global provider openai model gpt-4o: model-r"},
			law:   append([]string{"global provider openai model gpt-4o: model-r"}, added...)},
		{name: "a key's model config without its lists", file: edit(`, "budget_ids": ["tier-b"], "rate_limit_id": "tier-r"`, ``),
			split: []string{"virtual_key cc: tier-r"},
			law:   append([]string{"virtual_key cc: tier-r"}, added...)},
		{name: "a team without its caps", file: edit(`, "rate_limit_id": "team-r", "budgets": [{"id": "team-own", "max_limit": 10, "reset_duration": "1M"}]`, ``),
			split: []string{"team ml: team-r"},
			law:   append([]string{"team ml: team-own", "team ml: team-r"}, added...)},
		{name: "a customer without its caps", file: edit(`, "budget_id": "customer-b", "rate_limit_id": "customer-r"`, ``),
			split: []string{"customer cu: customer-b", "customer cu: customer-r"},
			law:   append([]string{"customer cu: customer-b", "customer cu: customer-r"}, added...)},
		{name: "a key without its caps", file: edit(`, "rate_limit_id": "key-r", "budgets": [{"id": "key-own", "max_limit": 10, "reset_duration": "1d"}]`, ``),
			split: []string{"virtual_key ci: key-r"},
			law:   append([]string{"virtual_key ci: key-own", "virtual_key ci: key-r"}, added...)},
		{name: "a key's budgets changed to another", file: edit(`{"id": "key-own", "max_limit": 10, "reset_duration": "1d"}`, `{"id": "key-new", "max_limit": 10, "reset_duration": "1d"}`, `"name": "ci",`, `"name": "ci", "description": "edited",`),
			law: append([]string{"virtual_key ci: key-own"}, added...)},
		{name: "a key's provider without its caps", file: edit(`, "rate_limit_id": "key-openai-r", "budgets": [{"id": "key-openai-own", "max_limit": 10, "reset_duration": "1d"}]`, ``),
			split: []string{"virtual_key ci provider openai: key-openai-r"},
			law:   append([]string{"virtual_key ci provider openai: key-openai-own", "virtual_key ci provider openai: key-openai-r"}, added...)},
		{name: "a key without its provider", file: edit(`"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1, "rate_limit_id": "key-openai-r", "budgets": [{"id": "key-openai-own", "max_limit": 10, "reset_duration": "1d"}]}]`, `"provider_configs": []`),
			split: []string{"virtual_key ci provider openai: added-ci-openai", "virtual_key ci provider openai: key-openai-own", "virtual_key ci provider openai: key-openai-r"},
			law:   append([]string{"virtual_key ci provider openai: key-openai-own", "virtual_key ci provider openai: key-openai-r"}, added...)},
		{name: "keys, teams and customers dropped", file: edit(`"virtual_keys": [{"id": "ci"`, `"virtual_keys": [], "was": [{"id": "ci"`, `"teams": [{`, `"teams": [], "were": [{`, `"customers": [{`, `"customers": [], "had": [{`, `, "virtual_key_id": "ci"`, ``, `, "team_id": "ml"`, ``, `"model_configs": [{"id": "model", "model_name": "gpt-4o", "provider": "openai", "budget_ids": ["model-b"], "rate_limit_id": "model-r"}, {"id": "tier", "model_name": "*", "scope": "virtual_key", "scope_id": "cc", "budget_ids": ["tier-b"], "rate_limit_id": "tier-r"}]`, `"model_configs": []`),
			law: append([]string{"customer cu: customer-b", "customer cu: customer-r", "global provider openai model gpt-4o: model-b", "global provider openai model gpt-4o: model-r", "team ml: team-b", "team ml: team-own", "team ml: team-r", "virtual_key cc: tier-b", "virtual_key cc: tier-r", "virtual_key ci provider openai: key-openai-own", "virtual_key ci provider openai: key-openai-r", "virtual_key ci: key-b", "virtual_key ci: key-own", "virtual_key ci: key-r"}, added...)},
	} {
		for mode, gone := range map[string][]string{SourceOfTruthSplit: c.split, SourceOfTruthConfigJSON: c.law} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				log := initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				var stored, after *configstore.GovernanceConfig
				f.start(startWithEveryCap, func(config *Config) {
					addLimitsBesideTheFile(t, config)
					stored = governanceOf(t, config)
				})
				data := fileAgainst(t, mode, c.file, stored)
				set, err := declaredLimits(data, stored, nil, nil, nil, t.Logf, t.Logf)
				require.NoError(t, err)
				f.start(c.file, func(config *Config) { after = governanceOf(t, config) })
				require.Empty(t, log.fatals)

				declares := func(held storedCap) bool {
					return slices.ContainsFunc(set.Limits, func(l fileLimit) bool {
						return slices.ContainsFunc(l.Rows, func(r tables.TableLimitV2Row) bool { return r.Kind == held.row.Kind && r.V2ID == held.row.V2ID })
					})
				}
				var removes, removed []string
				left := storedCaps(t, after)
				for _, held := range storedCaps(t, stored) {
					owner, modelConfig := entriesEdited(t, stored, data, held.place)
					if !declares(held) && !set.keeps(held.place, held.row, owner, modelConfig, false) {
						removes = append(removes, held.String())
					}
					if !slices.ContainsFunc(left, func(l storedCap) bool { return l.String() == held.String() }) {
						removed = append(removed, held.String())
					}
				}
				assert.ElementsMatch(t, gone, removes, "what the file says")
				assert.ElementsMatch(t, gone, removed, "what the start does")
			})
		}
	}
}

// A key's switch reaches a limit of the key on a model only when the switch changes. Otherwise the limit has the calendar
// setting of its own model config, also when that states no cap any more, or keeps the one it has when the file no longer
// lists model configs. Where the key's own entry sets limits, a model config in the file still decides first.
func TestAKeysCalendarSwitchLeavesItsModelConfigsSettingAlone(t *testing.T) {
	initTestLogger()
	model := func(aligned bool, more string) string {
		return fmt.Sprintf(`"model_configs": [{"id": "m", "scope": "virtual_key", "scope_id": "ci", "model_name": "gpt-4o", "calendar_aligned": %v%s}]`, aligned, more)
	}
	key := func(aligned bool) string {
		return fmt.Sprintf(`"virtual_keys": [{"id": "ci", "name": "ci %[1]v", "value": "sk-bf-ci", "calendar_aligned": %[1]v, "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "budgets": [{"id": "p", "max_limit": 10, "reset_duration": "1d"}]}]}]`, aligned)
	}
	provider := `"model_configs": [{"id": "m", "scope": "virtual_key", "scope_id": "ci", "model_name": "*", "provider": "openai"}]`
	budget := `"budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d"}]`
	onModel, onProvider := ownerPlace(tables.ModelConfigScopeVirtualKey, "ci"), ownerPlace(tables.ModelConfigScopeVirtualKey, "ci")
	onModel.Model, onProvider.Provider = "gpt-4o", "openai"
	for _, tc := range []struct {
		name, mode string
		files      []string
		place      tables.LimitPlace
		want       []bool // after each start
	}{
		{"the file stops listing model configs", SourceOfTruthConfigJSON, []string{
			budget + "," + key(false) + "," + model(true, `, "budget_ids": ["b"]`), budget + "," + key(false), budget + "," + key(true), budget + "," + key(false)}, onModel, []bool{true, true, true, false}},
		{"the model config states no cap any more", SourceOfTruthSplit, []string{
			budget + "," + key(false) + "," + model(true, `, "budget_ids": ["b"]`), budget + "," + key(false) + "," + model(true, "")}, onModel, []bool{true, true}},
		{"the file stops listing keys", SourceOfTruthConfigJSON, []string{key(true) + "," + provider, provider}, onProvider, []bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: tc.mode}
			for i, sections := range tc.files {
				f.start("{"+sections+"}", func(config *Config) {
					var limits []tables.TableLimit
					require.NoError(t, config.ConfigStore.DB().Where("scope = ?", tables.ModelConfigScopeVirtualKey).Find(&limits).Error)
					at := slices.IndexFunc(limits, func(l tables.TableLimit) bool { return storedPlace(&l) == tc.place })
					require.NotEqual(t, -1, at, "start %d: no limit at %s", i+1, tc.place)
					require.Equal(t, tc.want[i], limits[at].CalendarAligned, "start %d", i+1)
				})
			}
		})
	}
}

// TestWindowsAFileMoves checks which stored windows are in the way of the limits a file declares: those whose ID it gives
// to another place, and not those that stay or whose limit moves as a whole.
func TestWindowsAFileMoves(t *testing.T) {
	initTestLogger()
	set, err := declaredLimits(fileAgainst(t, SourceOfTruthSplit, `{
		"budgets": [{"id": "stays", "max_limit": 1, "reset_duration": "1d"}, {"id": "with-its-limit", "max_limit": 1, "reset_duration": "1d"}, {"id": "from-a-key", "max_limit": 1, "reset_duration": "1h"}],
		"model_configs": [{"id": "m", "model_name": "gpt-4o", "budget_ids": ["with-its-limit"]}, {"id": "n", "model_name": "gpt-4", "budget_ids": ["from-a-key"]}],
		"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [{"id": "stays", "max_limit": 1, "reset_duration": "1d"}, {"id": "new", "max_limit": 1, "reset_duration": "1M"}],
			"rate_limit": {"id": "r", "token_max_limit": 9, "token_reset_duration": "1w"},
			"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "budgets": [{"id": "to-its-provider", "max_limit": 1, "reset_duration": "1d"}]}]}]}`, configuredProviders()),
		configuredProviders(), nil, nil, nil, t.Logf, t.Logf)
	require.NoError(t, err)
	ci, model := "ci", func(name string) tables.LimitPlace {
		return tables.LimitPlace{Scope: tables.ModelConfigScopeGlobal, Model: name}
	}
	key := ownerPlace(tables.ModelConfigScopeVirtualKey, ci)
	provider := key
	provider.Provider = "openai"
	moved := set.movedWindows(
		[]tables.TableLimit{{ID: "of-the-key", Scope: key.Scope, ScopeID: &ci, Model: key.Model}, {ID: "m", Scope: tables.ModelConfigScopeGlobal, Model: "gpt-3.5"}},
		[]tables.TableLimitWindow{{ID: "stays", LimitID: "of-the-key"}, {ID: "to-its-provider", LimitID: "of-the-key"}, {ID: "from-a-key", LimitID: "of-the-key"},
			{ID: "undeclared", LimitID: "of-the-key"}, {ID: "with-its-limit", LimitID: "m"}})
	assert.Equal(t, []movedWindow{{ID: "from-a-key", From: key, To: model("gpt-4")}, {ID: "to-its-provider", From: key, To: provider}}, moved)
	assert.Empty(t, set.movedWindows(nil, nil))
}

// TestCapsAFileHasNoSayIn checks the stored caps a start keeps whatever the file leaves out: those of a scope a file
// cannot limit, of a protected key and of a key an access profile limits. Caps set since the upgrade, which no v2 row
// names, are the file's to remove as any other.
func TestCapsAFileHasNoSayIn(t *testing.T) {
	initTestLogger()
	stored := configuredProviders()
	stored.VirtualKeys = []tables.TableVirtualKey{{ID: "ci", Name: "ci"}}
	file := fileAgainst(t, SourceOfTruthConfigJSON, `{"budgets": [], "rate_limits": [], "providers": [], "model_configs": [], "virtual_keys": []}`, stored)
	is := func(_, id string) bool { return id == "ci" }
	for _, c := range []struct {
		name      string
		place     tables.LimitPlace
		protected map[string]bool
		governed  func(scope, scopeID string) bool
		want      bool
	}{
		{name: "a scope of another owner", place: ownerPlace("another", "a"), want: true},
		{name: "a protected key", place: ownerPlace(tables.ModelConfigScopeVirtualKey, "ci"), protected: map[string]bool{"ci": true}, want: true},
		{name: "a key with an access profile", place: ownerPlace(tables.ModelConfigScopeVirtualKey, "ci"), governed: is, want: true},
		{name: "a dropped key", place: ownerPlace(tables.ModelConfigScopeVirtualKey, "ci")},
		{name: "a model", place: tables.LimitPlace{Scope: tables.ModelConfigScopeGlobal, Model: "gpt-4o"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			set, err := declaredLimits(file, stored, c.protected, c.governed, nil, t.Logf, t.Logf)
			require.NoError(t, err)
			for _, kind := range []string{"budget", "rate_limit"} {
				assert.Equal(t, c.want, set.keeps(c.place, tables.TableLimitV2Row{Kind: kind}, false, false, false), kind)
			}
		})
	}
}

// TestADescribedOwnersLimitsAreStoredWithWindows checks that the description of a kind of owner is all that decides how its
// limits are stored: described with windows, a team's and a customer's entries become limits with windows, which a start on
// the same file leaves alone, an edited cap changes in place, and an entry that is left out takes along. A budget a team's
// entry states itself is only made from it (keepsBudgets).
func TestADescribedOwnersLimitsAreStoredWithWindows(t *testing.T) {
	was := slices.Clone(limitOwners)
	t.Cleanup(func() { limitOwners = was })
	limitOwners = slices.Clone(limitOwners)
	for i := range limitOwners {
		limitOwners[i].windows = true
	}
	file := func(cap int) string {
		return fmt.Sprintf(`{
	"budgets": [{"id": "listed", "max_limit": %[1]d, "reset_duration": "1M", "team_id": "ml"}, {"id": "linked", "max_limit": %[1]d, "reset_duration": "1M"}],
	"rate_limits": [{"id": "team-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}, {"id": "customer-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}],
	"teams": [{"id": "ml", "name": "ml %[1]d", "rate_limit_id": "team-rate", "budgets": [{"id": "own", "max_limit": %[1]d, "reset_duration": "1d"}]}],
	"customers": [{"id": "acme", "name": "acme", "budget_id": "linked", "rate_limit_id": "customer-rate"}]
}`, cap)
	}
	team := func(cap, cost, tokens int) []string {
		return []string{fmt.Sprintf("listed %d/1M used %d", cap, cost), fmt.Sprintf("own 10/1d used %d", cost), fmt.Sprintf("team-rate %d tokens/1h used %d", cap, tokens)}
	}
	customer := func(cap, cost, tokens int) []string {
		return []string{fmt.Sprintf("customer-rate %d tokens/1h used %d", cap, tokens), fmt.Sprintf("linked %d/1M used %d", cap, cost)}
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			require.Equal(t, map[string][]string{"ml: *": team(10, 0, 0), "acme: *": customer(10, 0, 0)}, f.start(file(10), func(config *Config) { useLimits(t, config) }))
			require.Equal(t, map[string][]string{"ml: *": team(10, 3, 4), "acme: *": customer(10, 3, 4)}, f.start(file(10), nil), "the same file again")
			require.Equal(t, map[string][]string{"ml: *": team(20, 3, 4), "acme: *": customer(20, 3, 4)}, f.start(file(20), func(config *Config) {
				var rows int64
				for _, table := range []any{&tables.TableBudget{}, &tables.TableRateLimit{}} {
					require.NoError(t, config.ConfigStore.DB().Model(table).Count(&rows).Error)
					require.Zero(t, rows, "a cap was written as a row of its own")
				}
			}), "edited caps")
			want := map[string][]string{"ml: *": team(20, 3, 4), "acme: *": customer(20, 3, 4)}
			if mode == SourceOfTruthConfigJSON {
				delete(want, "acme: *")
			}
			dropped := strings.Replace(strings.Replace(file(20), `"customers": [{`, `"customers": [], "were": [{`, 1), `, {"id": "linked", "max_limit": 20, "reset_duration": "1M"}`, ``, 1)
			require.Equal(t, want, f.start(dropped, nil), "the customer left out")
		})
	}
}
