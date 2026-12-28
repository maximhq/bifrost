package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// These tests state what the limits written in config.json become when a gateway starts on it. The text of
// the files is what deployments have, so it is written out here rather than built from Go values; where a
// limit is stored is known to storedLimits, useLimits and editLimits alone.

// limitFile starts a gateway on config.json text and reads back which limits it then has.
type limitFile struct {
	t             *testing.T
	dir           string
	sourceOfTruth string
}

// start boots with this governance section, runs then on the running gateway, closes it, and returns the
// limits stored at each place after the boot.
func (f *limitFile) start(governance string, then func(*Config)) map[string][]string {
	f.t.Helper()
	require.True(f.t, json.Valid([]byte(governance)), governance)
	createConfigFile(f.t, f.dir, makeConfigDataWithProvidersAndDir(map[string]providerFileEntry{
		"openai": {Keys: []schemas.Key{{ID: "key-1", Name: "key-1", Value: *schemas.NewSecretVar("sk-test"), Weight: 1}}},
	}, f.dir))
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
	config, err := LoadConfig(context.Background(), f.dir)
	require.NoError(f.t, err)
	defer config.Close(context.Background())
	limits := storedLimits(f.t, config)
	if then != nil {
		then(config)
	}
	return limits
}

// storedLimits lists the caps stored at each place as "ID cap/period used usage".
func storedLimits(t *testing.T, config *Config) map[string][]string {
	t.Helper()
	db := config.ConfigStore.DB()
	out := map[string][]string{}
	budget := func(place string, b *tables.TableBudget) {
		out[place] = append(out[place], fmt.Sprintf("%s %v/%s used %v", b.ID, b.MaxLimit, b.ResetDuration, b.CurrentUsage))
	}
	rateLimit := func(place string, id *string) {
		if id == nil {
			return
		}
		var rl tables.TableRateLimit
		require.NoError(t, db.First(&rl, "id = ?", *id).Error)
		out[place] = append(out[place], fmt.Sprintf("%s %d tokens/%s used %d", rl.ID, *rl.TokenMaxLimit, *rl.TokenResetDuration, rl.TokenCurrentUsage))
	}
	var configs []tables.TableModelConfig
	require.NoError(t, db.Preload("Budgets").Find(&configs).Error)
	for _, mc := range configs {
		place := mc.ModelName
		if mc.Provider != nil {
			place += " on " + *mc.Provider
		}
		if mc.ScopeID != nil {
			place = *mc.ScopeID + ": " + place
		}
		for i := range mc.Budgets {
			budget(place, &mc.Budgets[i])
		}
		rateLimit(place, mc.RateLimitID)
	}
	var providers []tables.TableProvider
	require.NoError(t, db.Preload("Budget").Find(&providers).Error)
	for _, p := range providers {
		if p.Budget != nil {
			budget(p.Name, p.Budget)
		}
		rateLimit(p.Name, p.RateLimitID)
	}
	for _, caps := range out {
		slices.Sort(caps)
	}
	return out
}

// limitFileText is the governance section of a file that limits the openai provider, gpt-4o there, a key
// and the key's openai, each to cap dollars and cap tokens. The key and its openai name one rate limit.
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
		"ci: * on openai":  {fmt.Sprintf("shared-rate %d tokens/1h used 4", cap)},
	}
	if keyBudgets != nil {
		limits["ci: *"] = append([]string{fmt.Sprintf("key-day %d/1d used 3", *keyBudgets), fmt.Sprintf("key-month %d/1M used 3", *keyBudgets)}, limits["ci: *"]...)
		limits["ci: * on openai"] = append([]string{fmt.Sprintf("key-openai %d/1M used 3", *keyBudgets)}, limits["ci: * on openai"]...)
	}
	return limits
}

// useLimits gives every stored cap the usage fileLimits expects.
func useLimits(t *testing.T, config *Config) {
	t.Helper()
	db := config.ConfigStore.DB()
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("1 = 1").UpdateColumn("current_usage", 3).Error)
	require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("1 = 1").UpdateColumn("token_current_usage", 4).Error)
}

// editLimits does what the dashboard does to a file's limits: every cap set to 50, and a limit on
// gpt-4o-mini the file never declares.
func editLimits(t *testing.T, config *Config) {
	t.Helper()
	ctx, db := context.Background(), config.ConfigStore.DB()
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("1 = 1").UpdateColumn("max_limit", 50).Error)
	require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("1 = 1").UpdateColumn("token_max_limit", 50).Error)
	require.NoError(t, config.ConfigStore.CreateModelConfig(ctx, &tables.TableModelConfig{ID: "dashboard-limit", ModelName: "gpt-4o-mini", Scope: tables.ModelConfigScopeGlobal}))
	require.NoError(t, config.ConfigStore.CreateBudget(ctx, &tables.TableBudget{ID: "dashboard-budget", MaxLimit: 7, ResetDuration: "1M", ModelConfigID: schemas.Ptr("dashboard-limit")}))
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
