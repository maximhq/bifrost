package lib

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// mergedCap is one of two version 2 caps on one place and period.
type mergedCap struct{ max, used, raise float64 }

// mergedOwners are the owners a database of version 2 can hold two budgets of one period for. file is the governance section
// that declares the owner without a limit, and own gives budget b, the higher or the lower of the two, to that owner.
var mergedOwners = map[string]struct {
	file string
	own  func(db *gorm.DB, b *tables.TableBudget, higher bool) error
}{
	"key": {`{"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci"}]}`, func(db *gorm.DB, b *tables.TableBudget, _ bool) error {
		b.VirtualKeyID = schemas.Ptr("ci")
		return nil
	}},
	"team": {`{"teams": [{"id": "ml", "name": "ml"}]}`, func(db *gorm.DB, b *tables.TableBudget, _ bool) error {
		b.TeamID = schemas.Ptr("ml")
		return nil
	}},
	"customer": {`{"customers": [{"id": "acme", "name": "acme"}]}`, func(db *gorm.DB, b *tables.TableBudget, _ bool) error {
		b.CustomerID = schemas.Ptr("acme")
		return nil
	}},
	"model": {`{}`, func(db *gorm.DB, b *tables.TableBudget, _ bool) error {
		b.ModelConfigID = schemas.Ptr("mc")
		return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&tables.TableModelConfig{ID: "mc", Scope: tables.ModelConfigScopeGlobal, ModelName: "gpt-4o"}).Error
	}},
	"provider beside its model limit": {`{}`, func(db *gorm.DB, b *tables.TableBudget, higher bool) error {
		if higher {
			return nil // the provider's row names it, once it is there
		}
		b.ModelConfigID = schemas.Ptr("mc")
		return db.Create(&tables.TableModelConfig{ID: "mc", Scope: tables.ModelConfigScopeGlobal, ModelName: tables.ModelConfigAllModels, Provider: schemas.Ptr("openai")}).Error
	}},
}

// upgradeMerged starts a gateway on a database that holds the two caps the way version 2 stores them for owner, and returns
// what a request held to the limit they became is told.
func upgradeMerged(t *testing.T, owner string, higher, lower mergedCap) governance.Decision {
	t.Helper()
	initTestLogger()
	o, f := mergedOwners[owner], &limitFile{t: t, dir: createTempDir(t)}
	f.start(o.file, func(config *Config) {
		raw, now := config.ConfigStore.DB(), time.Now().UTC()
		db := raw.Omit(clause.Associations).Session(&gorm.Session{SkipHooks: true})
		for id, c := range map[string]mergedCap{"higher": higher, "lower": lower} {
			b := tables.TableBudget{ID: id, MaxLimit: c.max, ResetDuration: "1M", CurrentUsage: c.used, LastReset: now.Add(-time.Hour), CreatedAt: now.Add(-time.Hour), UpdatedAt: now}
			if c.raise > 0 {
				b.OverrideAmount, b.OverrideMode = c.raise, tables.BudgetOverrideModeForever
			}
			require.NoError(t, o.own(db, &b, id == "higher"))
			require.NoError(t, db.Create(&b).Error)
			if owner == "provider beside its model limit" && id == "higher" {
				require.NoError(t, db.Model(&tables.TableProvider{}).Where("name = ?", "openai").UpdateColumn("budget_id", id).Error)
			}
		}
		require.NoError(t, raw.Table("migrations").Where("id IN ?", []string{"convert_global_model_configs_to_limits", "convert_virtual_key_model_configs_to_limits",
			"convert_team_limits", "convert_customer_limits"}).Delete(map[string]any{}).Error)
	})
	return decideOnOnlyLimit(t, f, o.file)
}

// decideOnOnlyLimit starts the gateway on file and checks the one limit it then holds as a request does.
func decideOnOnlyLimit(t *testing.T, f *limitFile, file string) governance.Decision {
	t.Helper()
	var decision governance.Decision
	f.start(file, func(config *Config) {
		var limits []tables.TableLimit
		require.NoError(t, config.ConfigStore.DB().Find(&limits).Error)
		require.Len(t, limits, 1)
		gs, err := governance.NewLocalGovernanceStore(context.Background(), governance.NewMockLogger(), config.ConfigStore, config.LiveStore, nil)
		require.NoError(t, err)
		defer gs.Close()
		decision, err = gs.CheckLimits(t.Context(), []schemas.Limit{{ID: limits[0].ID}}, nil)
		t.Logf("%v: %v", decision, err)
	})
	return decision
}

// Two caps on one place and period become one window with the lower cap. It goes on with what that cap had: the usage and
// the raise of the higher one stay behind, so a request both caps let through still passes, and one the lower cap refused is
// still refused.
func TestTwoCapsThatBecomeOneKeepWhatTheLowerOneHad(t *testing.T) {
	for owner := range mergedOwners {
		t.Run(owner+"/usage of the higher cap", func(t *testing.T) {
			require.Equal(t, governance.DecisionAllow, upgradeMerged(t, owner, mergedCap{max: 100, used: 60}, mergedCap{max: 40, used: 10}))
		})
		t.Run(owner+"/raise of the higher cap", func(t *testing.T) {
			require.Equal(t, governance.DecisionBudgetExceeded, upgradeMerged(t, owner, mergedCap{max: 100, used: 60, raise: 50}, mergedCap{max: 40, used: 45}))
		})
		t.Run(owner+"/raise of the lower cap", func(t *testing.T) {
			require.Equal(t, governance.DecisionAllow, upgradeMerged(t, owner, mergedCap{max: 100, used: 60}, mergedCap{max: 40, used: 45, raise: 50}))
		})
	}
}

// A lower cap the file adds beside a raised one of the same period is the cap of the window, without the raise of the other.
func TestALowerCapAFileAddsIsNotRaised(t *testing.T) {
	file := func(more, ids string) string {
		return fmt.Sprintf(`{"budgets": [{"id": "higher", "max_limit": 100, "reset_duration": "1M"}%s], "model_configs": [{"id": "mc", "model_name": "gpt-4o", "budget_ids": [%s]}]}`, more, ids)
	}
	initTestLogger()
	f := &limitFile{t: t, dir: createTempDir(t)}
	f.start(file("", `"higher"`), func(config *Config) {
		var w tables.TableLimitWindow
		require.NoError(t, config.ConfigStore.DB().First(&w).Error)
		require.NoError(t, config.ConfigStore.DB().Create(&tables.TableLimitOverride{WindowID: w.ID, Amount: 50, Mode: tables.BudgetOverrideModeForever}).Error)
	})
	f.start(file(`, {"id": "lower", "max_limit": 40, "reset_duration": "1M"}`, `"higher", "lower"`), func(config *Config) {
		var windows []tables.TableLimitWindow
		require.NoError(t, config.ConfigStore.DB().Find(&windows).Error)
		require.Len(t, windows, 1)
		require.Equal(t, 40.0, *windows[0].MaxCost)
		var raises []tables.TableLimitOverride
		require.NoError(t, config.ConfigStore.DB().Find(&raises).Error)
		require.Empty(t, raises)
	})
}

// The rate limit a provider's row names and the one of the model config on all its models become one window when their tokens
// have one period. Tokens counted under the higher cap do not use up the lower one.
func TestTwoRateLimitsThatBecomeOneKeepWhatTheLowerOneHad(t *testing.T) {
	initTestLogger()
	f := &limitFile{t: t, dir: createTempDir(t)}
	f.start(`{}`, func(config *Config) {
		raw, now := config.ConfigStore.DB(), time.Now().UTC()
		db := raw.Omit(clause.Associations).Session(&gorm.Session{SkipHooks: true})
		for id, c := range map[string][2]int64{"higher": {100, 60}, "lower": {40, 10}} {
			require.NoError(t, db.Create(&tables.TableRateLimit{ID: id, TokenMaxLimit: &c[0], TokenResetDuration: schemas.Ptr("1h"), TokenCurrentUsage: c[1],
				TokenLastReset: now, RequestLastReset: now, CreatedAt: now, UpdatedAt: now}).Error)
		}
		require.NoError(t, db.Model(&tables.TableProvider{}).Where("name = ?", "openai").UpdateColumn("rate_limit_id", "higher").Error)
		require.NoError(t, db.Create(&tables.TableModelConfig{ID: "mc", Scope: tables.ModelConfigScopeGlobal, ModelName: tables.ModelConfigAllModels, Provider: schemas.Ptr("openai"), RateLimitID: schemas.Ptr("lower")}).Error)
		require.NoError(t, raw.Table("migrations").Where("id = ?", "convert_global_model_configs_to_limits").Delete(map[string]any{}).Error)
	})
	require.Equal(t, governance.DecisionAllow, decideOnOnlyLimit(t, f, `{}`))
}
