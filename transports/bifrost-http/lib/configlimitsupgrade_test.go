package lib

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLimitsAFileDeclaresAreTheOnesTheUpgradeMakes starts a gateway on every file of limitsInFiles, converts the
// budgets and rate limits it stored, and checks that the limits are those the file declares. Teams and customers
// are left out, as the upgrade does not convert them. A limit no model config names has the ID of the model config
// the start gave it.
func TestLimitsAFileDeclaresAreTheOnesTheUpgradeMakes(t *testing.T) {
	sorted := func(l fileLimit) string { // windows in ID order, each with the ID it is stored under
		for i := range l.Config.Windows {
			w := &l.Config.Windows[i]
			w.ID = cmp.Or(w.ID, tables.DerivedWindowID(l.ID, w.Reset))
		}
		slices.SortFunc(l.Config.Windows, func(a, b tables.LimitWindowConfig) int { return strings.Compare(a.ID, b.ID) })
		return limitText(l)
	}
	for _, c := range limitsInFiles {
		for _, mode := range []string{SourceOfTruthSplit, SourceOfTruthConfigJSON} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				log := initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(c.file, nil)
				f.start(c.file, func(config *Config) {
					ctx, db, stored := context.Background(), config.ConfigStore.DB(), governanceOf(t, config)
					require.Empty(t, log.fatals)
					set, err := declaredLimits(fileAgainst(t, mode, c.file, stored), stored, nil, nil, nil, t.Logf, t.Logf)
					require.NoError(t, err)
					require.NoError(t, configstore.ConvertV2Limits(ctx, db, logger, "convert_global", tables.ModelConfigScopeGlobal, ""))
					require.NoError(t, configstore.ConvertV2Limits(ctx, db, logger, "convert_keys", tables.ModelConfigScopeVirtualKey, tables.TableVirtualKey{}.TableName()))

					var converted []tables.TableLimit
					require.NoError(t, db.Find(&converted).Error)
					got := map[tables.LimitPlace]string{}
					ids := map[tables.LimitPlace]string{}
					for _, l := range converted {
						var windows []tables.TableLimitWindow
						require.NoError(t, db.Where("limit_id = ?", l.ID).Order("id").Find(&windows).Error)
						limit := fileLimit{LimitPlace: tables.LimitPlace{Scope: l.Scope, Model: l.Model}, ID: l.ID,
							Config: tables.LimitConfig{CalendarAligned: l.CalendarAligned, ExcludeCachedReadTokens: l.ExcludeCachedReadTokens}}
						if l.ScopeID != nil {
							limit.ScopeID = *l.ScopeID
						}
						if l.Provider != nil {
							limit.Provider = *l.Provider
						}
						for _, w := range windows {
							limit.Config.Windows = append(limit.Config.Windows, tables.LimitWindowConfig{ID: w.ID, Reset: w.ResetPeriod, ResetConfig: w.ResetConfig, Cost: w.MaxCost, Tokens: w.MaxTokens, Requests: w.MaxRequests})
						}
						got[limit.LimitPlace], ids[limit.LimitPlace] = sorted(limit), l.ID
					}
					want := map[tables.LimitPlace]string{}
					for _, l := range set.Limits {
						if l.Scope != tables.ModelConfigScopeGlobal && l.Scope != tables.ModelConfigScopeVirtualKey {
							continue
						}
						if l.ID == l.DerivedLimitID() && l.Scope == tables.ModelConfigScopeVirtualKey {
							l.ID = ids[l.LimitPlace]
						}
						want[l.LimitPlace] = sorted(l)
					}
					assert.Equal(t, want, got)
				})
			})
		}
	}
}
