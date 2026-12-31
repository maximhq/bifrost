package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// These tests state what the limits written in config.json become when a gateway starts on it. The text of
// the files is what deployments have, so it is written out here rather than built from Go values; where a
// limit is stored is known to storedLimits, useLimits and editLimits alone.

// limitFile starts a gateway on config.json text and reads back which limits it then has.
type limitFile struct {
	t             *testing.T
	dir           string
	sourceOfTruth string
	moreProviders []string // configured beside openai
}

// start boots with this governance section, runs then on the running gateway, closes it, and returns the
// limits stored at each place after the boot.
func (f *limitFile) start(governance string, then func(*Config)) map[string][]string {
	f.t.Helper()
	f.write(governance)
	config, err := LoadConfig(context.Background(), f.dir)
	require.NoError(f.t, err)
	defer config.Close(context.Background())
	limits := storedLimits(f.t, config)
	if then != nil {
		then(config)
	}
	return limits
}

// write makes the config.json with this governance section.
func (f *limitFile) write(governance string) {
	f.t.Helper()
	require.True(f.t, json.Valid([]byte(governance)), governance)
	providers := map[string]providerFileEntry{}
	for i, name := range append([]string{"openai"}, f.moreProviders...) {
		id := fmt.Sprintf("key-%d", i+1)
		providers[name] = providerFileEntry{Keys: []schemas.Key{{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-test"), Weight: 1}}}
	}
	createConfigFile(f.t, f.dir, makeConfigDataWithProvidersAndDir(providers, f.dir))
	path := filepath.Join(f.dir, "config.json")
	file, err := os.ReadFile(path)
	require.NoError(f.t, err)
	var sections map[string]any
	require.NoError(f.t, json.Unmarshal(file, &sections))
	sections["governance"] = json.RawMessage(governance)
	if f.sourceOfTruth != "" {
		sections["source_of_truth"] = f.sourceOfTruth
	}
	file, err = json.Marshal(sections)
	require.NoError(f.t, err)
	require.NoError(f.t, os.WriteFile(path, file, 0644))
}

// storedLimits lists the caps stored at each place as "ID cap/period used usage". Those of a limit are each under the ID its
// entry in the file has; a provider's own are the ones its providers entry links.
func storedLimits(t *testing.T, config *Config) map[string][]string {
	t.Helper()
	db := config.ConfigStore.DB()
	out := map[string][]string{}
	placeOf := func(scopeID, provider *string, model string) string {
		place := model
		if provider != nil {
			place += " on " + *provider
		}
		if scopeID != nil {
			place = *scopeID + ": " + place
		}
		return place
	}
	var limits []tables.TableLimit
	require.NoError(t, db.Find(&limits).Error)
	for _, limit := range limits {
		var windows []tables.TableLimitWindow
		require.NoError(t, db.Where("limit_id = ?", limit.ID).Find(&windows).Error)
		var rows []tables.TableLimitV2Row
		require.NoError(t, db.Where("limit_id = ?", limit.ID).Order("v2_id").Find(&rows).Error)
		for _, w := range windows {
			var counter tables.TableLimitCounter
			require.NoError(t, db.Where("window_id = ?", w.ID).Limit(1).Find(&counter).Error)
			if w.UsageResetAt != nil && (counter.UsageResetAt == nil || counter.UsageResetAt.Before(*w.UsageResetAt)) {
				counter = tables.TableLimitCounter{} // left from an earlier window with this ID, and cleared
			}
			// named is the entry the window's cap of this kind came from, the window itself for none.
			named := func(kind string, of func(tables.TableLimitV2Row) *string) (string, string) {
				for _, row := range rows {
					if id := of(row); row.Kind == kind && id != nil && *id == w.ID {
						if row.Link == tables.V2LinkConfigProvider {
							return row.V2ID, *limit.Provider
						}
						return row.V2ID, placeOf(limit.ScopeID, limit.Provider, limit.Model)
					}
				}
				return w.ID, placeOf(limit.ScopeID, limit.Provider, limit.Model)
			}
			if w.MaxCost != nil {
				id, place := named(tables.V2KindBudget, func(row tables.TableLimitV2Row) *string { return row.WindowID })
				out[place] = append(out[place], fmt.Sprintf("%s %v/%s used %v", id, *w.MaxCost, w.ResetPeriod, counter.Cost))
			}
			if w.MaxTokens != nil {
				id, place := named(tables.V2KindRateLimit, func(row tables.TableLimitV2Row) *string { return row.TokenWindowID })
				out[place] = append(out[place], fmt.Sprintf("%s %d tokens/%s used %d", id, *w.MaxTokens, w.ResetPeriod, counter.Tokens))
			}
		}
	}
	for _, caps := range out {
		slices.Sort(caps)
	}
	return out
}

// limitFileText is the governance section of a file that limits the openai provider, gpt-4o there, a key
// and the key's openai, each to cap cost and cap tokens. The key and its openai name one rate limit,
// which the key has.
// budgets says how the key and its openai state their budgets: "listed", "empty", or "left out".
// description is the key's own.
func limitFileText(cap int, budgets, description string) string {
	key, provider := "", ""
	switch budgets {
	case "listed":
		key = fmt.Sprintf(`"budgets": [{"id": "key-day", "max_limit": %[1]d, "reset_duration": "1d"}, {"id": "key-month", "max_limit": %[1]d, "reset_duration": "1M"}],`, cap)
		provider = fmt.Sprintf(`"budgets": [{"id": "key-openai", "max_limit": %d, "reset_duration": "1M"}],`, cap)
	case "empty":
		key, provider = `"budgets": [],`, `"budgets": [],`
	}
	return fmt.Sprintf(`{
	"budgets": [
		{"id": "provider-budget", "max_limit": %[1]d, "reset_duration": "1M"},
		{"id": "model-budget", "max_limit": %[1]d, "reset_duration": "1M"}
	],
	"rate_limits": [
		{"id": "provider-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"},
		{"id": "model-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"},
		{"id": "shared-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}
	],
	"providers": [{"name": "openai", "budget_id": "provider-budget", "rate_limit_id": "provider-rate"}],
	"model_configs": [{"id": "model-limit", "model_name": "gpt-4o", "provider": "openai", "budget_ids": ["model-budget"], "rate_limit_id": "model-rate"}],
	"virtual_keys": [{"id": "ci", "name": "ci", "description": %[2]q, "value": "sk-bf-limit-file", "is_active": true, %[3]s "rate_limit_id": "shared-rate",
		"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1, %[4]s "rate_limit_id": "shared-rate"}]}]
}`, cap, description, key, provider)
}

// fileLimits is what the limits of limitFileText read after a start: the caps of the top-level sections
// and of the shared rate limit, and those of the key's budgets, nil budgets being none.
func fileLimits(cap int, keyBudgets *int) map[string][]string {
	limits := map[string][]string{
		"openai":           {fmt.Sprintf("provider-budget %d/1M used 3", cap), fmt.Sprintf("provider-rate %d tokens/1h used 4", cap)},
		"gpt-4o on openai": {fmt.Sprintf("model-budget %d/1M used 3", cap), fmt.Sprintf("model-rate %d tokens/1h used 4", cap)},
		"ci: *":            {fmt.Sprintf("shared-rate %d tokens/1h used 4", cap)},
	}
	if keyBudgets != nil {
		limits["ci: *"] = append([]string{fmt.Sprintf("key-day %d/1d used 3", *keyBudgets), fmt.Sprintf("key-month %d/1M used 3", *keyBudgets)}, limits["ci: *"]...)
		limits["ci: * on openai"] = []string{fmt.Sprintf("key-openai %d/1M used 3", *keyBudgets)}
	}
	return limits
}

// useLimits gives every stored cap the usage fileLimits expects.
func useLimits(t *testing.T, config *Config) {
	t.Helper()
	db := config.ConfigStore.DB()
	var windows []tables.TableLimitWindow
	require.NoError(t, db.Find(&windows).Error)
	for _, w := range windows {
		counter := tables.TableLimitCounter{WindowID: w.ID, WindowStart: &w.CreatedAt}
		if w.MaxCost != nil {
			counter.Cost = 3
		}
		if w.MaxTokens != nil {
			counter.Tokens = 4
		}
		require.NoError(t, db.Create(&counter).Error)
	}
}

// backToVersion2 stores the limits of config as version 2 has them: a model config for each, with its budgets and rate
// limit, and the links of a provider's entry, each with the hash of its entry and the usage useLimits gives. The next
// start upgrades them.
func backToVersion2(t *testing.T, config *Config) {
	t.Helper()
	ctx, db, now := context.Background(), config.ConfigStore.DB(), time.Now()
	rows := &configstore.GovernanceConfig{}
	require.NoError(t, db.Select("name").Find(&rows.Providers).Error)
	limits, err := configstore.LockScopeLimits(ctx, db, nil, configstore.LimitModelConfigScopes()...)
	require.NoError(t, err)
	for i := range limits {
		showStoredLimit(&limits[i], rows, nil)
	}
	ofProvider, inUse := map[string]bool{}, map[string]bool{}
	for _, p := range rows.Providers {
		if p.BudgetID != nil {
			ofProvider[*p.BudgetID] = true
		}
	}
	for i := range rows.Budgets {
		if b := &rows.Budgets[i]; ofProvider[b.ID] {
			b.ModelConfigID = nil
		} else {
			inUse[*b.ModelConfigID] = true
		}
	}
	rows.ModelConfigs = slices.DeleteFunc(rows.ModelConfigs, func(mc tables.TableModelConfig) bool {
		return !inUse[mc.ID] && mc.ConfigHash == "" && mc.RateLimitID == nil // stands for a provider's own caps
	})
	for i := range rows.RateLimits {
		rl := &rows.RateLimits[i]
		rl.TokenLastReset, rl.RequestLastReset, rl.TokenCurrentUsage = now, now, 4
		require.NoError(t, db.Create(rl).Error)
	}
	for i := range rows.ModelConfigs {
		require.NoError(t, db.Omit("Budgets", "RateLimit").Create(&rows.ModelConfigs[i]).Error)
	}
	for i := range rows.Budgets {
		rows.Budgets[i].LastReset, rows.Budgets[i].CurrentUsage = now, 3
		require.NoError(t, db.Create(&rows.Budgets[i]).Error)
	}
	for _, p := range rows.Providers {
		require.NoError(t, db.Model(&tables.TableProvider{}).Where("name = ?", p.Name).
			UpdateColumns(map[string]any{"budget_id": p.BudgetID, "rate_limit_id": p.RateLimitID}).Error)
	}
	for _, of := range []any{&tables.TableLimitV2Row{}, &tables.TableLimitCounter{}, &tables.TableLimitWindow{}, &tables.TableLimit{}} {
		require.NoError(t, db.Where("1 = 1").Delete(of).Error)
	}
	require.NoError(t, db.Table("migrations").Where("id IN ?", []string{"convert_global_model_configs_to_limits", "drop_global_model_config_limit_keys",
		"convert_virtual_key_model_configs_to_limits", "drop_virtual_key_limit_keys"}).Delete(map[string]any{}).Error)
}

// editLimits does what the dashboard does to a file's limits: every cap set to 50, and a limit on
// gpt-4o-mini the file never declares.
func editLimits(t *testing.T, config *Config) {
	t.Helper()
	ctx, db := context.Background(), config.ConfigStore.DB()
	require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_cost IS NOT NULL").UpdateColumn("max_cost", 50).Error)
	require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_tokens IS NOT NULL").UpdateColumn("max_tokens", 50).Error)
	require.NoError(t, config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		_, err := config.ConfigStore.SaveLimit(ctx, tx, tables.ModelConfigScopeGlobal, "", "", configstore.PlacedLimit{Model: "gpt-4o-mini", NewID: "dashboard-limit", NewWindowsTakeTheirIDs: true,
			Config: tables.LimitConfig{Windows: []tables.LimitWindowConfig{{ID: "dashboard-budget", Reset: "1M", Cost: schemas.Ptr(7.0)}}}})
		return err
	}))
}

// What the limits in a file become over starts, in both modes. A start keeps the usage of every cap the
// file still names, and a second start on the same file changes nothing.
//
// With source_of_truth config.json the sections the file has decide on every start: a dashboard edit is
// undone, a limit the section does not name goes, and a key's budgets left out read as an empty list.
// Otherwise an entry is applied when it changed in the file since the last start: a dashboard edit stays
// until then, a limit the file never named stays, and a key's inline budgets are read again only when the
// rest of the key's entry changed, which adds and edits the ones it lists and clears none. A section left
// out of the file is not touched in either mode.
func TestLimitsInAFileFollowItAcrossStarts(t *testing.T) {
	initTestLogger()
	dashboard := []string{"dashboard-budget 7/1M used 0"}
	with := func(limits map[string][]string, place string, caps []string) map[string][]string {
		limits[place] = caps
		return limits
	}
	for _, tc := range []struct {
		name string
		// file is started on after one start on the original file and a dashboard edit.
		file             string
		split, fileIsLaw map[string][]string
	}{
		{"the file as it was", limitFileText(10, "listed", ""),
			with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard), fileLimits(10, schemas.Ptr(10))},
		{"every cap changed, the key's entry otherwise as it was", limitFileText(20, "listed", ""),
			with(fileLimits(20, schemas.Ptr(50)), "gpt-4o-mini", dashboard), fileLimits(20, schemas.Ptr(20))},
		{"every cap and the key's entry changed", limitFileText(20, "listed", "builds"),
			with(fileLimits(20, schemas.Ptr(20)), "gpt-4o-mini", dashboard), fileLimits(20, schemas.Ptr(20))},
		{"the key's budgets left out", limitFileText(10, "left out", "builds"),
			with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard), fileLimits(10, nil)},
		{"the key's budgets empty", limitFileText(10, "empty", "builds"),
			with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard), fileLimits(10, nil)},
		{"every section left out", `{}`,
			with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard), with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard)},
		{"every section empty", `{"budgets": [], "rate_limits": [], "providers": [], "model_configs": [], "virtual_keys": []}`,
			with(fileLimits(50, schemas.Ptr(50)), "gpt-4o-mini", dashboard), map[string][]string{}},
	} {
		for mode, want := range map[string]map[string][]string{"": tc.split, SourceOfTruthConfigJSON: tc.fileIsLaw} {
			t.Run("source_of_truth="+mode+"/"+tc.name, func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(limitFileText(10, "listed", ""), func(config *Config) { useLimits(t, config) })
				require.Equal(t, fileLimits(10, schemas.Ptr(10)), f.start(limitFileText(10, "listed", ""), func(config *Config) { editLimits(t, config) }), "the same file again")
				require.Equal(t, want, f.start(tc.file, nil))
				require.Equal(t, want, f.start(tc.file, nil), "started again on the same file")
			})
		}
	}
}

// TestAStartGoesOnWithoutWhatAnEntryNamesInVain checks an entry that names a budget, a rate limit or an owner that is gone,
// or a budget another entry has: each start says so in an ERROR line that names both, and has the other limits.
func TestAStartGoesOnWithoutWhatAnEntryNamesInVain(t *testing.T) {
	section := func(name string, entries ...string) string {
		return fmt.Sprintf("%q: [%s]", name, strings.Join(entries, ","))
	}
	budgets := func(ids ...string) string {
		var rows []string
		for i, id := range ids {
			rows = append(rows, fmt.Sprintf(`{"id": %q, "max_limit": %d, "reset_duration": "%dd"}`, id, 10*(i+1), i+1))
		}
		return section("budgets", rows...)
	}
	rates := func(ids ...string) string {
		var rows []string
		for _, id := range ids {
			rows = append(rows, fmt.Sprintf(`{"id": %q, "token_max_limit": 100, "token_reset_duration": "1h"}`, id))
		}
		return section("rate_limits", rows...)
	}
	config := func(more string) string {
		return section("model_configs", `{"id": "m", "model_name": "gpt-4o", `+more+`}`)
	}
	keys := func(id, more string) string {
		return section("virtual_keys", fmt.Sprintf(`{"id": %q, "name": %q, "value": "sk-bf-%s"%s}`, id, id, id, more))
	}
	const both, ofKey, provider = `"budget_ids": ["a", "b"], "rate_limit_id": "r"`, `"scope": "virtual_key", "scope_id": "ci", `, `"providers": [{"name": "openai", "budget_id": "b"}]`
	for _, tc := range []struct {
		name, mode    string
		first, second []string
		want          map[string][]string // storedLimits after each start with second
		errors        []string
	}{
		{"a model config's budget is gone", SourceOfTruthConfigJSON, []string{budgets("a", "b"), rates("r"), config(both)}, []string{budgets("a"), rates("r"), config(both)},
			map[string][]string{"gpt-4o": {"a 10/1d used 3", "r 100 tokens/1h used 4"}}, []string{`model config "m" (global model gpt-4o) names budget "b"`}},
		{"a model config's rate limit is gone", SourceOfTruthConfigJSON, []string{budgets("a", "b"), rates("r"), config(both)}, []string{budgets("a", "b"), rates(), config(both)},
			map[string][]string{"gpt-4o": {"a 10/1d used 3", "b 20/2d used 3"}}, []string{`model config "m" (global model gpt-4o) names rate limit "r"`}},
		{"both of a key's model config are gone", SourceOfTruthConfigJSON, []string{keys("ci", ""), budgets("a", "b"), rates("r"), config(ofKey + both)}, []string{keys("ci", ""), budgets("a"), rates(), config(ofKey + both)},
			map[string][]string{"ci: gpt-4o": {"a 10/1d used 3"}}, []string{`model config "m" (virtual_key ci model gpt-4o) names budget "b"`, `model config "m" (virtual_key ci model gpt-4o) names rate limit "r"`}},
		{"a provider's budget is gone", SourceOfTruthConfigJSON, []string{budgets("a", "b"), provider}, []string{budgets("a"), provider},
			map[string][]string{}, []string{`global provider openai names budget "b"`}},
		{"the key of a model config is gone", "", nil, []string{keys("cj", ""), budgets("a", "b"), rates("r"), config(ofKey + both)},
			map[string][]string{}, []string{`model config "m" names virtual key "ci"`}},
		{"the key of a model config is gone", SourceOfTruthConfigJSON, []string{keys("ci", ""), budgets("a", "b"), rates("r"), config(ofKey + both)}, []string{keys("cj", ""), budgets("a", "b"), rates("r"), config(ofKey + both)},
			map[string][]string{}, []string{`model config "m" names virtual key "ci"`}},
		{"a budget names a key and a model config", "", nil, []string{keys("ci", ""), config(`"provider": "openai"`), section("budgets", `{"id": "a", "max_limit": 10, "reset_duration": "1d", "virtual_key_id": "ci", "model_config_id": "m"}`)},
			map[string][]string{"ci: *": {"a 10/1d used 0"}}, nil},
		{"a budget names a key and a model config", SourceOfTruthConfigJSON, nil, []string{keys("ci", ""), config(`"provider": "openai"`), section("budgets", `{"id": "a", "max_limit": 10, "reset_duration": "1d", "virtual_key_id": "ci", "model_config_id": "m"}`)},
			map[string][]string{"ci: *": {"a 10/1d used 0"}}, nil},
		{"a budget names a model config whose key is gone", "", nil, []string{keys("cj", ""), config(ofKey + `"provider": "openai"`), section("budgets", `{"id": "a", "max_limit": 10, "reset_duration": "1d", "model_config_id": "m"}`)},
			map[string][]string{}, []string{`model config "m" names virtual key "ci"`}},
		{"a budget of a provider config there is none of", "", nil, []string{keys("cj", ""), section("budgets", `{"id": "a", "max_limit": 10, "reset_duration": "1d", "provider_config_id": 9}`)},
			map[string][]string{}, []string{`budget "a" names provider config 9`}},
		{"a provider names the budget a key's entry states", "", nil, []string{keys("ci", ", "+budgets("b")), provider},
			map[string][]string{"ci: *": {"b 10/1d used 0"}}, []string{`budget "b" for more than one owner: virtual_key ci has it, and global provider openai has no budget from it`}},
		{"a key and its model config name one rate limit", "", nil, []string{keys("ci", `, "rate_limit_id": "r"`), rates("r"), config(ofKey + `"rate_limit_id": "r"`)},
			map[string][]string{"ci: *": {"r 100 tokens/1h used 0"}}, nil},
		{"a key and its model config name one rate limit", SourceOfTruthConfigJSON, nil, []string{keys("ci", `, "rate_limit_id": "r"`), rates("r"), config(ofKey + `"rate_limit_id": "r"`)},
			map[string][]string{"ci: *": {"r 100 tokens/1h used 0"}}, nil},
		{"a provider names a budget of a model config", "", nil, []string{budgets("a", "b"), rates("r"), config(both), provider},
			map[string][]string{"gpt-4o": {"a 10/1d used 0", "b 20/2d used 0", "r 100 tokens/1h used 0"}}, []string{`budget "b" for more than one owner: global model gpt-4o has it, and global provider openai has no budget from it`}},
	} {
		t.Run("source_of_truth="+tc.mode+"/"+tc.name, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: tc.mode}
			if tc.first != nil {
				f.start("{"+strings.Join(tc.first, ",")+"}", func(config *Config) { useLimits(t, config) })
			}
			for range 2 {
				log := initTestLogger() // a start that fails says so as a fatal line, which ends the process
				require.Equal(t, tc.want, f.start("{"+strings.Join(tc.second, ",")+"}", nil))
				require.Empty(t, log.Fatals())
				for _, line := range tc.errors {
					require.Contains(t, strings.Join(log.Errors(), " "), line)
				}
			}
		})
	}
}

// A start refuses a file in which a model's or provider's limit names a budget or rate limit another owner has, or one
// that does not exist, and says which.
func TestAFileNamingALimitTwiceIsRefused(t *testing.T) {
	const budget, rate = `"budgets": [{"id": "b", "max_limit": 5, "reset_duration": "1d"%s}]`, `"rate_limits": [{"id": "r", "token_max_limit": 5, "token_reset_duration": "1h"}]`
	owned := func(owner string) string { return fmt.Sprintf(budget, owner) }
	for _, tc := range []struct{ name, file, want string }{
		{"a budget of two model configs", `{` + owned("") + `, "model_configs": [{"id": "one", "model_name": "gpt-4o", "budget_id": "b"}, {"id": "two", "model_name": "gpt-5", "budget_id": "b"}]}`,
			`budget_id "b" is already linked to model config`},
		{"a rate limit of two model configs", `{` + rate + `, "model_configs": [{"id": "one", "model_name": "gpt-4o", "rate_limit_id": "r"}, {"id": "two", "model_name": "gpt-5", "rate_limit_id": "r"}]}`,
			`rate_limit_id "r" is already linked to model config`},
		{"a budget of a model config and a provider", `{` + owned("") + `, "model_configs": [{"id": "one", "model_name": "gpt-4o", "budget_id": "b"}], "providers": [{"name": "openai", "budget_id": "b"}]}`,
			`budget_id "b" is already linked to`},
		{"a rate limit of a model config and a provider", `{` + rate + `, "model_configs": [{"id": "one", "model_name": "gpt-4o", "rate_limit_id": "r"}], "providers": [{"name": "openai", "rate_limit_id": "r"}]}`,
			`rate_limit_id "r" is already linked to`},
		{"a rate limit of a team and a model config", `{` + rate + `, "teams": [{"id": "team", "name": "team", "rate_limit_id": "r"}], "model_configs": [{"id": "one", "model_name": "gpt-4o", "rate_limit_id": "r"}]}`,
			`rate_limit_id "r" is already linked to team "team"; cannot link to model config "one"`},
		{"a team's budget on a model config", `{` + owned(`, "team_id": "team"`) + `, "teams": [{"id": "team", "name": "team"}], "model_configs": [{"id": "one", "model_name": "gpt-4o", "budget_ids": ["b"]}]}`,
			`budget_id "b" is already owned by another governance entity and cannot be linked to model config "one"`},
		{"a budget there is none of", `{"model_configs": [{"id": "one", "model_name": "gpt-4o", "budget_ids": ["b"]}]}`,
			`budget_id "b" referenced by model config "one" does not exist`},
		{"a rate limit there is none of", `{"providers": [{"name": "openai", "rate_limit_id": "r"}]}`,
			`rate_limit_id "r" referenced by provider "openai" does not exist`},
		{"a provider there is none of", `{` + owned("") + `, "providers": [{"name": "groq", "budget_id": "b"}]}`,
			`failed to create provider governance mapping for groq: no provider row found`},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run("source_of_truth="+mode+"/"+tc.name, func(t *testing.T) {
				log := initTestLogger() // a start that fails says so as a fatal line, which ends the process
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(tc.file, nil)
				require.Contains(t, strings.Join(log.Fatals(), " "), tc.want)
			})
		}
	}
}

// TestACapWithoutAPeriodIsRefused checks a file that gives a cap no period: a start refuses it in governance.budgets, in
// governance.rate_limits and in a new entry, and says which it is. Where a start goes on, an ERROR line names the cap and
// what the entry had stays. A period of "never" is one, and a cap that was stored without a period goes on counting.
func TestACapWithoutAPeriodIsRefused(t *testing.T) {
	const tokens, requests, noPeriod = `"token_max_limit": 100`, `"request_max_limit": 5`, `"max_limit": 10`
	listed := func(section, caps, more string) string {
		return fmt.Sprintf(`{"%s": [{"id": "x", %s}], %s}`, section, caps, more)
	}
	config := func(more string) string { return `"model_configs": [{"id": "m", "model_name": "gpt-4o"` + more + `}]` }
	key := func(id, more string) string {
		return fmt.Sprintf(`"virtual_keys": [{"id": %q, "name": %q, "value": "sk-bf-%s"%s}]`, id, id, id, more)
	}
	onProvider := func(more string) string { return `, "provider_configs": [{"provider": "openai"` + more + `}]` }
	const ownTokens, ownBudget = `, "rate_limit": {"id": "x", ` + tokens + `}`, `, "budgets": [{"id": "x", ` + noPeriod + `}]`
	// With these a file that decides removes each cap that no entry states.
	const empty = `"budgets": [], "rate_limits": [], `
	both := []string{"", SourceOfTruthConfigJSON}
	for _, tc := range []struct {
		name          string
		modes         []string
		first, second string
		refused       string
		want          map[string][]string // storedLimits after a start with second that goes on
		line          string
	}{
		{"a model's listed token cap", both, "", listed("rate_limits", tokens, config(`, "rate_limit_id": "x"`)), `rate limit "x": token_reset_duration is required when token_max_limit is set`, nil, ""},
		{"a provider's listed request cap", both, "", listed("rate_limits", requests, `"providers": [{"name": "openai", "rate_limit_id": "x"}]`), `rate limit "x": request_reset_duration is required when request_max_limit is set`, nil, ""},
		{"a model's listed budget", both, "", listed("budgets", noPeriod, config(`, "budget_ids": ["x"]`)), `budget "x": invalid reset duration format`, nil, ""},
		{"a listed token cap loses its period", both, listed("rate_limits", tokens+`, "token_reset_duration": "1h"`, config(`, "rate_limit_id": "x"`)), listed("rate_limits", tokens, config(`, "rate_limit_id": "x"`)), `rate limit "x": token_reset_duration is required`, nil, ""},
		{"a new model config's own token cap", both, "", `{` + config(`, "rate_limit": {"id": "x", `+tokens+`}`) + `}`, `the rate limit of model config "m": token_reset_duration is required`, nil, ""},
		{"a new model config's own budget", both, "", `{` + config(`, "budgets": [{"id": "x", `+noPeriod+`}]`) + `}`, `budget "x" of model config "m": invalid reset duration format`, nil, ""},
		{"a model config gets a token cap of its own", []string{SourceOfTruthConfigJSON}, listed("budgets", noPeriod+`, "reset_duration": "1d"`, config(`, "budget_ids": ["x"]`)),
			listed("budgets", noPeriod+`, "reset_duration": "1d"`, config(`, "budget_ids": ["x"], "rate_limit": {"id": "r", `+tokens+`}`)), "",
			map[string][]string{"gpt-4o": {"x 10/1d used 3"}}, `the rate limit of model config "m" is left out: token_reset_duration is required`},
		{"a model config's own caps lose their periods", []string{SourceOfTruthConfigJSON}, "{" + empty + config(`, "budgets": [{"id": "x", `+noPeriod+`, "reset_duration": "1d"}], "rate_limit": {"id": "r", `+tokens+`, "token_reset_duration": "1h"}`) + `}`,
			`{` + empty + config(`, "budgets": [{"id": "x", `+noPeriod+`}], "rate_limit": {"id": "r", `+tokens+`}`) + `}`, "",
			map[string][]string{"gpt-4o": {"r 100 tokens/1h used 4", "x 10/1d used 3"}}, `budget "x" of model config "m" stays as it was: invalid reset duration format`},
		{"a cap that never resets", both, "", listed("rate_limits", tokens+`, "token_reset_duration": "never"`, config(`, "rate_limit_id": "x"`)), "", map[string][]string{"gpt-4o": {"x 100 tokens/never used 0"}}, ""},
		{"a key's listed token cap", both, "", listed("rate_limits", tokens, key("ci", `, "rate_limit_id": "x"`)), `rate limit "x": token_reset_duration is required`, nil, ""},
		{"a new key's own token cap", both, `{` + key("ci", "") + `}`, `{` + key("cj", ownTokens) + `}`, `the rate limit of virtual key "cj": token_reset_duration is required`, nil, ""},
		{"a new key's own budget", both, `{` + key("ci", "") + `}`, `{` + key("cj", ownBudget) + `}`, `budget "x" of virtual key "cj": invalid reset duration format`, nil, ""},
		{"a changed key's own budget", both, `{` + key("ci", "") + `}`, `{` + key("ci", ownBudget+`, "description": "changed"`) + `}`, `budget "x" of virtual key "ci": invalid reset duration format`, nil, ""},
		{"the own token cap of a key's new provider", both, `{` + key("ci", "") + `}`, `{` + key("ci", onProvider(ownTokens)) + `}`, `the rate limit of virtual key "ci" on provider openai: token_reset_duration is required`, nil, ""},
		{"a changed key gets a token cap of its own", both, `{` + key("ci", `, "budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d"}]`) + `}`,
			`{` + key("ci", `, "description": "changed", "budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d"}]`+ownTokens) + `}`, "",
			map[string][]string{"ci: *": {"b 10/1d used 3"}}, `the rate limit of virtual key "ci" is left out: token_reset_duration is required`},
		{"a changed key's own token cap loses its period", both, `{` + empty + key("ci", `, "rate_limit": {"id": "x", `+tokens+`, "token_reset_duration": "1h"}`) + `}`, `{` + empty + key("ci", `, "description": "changed"`+ownTokens) + `}`, "",
			map[string][]string{"ci: *": {"x 100 tokens/1h used 4"}}, `the rate limit of virtual key "ci" stays as it was: token_reset_duration is required`},
		{"the own token cap of a changed key's provider loses its period", both, `{` + empty + key("ci", onProvider(`, "rate_limit": {"id": "x", `+tokens+`, "token_reset_duration": "1h"}`)) + `}`,
			`{` + empty + key("ci", `, "description": "changed"`+onProvider(`, "weight": 0.5`+ownTokens)) + `}`, "",
			map[string][]string{"ci: * on openai": {"x 100 tokens/1h used 4"}}, `the rate limit of virtual key "ci" on provider openai stays as it was: token_reset_duration is required`},
	} {
		for _, mode := range tc.modes {
			t.Run("source_of_truth="+mode+"/"+tc.name, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				if tc.first != "" {
					f.start(tc.first, func(config *Config) { useLimits(t, config) })
				}
				for start := range 2 {
					log := initTestLogger()
					got := f.start(tc.second, nil)
					if tc.refused != "" {
						require.Contains(t, strings.Join(log.Fatals(), " "), tc.refused)
						continue
					}
					require.Empty(t, log.Fatals())
					require.Equal(t, tc.want, got)
					if start == 0 || mode == SourceOfTruthConfigJSON { // else the entry is as the start before left it
						require.Contains(t, strings.Join(log.Errors(), " "), tc.line)
					}
				}
			})
		}
	}
	t.Run("stored without a period", func(t *testing.T) {
		initTestLogger()
		f := &limitFile{t: t, dir: createTempDir(t)}
		stored := listed("rate_limits", tokens, config(`, "rate_limit_id": "x"`))
		f.start(listed("rate_limits", tokens+`, "token_reset_duration": "1h"`, config(`, "rate_limit_id": "x"`)), func(config *Config) {
			backToVersion2(t, config)
			hash, err := configstore.GenerateRateLimitHash(tables.TableRateLimit{ID: "x", TokenMaxLimit: schemas.Ptr(int64(100))})
			require.NoError(t, err)
			require.NoError(t, config.ConfigStore.DB().Model(&tables.TableRateLimit{}).Where("id = ?", "x").
				UpdateColumns(map[string]any{"token_reset_duration": nil, "config_hash": hash, "token_current_usage": 4}).Error)
		})
		for range 2 {
			log := initTestLogger()
			require.Equal(t, map[string][]string{"gpt-4o": {"x 100 tokens/never used 4"}}, f.start(stored, nil))
			require.Empty(t, log.Fatals())
		}
	})
	for _, mode := range both { // the upgrade makes no limit of a model config without a cap and leaves its row
		t.Run("source_of_truth="+mode+"/of a model config that had no cap before the upgrade", func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			f.start("{}", func(config *Config) {
				require.NoError(t, config.ConfigStore.DB().Create(&tables.TableModelConfig{ID: "m", ModelName: "gpt-4o", Scope: "global"}).Error)
			})
			for range 2 {
				log := initTestLogger()
				own := `, "budgets": [{"id": "b", ` + noPeriod + `}], "rate_limit": {"id": "x", ` + tokens + `}`
				require.Empty(t, f.start(`{`+config(own)+`}`, nil))
				require.Empty(t, log.Fatals())
				require.Contains(t, strings.Join(log.Errors(), " "), `budget "b" of model config "m" is left out: invalid reset duration format`)
				require.Contains(t, strings.Join(log.Errors(), " "), `the rate limit of model config "m" is left out: token_reset_duration is required`)
			}
		})
	}
}

// A provider's own budget and rate limit, named in its config.json entry or stored that way before an upgrade, hold
// every request to the provider: alone, and beside a model config for all of the provider's models, where the lower cap
// of each period counts. The refusal reads as the dashboard's limit on the provider does, and routing leaves a spent
// provider out.
func TestAProviderWithABudgetAndARateLimitHoldsItsRequests(t *testing.T) {
	initTestLogger()
	tokens := func(id string, limit int64) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenMaxLimit: &limit, TokenResetDuration: schemas.Ptr("1h")}
	}
	alone := configstore.GovernanceConfig{
		Budgets:    []tables.TableBudget{{ID: "b-provider", MaxLimit: 10, ResetDuration: "1d"}},
		RateLimits: []tables.TableRateLimit{tokens("rl-provider", 5000)},
		Providers:  []tables.TableProvider{{Name: "openai", BudgetID: schemas.Ptr("b-provider"), RateLimitID: schemas.Ptr("rl-provider")}},
	}
	// The model config has the lower cost cap and the provider the lower token cap.
	beside := alone
	beside.Budgets = append(slices.Clone(alone.Budgets), tables.TableBudget{ID: "b-model", MaxLimit: 4, ResetDuration: "1d"})
	beside.RateLimits = append(slices.Clone(alone.RateLimits), tokens("rl-model", 9000))
	beside.ModelConfigs = []tables.TableModelConfig{{ID: "mc", ModelName: tables.ModelConfigAllModels, Provider: schemas.Ptr("openai"), BudgetIDs: []string{"b-model"}, RateLimitID: schemas.Ptr("rl-model")}}

	// inFile starts on a config.json with these entries.
	inFile := func(t *testing.T, gov configstore.GovernanceConfig) *Config {
		config, log := bootGovernance(t, createTempDir(t), "", gov, nil)
		require.Empty(t, log.Fatals())
		return config
	}
	// upgraded starts on a database that holds them as rows no step has moved yet.
	upgraded := func(t *testing.T, gov configstore.GovernanceConfig) *Config {
		ctx, dir := context.Background(), createTempDir(t)
		config, log := bootGovernance(t, dir, "", configstore.GovernanceConfig{}, nil)
		require.Empty(t, log.Fatals())
		db := config.ConfigStore.DB()
		require.NoError(t, db.Create(gov.Budgets).Error)
		require.NoError(t, db.Create(gov.RateLimits).Error)
		for i := range gov.ModelConfigs {
			require.NoError(t, db.Omit(clause.Associations).Create(&gov.ModelConfigs[i]).Error)
			require.NoError(t, db.Model(&tables.TableBudget{}).Where("id IN ?", gov.ModelConfigs[i].BudgetIDs).UpdateColumn("model_config_id", gov.ModelConfigs[i].ID).Error)
		}
		require.NoError(t, db.Model(&tables.TableProvider{}).Where("name = ?", "openai").
			UpdateColumns(map[string]any{"budget_id": "b-provider", "rate_limit_id": "rl-provider"}).Error)
		require.NoError(t, db.Table("migrations").Where("id IN ?", []string{"convert_global_model_configs_to_limits", "drop_global_model_config_limit_keys"}).Delete(map[string]any{}).Error)
		config.Close(ctx)
		config, log = bootGovernance(t, dir, "", configstore.GovernanceConfig{}, nil)
		require.Empty(t, log.Fatals())
		return config
	}

	for how, start := range map[string]func(*testing.T, configstore.GovernanceConfig) *Config{"in config.json": inFile, "in an upgraded database": upgraded} {
		for _, tc := range []struct {
			name string
			gov  configstore.GovernanceConfig
			cost float64
		}{{"alone", alone, 10}, {"beside a model config", beside, 4}} {
			for _, spent := range []struct {
				unit     string
				almost   governance.CounterUsage
				rest     governance.CounterUsage
				decision governance.Decision
				message  string
			}{
				{"cost", governance.CounterUsage{Cost: tc.cost - 1}, governance.CounterUsage{Cost: 1}, governance.DecisionBudgetExceeded,
					fmt.Sprintf("Budget exceeded: model_config * on openai budget exceeded: %.4f >= %.4f dollars", tc.cost, tc.cost)},
				{"tokens", governance.CounterUsage{Tokens: 4999}, governance.CounterUsage{Tokens: 1}, governance.DecisionTokenLimited, "model_config * on openai"},
			} {
				t.Run(how+"/"+tc.name+"/"+spent.unit, func(t *testing.T) {
					config := start(t, tc.gov)
					ctx, log := context.Background(), governance.NewMockLogger()
					store, err := governance.NewLocalGovernanceStore(ctx, log, config.ConfigStore, config.LiveStore, nil)
					require.NoError(t, err)
					plugin, err := governance.InitFromStore(ctx, &governance.Config{}, log, store, nil, nil, nil, config.LiveStore)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
					ask := func(provider schemas.ModelProvider) *schemas.BifrostError {
						t.Helper()
						request := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
						request.SetGrant(grant.New())
						req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: provider, Model: "gpt-4o"}}
						require.NoError(t, plugin.PreRequestHook(request, req))
						_, refused, err := plugin.PreLLMHook(request, req)
						require.NoError(t, err)
						if refused == nil {
							return nil
						}
						return refused.Error
					}
					routes := func(provider schemas.ModelProvider) governance.Decision {
						decision, _ := store.CheckProviderCandidateExclusion(schemas.NewBifrostContext(ctx, schemas.NoDeadline), nil, schemas.ProviderCandidate{Provider: string(provider)}, "gpt-4o")
						return decision
					}
					charge := func(used governance.CounterUsage) {
						limits := store.GlobalModelLimits(ctx, schemas.OpenAI, "gpt-4o")
						require.Len(t, limits, 1, "the two are one limit")
						store.ChargeLimits(ctx, limits, used)
					}

					charge(spent.almost)
					require.Nil(t, ask(schemas.OpenAI), "there is room left")
					require.Equal(t, governance.DecisionAllow, routes(schemas.OpenAI))
					charge(spent.rest)
					refused := ask(schemas.OpenAI)
					require.NotNil(t, refused)
					require.Contains(t, refused.Error.Message, spent.message)
					require.Equal(t, string(spent.decision), *refused.Type)
					require.Equal(t, spent.decision, routes(schemas.OpenAI))
					require.Nil(t, ask(schemas.Anthropic), "another provider is not held")
					require.Equal(t, governance.DecisionAllow, routes(schemas.Anthropic))
				})
			}
		}
	}
}

// A budget or rate limit config.json gives to another owner starts at zero there, whether it goes from a model's or a
// key's limit to a team or back, and also when a row with its ID is still stored from before the upgrade. It belongs to
// one owner only. Without a source_of_truth a budget that only names another owner stays where it is while its limit has
// it, so a key's and a team's move with the file in charge. What is stored of an older version stays as it is.
func TestABudgetAFileGivesToAnotherOwnerStartsAtZero(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	const model, key = "gpt-4o", "ci: *"
	file := func(from string, teams bool) configstore.GovernanceConfig {
		gov := configstore.GovernanceConfig{
			Budgets:      []tables.TableBudget{{ID: "b", MaxLimit: 10, ResetDuration: "1M"}, {ID: "b-stays", MaxLimit: 10, ResetDuration: "1d"}},
			RateLimits:   []tables.TableRateLimit{{ID: "rl", TokenMaxLimit: schemas.Ptr(int64(10)), TokenResetDuration: schemas.Ptr("1M")}},
			Teams:        []tables.TableTeam{{ID: "team", Name: "team"}},
			ModelConfigs: []tables.TableModelConfig{{ID: "mc", ModelName: "gpt-4o", BudgetIDs: []string{"b", "b-stays"}, RateLimitID: schemas.Ptr("rl")}},
		}
		if from == key {
			gov.ModelConfigs = nil
			gov.VirtualKeys = []tables.TableVirtualKey{{ID: "ci", Name: "ci", Value: *schemas.NewSecretVar("sk-bf-ci"), RateLimitID: schemas.Ptr("rl")}}
			gov.Budgets[0].VirtualKeyID, gov.Budgets[1].VirtualKeyID = schemas.Ptr("ci"), schemas.Ptr("ci")
		}
		if !teams {
			return gov
		}
		gov.Budgets[0].VirtualKeyID, gov.Budgets[0].TeamID, gov.Teams[0].RateLimitID = nil, schemas.Ptr("team"), schemas.Ptr("rl")
		gov.Teams[0].Name = "team with limits" // a team's hash leaves out its rate limit
		if from == key {
			gov.VirtualKeys[0].RateLimitID = nil
		} else {
			gov.ModelConfigs[0].BudgetIDs, gov.ModelConfigs[0].RateLimitID = []string{"b-stays"}, nil
		}
		return gov
	}
	for _, tc := range []struct{ from, mode string }{{model, ""}, {model, SourceOfTruthConfigJSON}, {key, SourceOfTruthConfigJSON}} {
		for _, kept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s/old rows=%t", tc.from, tc.mode, kept), func(t *testing.T) {
				dir := createTempDir(t)
				start := func(teams bool) *Config {
					t.Helper()
					config, log := bootGovernance(t, dir, tc.mode, file(tc.from, teams), nil)
					require.Empty(t, log.Fatals())
					return config
				}
				config := start(false)
				useLimits(t, config)
				if kept {
					db := config.ConfigStore.DB()
					budget := tables.TableBudget{ID: "b", MaxLimit: 10, ResetDuration: "1M", CurrentUsage: 9}
					require.NoError(t, db.Create(&tables.TableRateLimit{ID: "rl", TokenMaxLimit: schemas.Ptr(int64(10)), TokenResetDuration: schemas.Ptr("1M"), TokenCurrentUsage: 9}).Error)
					if tc.from == key {
						budget.VirtualKeyID = schemas.Ptr("ci")
						require.NoError(t, db.Model(&tables.TableVirtualKey{}).Where("id = ?", "ci").UpdateColumn("rate_limit_id", "rl").Error)
					} else {
						budget.ModelConfigID = schemas.Ptr("mc")
						require.NoError(t, db.Omit("Budgets", "RateLimit").Create(&tables.TableModelConfig{ID: "mc", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeGlobal, RateLimitID: schemas.Ptr("rl")}).Error)
					}
					require.NoError(t, db.Create(&budget).Error)
				}
				config.Close(ctx)

				for range 2 { // the second start on a file changes nothing
					config = start(true)
					team, err := config.ConfigStore.GetTeam(ctx, "team")
					require.NoError(t, err)
					require.NotNil(t, team.RateLimit)
					require.Zero(t, team.RateLimit.TokenCurrentUsage)
					require.Len(t, team.Budgets, 1)
					var rows []float64
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Pluck("current_usage", &rows).Error)
					if kept {
						require.Equal(t, []float64{9}, rows)
					} else {
						require.Empty(t, rows)
					}
					require.Equal(t, map[string][]string{tc.from: {"b-stays 10/1d used 3"}, "team: *": {"b 10/1M used 0", "rl 10 tokens/1M used 0"}}, storedLimits(t, config))
					config.Close(ctx)
				}
				config = start(true)
				useLimitWindow(t, config, "rl", tables.TableLimitCounter{Cost: 5, Tokens: 5})
				config.Close(ctx)

				for range 2 {
					config = start(false)
					team, err := config.ConfigStore.GetTeam(ctx, "team")
					require.NoError(t, err)
					require.Empty(t, team.Budgets)
					require.Nil(t, team.RateLimit)
					require.ElementsMatch(t, []string{"b 10/1M used 0", "b-stays 10/1d used 3", "rl 10 tokens/1M used 0"}, storedLimits(t, config)[tc.from])
					config.Close(ctx)
				}
			})
		}
	}
}

// An edit of config.json leaves the limits it does not touch as they are: their caps, and what was used of every cap that
// stays, also when it shares its place and period with one that comes, goes or moves. The gateway starts on the edited
// file, and a second start on it changes nothing. It is the same when the start on the edited file is the one that upgrades
// the database, and when one on the old file did.
func TestAnEditedFileKeepsTheCapsAndUsageItDoesNotTouch(t *testing.T) {
	initTestLogger()
	budget := func(id string, cost int, period string) string {
		return fmt.Sprintf(`{"id":%q,"max_limit":%d,"reset_duration":%q}`, id, cost, period)
	}
	tokens := func(id string, limit int, period string) string {
		return fmt.Sprintf(`{"id":%q,"token_max_limit":%d,"token_reset_duration":%q}`, id, limit, period)
	}
	section := func(name string, entries ...string) string {
		return fmt.Sprintf("%q:[%s]", name, strings.Join(entries, ","))
	}
	budgets := func(entries ...string) string { return section("budgets", entries...) }
	rates := func(entries ...string) string { return section("rate_limits", entries...) }
	model := func(links string) string {
		return section("model_configs", `{"id":"m","model_name":"gpt-4o"`+links+`}`)
	}
	provider := func(links string) string { return section("providers", `{"name":"openai"`+links+`}`) }
	owned := func(id, field, owner string) string {
		return fmt.Sprintf(`{"id":%q,"max_limit":10,"reset_duration":"1d",%q:%q}`, id, field, owner)
	}
	key := func(id, more string) string {
		return fmt.Sprintf(`{"id":%q,"name":%q,"value":"sk-bf-%s"%s}`, id, id, id, more)
	}
	keys := func(entries ...string) string { return section("virtual_keys", entries...) }
	star := func(links string) string { // the provider's model config for every model, at the provider's own place
		return section("model_configs", `{"id":"s","model_name":"*","provider":"openai"`+links+`}`)
	}
	at := func(id, provider, model, budget string) string {
		return fmt.Sprintf(`{"id":%q,"provider":%q,"model_name":%q,"budget_ids":[%q]}`, id, provider, model, budget)
	}
	const changed = `,"description":"changed"`
	own := func(entries ...string) string { return "," + budgets(entries...) }
	onProviders := func(configs ...string) string {
		return `,"provider_configs":[` + strings.Join(configs, ",") + `]`
	}
	at1 := func(provider, more string) string { return fmt.Sprintf(`{"provider":%q%s}`, provider, more) }
	ofKey := func(model, more string) string {
		return section("model_configs", fmt.Sprintf(`{"id":"km","scope":"virtual_key","scope_id":"ci","model_name":%q%s}`, model, more))
	}
	both, split, file := []string{"", SourceOfTruthConfigJSON}, []string{""}, []string{SourceOfTruthConfigJSON}
	const onProvider, onStar, onModel = "openai", "* on openai", "gpt-4o"
	for _, tc := range []struct {
		name          string
		modes         []string
		first, second []string
		want          map[string][]string
	}{
		// The start.
		{"a model config takes the place of a provider's dropped entry", split,
			[]string{budgets(budget("b1", 10, "1d")), provider(`,"budget_id":"b1"`)},
			[]string{budgets(budget("b2", 20, "1d")), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 10/1d used 3"}}},
		{"a provider's entry takes the place of a dropped model config", split,
			[]string{budgets(budget("b1", 10, "1d")), star(`,"budget_ids":["b1"]`)},
			[]string{budgets(budget("b2", 20, "1d")), provider(`,"budget_id":"b2"`)},
			map[string][]string{onStar: {"b1 10/1d used 3"}}},
		// Usage.
		{"a model's token cap gets another period", both,
			[]string{rates(tokens("r", 100, "1h")), model(`,"rate_limit_id":"r"`)},
			[]string{rates(tokens("r", 100, "1d")), model(`,"rate_limit_id":"r"`)},
			map[string][]string{onModel: {"r 100 tokens/1d used 4"}}},
		{"a provider's token cap gets another period", both,
			[]string{rates(tokens("r", 100, "1h")), provider(`,"rate_limit_id":"r"`)},
			[]string{rates(tokens("r", 100, "1d")), provider(`,"rate_limit_id":"r"`)},
			map[string][]string{onProvider: {"r 100 tokens/1d used 4"}}},
		{"a budget joins the period of a token cap", both,
			[]string{rates(tokens("r", 100, "1h")), model(`,"rate_limit_id":"r"`)},
			[]string{rates(tokens("r", 100, "1h")), budgets(budget("b", 10, "1h")), model(`,"rate_limit_id":"r","budget_ids":["b"]`)},
			map[string][]string{onModel: {"b 10/1h used 0", "r 100 tokens/1h used 4"}}},
		{"a budget leaves the period of a token cap", both,
			[]string{rates(tokens("r", 100, "1d")), budgets(budget("b", 10, "1d")), model(`,"rate_limit_id":"r","budget_ids":["b"]`)},
			[]string{rates(tokens("r", 100, "1d")), budgets(budget("b", 10, "1M")), model(`,"rate_limit_id":"r","budget_ids":["b"]`)},
			map[string][]string{onModel: {"b 10/1M used 3", "r 100 tokens/1d used 4"}}},
		{"a budget joins a provider's", both,
			[]string{budgets(budget("b1", 10, "1d")), provider(`,"budget_id":"b1"`)},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1d")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 10/1d used 3"}}},
		{"one of two budgets on a period gets another", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 10/1d used 3"}, onStar: {"b2 30/1M used 3"}}},
		// Caps.
		{"the lower of two caps is raised above the other", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			[]string{budgets(budget("b1", 50, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 30/1M used 3"}}},
		{"the lower of a model config's two caps is raised", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), model(`,"budget_ids":["b1","b2"]`)},
			[]string{budgets(budget("b1", 20, "1M"), budget("b2", 30, "1M")), model(`,"budget_ids":["b1","b2"]`)},
			map[string][]string{onModel: {"b1 20/1M used 3"}}},
		{"the lower of two token caps is raised", both,
			[]string{rates(tokens("r1", 10, "1h"), tokens("r2", 30, "1h")), provider(`,"rate_limit_id":"r1"`), star(`,"rate_limit_id":"r2"`)},
			[]string{rates(tokens("r1", 50, "1h"), tokens("r2", 30, "1h")), provider(`,"rate_limit_id":"r1"`), star(`,"rate_limit_id":"r2"`)},
			map[string][]string{onProvider: {"r1 30 tokens/1h used 4"}}},
		{"the lower of two caps is replaced on another period", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			[]string{budgets(budget("b2", 30, "1M"), budget("b3", 25, "1d")), provider(`,"budget_id":"b3"`), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b3 25/1d used 0"}, onStar: {"b2 30/1M used 3"}}},
		{"the higher of two caps goes to another model", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 30, "1M")), provider(`,"budget_id":"b1"`), model(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 10/1M used 3"}, onModel: {"b2 30/1M used 0"}}},
		{"the providers section is left out", file,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1d")), provider(`,"budget_id":"b1"`), star(`,"budget_ids":["b2"]`)},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1d")), star(`,"budget_ids":["b2"]`)},
			map[string][]string{onProvider: {"b1 10/1d used 3"}}},
		// A budget a model config's entry states itself, which only a file that decides can change.
		{"a model config's own budget gets another cap", file,
			[]string{model(own(budget("a", 10, "1d")))},
			[]string{model(own(budget("a", 20, "1d")))},
			map[string][]string{onModel: {"a 20/1d used 3"}}},
		{"a model config's own budget gets another period", file,
			[]string{model(own(budget("a", 10, "1d")))},
			[]string{model(own(budget("a", 10, "1M")))},
			map[string][]string{onModel: {"a 10/1M used 3"}}},
		{"a provider's budget that shares a window with a model config's own gets another cap", both,
			[]string{budgets(budget("p", 10, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 20, "1d")))},
			[]string{budgets(budget("p", 15, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 20, "1d")))},
			map[string][]string{onStar: {"a 15/1d used 3"}}},
		{"a model config's own budget that shares a window gets another cap", file,
			[]string{budgets(budget("p", 20, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 10, "1d")))},
			[]string{budgets(budget("p", 20, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 15, "1d")))},
			map[string][]string{onStar: {"a 15/1d used 3"}}},
		{"a model config's own budget leaves a window it named", file,
			[]string{budgets(budget("p", 20, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 10, "1d")))},
			[]string{budgets(budget("p", 20, "1d")), provider(`,"budget_id":"p"`), star(own(budget("a", 10, "1M")))},
			map[string][]string{onStar: {"a 10/1M used 3"}, onProvider: {"p 20/1d used 3"}}},
		// A model config that names another model.
		{"a model config goes to a model another one leaves", both,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1d"), budget("b3", 30, "1d")),
				section("model_configs", at("m1", "openai", "gpt-4o", "b1"), at("m2", "openai", "gpt-4o-mini", "b2"), at("m3", "openai", "a-model", "b3"))},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1d"), budget("b3", 30, "1d")),
				section("model_configs", at("m1", "openai", "gpt-4.1", "b1"), at("m2", "openai", "gpt-4o", "b2"), at("m3", "openai", "gpt-4o-mini", "b3"))},
			map[string][]string{"gpt-4.1 on openai": {"b1 10/1d used 3"}, "gpt-4o on openai": {"b2 20/1d used 3"}, "gpt-4o-mini on openai": {"b3 30/1d used 3"}}},
		{"two model configs change places", both,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), rates(tokens("r", 100, "1h")),
				section("model_configs", `{"id":"m1","provider":"openai","model_name":"gpt-4o","budget_ids":["b1"],"rate_limit_id":"r"}`, at("m2", "openai", "gpt-4o-mini", "b2"))},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), rates(tokens("r", 100, "1h")),
				section("model_configs", `{"id":"m1","provider":"openai","model_name":"gpt-4o-mini","budget_ids":["b1"],"rate_limit_id":"r"}`, at("m2", "openai", "gpt-4o", "b2"))},
			map[string][]string{"gpt-4o-mini on openai": {"b1 10/1d used 3", "r 100 tokens/1h used 4"}, "gpt-4o on openai": {"b2 20/1M used 3"}}},
		{"a model config goes to a model the file no longer limits", split,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), section("model_configs", at("m1", "openai", "gpt-4o", "b1"), at("m2", "openai", "gpt-4o-mini", "b2"))},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), section("model_configs", at("m2", "openai", "gpt-4o", "b2"))},
			map[string][]string{"gpt-4o on openai": {"b1 10/1d used 3", "b2 20/1M used 3"}}},
		{"a model config joins a provider's own budget", both,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "gpt-4o", "b2"))},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "*", "b2"))},
			map[string][]string{onProvider: {"b1 10/1d used 3"}, "* on openai": {"b2 20/1M used 3"}}},
		{"a model config leaves a provider's own budget", both,
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "*", "b2"))},
			[]string{budgets(budget("b1", 10, "1d"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "gpt-4o", "b2"))},
			map[string][]string{onProvider: {"b1 10/1d used 3"}, "gpt-4o on openai": {"b2 20/1M used 3"}}},
		{"a model config leaves a provider's own budget on its period", both,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "*", "b2"))},
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 20, "1M")), provider(`,"budget_id":"b1"`), section("model_configs", at("s", "openai", "gpt-4o", "b2"))},
			map[string][]string{onProvider: {"b1 10/1M used 3"}, "gpt-4o on openai": {"b2 20/1M used 3"}}},
		{"a model config leaves a provider the file has no entry for", split,
			[]string{budgets(budget("b1", 10, "1M"), budget("b2", 20, "1M")), rates(tokens("r", 100, "1h")), provider(`,"budget_id":"b1","rate_limit_id":"r"`), section("model_configs", at("s", "openai", "*", "b2"))},
			[]string{budgets(budget("b2", 20, "1M")), section("model_configs", at("s", "openai", "gpt-4o", "b2"))},
			map[string][]string{onProvider: {"b1 10/1M used 3", "r 100 tokens/1h used 4"}, "gpt-4o on openai": {"b2 20/1M used 3"}}},
		// A budget whose entry changed only in the owner it names stays where it is, unless the file decides.
		{"a budget nobody has names a key", both,
			[]string{budgets(budget("b1", 10, "1d")), keys(key("ci", ""))},
			[]string{budgets(owned("b1", "virtual_key_id", "ci")), keys(key("ci", ""))},
			map[string][]string{"ci: *": {"b1 10/1d used 0"}}},
		{"a budget nobody has names a key that changed", both,
			[]string{budgets(budget("b1", 10, "1d")), keys(key("ci", ""))},
			[]string{budgets(owned("b1", "virtual_key_id", "ci")), keys(key("ci", `,"description":"changed"`))},
			map[string][]string{"ci: *": {"b1 10/1d used 0"}}},
		{"a budget names another key", split,
			[]string{budgets(owned("b1", "virtual_key_id", "ci")), keys(key("ci", ""), key("cc", ""))},
			[]string{budgets(owned("b1", "virtual_key_id", "cc")), keys(key("ci", ""), key("cc", ""))},
			map[string][]string{"ci: *": {"b1 10/1d used 3"}}},
		{"a budget nobody has names a model config", both,
			[]string{budgets(budget("b1", 10, "1d")), rates(tokens("r", 100, "1h")), model(`,"rate_limit_id":"r"`)},
			[]string{budgets(owned("b1", "model_config_id", "m")), rates(tokens("r", 100, "1h")), model(`,"rate_limit_id":"r"`)},
			map[string][]string{onModel: {"b1 10/1d used 0", "r 100 tokens/1h used 4"}}},
		{"a model config takes a budget that names it to another model", both,
			[]string{budgets(owned("b1", "model_config_id", "m")), model("")},
			[]string{budgets(owned("b1", "model_config_id", "m")), section("model_configs", `{"id":"m","model_name":"gpt-4o-mini"}`)},
			map[string][]string{"gpt-4o-mini": {"b1 10/1d used 3"}}},
		// A provider a key no longer has.
		{"a key drops a provider that also has a model config", split,
			[]string{budgets(budget("b1", 10, "1d")), rates(tokens("r", 100, "1h")), keys(key("ci", `,"provider_configs":[{"provider":"openai","rate_limit_id":"r"}]`)),
				section("model_configs", `{"id":"k","scope":"virtual_key","scope_id":"ci","model_name":"*","provider":"openai","budget_ids":["b1"]}`)},
			[]string{budgets(budget("b1", 10, "1d")), rates(tokens("r", 100, "1h")), keys(key("ci", "")),
				section("model_configs", `{"id":"k","scope":"virtual_key","scope_id":"ci","model_name":"*","provider":"openai","budget_ids":["b1"]}`)},
			map[string][]string{"ci: * on openai": {"b1 10/1d used 3"}}},
		// A budget a key's entry states itself.
		{"a key's own budget gets another cap", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))))},
			[]string{keys(key("ci", changed+own(budget("k", 20, "1d"))))},
			map[string][]string{"ci: *": {"k 20/1d used 3"}}},
		{"a key's own budget gets another period", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))))},
			[]string{keys(key("ci", changed+own(budget("k", 10, "1M"))))},
			map[string][]string{"ci: *": {"k 10/1M used 3"}}},
		{"a key's own budget goes to one of its providers", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))+onProviders(at1("openai", ""))))},
			[]string{keys(key("ci", changed+onProviders(at1("openai", own(budget("k", 10, "1d"))))))},
			map[string][]string{"ci: * on openai": {"k 10/1d used 0"}}},
		{"a key's own budget goes to a provider that has one", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))+onProviders(at1("openai", own(budget("p", 10, "1M"))))))},
			[]string{keys(key("ci", onProviders(at1("openai", own(budget("p", 10, "1M"), budget("k", 10, "1d"))))))},
			map[string][]string{"ci: * on openai": {"k 10/1d used 0", "p 10/1M used 3"}}},
		{"a key's own budget goes to another key", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))), key("cj", ""))},
			[]string{keys(key("ci", ""), key("cj", own(budget("k", 10, "1d"))))},
			map[string][]string{"cj: *": {"k 10/1d used 0"}}},
		{"a key's own budget goes to another key that has one", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d"))), key("cj", own(budget("j", 10, "1w"))))},
			[]string{keys(key("ci", ""), key("cj", own(budget("j", 10, "1w"), budget("k", 10, "1d"))))},
			map[string][]string{"cj: *": {"j 10/1w used 3", "k 10/1d used 0"}}},
		{"a key's own budget goes to a team", both,
			[]string{keys(key("ci", own(budget("k", 10, "1d")))), section("teams", `{"id":"t","name":"t"}`)},
			[]string{keys(key("ci", changed)), section("teams", `{"id":"t","name":"t2"`+own(budget("k", 10, "1d"))+`}`)},
			map[string][]string{"t: *": {"k 10/1d used 0"}}},
		{"a model config leaves a key's own caps", both,
			[]string{budgets(budget("b", 10, "1M")), rates(tokens("r", 100, "1h")), keys(key("ci", own(budget("k", 10, "1d"))+`,"rate_limit_id":"r"`)), ofKey("*", `,"budget_ids":["b"]`)},
			[]string{budgets(budget("b", 10, "1M")), rates(tokens("r", 100, "1h")), keys(key("ci", own(budget("k", 10, "1d"))+`,"rate_limit_id":"r"`)), ofKey("gpt-4o", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: *": {"k 10/1d used 3", "r 100 tokens/1h used 4"}, "ci: gpt-4o": {"b 10/1M used 3"}}},
		{"a model config leaves a key's own budget on its period", both,
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("k", 10, "1d")))), ofKey("*", `,"budget_ids":["b"]`)},
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("k", 10, "1d")))), ofKey("gpt-4o", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: *": {"k 10/1d used 3"}, "ci: gpt-4o": {"b 20/1d used 3"}}},
		{"a model config leaves a key's own budget that named their window", both,
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("a", 10, "1d")))), ofKey("*", `,"budget_ids":["b"]`)},
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("a", 10, "1d")))), ofKey("gpt-4o", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: *": {"a 10/1d used 3"}, "ci: gpt-4o": {"b 20/1d used 3"}}},
		{"a key's own budget that shares a window gets another cap", both,
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("a", 10, "1d")))), ofKey("*", `,"budget_ids":["b"]`)},
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", changed+own(budget("a", 15, "1d")))), ofKey("*", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: *": {"a 15/1d used 3"}}},
		{"a key's own budget leaves a window it named", both,
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", own(budget("a", 10, "1d")))), ofKey("*", `,"budget_ids":["b"]`)},
			[]string{budgets(budget("b", 20, "1d")), keys(key("ci", changed+own(budget("a", 10, "1M")))), ofKey("*", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: *": {"a 10/1M used 3", "b 20/1d used 3"}}},
		{"a model config leaves the own caps of a key's provider", both,
			[]string{budgets(budget("b", 10, "1M")), keys(key("ci", onProviders(at1("openai", own(budget("k", 10, "1d")))))), ofKey("*", `,"provider":"openai","budget_ids":["b"]`)},
			[]string{budgets(budget("b", 10, "1M")), keys(key("ci", onProviders(at1("openai", own(budget("k", 10, "1d")))))), ofKey("gpt-4o", `,"budget_ids":["b"]`)},
			map[string][]string{"ci: * on openai": {"k 10/1d used 3"}, "ci: gpt-4o": {"b 10/1M used 3"}}},
		{"a listed budget that a key states with another cap", both,
			[]string{budgets(budget("k", 15, "1d")), keys(key("ci", own(budget("k", 10, "1d"))))},
			[]string{budgets(budget("k", 15, "1d")), keys(key("ci", changed+own(budget("k", 10, "1d"))))},
			map[string][]string{"ci: *": {"k 10/1d used 3"}}},
		{"a listed budget that a key states gets another cap", split,
			[]string{budgets(budget("k", 15, "1d")), keys(key("ci", own(budget("k", 10, "1d"))))},
			[]string{budgets(budget("k", 25, "1d")), keys(key("ci", own(budget("k", 10, "1d"))))},
			map[string][]string{"ci: *": {"k 25/1d used 3"}}},
		// A budget or rate limit nothing links any more.
		{"a provider's budget changes with its section left out", both,
			[]string{budgets(budget("b1", 10, "1d")), provider(`,"budget_id":"b1"`)},
			[]string{budgets(budget("b1", 15, "1M"))},
			map[string][]string{onProvider: {"b1 15/1M used 3"}}},
		{"a model's rate limit changes with its section left out", both,
			[]string{rates(tokens("r", 100, "1h")), model(`,"rate_limit_id":"r"`)},
			[]string{rates(tokens("r", 200, "1d"))},
			map[string][]string{onModel: {"r 200 tokens/1d used 4"}}},
	} {
		for _, mode := range tc.modes {
			for _, upgrade := range []string{"no upgrade", "upgraded by the edited file", "upgraded by the old file"} {
				t.Run(fmt.Sprintf("%s/source_of_truth=%s/%s", tc.name, mode, upgrade), func(t *testing.T) {
					log := initTestLogger()
					f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
					first, second := "{"+strings.Join(tc.first, ",")+"}", "{"+strings.Join(tc.second, ",")+"}"
					f.start(first, func(config *Config) {
						if upgrade != "no upgrade" {
							backToVersion2(t, config)
						}
						useLimits(t, config)
					})
					if upgrade == "upgraded by the old file" {
						f.start(first, nil)
					}
					for range 2 {
						require.Equal(t, tc.want, f.start(second, nil))
						require.Empty(t, log.Fatals())
					}
				})
			}
		}
	}
}

// TestABudgetMovedToTheMonthOfAnotherCountsTheMonth checks a file that gives one budget the period of another of its model
// config: they are one window with the lower cap, and it goes on with what was used of that period.
func TestABudgetMovedToTheMonthOfAnotherCountsTheMonth(t *testing.T) {
	const file = `{"budgets":[{"id":"b1","max_limit":10,"reset_duration":%q},{"id":"b2","max_limit":20,"reset_duration":"1M"}],"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":["b1","b2"]}]}`
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			log := initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			f.start(fmt.Sprintf(file, "1d"), func(config *Config) {
				useLimits(t, config)
				require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimitCounter{}).Where("window_id = ?", "b2").UpdateColumn("cost", 9).Error)
			})
			for range 2 {
				require.Equal(t, map[string][]string{"gpt-4o": {"b1 10/1M used 9"}}, f.start(fmt.Sprintf(file, "1M"), nil))
				require.Empty(t, log.Fatals())
			}
		})
	}
}

// TestABudgetThatJoinsASharedMonthCountsTheMonth checks a file that takes away one of two budgets that share a month and
// gives another budget of the model config that period: the month goes on with what was used of it, whichever of the two
// its window is named after.
func TestABudgetThatJoinsASharedMonthCountsTheMonth(t *testing.T) {
	file := func(day, gone string) string {
		listed, named := fmt.Sprintf(`{"id":"b1","max_limit":10,"reset_duration":%q}`, day), `"b1"`
		for _, id := range []string{"b2", "b3"} {
			if id != gone {
				listed, named = listed+fmt.Sprintf(`,{"id":%q,"max_limit":20,"reset_duration":"1M"}`, id), named+fmt.Sprintf(`,%q`, id)
			}
		}
		return `{"budgets":[` + listed + `],"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":[` + named + `]}]}`
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		for _, gone := range []string{"b2", "b3"} {
			t.Run("source_of_truth="+mode+"/without "+gone, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(file("1d", ""), func(config *Config) {
					useLimits(t, config)
					month := config.ConfigStore.DB().Model(&tables.TableLimitWindow{}).Select("id").Where("reset_period = ?", "1M")
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimitCounter{}).Where("window_id IN (?)", month).UpdateColumn("cost", 9).Error)
				})
				for range 2 {
					log := initTestLogger()
					require.Equal(t, map[string][]string{"gpt-4o": {"b1 10/1M used 9"}}, f.start(file("1M", gone), nil))
					require.Empty(t, log.fatals)
				}
			})
		}
	}
}

// TestARaiseGoesAlongWithItsModelConfig checks what becomes of the raised caps when a file gives a model config the place
// of another: each budget keeps its own raise, also when two change places or the other one is gone, and one whose period
// changes too has none.
func TestARaiseGoesAlongWithItsModelConfig(t *testing.T) {
	config := func(id, model string) string {
		return fmt.Sprintf(`{"id":"m%[1]s","model_name":%[2]q,"budget_ids":["b%[1]s"]}`, id, model)
	}
	file := func(period string, configs ...string) string {
		return fmt.Sprintf(`{"budgets":[{"id":"b1","max_limit":10,"reset_duration":%q},{"id":"b2","max_limit":20,"reset_duration":"1d"}],"model_configs":[%s]}`, period, strings.Join(configs, ","))
	}
	for name, tc := range map[string]struct {
		second string
		want   map[string]float64 // the cap with its raise, by model
	}{
		"they change places":             {file("1d", config("1", "gpt-5"), config("2", "gpt-4o")), map[string]float64{"gpt-5": 15, "gpt-4o": 26}},
		"one goes to a free place":       {file("1d", config("1", "o3"), config("2", "gpt-5")), map[string]float64{"o3": 15, "gpt-5": 26}},
		"one takes the place of another": {file("1d", config("1", "gpt-5")), map[string]float64{"gpt-5": 15}},
		"its period changes too":         {file("1M", config("1", "gpt-5"), config("2", "gpt-4o")), map[string]float64{"gpt-5": 10, "gpt-4o": 26}},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run("source_of_truth="+mode+"/"+name, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(file("1d", config("1", "gpt-4o"), config("2", "gpt-5")), func(config *Config) {
					require.NoError(t, config.ConfigStore.DB().Create([]tables.TableLimitOverride{{WindowID: "b1", Amount: 5, Mode: tables.BudgetOverrideModeForever}, {WindowID: "b2", Amount: 6, Mode: tables.BudgetOverrideModeForever}}).Error)
				})
				for range 2 {
					log := initTestLogger()
					f.start(tc.second, func(config *Config) {
						var caps []struct {
							Model string
							Cap   float64
						}
						require.NoError(t, config.ConfigStore.DB().Table("governance_limits AS l").Joins("JOIN governance_limit_windows w ON w.limit_id = l.id").
							Joins("LEFT JOIN governance_limit_overrides o ON o.window_id = w.id").Select("l.model, w.max_cost + COALESCE(o.amount, 0) AS cap").Scan(&caps).Error)
						got := map[string]float64{}
						for _, c := range caps {
							got[c.Model] = c.Cap
						}
						require.Equal(t, tc.want, got)
					})
					require.Empty(t, log.fatals)
				}
			})
		}
	}
}

// TestAModelConfigAFilePutsBackCountsAgain checks a model config that a file changes and changes back: without its links, or
// on every model, where the provider's or the key's own caps are. It has its caps again each time, and what the dashboard
// gives it while it has no links stays on the next starts. The file does not decide.
func TestAModelConfigAFilePutsBackCountsAgain(t *testing.T) {
	const caps, links = `"budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1M"}, {"id": "own", "max_limit": 10, "reset_duration": "1d"}],
		"rate_limits": [{"id": "r", "token_max_limit": 1000, "token_reset_duration": "1h"}, {"id": "all", "token_max_limit": 9000, "token_reset_duration": "1h"}], `, `, "budget_ids": ["b"], "rate_limit_id": "r"`
	for _, owner := range []struct{ name, file, narrow, place, wide, widePlace string }{
		{"everyone", `{` + caps + `"providers": [{"name": "openai", "budget_id": "own", "rate_limit_id": "all"}], "model_configs": [{"id": "m", %s}]}`,
			`"model_name": "gpt-4o"`, "gpt-4o", `"model_name": "*", "provider": "openai"`, "openai"},
		{"a key", `{` + caps + `"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "rate_limit_id": "all", "budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1d"}]}], "model_configs": [{"id": "m", "scope": "virtual_key", "scope_id": "ci", %s}]}`,
			`"model_name": "gpt-4o"`, "ci: gpt-4o", `"model_name": "*"`, "ci: *"},
	} {
		linked, without, wide := fmt.Sprintf(owner.file, owner.narrow+links), fmt.Sprintf(owner.file, owner.narrow), fmt.Sprintf(owner.file, owner.wide+links)
		start := func(t *testing.T, files ...string) *limitFile {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t)}
			for _, file := range files {
				log := initTestLogger()
				f.start(file, nil)
				require.Empty(t, log.Fatals())
			}
			return f
		}
		t.Run(owner.name+"/its links", func(t *testing.T) {
			f := start(t, linked, without)
			require.Equal(t, []string{"b 10/1M used 0", "r 1000 tokens/1h used 0"}, f.start(linked, nil)[owner.place])
		})
		t.Run(owner.name+"/no links, a cap of the dashboard", func(t *testing.T) {
			f := start(t, linked)
			f.start(without, func(config *Config) {
				require.NoError(t, config.ConfigStore.ExecuteTransaction(context.Background(), func(tx *gorm.DB) error {
					return tx.Omit("Limit").Create(&tables.TableLimitWindow{ID: "mine", LimitID: "m", ResetPeriod: "1h", MaxTokens: schemas.Ptr(int64(777))}).Error
				}))
			})
			for range 2 {
				require.Contains(t, strings.Join(f.start(without, nil)[owner.place], ", "), "777 tokens/1h")
			}
		})
		t.Run(owner.name+"/the place of its owner's caps", func(t *testing.T) {
			f := start(t, linked, wide)
			for range 2 {
				limits := f.start(linked, nil)
				require.Equal(t, []string{"b 10/1M used 0", "r 1000 tokens/1h used 0"}, limits[owner.place])
				require.Equal(t, []string{"all 9000 tokens/1h used 0", "own 10/1d used 0"}, limits[owner.widePlace])
			}
		})
	}
}

// Two model config scopes a build registers, whose model configs are limits with windows in every database. Callers can
// declare those of an account, whose owner has limits of its own as well, and none of a person.
const (
	peopleScope  = "person"
	accountScope = "account"
)

func init() {
	configstore.RegisterLimitModelConfigScope(peopleScope)
	tables.RegisterModelConfigScope(accountScope)
	configstore.RegisterModelConfigOwner(accountScope, "governance_customers")
}

// convertPeople stores the budgets, rate limits and model configs of this governance section as version 2 stored those of
// peopleScope, with the hashes of their entries and usage, and converts them to limits with windows.
func convertPeople(t *testing.T, config *Config, governance string) {
	t.Helper()
	ctx, db := context.Background(), config.ConfigStore.DB()
	var file configstore.GovernanceConfig
	require.NoError(t, json.Unmarshal([]byte(governance), &file))
	ownerOf := map[string]*string{}
	for i := range file.ModelConfigs {
		for _, id := range file.ModelConfigs[i].BudgetIDs {
			ownerOf[id] = &file.ModelConfigs[i].ID
		}
	}
	var err error
	for i := range file.RateLimits {
		file.RateLimits[i].ConfigHash, err = configstore.GenerateRateLimitHash(file.RateLimits[i])
		require.NoError(t, err)
		file.RateLimits[i].TokenCurrentUsage = 4
		require.NoError(t, db.Create(&file.RateLimits[i]).Error)
	}
	for i := range file.ModelConfigs {
		file.ModelConfigs[i].ConfigHash, err = configstore.GenerateModelConfigHash(file.ModelConfigs[i])
		require.NoError(t, err)
		file.ModelConfigs[i].Scope = accountScope // no write takes a person's any more
		require.NoError(t, db.Omit(clause.Associations).Create(&file.ModelConfigs[i]).Error)
		require.NoError(t, db.Model(&file.ModelConfigs[i]).UpdateColumn("scope", peopleScope).Error)
	}
	for i := range file.Budgets {
		file.Budgets[i].ConfigHash, err = configstore.GenerateBudgetHash(file.Budgets[i])
		require.NoError(t, err)
		if owner := ownerOf[file.Budgets[i].ID]; owner != nil {
			file.Budgets[i].ModelConfigID = owner
		}
		file.Budgets[i].CurrentUsage = 3
		require.NoError(t, db.Create(&file.Budgets[i]).Error)
	}
	require.NoError(t, configstore.ConvertV2Limits(ctx, db, logger, "test_convert_people", peopleScope, "governance_customers"))
}

// The model configs a file has for the owners of a kind a build registers become limits of those owners and follow the
// file by their hash like everyone's: one that did not change keeps what an admin set since, and one that did replaces it.
// None goes because the file leaves it, or a section, out.
func TestAFileLimitsAModelForARegisteredOwner(t *testing.T) {
	budget := func(cost int, period string) string {
		return fmt.Sprintf(`"budgets":[{"id":"b","max_limit":%d,"reset_duration":%q}]`, cost, period)
	}
	tokens := func(limit int) string {
		return fmt.Sprintf(`"rate_limits":[{"id":"r","token_max_limit":%d,"token_reset_duration":"1h"}]`, limit)
	}
	config := func(id, owner, model, links string) string {
		return fmt.Sprintf(`{"id":%q,"model_name":%q,"scope":"account","scope_id":%q%s}`, id, model, owner, links)
	}
	configs := func(entries ...string) string { return `"model_configs":[` + strings.Join(entries, ",") + `]` }
	const customers, links = `"customers":[{"id":"ann","name":"ann"},{"id":"bob","name":"bob"}]`, `,"budget_ids":["b"],"rate_limit_id":"r"`
	first := []string{customers, budget(10, "1d"), tokens(100), configs(config("m", "ann", "gpt-4o", links))}
	caps := func(place string, lines ...string) map[string][]string { return map[string][]string{place: lines} }
	edited := caps("ann: gpt-4o", "b 50/1d used 3", "r 50 tokens/1h used 4")
	asDeclared := caps("ann: gpt-4o", "b 10/1d used 3", "r 100 tokens/1h used 4")
	for _, tc := range []struct {
		name        string
		second      []string
		split, file map[string][]string // what is stored once an admin set every cap to 50 and the second file was started on
	}{
		{"the file as it was", first, edited, asDeclared},
		{"other caps", []string{customers, budget(20, "1d"), tokens(200), first[3]},
			caps("ann: gpt-4o", "b 20/1d used 3", "r 200 tokens/1h used 4"), caps("ann: gpt-4o", "b 20/1d used 3", "r 200 tokens/1h used 4")},
		{"no entry for it", []string{customers}, edited, edited},
		{"sections without it", []string{customers, `"budgets":[],"rate_limits":[],"model_configs":[]`}, edited, edited},
		{"its entry without limits", []string{customers, `"budgets":[],"rate_limits":[]`, configs(config("m", "ann", "gpt-4o", ""))},
			caps("ann: gpt-4o", "b 50/1d used 3"), caps("ann: gpt-4o", "b 50/1d used 3")},
		{"its entry for another model", []string{customers, budget(10, "1d"), tokens(100), configs(config("m", "ann", "gpt-5", links))},
			caps("ann: gpt-5", "b 50/1d used 3", "r 50 tokens/1h used 4"), caps("ann: gpt-5", "b 10/1d used 3", "r 100 tokens/1h used 4")},
		{"its entry for another owner", []string{customers, budget(10, "1d"), tokens(100), configs(config("m", "bob", "gpt-4o", links))},
			caps("bob: gpt-4o", "b 50/1d used 3", "r 50 tokens/1h used 4"), caps("bob: gpt-4o", "b 10/1d used 3", "r 100 tokens/1h used 4")},
		{"another without a limit beside it", []string{customers, budget(10, "1d"), tokens(100), configs(config("m", "ann", "gpt-4o", links), config("n", "bob", "gpt-5", ""))}, edited, asDeclared},
	} {
		for mode, want := range map[string]map[string][]string{"": tc.split, SourceOfTruthConfigJSON: tc.file} {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s", tc.name, mode), func(t *testing.T) {
				log := initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				require.Equal(t, caps("ann: gpt-4o", "b 10/1d used 0", "r 100 tokens/1h used 0"), f.start("{"+strings.Join(first, ",")+"}", func(config *Config) {
					useLimits(t, config)
					for _, column := range []string{"max_cost", "max_tokens"} {
						require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimitWindow{}).Where(column+" IS NOT NULL").UpdateColumn(column, 50).Error)
					}
				}))
				for range 2 {
					require.Equal(t, want, f.start("{"+strings.Join(tc.second, ",")+"}", nil))
					require.Empty(t, log.Fatals())
				}
			})
		}
	}
}

// A model config on every model of an owner that has a limit of its own there is not applied: it would replace that limit,
// which is set with the owner. Every start says so and applies the rest of the file, and the owner's own limit stays as it is.
func TestAFileLeavesAnOwnersOwnLimitToTheOwner(t *testing.T) {
	const governance = `{"customers":[{"id":"ann","name":"ann"}],"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"},{"id":"c","max_limit":20,"reset_duration":"1d"}],
		"rate_limits":[{"id":"r","token_max_limit":100,"token_reset_duration":"1h"}],"model_configs":[
		{"id":"all","model_name":"*","scope":"account","scope_id":"ann","budget_ids":["b"],"rate_limit_id":"r"},
		{"id":"m","model_name":"gpt-4o","scope":"account","scope_id":"ann","budget_ids":["c"]}]}`
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			log := initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			want := map[string][]string{"ann: gpt-4o": {"c 20/1d used 0"}}
			require.Equal(t, want, f.start(governance, func(config *Config) {
				store := config.ConfigStore
				require.NoError(t, store.ExecuteTransaction(t.Context(), func(tx *gorm.DB) error {
					placed, err := store.GetPlacedLimits(t.Context(), accountScope, []string{"ann"}, tx)
					if err != nil {
						return err
					}
					own := configstore.PlacedLimit{Model: tables.ModelConfigAllModels, NewWindowsTakeTheirIDs: true,
						Config: tables.LimitConfig{Windows: []tables.LimitWindowConfig{{ID: "own", Cost: new(5.0), Reset: "1d"}}}}
					return store.SaveOwnerLimits(t.Context(), tx, accountScope, "ann", append(placed["ann"], own))
				}))
			}))
			want["ann: *"] = []string{"own 5/1d used 0"}
			for start := 2; start < 4; start++ {
				require.Equal(t, want, f.start(governance, nil))
			}
			require.Empty(t, log.Fatals())
			line := `config.json: model config "all" on model "*" of account "ann" is not applied: a limit on every model is the account's own and is set with the account`
			ofFile := slices.DeleteFunc(log.Errors(), func(logged string) bool { return !strings.HasPrefix(logged, "config.json: ") })
			require.Equal(t, []string{line, line, line}, ofFile)
		})
	}
}

// The limits of a scope a build registers came from a file while that scope was still one a file could declare. A file that
// has their entries as they were starts, and what it changes of their budgets and rate limits is applied to them. It takes
// none of them away, by leaving entries out or by a section without them, and an entry of such a model config that is
// changed or new is refused, as the check of its row refuses it.
func TestAFileKeepsTheLimitsOfARegisteredScope(t *testing.T) {
	budget := func(cost int, period string) string {
		return fmt.Sprintf(`"budgets":[{"id":"b","max_limit":%d,"reset_duration":%q}]`, cost, period)
	}
	tokens := func(limit int) string {
		return fmt.Sprintf(`"rate_limits":[{"id":"r","token_max_limit":%d,"token_reset_duration":"1h"}]`, limit)
	}
	config := func(id, model, links string) string {
		return fmt.Sprintf(`"model_configs":[{"id":%q,"model_name":%q,"scope":"person","scope_id":"ann"%s}]`, id, model, links)
	}
	const customer, links = `"customers":[{"id":"ann","name":"ann"}]`, `,"budget_ids":["b"],"rate_limit_id":"r"`
	first := []string{customer, budget(10, "1d"), tokens(100), config("m", "gpt-4o", links)}
	both, split, file := []string{"", SourceOfTruthConfigJSON}, []string{""}, []string{SourceOfTruthConfigJSON}
	caps := func(lines ...string) map[string][]string { return map[string][]string{"ann: gpt-4o": lines} }
	kept := caps("b 10/1d used 3", "r 100 tokens/1h used 4")
	const teamsBudget = `"teams":[{"id":"t","name":"t"}],"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d","team_id":"t"}]`
	for _, tc := range []struct {
		name    string
		modes   []string
		second  []string
		want    map[string][]string
		refused string
	}{
		{"the file as it was", split, first, kept, ""},
		{"another budget cap", split, []string{customer, budget(20, "1d"), tokens(100), first[3]}, caps("b 20/1d used 3", "r 100 tokens/1h used 4"), ""},
		{"another budget period", split, []string{customer, budget(10, "1M"), tokens(100), first[3]}, caps("b 10/1M used 3", "r 100 tokens/1h used 4"), ""},
		{"another token cap", split, []string{customer, budget(10, "1d"), tokens(200), first[3]}, caps("b 10/1d used 3", "r 200 tokens/1h used 4"), ""},
		{"no entry for the model config", both, []string{customer, budget(20, "1d"), tokens(200)}, caps("b 20/1d used 3", "r 200 tokens/1h used 4"), ""},
		{"no entry for the model config among others", both, []string{customer, budget(20, "1d"), tokens(100), `"model_configs":[]`}, caps("b 20/1d used 3", "r 100 tokens/1h used 4"), ""},
		{"nothing left of it", both, []string{customer}, kept, ""},
		{"sections without it", both, []string{customer, `"budgets":[],"rate_limits":[],"model_configs":[]`}, kept, ""},
		{"its budget names a team", split, []string{customer, teamsBudget, tokens(100)}, kept, ""},
		{"its budget is a team's", file, []string{customer, teamsBudget, tokens(100)},
			map[string][]string{"t: *": {"b 10/1d used 0"}, "ann: gpt-4o": {"r 100 tokens/1h used 4"}}, ""},
		{"its rate limit is a team's too", both, []string{customer, `"teams":[{"id":"t","name":"t","rate_limit_id":"r"}]`, budget(20, "1d"), tokens(100)}, caps("b 20/1d used 3", "r 100 tokens/1h used 4"), ""},
		{"its rate limit is a key's too", both, []string{customer, `"virtual_keys":[{"id":"k","name":"k","value":"sk-bf-k","rate_limit_id":"r"}]`, budget(20, "1d"), tokens(100)}, caps("b 20/1d used 3", "r 100 tokens/1h used 4"), ""},
		{"its budget is a key's", file, []string{customer, `"virtual_keys":[{"id":"k","name":"k","value":"sk-bf-k"}],"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d","virtual_key_id":"k"}]`, tokens(100)},
			map[string][]string{"k: *": {"b 10/1d used 0"}, "ann: gpt-4o": {"r 100 tokens/1h used 4"}}, ""},
		{"its budget is a model's of everyone's", both, []string{customer, budget(20, "1d"), `"model_configs":[{"id":"all","model_name":"gpt-4o","budget_ids":["b"]}]`},
			map[string][]string{"gpt-4o": {"b 20/1d used 0"}, "ann: gpt-4o": {"r 100 tokens/1h used 4"}}, ""},
		{"its model config is a model's of everyone's", both, []string{customer, budget(20, "1d"), tokens(100), `"model_configs":[{"id":"m","model_name":"gpt-4o"` + links + `}]`},
			map[string][]string{"gpt-4o": {"b 20/1d used 3", "r 100 tokens/1h used 4"}}, ""},
		{"its rate limit is a model's of everyone's too", both, []string{customer, tokens(100), `"model_configs":[{"id":"all","model_name":"gpt-4o","rate_limit_id":"r"}]`}, kept,
			`rate_limit_id "r" is already linked to model config "m"; cannot link to model config "all"`},
		{"its model config is changed", both, []string{customer, budget(10, "1d"), tokens(100), config("m", "gpt-5", links)}, kept, `failed to update model config m: invalid scope "person" for model config`},
		{"its model config is as it was and the file decides", file, first, kept, `failed to update model config m: invalid scope "person" for model config`},
		{"another model config of it", both, []string{customer, `"model_configs":[{"id":"n","model_name":"gpt-5","scope":"person","scope_id":"ann"}]`}, kept, `failed to create model config n: invalid scope "person" for model config`},
	} {
		for _, mode := range tc.modes {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s", tc.name, mode), func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t)}
				f.start("{"+customer+"}", func(config *Config) { convertPeople(t, config, "{"+strings.Join(first[1:], ",")+"}") })
				f.sourceOfTruth = mode
				for range 2 {
					log := initTestLogger()
					require.Equal(t, tc.want, f.start("{"+strings.Join(tc.second, ",")+"}", nil))
					if tc.refused == "" {
						require.Empty(t, log.Fatals())
					} else {
						require.Contains(t, strings.Join(log.Fatals(), " "), tc.refused)
					}
				}
			})
		}
	}
}

// An entry of a registered scope's model config whose limit is gone, or that never had a cap, stays in the file as an
// earlier version applied it. The gateway starts on it and does not make the limit again; a file that decides is refused.
func TestAnEntryOfARegisteredScopeWithoutALimitStarts(t *testing.T) {
	const customers = `"customers":[{"id":"ann","name":"ann"}]`
	limits := `"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d","model_config_id":"n"}],
		"model_configs":[{"id":"m","model_name":"gpt-4o","scope":"person","scope_id":"ann"},{"id":"n","model_name":"gpt-5","scope":"person","scope_id":"ann"}]`
	file := "{" + customers + "," + limits + "}"
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			log := initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t)}
			f.start("{"+customers+"}", func(config *Config) {
				convertPeople(t, config, "{"+limits+"}")
				require.NoError(t, config.ConfigStore.DeleteModelConfig(context.Background(), "n"))
			})
			require.Empty(t, log.Fatals())
			f.sourceOfTruth = mode
			for range 2 {
				log = initTestLogger()
				require.Empty(t, f.start(file, nil))
				if mode == "" {
					require.Empty(t, log.Fatals())
				} else {
					require.Contains(t, strings.Join(log.Fatals(), " "), `failed to create model config m: invalid scope "person" for model config`)
				}
			}
		})
	}
}

// A budget whose entry in the file only names a team instead of its model config or provider has one owner after the start:
// the team when the file decides, where it starts at zero, else the one that had it, since the entry did not change. That
// also holds while the provider's own entry still names the budget.
func TestABudgetWhoseEntryNamesATeamHasOneOwner(t *testing.T) {
	log := initTestLogger()
	file := func(owner string) string {
		return fmt.Sprintf(`{"teams":[{"id":"t","name":"t"}],"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d",%s}],"model_configs":[{"id":"m","model_name":"gpt-4o"}]}`, owner)
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			require.Equal(t, map[string][]string{"gpt-4o": {"b 10/1d used 0"}}, f.start(file(`"model_config_id":"m"`), func(config *Config) { useLimits(t, config) }))
			after := map[string][]string{"gpt-4o": {"b 10/1d used 3"}}
			if mode == SourceOfTruthConfigJSON {
				after = map[string][]string{"t: *": {"b 10/1d used 0"}}
			}
			for range 2 {
				require.Equal(t, after, f.start(file(`"team_id":"t"`), nil))
			}
		})
	}
	t.Run("a provider's", func(t *testing.T) {
		f := &limitFile{t: t, dir: createTempDir(t)}
		file := func(owner string) string {
			return fmt.Sprintf(`{"teams":[{"id":"t","name":"t"}],"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"%s}],"providers":[{"name":"openai","budget_id":"b"}]}`, owner)
		}
		first := f.start(file(""), func(config *Config) { useLimits(t, config) })
		require.Len(t, first, 1)
		for place, caps := range first {
			require.Equal(t, []string{"b 10/1d used 0"}, caps)
			first[place] = []string{"b 10/1d used 3"}
		}
		for range 2 {
			require.Equal(t, first, f.start(file(`,"team_id":"t"`), nil))
			require.Empty(t, log.Fatals())
		}
	})
}

// A model config whose scope the file changes, from everyone's to a key's or back, holds only where the file puts it now,
// also when a row with its ID is still stored from before the upgrade. Its caps start at zero there.
func TestAModelConfigTheFileGivesAnotherScopeLeavesTheOldOne(t *testing.T) {
	file := func(scope string) string {
		return fmt.Sprintf(`{"virtual_keys":[{"id":"k","name":"k","value":"sk-bf-moved-config","is_active":true}],
			"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"}],"rate_limits":[{"id":"r","token_max_limit":100,"token_reset_duration":"1h"}],
			"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":["b"],"rate_limit_id":"r"%s}]}`, scope)
	}
	everyone, key := file(""), file(`,"scope":"virtual_key","scope_id":"k"`)
	for _, tc := range []struct {
		name, first, second, place string
		kept                       bool
	}{
		{"everyone's to a key's", everyone, key, "k: gpt-4o", false},
		{"everyone's to a key's after the upgrade", everyone, key, "k: gpt-4o", true},
		{"a key's to everyone's", key, everyone, "gpt-4o", false},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s", tc.name, mode), func(t *testing.T) {
				log := initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(tc.first, func(config *Config) {
					useLimits(t, config)
					if tc.kept {
						db := config.ConfigStore.DB()
						require.NoError(t, db.Create(&tables.TableRateLimit{ID: "r", TokenMaxLimit: schemas.Ptr(int64(100)), TokenResetDuration: schemas.Ptr("1h"), TokenCurrentUsage: 9}).Error)
						require.NoError(t, db.Omit("Budgets", "RateLimit").Create(&tables.TableModelConfig{ID: "m", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeGlobal, RateLimitID: schemas.Ptr("r")}).Error)
						require.NoError(t, db.Create(&tables.TableBudget{ID: "b", MaxLimit: 10, ResetDuration: "1d", CurrentUsage: 9, ModelConfigID: schemas.Ptr("m")}).Error)
					}
				})
				for range 2 {
					limits := f.start(tc.second, nil)
					require.Empty(t, log.Fatals())
					require.Equal(t, map[string][]string{tc.place: {"b 10/1d used 3", "r 100 tokens/1h used 4"}}, limits)
				}
			})
		}
	}
}

// A dashboard edit of a cap two entries of the file share outlasts every start on the same file, and an edit of the file
// that touches neither.
func TestADashboardEditOfASharedCapStays(t *testing.T) {
	initTestLogger()
	file := func(other int) string {
		return fmt.Sprintf(`{"budgets":[{"id":"b1","max_limit":10,"reset_duration":"1M"},{"id":"b2","max_limit":30,"reset_duration":"1M"},{"id":"b3","max_limit":%d,"reset_duration":"1M"}],
			"providers":[{"name":"openai","budget_id":"b1"}],
			"model_configs":[{"id":"s","model_name":"*","provider":"openai","budget_ids":["b2"]},{"id":"m","model_name":"gpt-4o","budget_ids":["b3"]}]}`, other)
	}
	for _, edited := range []float64{5, 77} {
		f := &limitFile{t: t, dir: createTempDir(t)}
		f.start(file(10), func(config *Config) {
			useLimits(t, config)
			require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimitWindow{}).Where("max_cost = 10 AND id <> ?", "b3").UpdateColumn("max_cost", edited).Error)
		})
		for _, other := range []int{10, 20, 20} {
			require.Equal(t, map[string][]string{"openai": {fmt.Sprintf("b1 %v/1M used 3", edited)}, "gpt-4o": {fmt.Sprintf("b3 %d/1M used 3", other)}}, f.start(file(other), nil))
		}
	}
}

// A cap set in the dashboard outlasts an entry of the file that shares its place and period for a while, when the file
// may leave it: the window has the lower cap of the two, and the dashboard's own again once the entry goes elsewhere, is
// raised or is dropped.
func TestADashboardCapOutlastsAnEntryThatJoinsIt(t *testing.T) {
	initTestLogger()
	file := func(cost int, period string) string {
		return fmt.Sprintf(`{"budgets":[{"id":"b","max_limit":%d,"reset_duration":%q}],"providers":[{"name":"openai","budget_id":"b"}]}`, cost, period)
	}
	for name, tc := range map[string]struct {
		then string
		want []string
	}{
		"the entry gets another period": {file(25, "1d"), []string{"77/1M used 3", "25/1d used 3"}},
		"the entry drops it":            {`{"providers":[{"name":"openai"}]}`, []string{"77/1M used 3"}},
		"the entry is raised":           {file(50, "1M"), []string{"50/1M used 3"}},
		"the entry is raised above it":  {file(90, "1M"), []string{"77/1M used 3"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t)}
			f.start("{}", func(config *Config) {
				db := config.ConfigStore.DB()
				openai, cost := "openai", 77.0
				require.NoError(t, db.Create(&tables.TableLimit{ID: "own", Scope: tables.ModelConfigScopeGlobal, Provider: &openai, Model: tables.ModelConfigAllModels}).Error)
				require.NoError(t, db.Create(&tables.TableLimitWindow{ID: "own-month", LimitID: "own", ResetPeriod: "1M", MaxCost: &cost}).Error)
				useLimits(t, config)
			})
			caps := func(governance string) []string {
				var out []string
				for _, of := range f.start(governance, nil) {
					for _, c := range of {
						out = append(out, c[strings.Index(c, " ")+1:])
					}
				}
				return out
			}
			for range 2 {
				require.Equal(t, []string{"20/1M used 3"}, caps(file(20, "1M")))
			}
			for range 2 {
				require.ElementsMatch(t, tc.want, caps(tc.then))
			}
		})
	}
}

// A model config's calendar switch holds for the cap its place keeps, also when the entry no longer states that cap.
func TestACalendarSwitchReachesACapItsEntryNoLongerStates(t *testing.T) {
	initTestLogger()
	f := &limitFile{t: t, dir: createTempDir(t)}
	file := func(model string) string {
		return `{"budgets":[{"id":"b","max_limit":10,"reset_duration":"1M"}],"model_configs":[{"id":"m","model_name":"gpt-4o"` + model + `}]}`
	}
	f.start(file(`,"budget_ids":["b"]`), nil)
	for range 2 {
		limits := f.start(file(`,"calendar_aligned":true`), func(config *Config) {
			var aligned []bool
			require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimit{}).Pluck("calendar_aligned", &aligned).Error)
			require.Equal(t, []bool{true}, aligned)
		})
		require.Equal(t, map[string][]string{"gpt-4o": {"b 10/1M used 0"}}, limits)
	}
}

// A model config that names another model leaves the raise of the provider's own cap where it is.
func TestARaiseOfAProvidersCapStaysWhenAModelConfigLeaves(t *testing.T) {
	initTestLogger()
	file := func(model string) string {
		return fmt.Sprintf(`{"budgets":[{"id":"b1","max_limit":10,"reset_duration":"1d"},{"id":"b2","max_limit":20,"reset_duration":"1M"}],
			"providers":[{"name":"openai","budget_id":"b1"}],"model_configs":[{"id":"s","model_name":%q,"provider":"openai","budget_ids":["b2"]}]}`, model)
	}
	f := &limitFile{t: t, dir: createTempDir(t)}
	f.start(file("*"), func(config *Config) {
		require.NoError(t, config.ConfigStore.DB().Create([]tables.TableLimitOverride{{WindowID: "b1", Amount: 5, Mode: tables.BudgetOverrideModeForever}, {WindowID: "b2", Amount: 6, Mode: tables.BudgetOverrideModeForever}}).Error)
	})
	f.start(file("gpt-4o"), func(config *Config) {
		raised := map[string]float64{}
		var rows []tables.TableLimitOverride
		require.NoError(t, config.ConfigStore.DB().Find(&rows).Error)
		for _, o := range rows {
			raised[o.WindowID] = o.Amount
		}
		require.Equal(t, map[string]float64{"b1": 5, "b2": 6}, raised)
	})
}

// A limit of the file on a provider that is not configured is named, with the provider, when the gateway starts: it
// cannot be stored, so nobody is held to it.
func TestALimitOnAProviderThatIsNotConfiguredIsNamed(t *testing.T) {
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		for cap, links := range map[string]string{"budget": `"budget_ids":["b"]`, "rate limit": `"rate_limit_id":"r"`} {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s", cap, mode), func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				log := initTestLogger()
				require.Empty(t, f.start(`{"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"}],"rate_limits":[{"id":"r","token_max_limit":10,"token_reset_duration":"1d"}],
					"model_configs":[{"id":"groq-limit","model_name":"gpt-4o","provider":"groq",`+links+`}]}`, nil))
				require.True(t, slices.ContainsFunc(log.Warnings(), func(w string) bool {
					return strings.Contains(w, `limit "groq-limit"`) && strings.Contains(w, `provider "groq" is not configured`)
				}), log.Warnings())
			})
		}
	}
}

// A limit of an unchanged file that was left out for want of its provider applies from the first start with the provider
// configured, whichever entry states it. One the dashboard then removes stays away.
func TestALimitAppliesOnceItsProviderIsConfigured(t *testing.T) {
	key := func(more string) string {
		return `"virtual_keys":[{"id":"ci","name":"ci","value":"sk-bf-ci","provider_configs":[{"provider":"groq","allowed_models":["*"],"weight":1` + more + `}]}]`
	}
	rate := `"rate_limits":[{"id":"r","token_max_limit":10,"token_reset_duration":"1d"}]`
	for name, file := range map[string]string{
		"model config":                    `{` + rate + `,"model_configs":[{"id":"m","model_name":"gpt-4o","provider":"groq","rate_limit_id":"r"}]}`,
		"rate limit of a key's provider":  `{` + rate + `,` + key(`,"rate_limit_id":"r"`) + `}`,
		"a key's provider states its own": `{` + key(`,"rate_limit":{"id":"r","token_max_limit":10,"token_reset_duration":"1d"}`) + `}`,
		"budget of a key's provider":      `{` + key(`,"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"}]`) + `}`,
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				for range 2 {
					require.Empty(t, f.start(file, nil))
				}
				f.moreProviders = []string{"groq"}
				require.Len(t, f.start(file, nil), 1)
				require.Len(t, f.start(file, func(config *Config) {
					require.NoError(t, config.ConfigStore.DB().Where("1 = 1").Delete(&tables.TableLimit{}).Error)
				}), 1)
				if mode == "" && name != "model config" {
					require.Empty(t, f.start(file, nil), "removed in the dashboard")
				}
			})
		}
	}
}

// A model config of the file that takes the place of another one goes on with its own usage of tokens, whether the other is
// dropped or takes its place in turn, and whether the model, the provider or the key it names changed.
func TestAModelConfigThatTakesAnothersPlaceKeepsItsOwnTokens(t *testing.T) {
	config := func(id, place string) string {
		return fmt.Sprintf(`{"id": "m%[1]s", %[2]s, "rate_limit_id": "r%[1]s"}`, id, place)
	}
	file := func(configs string) string {
		return `{"rate_limits": [{"id": "r1", "token_max_limit": 30, "token_reset_duration": "1d"}, {"id": "r2", "token_max_limit": 200, "token_reset_duration": "1d"}],
			"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci"}], "model_configs": [` + configs + `]}`
	}
	for name, places := range map[string][2]string{
		"model":          {`"model_name": "gpt-4o"`, `"model_name": "gpt-5"`},
		"provider":       {`"model_name": "gpt-4o"`, `"model_name": "gpt-4o", "provider": "openai"`},
		"key":            {`"model_name": "gpt-4o"`, `"model_name": "gpt-4o", "scope": "virtual_key", "scope_id": "ci"`},
		"model of a key": {`"model_name": "gpt-4o", "scope": "virtual_key", "scope_id": "ci"`, `"model_name": "gpt-5", "scope": "virtual_key", "scope_id": "ci"`},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			for change, after := range map[string]string{"dropped": config("1", places[1]), "swapped": config("1", places[1]) + ", " + config("2", places[0])} {
				t.Run(name+"/"+change+"/"+mode, func(t *testing.T) {
					initTestLogger()
					f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
					tokens := func(config *Config) map[int64]int64 {
						var windows []tables.TableLimitWindow
						require.NoError(t, config.ConfigStore.DB().Find(&windows).Error)
						used := map[int64]int64{}
						for _, w := range windows {
							var c tables.TableLimitCounter
							require.NoError(t, config.ConfigStore.DB().Where("window_id = ?", w.ID).Limit(1).Find(&c).Error)
							used[*w.MaxTokens] = c.Tokens
						}
						return used
					}
					f.start(file(config("1", places[0])+", "+config("2", places[1])), func(config *Config) {
						var windows []tables.TableLimitWindow
						require.NoError(t, config.ConfigStore.DB().Find(&windows).Error)
						for _, w := range windows {
							require.NoError(t, config.ConfigStore.DB().Create(&tables.TableLimitCounter{WindowID: w.ID, WindowStart: &w.CreatedAt, Tokens: map[int64]int64{30: 4, 200: 50}[*w.MaxTokens]}).Error)
						}
						require.Equal(t, map[int64]int64{30: 4, 200: 50}, tokens(config))
					})
					want := map[int64]int64{30: 4}
					if change == "swapped" {
						want[200] = 50
					}
					for range 2 {
						f.start(file(after), func(config *Config) { require.Equal(t, want, tokens(config), "tokens used, by cap") })
					}
				})
			}
		}
	}
}

// Without a database, what config.json says was already used of a model's or provider's limit counts.
func TestUsageAFileStatesCountsWithoutADatabase(t *testing.T) {
	log, dir, ctx := initTestLogger(), createTempDir(t), context.Background()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{
		"$schema": "https://www.getbifrost.ai/schema", "config_store": {"enabled": false},
		"providers": {"openai": {"keys": [{"name": "k", "value": "sk-1", "models": ["*"], "weight": 1}]}},
		"governance": {
			"budgets": [{"id": "b-provider", "max_limit": 10, "reset_duration": "1d", "current_usage": 10}, {"id": "b-model", "max_limit": 10, "reset_duration": "1d", "current_usage": 9, "model_config_id": "m"}],
			"rate_limits": [{"id": "r", "token_max_limit": 100, "token_reset_duration": "1h", "token_current_usage": 100}],
			"providers": [{"name": "openai", "budget_id": "b-provider"}],
			"model_configs": [{"id": "m", "model_name": "gpt-4o"}, {"id": "n", "model_name": "o3", "rate_limit_id": "r"}]
		}}`), 0o600))
	config, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { config.Close(ctx) })
	require.Nil(t, config.ConfigStore)
	require.Empty(t, log.Fatals())
	store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, config.LiveStore, nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		want     governance.Decision
	}{
		{schemas.OpenAI, "gpt-3.5", governance.DecisionBudgetExceeded},
		{schemas.Anthropic, "o3", governance.DecisionTokenLimited},
		{schemas.Anthropic, "gpt-4o", governance.DecisionAllow},
	} {
		limits := store.GlobalModelLimits(ctx, tc.provider, tc.model)
		require.Len(t, limits, 1)
		decision, _ := store.CheckLimits(ctx, limits, nil)
		require.Equal(t, tc.want, decision, "%s %s", tc.provider, tc.model)
		if tc.want == governance.DecisionAllow {
			store.ChargeLimits(ctx, limits, governance.CounterUsage{Cost: 1})
			decision, _ = store.CheckLimits(ctx, limits, nil)
			require.Equal(t, governance.DecisionBudgetExceeded, decision, "the 9 dollars stated and the one charged")
		}
	}
}

// Without a database, a key of config.json is held to the limits its entry gives it, on every model, on one of its
// providers and on a model of that provider, and its team and customer are held to the limit of their entries, with the usage the file states.
func TestAKeysLimitsHoldWithoutADatabase(t *testing.T) {
	log, dir, ctx := initTestLogger(), createTempDir(t), context.Background()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{
		"$schema": "https://www.getbifrost.ai/schema", "config_store": {"enabled": false},
		"providers": {"openai": {"keys": [{"name": "k", "value": "sk-1", "models": ["*"], "weight": 1}]}, "anthropic": {"keys": [{"name": "k2", "value": "sk-2", "models": ["*"], "weight": 1}]}},
		"governance": {
			"budgets": [{"id": "b-model", "max_limit": 10, "reset_duration": "1d", "current_usage": 10, "model_config_id": "m"}, {"id": "b-team", "max_limit": 10, "reset_duration": "1d", "current_usage": 10, "team_id": "ml"}, {"id": "b-customer", "max_limit": 10, "reset_duration": "1d", "current_usage": 9}],
			"rate_limits": [{"id": "r", "token_max_limit": 100, "token_reset_duration": "1h", "token_current_usage": 100}, {"id": "r-customer", "token_max_limit": 100, "token_reset_duration": "1h", "token_current_usage": 100}],
			"teams": [{"id": "ml", "name": "ml"}],
			"customers": [{"id": "acme", "name": "acme", "budget_id": "b-customer", "rate_limit_id": "r-customer"}],
			"virtual_keys": [
				{"id": "spent", "name": "spent", "value": "sk-bf-spent", "is_active": true, "rate_limit_id": "r", "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1}]},
				{"id": "ci", "name": "ci", "value": "sk-bf-ci", "is_active": true, "budgets": [{"id": "b-key", "max_limit": 10, "reset_duration": "1d", "current_usage": 9}],
					"provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1}, {"provider": "anthropic", "allowed_models": ["*"], "weight": 1, "budgets": [{"id": "b-provider", "max_limit": 10, "reset_duration": "1d", "current_usage": 10}]}]}],
			"model_configs": [{"id": "m", "model_name": "gpt-4o", "scope": "virtual_key", "scope_id": "ci"}]
		}}`), 0o600))
	config, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { config.Close(ctx) })
	require.Nil(t, config.ConfigStore)
	require.Empty(t, log.Fatals())
	store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, config.LiveStore, nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		key      string
		provider schemas.ModelProvider
		model    string
		limits   int
		want     governance.Decision
	}{
		{"spent", schemas.OpenAI, "gpt-4o", 1, governance.DecisionTokenLimited},
		{"ci", schemas.OpenAI, "gpt-3.5", 1, governance.DecisionAllow},
		{"ci", schemas.OpenAI, "gpt-4o", 2, governance.DecisionBudgetExceeded},
		{"ci", schemas.Anthropic, "claude", 2, governance.DecisionBudgetExceeded},
	} {
		limits := store.PermitModelLimits(ctx, grant.NewPermit(grant.PermitVirtualKey, tc.key, tc.key, true, false), tc.provider, tc.model)
		require.Len(t, limits, tc.limits, "%s %s", tc.key, tc.model)
		decision, _ := store.CheckLimits(ctx, limits, nil)
		require.Equal(t, tc.want, decision, "%s %s %s", tc.key, tc.provider, tc.model)
	}
	decision, _ := store.CheckLimits(ctx, store.TeamLimits("ml"), nil)
	require.Equal(t, governance.DecisionBudgetExceeded, decision)
	decision, _ = store.CheckLimits(ctx, store.CustomerLimits("acme"), nil)
	require.Equal(t, governance.DecisionTokenLimited, decision)
}

// A rate limit has the owner whose entry names it. One that several entries name stays with the first of them, and when that
// one names it no more it goes to the other, from the first start on, though the other's entry is as it was and the hash of a
// team's or a customer's leaves its rate limit out. One the dashboard removed does not come back. A model config stops the
// start when it names the rate limit of another model config, which a key's limits are too, or of a team.
func TestARateLimitGoesToTheOwnerTheFileNames(t *testing.T) {
	type owner struct{ name, section, place, entry string }
	owners := []owner{
		{"key", "virtual_keys", "%s: *", `"id": "%[1]s", "name": "%[1]s", "value": "sk-bf-%[1]s"%[2]s`},
		{"key's provider", "virtual_keys", "%s: * on openai", `"id": "%[1]s", "name": "%[1]s", "value": "sk-bf-%[1]s", "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1%[2]s}]`},
		{"team", "teams", "%s: *", `"id": "%[1]s", "name": "%[1]s"%[2]s`},
		{"customer", "customers", "%s: *", `"id": "%[1]s", "name": "%[1]s"%[2]s`},
		{"model", "model_configs", "%s", `"id": "of %[1]s", "model_name": "%[1]s"%[2]s`},
	}
	// file has the owner "from" and the owner "to", each with or without the rate limit.
	file := func(from, to owner, fromHas, toHas bool) string {
		sections := map[string][]string{}
		for _, end := range []struct {
			owner
			id  string
			has bool
		}{{from, "from", fromHas}, {to, "to", toHas}} {
			names := ""
			if end.has {
				names = `, "rate_limit_id": "r"`
			}
			sections[end.section] = append(sections[end.section], "{"+fmt.Sprintf(end.entry, end.id, names)+"}")
		}
		text := `{"rate_limits": [{"id": "r", "token_max_limit": 10, "token_reset_duration": "1h"}]`
		for _, section := range slices.Sorted(maps.Keys(sections)) {
			text += fmt.Sprintf(", %q: [%s]", section, strings.Join(sections[section], ", "))
		}
		return text + "}"
	}
	caps := func(at string, used int) map[string][]string {
		return map[string][]string{at: {fmt.Sprintf("r 10 tokens/1h used %d", used)}}
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		for _, from := range owners {
			for _, to := range owners {
				for _, both := range []bool{false, true} {
					t.Run(fmt.Sprintf("source_of_truth=%s/%s to %s/named by both before=%t", mode, from.name, to.name, both), func(t *testing.T) {
						log := initTestLogger()
						f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
						// refused checks a start that a model config stops, since a key, a team or another model config has its rate limit.
						refused := func() {
							require.Contains(t, strings.Join(log.Fatals(), "; "), `rate_limit_id "r" is already linked to`)
						}
						had := f.start(file(from, to, true, both), func(config *Config) { useLimits(t, config) })
						if both && (from.name == "model" && (to.name == "team" || to.name == "model") || from.name == "team" && to.name == "model") {
							refused()
							return
						}
						at, goes := fmt.Sprintf(from.place, "from"), fmt.Sprintf(to.place, "to")
						want := caps(goes, 0)
						if len(had[goes]) > 0 {
							require.True(t, both)
							want = caps(goes, 4) // it had it already
						} else {
							require.Equal(t, caps(at, 0), had)
						}
						for start := range 3 {
							log = initTestLogger()
							limits := f.start(file(from, to, false, true), nil)
							if mode == "" && !both && to.name == "model" && (from.section == "virtual_keys" || from.name == "team") {
								refused()
								continue
							}
							require.Equal(t, want, limits, "start %d: %q", start+1, log.Fatals())
						}
					})
				}
			}
		}
	}
	for _, o := range owners {
		if o.name == "model" { // without its limit there is no model config, so the file makes it again
			continue
		}
		t.Run("removed in the dashboard/"+o.name, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t)}
			text := file(o, o, true, false)
			f.start(text, func(config *Config) {
				require.NoError(t, config.ConfigStore.DB().Where("1 = 1").Delete(&tables.TableLimitV2Row{}).Error)
				require.NoError(t, config.ConfigStore.DB().Where("1 = 1").Delete(&tables.TableLimitWindow{}).Error)
				require.NoError(t, config.ConfigStore.DB().Where("1 = 1").Delete(&tables.TableLimit{}).Error)
			})
			require.Empty(t, f.start(text, nil))
		})
	}
}

// A rate limit two keys and a team state themselves under one ID stays with the first key, with the caps that one states.
func TestARateLimitTwoKeysStateHasTheCapsOfTheOneThatKeepsIt(t *testing.T) {
	initTestLogger()
	owner := func(id string, tokens int) string {
		return fmt.Sprintf(`{"id": "%[1]s", "name": "%[1]s", "value": "sk-bf-%[1]s", "rate_limit": {"id": "x", "token_max_limit": %[2]d, "token_reset_duration": "1h"}}`, id, tokens)
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
		for range 2 {
			require.Equal(t, map[string][]string{"ci: *": {"x 10 tokens/1h used 0"}},
				f.start(`{"virtual_keys": [`+owner("ci", 10)+", "+owner("deploy", 20)+`], "teams": [`+owner("ml", 30)+`]}`, func(config *Config) {
					var team tables.TableTeam
					require.NoError(t, config.ConfigStore.DB().First(&team, "id = ?", "ml").Error)
					require.Nil(t, team.RateLimitID, "source_of_truth=%q", mode)
				}), "source_of_truth=%q", mode)
		}
	}
}

// A new model config whose entry states a budget that another owner has stored takes it whole, as one that lists the budget
// by ID does: the budget has one owner, with the cap and period of the entry and nothing used, the other owner is left
// without it, and the next start on the file changes nothing. The sync locks the owner that loses it. An owner the file
// names too and that keeps the budget is TestABudgetAKeyAndATeamState's.
func TestAModelConfigTakesABudgetItsEntryStatesFromItsOwner(t *testing.T) {
	const budget = `"budgets": [{"id": "b", "max_limit": 100, "reset_duration": "1d"}]`
	const file = `{"model_configs": [{"id": "new", "model_name": "gpt-4o", "budgets": [{"id": "b", "max_limit": 7, "reset_duration": "1M"}]}]}`
	for _, owner := range []struct{ name, entry, place, scope, id string }{
		{"a team", `"teams": [{"id": "ml", "name": "ml", ` + budget + `}]`, "ml: *", tables.LimitScopeTeam, "ml"},
		{"a customer", `"customers": [{"id": "acme", "name": "acme", ` + budget + `}]`, "acme: *", tables.LimitScopeCustomer, "acme"},
		{"a key", `"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", ` + budget + `}]`, "ci: *", tables.ModelConfigScopeVirtualKey, "ci"},
		{"a key's provider", `"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "provider_configs": [{"provider": "openai", ` + budget + `}]}]`, "ci: * on openai", tables.ModelConfigScopeVirtualKey, "ci"},
		{"another model config", `"model_configs": [{"id": "old", "model_name": "gpt-5", ` + budget + `}]`, "gpt-5", "", ""},
		{"a provider", budget + `, "providers": [{"name": "openai", "budget_id": "b"}]`, "openai", "", ""},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run("source_of_truth="+mode+"/"+owner.name, func(t *testing.T) {
				log := initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				first := f.start(`{`+owner.entry+`}`, func(config *Config) {
					useLimits(t, config)
					if owner.scope == "" {
						return // the limits of the deployment are locked whole
					}
					stated := &configstore.GovernanceConfig{ModelConfigs: []tables.TableModelConfig{{ID: "new", ModelName: "gpt-4o", Budgets: []tables.TableBudget{{ID: "b"}}}}}
					require.NoError(t, config.ConfigStore.DB().Transaction(func(tx *gorm.DB) error {
						locked, err := lockLimitOwners(context.Background(), tx, &configstore.GovernanceConfig{}, stated, false)
						require.Equal(t, []string{owner.id}, locked[owner.scope])
						return err
					}))
				})
				require.Equal(t, map[string][]string{owner.place: {"b 100/1d used 0"}}, first)
				for i := range 2 {
					limits := f.start(file, nil)
					require.Empty(t, log.Fatals(), "start %d", i+1)
					require.Equal(t, map[string][]string{"gpt-4o": {"b 7/1M used 0"}}, limits, "start %d", i+1)
				}
			})
		}
	}
}

// A start refuses a new budget that a key and a team or customer both state in their entries when governance.budgets lists
// it as well. Any other budget they share goes to one of them, with an error in the log at every start, and a file that
// started once starts again with the same limits, also when the key had the budget before the other entry stated it.
func TestABudgetAKeyAndATeamState(t *testing.T) {
	budget := func(more string) string { return `{"id": "x", "max_limit": 10, "reset_duration": "1M"` + more + `}` }
	file := func(listed, key, provider, team, customer string) string {
		return `{"budgets": [` + listed + `], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [` + key + `], "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "budgets": [` + provider + `]}]}],
			"teams": [{"id": "ml", "name": "ml", "budgets": [` + team + `]}], "customers": [{"id": "acme", "name": "acme", "budgets": [` + customer + `]}]}`
	}
	x := budget("")
	onKey, onProvider := file("", x, "", "", ""), file("", "", x, "", "")
	fresh, kept := map[string][]string{"ci: *": {"x 10/1M used 0"}}, map[string][]string{"ci: *": {"x 10/1M used 3"}}
	keptOnProvider := map[string][]string{"ci: * on openai": {"x 10/1M used 3"}}
	theTeams := map[string][]string{"ml: *": {"x 10/1M used 0"}}
	for _, tc := range []struct {
		name, first, file string
		split, configJSON map[string][]string // storedLimits by source of truth
	}{
		{"new and listed, with a team", "", file(x, x, "", x, ""), fresh, fresh},
		{"new and listed, with a customer", "", file(x, x, "", "", x), fresh, fresh},
		{"new, with a team", "", file("", x, "", x, ""), fresh, fresh},
		{"new, with a customer", "", file("", x, "", "", x), fresh, fresh},
		{"new, listed for a team", "", file(budget(`, "team_id": "ml"`), x, "", "", ""), theTeams, fresh},
		{"the key's, with a team", onKey, file("", x, "", x, ""), kept, kept},
		{"the key's, listed and with a team", onKey, file(x, x, "", x, ""), kept, kept},
		{"the key's, with a customer", onKey, file("", x, "", "", x), kept, kept},
		{"the key's, listed for a team", onKey, file(budget(`, "team_id": "ml"`), x, "", "", ""), theTeams, kept},
		{"its provider's, listed for a customer", onProvider, file(budget(`, "customer_id": "acme"`), "", x, "", ""), map[string][]string{"acme: *": {"x 10/1M used 0"}}, keptOnProvider},
	} {
		for mode, want := range map[string]map[string][]string{"": tc.split, SourceOfTruthConfigJSON: tc.configJSON} {
			t.Run("source_of_truth="+mode+"/"+tc.name, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				if tc.first != "" {
					f.start(tc.first, func(config *Config) { useLimits(t, config) })
				}
				renamed := strings.NewReplacer(`"name": "ml"`, `"name": "ml 2"`, `"name": "acme"`, `"name": "acme 2"`).Replace(tc.file)
				for i, text := range []string{tc.file, tc.file, renamed} {
					log := initTestLogger() // a start that fails says so as a fatal line, which ends the process
					limits := f.start(text, nil)
					require.Empty(t, log.Fatals(), "start %d", i+1)
					require.Equal(t, want, limits, "start %d", i+1)
					require.True(t, slices.ContainsFunc(log.Errors(), func(e string) bool { return strings.Contains(e, `budget "x" for more than one owner`) }), "start %d", i+1)
				}
			})
		}
	}
}

// The entry of a key, a team or a customer in a file keeps its calendar switch on its own row when it has no limit. A
// budget it gets in the dashboard later takes the switch, which stays through a restart, and a switch turned off in an
// edited entry reaches that budget. Without source_of_truth the switch alone does not make an entry an edited one, and an edited entry of a
// customer states all its budgets, so the one of the dashboard goes.
func TestAnOwnerOfAFileKeepsItsCalendarSwitchWithoutALimit(t *testing.T) {
	for scope, entry := range map[string]string{
		tables.ModelConfigScopeVirtualKey: `{"virtual_keys": [{"id": "ci", "name": "ci%[2]s", "value": "sk-bf-ci", "is_active": true, "calendar_aligned": %[1]v, "provider_configs": [{"provider": "openai", "allowed_models": ["*"], "weight": 1}]}]}`,
		tables.LimitScopeTeam:             `{"budgets": [], "teams": [{"id": "ci", "name": "ci%[2]s", "calendar_aligned": %[1]v}]}`,
		tables.LimitScopeCustomer:         `{"customers": [{"id": "ci", "name": "ci%[2]s", "calendar_aligned": %[1]v}]}`,
	} {
		t.Run(scope, func(t *testing.T) { checkCalendarSwitchWithoutALimit(t, scope, entry) })
	}
}

// checkCalendarSwitchWithoutALimit is TestAnOwnerOfAFileKeepsItsCalendarSwitchWithoutALimit for an owner of scope, whose
// entry takes the switch and an addition to its name.
func checkCalendarSwitchWithoutALimit(t *testing.T, scope, entry string) {
	initTestLogger()
	key := func(aligned bool, edited string) string { return fmt.Sprintf(entry, aligned, edited) }
	switches := func(config *Config) (onKey bool, onLimits []bool) {
		db := config.ConfigStore.DB()
		require.NoError(t, db.Table(limitOwnerOf(scope).table).Where("id = ?", "ci").Pluck("calendar_aligned", &onKey).Error)
		require.NoError(t, db.Model(&tables.TableLimit{}).Where("scope_id = ?", "ci").Pluck("calendar_aligned", &onLimits).Error)
		return onKey, onLimits
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
		require.Empty(t, f.start(key(true, ""), func(config *Config) {
			onKey, onLimits := switches(config)
			require.True(t, onKey)
			require.Empty(t, onLimits)
			require.NoError(t, config.ConfigStore.ExecuteTransaction(context.Background(), func(tx *gorm.DB) error {
				_, err := config.ConfigStore.SaveLimit(context.Background(), tx, scope, "ci", "", configstore.PlacedLimit{Model: tables.ModelConfigAllModels,
					Config: tables.LimitConfig{CalendarAligned: onKey, Windows: []tables.LimitWindowConfig{{Reset: "1M", Cost: schemas.Ptr(100.0)}}}})
				return err
			}))
		}))
		for _, step := range []struct {
			governance string
			aligned    bool
			keeps      bool
		}{
			{key(true, ""), true, mode == ""},
			{key(false, ""), mode == "", mode == ""},
			{key(false, "edited"), false, mode == "" && !limitOwnerOf(scope).allBudgets},
		} {
			f.start(step.governance, func(config *Config) {
				onKey, onLimits := switches(config)
				require.Equal(t, step.aligned, onKey, "%q %s", mode, step.governance)
				if !step.keeps {
					require.Empty(t, onLimits, "the file decides, and gives the owner no limit")
					return
				}
				require.Equal(t, []bool{step.aligned}, onLimits)
				var limit string
				require.NoError(t, config.ConfigStore.DB().Model(&tables.TableLimit{}).Where("scope_id = ?", "ci").Pluck("id", &limit).Error)
				store, err := governance.NewLocalGovernanceStore(context.Background(), governance.NewMockLogger(), config.ConfigStore, config.LiveStore, nil)
				require.NoError(t, err)
				defer store.Close()
				_, windows := store.LimitUse(schemas.LimitRef{ID: limit}, nil)
				require.Len(t, windows, 1)
				month := time.Now().UTC()
				require.Equal(t, step.aligned, windows[0].Start.Equal(time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)), "the period starts on %v", windows[0].Start)
			})
		}
	}
}

// governs plays an access profile that replaces the own limits of the team, customer or business unit id, and of the keys
// under it, until the test ends.
func governs(t *testing.T, id string) {
	governance.RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, _, holder string) (string, error) {
		if holder == id {
			return "Gold", nil
		}
		return "", nil
	})
	t.Cleanup(func() { governance.RegisterLegacyLimitGuard(nil) })
}

// A key whose team has an access profile gets no limit from a file at any start, whether nothing has the budget its entry
// states or another key does. It keeps the limits it has from before, and the other key keeps its budget.
func TestAFileNeverGivesAKeyUnderAProfileALimit(t *testing.T) {
	const own, x, r = `{"id": "own", "max_limit": 5, "reset_duration": "1h"}`, `{"id": "x", "max_limit": 10, "reset_duration": "1d"}`, `, "rate_limit_id": "r"`
	key := func(id, budgets, provider, more string) string {
		return fmt.Sprintf(`{"id": %[1]q, "name": %[1]q, "value": "sk-bf-%[1]s", "budgets": [%s], "provider_configs": [{"provider": "openai", "allowed_models": ["*"]%s}]%s}`, id, budgets, provider, more)
	}
	file := func(keys ...string) string {
		return `{"rate_limits": [{"id": "r", "token_max_limit": 10, "token_reset_duration": "1h"}], "teams": [{"id": "ml", "name": "ml"}], "virtual_keys": [` + strings.Join(keys, ", ") + `]}`
	}
	const ofTeam = `, "team_id": "ml"`
	for _, tc := range []struct {
		name, before, after string
		want                map[string][]string
	}{
		{"new", "", file(key("ci", x, `, "budgets": [`+own+`]`+r, ofTeam+r)), map[string][]string{}},
		{"without a limit", file(key("ci", "", "", ofTeam)), file(key("ci", x, `, "budgets": [`+own+`]`+r, ofTeam+r)), map[string][]string{}},
		{"with a limit", file(key("ci", own, "", ofTeam)), file(key("ci", own+", "+x, "", ofTeam+r)), map[string][]string{"ci: *": {"own 5/1h used 3"}}},
		{"another key's budget", file(key("ci", own, "", ofTeam), key("cj", x, "", "")), file(key("ci", own+", "+x, "", ofTeam), key("cj", "", "", "")),
			map[string][]string{"ci: *": {"own 5/1h used 3"}, "cj: *": {"x 10/1d used 3"}}},
		{"another key's budget, on a provider", file(key("ci", "", `, "budgets": [`+own+`]`, ofTeam), key("cj", x, "", "")), file(key("ci", "", `, "budgets": [`+own+", "+x+`]`, ofTeam), key("cj", "", "", "")),
			map[string][]string{"ci: * on openai": {"own 5/1h used 3"}, "cj: *": {"x 10/1d used 3"}}},
		{"another key's rate limit", file(key("ci", own, "", ofTeam), key("cj", "", "", r)), file(key("ci", own, "", ofTeam+r), key("cj", "", "", "")),
			map[string][]string{"ci: *": {"own 5/1h used 3"}}}, // the entry of cj, which changed too, no longer names it
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t)}
			if tc.before != "" {
				f.start(tc.before, func(config *Config) { useLimits(t, config) })
			}
			governs(t, "ml")
			for start := range 3 {
				log := initTestLogger()
				require.Equal(t, tc.want, f.start(tc.after, nil), "start %d", start+1)
				require.Empty(t, log.Fatals())
				require.Contains(t, strings.Join(log.Warnings(), " "), `virtual key "ci" in config.json carries budgets`, "start %d", start+1)
			}
		})
	}
}

// A listed cap that no limit can have does not stop a start when only a key under an access profile would have it, since
// such a key has no limit from a file. A warning says so. One that a key without a profile has too stops the start.
func TestACapOfAKeyUnderAProfileStopsNoStart(t *testing.T) {
	file := func(period string, tokens int, budgetOf, onKey, more string) string {
		return fmt.Sprintf(`{"budgets": [{"id": "b", "max_limit": 10, "reset_duration": %q%s}], "rate_limits": [{"id": "r", "token_max_limit": %d, "token_reset_duration": "1h"}],
			"teams": [{"id": "ml", "name": "ml"}], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "team_id": "ml"%s}]%s}`, period, budgetOf, tokens, onKey, more)
	}
	onProvider := `, "provider_configs": [{"id": 7, "provider": "openai", "allowed_models": ["*"], "rate_limit_id": "r"}]`
	config := `, "model_configs": [{"id": "m", "model_name": "gpt-4o", "scope": "virtual_key", "scope_id": "ci", "budget_ids": ["b"], "rate_limit_id": "r"}]`
	for name, tc := range map[string]struct{ budgetOf, onKey, more, refused string }{
		"on the key":           {`, "virtual_key_id": "ci"`, `, "rate_limit_id": "r"`, "", ""},
		"on its provider":      {`, "provider_config_id": 7`, onProvider, "", ""},
		"on its model":         {"", "", config, ""},
		"on another model too": {"", "", strings.Replace(config, `}]`, `}, {"id": "n", "model_name": "gpt-4o", "budget_ids": ["b"], "rate_limit_id": "r"}]`, 1), "budget \"b\" is attached"},
		"on a provider too":    {`, "virtual_key_id": "ci"`, `, "rate_limit_id": "r"`, `, "providers": [{"name": "openai", "budget_id": "b", "rate_limit_id": "r"}]`, `"b"`},
		"on nobody":            {"", "", "", `"b"`},
	} {
		for wrong, text := range map[string]string{"period": file("monthly", 1000, tc.budgetOf, tc.onKey, tc.more), "tokens": file("1d", 0, tc.budgetOf, tc.onKey, tc.more)} {
			t.Run(name+"/"+wrong, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t)}
				f.start(file("1d", 1000, tc.budgetOf, tc.onKey, tc.more), nil)
				governs(t, "ml")
				for range 2 {
					log := initTestLogger()
					f.start(text, nil)
					if tc.refused != "" {
						require.NotEmpty(t, log.Fatals())
						continue
					}
					require.Empty(t, log.Fatals())
					require.Contains(t, strings.Join(log.Warnings(), " "), `virtual key "ci" in config.json carries budgets`)
				}
			})
		}
	}
}

// A budget or a rate limit of the file that no owner has limits nothing. Every start names it, with a database or
// without, and none stores or lists it; the ones an owner has, whichever of the two names the other, are not named. One that
// is no valid cap stops the start, as one an owner has does.
func TestACapOfTheFileNobodyHasIsNamedAndNotStored(t *testing.T) {
	const held = `"budgets":[{"id":"alone","max_limit":10,"reset_duration":"1d"},{"id":"of-team","max_limit":10,"reset_duration":"1d","team_id":"t"},{"id":"named","max_limit":10,"reset_duration":"1d"}],
		"rate_limits":[{"id":"alone-rate","token_max_limit":10,"token_reset_duration":"1d"},{"id":"named-rate","token_max_limit":10,"token_reset_duration":"1d"}],
		"teams":[{"id":"t","name":"t"}],"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":["named"],"rate_limit_id":"named-rate"}]`
	requireNamed := func(t *testing.T, log *testLogger) {
		t.Helper()
		named := slices.DeleteFunc(slices.Clone(log.Warnings()), func(w string) bool { return !strings.Contains(w, "no owner has") })
		require.Equal(t, []string{
			`config.json: no owner has "alone" of governance.budgets, so it limits nothing and is not stored`,
			`config.json: no owner has "alone-rate" of governance.rate_limits, so it limits nothing and is not stored`,
		}, named)
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			for range 2 {
				log := initTestLogger()
				limits := f.start("{"+held+"}", func(config *Config) {
					budgets, err := config.ConfigStore.GetBudgets(t.Context())
					require.NoError(t, err)
					require.Len(t, budgets, 2)
					var rows int64
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Count(&rows).Error)
					require.Zero(t, rows)
				})
				require.Equal(t, map[string][]string{"t: *": {"of-team 10/1d used 0"}, "gpt-4o": {"named 10/1d used 0", "named-rate 10 tokens/1d used 0"}}, limits)
				requireNamed(t, log)
			}
			for _, bad := range []string{`"budgets":[{"id":"alone","max_limit":-1,"reset_duration":"1d"}]`, `"rate_limits":[{"id":"alone","token_max_limit":10,"token_reset_duration":"soon"}]`} {
				f.write("{" + bad + "}")
				log := initTestLogger()
				config, err := LoadConfig(t.Context(), f.dir)
				require.NoError(t, err)
				config.Close(t.Context())
				require.Contains(t, strings.Join(log.Fatals(), " "), `"alone"`)
			}
		})
	}
	t.Run("without a database", func(t *testing.T) {
		log, dir := initTestLogger(), createTempDir(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"config_store": {"enabled": false}, "governance": {`+held+`}}`), 0o600))
		config, err := LoadConfig(t.Context(), dir)
		require.NoError(t, err)
		t.Cleanup(func() { config.Close(context.Background()) })
		held := 0
		config.LiveStore.Collections.Limits.Range(func(*registry.Limit) bool { held++; return true })
		require.Equal(t, 2, held)
		requireNamed(t, log)
	})
}

// A listed budget or rate limit that a stored limit has is not called one nobody has, though no owner in the file names it:
// the file no longer has the model config, or leaves its limits out, and the limit keeps them.
func TestACapAStoredLimitKeepsIsNotCalledUnheld(t *testing.T) {
	const caps = `"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"}],"rate_limits":[{"id":"r","token_max_limit":10,"token_reset_duration":"1d"}]`
	const held = `{` + caps + `,"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":["b"],"rate_limit_id":"r"}]}`
	for name, tc := range map[string]struct {
		mode, edited string
		unheld       []string
	}{
		"the model config left the file": {"", `{` + caps + `,"model_configs":[]}`, nil},
		"it left a file that decides": {SourceOfTruthConfigJSON, `{` + caps + `,"model_configs":[]}`, []string{
			`config.json: no owner has "b" of governance.budgets, so it limits nothing and is not stored`,
			`config.json: no owner has "r" of governance.rate_limits, so it limits nothing and is not stored`,
		}},
		"it no longer names the budget": {"", `{` + caps + `,"model_configs":[{"id":"m","model_name":"gpt-4o","rate_limit_id":"r"}]}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: tc.mode}
			stored := f.start(held, nil)
			for range 2 {
				log := initTestLogger()
				limits := f.start(tc.edited, nil)
				require.Empty(t, log.Fatals())
				if tc.unheld == nil {
					require.Equal(t, stored, limits)
				} else {
					require.Empty(t, limits)
				}
				require.ElementsMatch(t, tc.unheld, slices.DeleteFunc(log.Warnings(), func(w string) bool { return !strings.Contains(w, "no owner has") }))
			}
		})
	}
}

// A model config of a project in the file of a build without projects is left out with a warning at each start, and the rest
// of the file is applied.
func TestAModelConfigOfAProjectStopsNoStart(t *testing.T) {
	const file = `{"budgets":[{"id":"b","max_limit":10,"reset_duration":"1d"},{"id":"of-project","max_limit":10,"reset_duration":"1d"}],
		"model_configs":[{"id":"m","model_name":"gpt-4o","budget_ids":["b"]},{"id":"p","model_name":"gpt-4o","scope":"project","scope_id":"one","budget_ids":["of-project"]}]}`
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			for range 2 {
				log := initTestLogger()
				require.Equal(t, map[string][]string{"gpt-4o": {"b 10/1d used 0"}}, f.start(file, nil))
				require.Empty(t, log.Fatals())
				require.Contains(t, log.Warnings(), `config.json: model config "p" is of a project, which this build does not have, so it limits nothing and is not stored`)
			}
		})
	}
}
