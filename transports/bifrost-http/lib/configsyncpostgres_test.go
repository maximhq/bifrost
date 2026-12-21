package lib

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// usePostgresConfigStore points a boot at a fresh database on local Postgres
// (docker compose -f tests/docker-compose.yml up -d postgres), dropped when the test ends, or skips the
// test when no server is reachable.
func usePostgresConfigStore(t *testing.T) func(*ConfigData) {
	t.Helper()
	env := func(key, fallback string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return fallback
	}
	pgConfig := func(db string) *configstore.PostgresConfig {
		return &configstore.PostgresConfig{
			Host:     schemas.NewSecretVar(env("BIFROST_TEST_PG_HOST", "localhost")),
			Port:     schemas.NewSecretVar(env("BIFROST_TEST_PG_PORT", "5432")),
			User:     schemas.NewSecretVar(env("BIFROST_TEST_PG_USER", "bifrost")),
			Password: schemas.NewSecretVar(env("BIFROST_TEST_PG_PASSWORD", "bifrost_password")),
			DBName:   schemas.NewSecretVar(db),
			SSLMode:  schemas.NewSecretVar("disable"),
		}
	}
	adminConfig := pgConfig(env("BIFROST_TEST_PG_DB", "bifrost"))
	admin, err := postgresconn.Open(postgresconn.BuildDSN(adminConfig)+" connect_timeout=2", adminConfig, gormlogger.Discard)
	if err == nil {
		err = admin.Exec("SELECT 1").Error
	}
	if err != nil {
		t.Skipf("local Postgres unavailable: %v", err)
	}
	dbName := fmt.Sprintf("lib_governance_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)").Error
		postgresconn.Close(admin, nil)
	})
	return func(configData *ConfigData) {
		configData.ConfigStoreConfig = &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypePostgres, Config: pgConfig(dbName)}
	}
}

// TestPostgres_SourceOfTruthConfigJSON_PruneGuardsRunInsideTheSync: the prune guards read through the sync's transaction: the limit guard sees rows the sync wrote earlier
// in it, and the key guard, asked once at the start of the sync, sees the stored keys but none the sync
// writes yet. A guard whose query fails on Postgres does not abort the sync: startup succeeds and what the
// guard would have decided is kept this boot.
func TestPostgres_SourceOfTruthConfigJSON_PruneGuardsRunInsideTheSync(t *testing.T) {
	key := func(id string) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}
	}
	budget := func(id string) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 10, ResetDuration: "1M"}
	}
	for _, failing := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing=%v", failing), func(t *testing.T) {
			initTestLogger()
			usePostgres := usePostgresConfigStore(t)
			tempDir := createTempDir(t)
			ctx := context.Background()
			config, log := bootGovernance(t, tempDir, "", configstore.GovernanceConfig{
				VirtualKeys: []tables.TableVirtualKey{key("vk-old")},
				Budgets:     []tables.TableBudget{budget("old-budget")},
			}, usePostgres)
			require.Empty(t, log.Fatals())
			config.Close(ctx)

			// Each guard reports whether the row this sync adds is visible to it.
			var keyGuardSaw, limitGuardSaw bool
			countThrough := func(tx *gorm.DB, table, id string) (bool, error) {
				if failing {
					return false, tx.WithContext(ctx).Exec("SELECT * FROM no_such_table").Error
				}
				var n int64
				err := tx.WithContext(ctx).Table(table).Where("id = ?", id).Count(&n).Error
				return n == 1, err
			}
			// The transaction each guard and the sync's first key write ran in, by Postgres transaction id.
			var keyGuardTx, limitGuardTx, syncTx int64
			txid := func(tx *gorm.DB, into *int64) {
				if !failing {
					require.NoError(t, tx.WithContext(ctx).Raw("SELECT txid_current()").Scan(into).Error)
				}
			}
			onConfigStoreReady(func(_ context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register("test:sync_txid", func(tx *gorm.DB) {
					if tx.Statement.Table == "governance_virtual_keys" && syncTx == 0 {
						txid(tx, &syncTx)
					}
				}))
			})
			defer RegisterConfigStoreReadyHook(nil)
			var keyGuardSawNew bool
			RegisterVirtualKeyPruneGuard(func(_ context.Context, _ configstore.ConfigStore, tx *gorm.DB, _ []string) (map[string]bool, error) {
				txid(tx, &keyGuardTx)
				saw, err := countThrough(tx, "governance_virtual_keys", "vk-old")
				if err != nil {
					return nil, err
				}
				keyGuardSaw = saw
				keyGuardSawNew, err = countThrough(tx, "governance_virtual_keys", "vk-new")
				return nil, err
			})
			defer RegisterVirtualKeyPruneGuard(nil)
			RegisterGovernanceLimitPruneGuard(func(_ context.Context, _ configstore.ConfigStore, tx *gorm.DB, _, _ []string) (map[string]bool, map[string]bool, error) {
				txid(tx, &limitGuardTx)
				saw, err := countThrough(tx, "governance_budgets", "new-budget")
				limitGuardSaw = saw
				return nil, nil, err
			})
			defer RegisterGovernanceLimitPruneGuard(nil)

			config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
				VirtualKeys: []tables.TableVirtualKey{key("vk-new")},
				Budgets:     []tables.TableBudget{budget("new-budget")},
			}, usePostgres)
			defer config.Close(ctx)
			require.Empty(t, log.Fatals())
			var keys, budgets []string
			require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Order("id").Pluck("id", &keys).Error)
			require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Order("id").Pluck("id", &budgets).Error)
			if failing {
				assert.Equal(t, []string{"vk-new", "vk-old"}, keys, "a failed key guard must skip key pruning")
				assert.Equal(t, []string{"new-budget", "old-budget"}, budgets, "a failed limit guard must skip limit pruning")
				return
			}
			assert.True(t, keyGuardSaw, "the key guard did not read through the sync's transaction")
			assert.False(t, keyGuardSawNew, "the key guard ran after the sync wrote keys, not at its start")
			assert.True(t, limitGuardSaw, "the limit guard did not read through the sync's transaction")
			require.NotZero(t, syncTx, "the sync's key write was not seen")
			assert.Equal(t, syncTx, keyGuardTx, "the key guard ran in another transaction than the sync")
			assert.Equal(t, syncTx, limitGuardTx, "the limit guard ran in another transaction than the sync")
			assert.Equal(t, []string{"vk-new"}, keys)
			assert.Equal(t, []string{"new-budget"}, budgets)
			requireMemoryMatchesStore(t, config)
		})
	}
}

// TestPostgres_SourceOfTruthConfigJSON_SyncLocksEachLimitOnce: the write pass and the prune run in one
// transaction, so each budget and rate limit is locked by the first of them and not again. Default mode
// locks only the rows it writes.
func TestPostgres_SourceOfTruthConfigJSON_SyncLocksEachLimitOnce(t *testing.T) {
	rateLimit := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, RequestMaxLimit: schemas.Ptr(int64(5)), RequestResetDuration: schemas.Ptr("1m")}
	}
	governanceFile := func(budgetLimit float64) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			Budgets:    []tables.TableBudget{{ID: "budget-1", MaxLimit: budgetLimit, ResetDuration: "1M"}, {ID: "budget-2", MaxLimit: 20, ResetDuration: "1M"}},
			RateLimits: []tables.TableRateLimit{rateLimit("rl-1"), rateLimit("rl-2")},
		}
	}
	for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+sourceOfTruth, func(t *testing.T) {
			initTestLogger()
			usePostgres := usePostgresConfigStore(t)
			tempDir := createTempDir(t)
			ctx := context.Background()
			config, log := bootGovernance(t, tempDir, sourceOfTruth, governanceFile(10), usePostgres)
			require.Empty(t, log.Fatals())
			config.Close(ctx)

			// The edited budget makes both modes write, and so lock.
			var mu sync.Mutex
			locks := map[string]int{}
			onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.DB().Callback().Row().Before("gorm:row").Register("test:count_locks", func(tx *gorm.DB) {
					sql := tx.Statement.SQL.String()
					if !strings.Contains(sql, "FOR UPDATE OF t") {
						return
					}
					table := strings.Fields(strings.SplitN(sql, " FROM ", 2)[1])[0]
					mu.Lock()
					// gorm expands the IN list, so each id is its own var.
					for _, v := range tx.Statement.Vars {
						if id, ok := v.(string); ok {
							locks[table+"/"+id]++
						}
					}
					mu.Unlock()
				}))
			})
			defer RegisterConfigStoreReadyHook(nil)
			config, log = bootGovernance(t, tempDir, sourceOfTruth, governanceFile(11), usePostgres)
			defer config.Close(ctx)
			require.Empty(t, log.Fatals())
			want := map[string]int{
				"governance_budgets/budget-1": 1, "governance_budgets/budget-2": 1,
				"governance_rate_limits/rl-1": 1, "governance_rate_limits/rl-2": 1,
			}
			if sourceOfTruth == "" {
				// Default mode locks only the rows it writes.
				want = map[string]int{"governance_budgets/budget-1": 1}
			}
			assert.Equal(t, want, locks)
		})
	}
}

// TestPostgres_GovernanceSyncLocksEveryLimitRowItWrites boots a Postgres store twice and checks, from the
// rows' xmin, that every existing budget and rate limit the second sync updated or deleted (cascades
// included) was taken by the ordered lock before the first limit write. A row written without it is a lock
// taken out of order, which can deadlock with the usage dump. In default mode untouched rows stay unlocked;
// under source of truth every row is locked.
func TestPostgres_GovernanceSyncLocksEveryLimitRowItWrites(t *testing.T) {
	readEveryEntityType(t)
	str := func(s string) *string { return &s }
	month := "1M"
	tokens := int64(1000)
	rl := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenMaxLimit: &tokens, TokenResetDuration: &month}
	}
	budget := func(id string) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 100, ResetDuration: month}
	}
	ownedBudget := func(id, ownerType, ownerID string) tables.TableBudget {
		b := budget(id)
		b.OwnerType, b.OwnerID = &ownerType, &ownerID
		return b
	}
	key := func(id string) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true),
			RateLimitID: str("rl-" + id), Budgets: []tables.TableBudget{budget("b-" + id)},
			ProviderConfigs: []tables.TableVirtualKeyProviderConfig{
				{Provider: "openai", Weight: ptrFloat64(1), AllowedModels: []string{"*"}, RateLimitID: str("rl-pc-" + id), Budgets: []tables.TableBudget{budget("b-pc-" + id)}},
				{Provider: "anthropic", Weight: ptrFloat64(1), AllowedModels: []string{"*"}, Budgets: []tables.TableBudget{budget("b-pc2-" + id)}},
			}}
	}
	v1 := func() configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{rl("rl-a"), rl("rl-b"), rl("rl-c"), rl("rl-d"), rl("rl-e"), rl("rl-t1"), rl("rl-t2"), rl("rl-t3"), rl("rl-s1"),
				rl("rl-k1"), rl("rl-pc-k1"), rl("rl-k2"), rl("rl-pc-k2")},
			Budgets:     []tables.TableBudget{budget("b-free"), budget("b-free2"), budget("b-mc"), ownedBudget("b-link", schemas.EntityTypeCustomer, "c1"), budget("b-named")},
			EntityTypes: []configstore.EntityTypeConfig{squadTypeConfig()},
			Entities: []configstore.EntityConfig{
				{Type: schemas.EntityTypeTeam, ID: "t1", Name: "t1", RateLimitID: str("rl-t1"), Budgets: []tables.TableBudget{budget("b-t1")}},
				{Type: schemas.EntityTypeTeam, ID: "t2", Name: "t2", RateLimitID: str("rl-t2"), Budgets: []tables.TableBudget{budget("b-t2")}},
				{Type: schemas.EntityTypeTeam, ID: "t3", Name: "t3", RateLimitID: str("rl-t3"), Budgets: []tables.TableBudget{budget("b-t3")}},
				{Type: schemas.EntityTypeCustomer, ID: "c1", Name: "c1", Budgets: []tables.TableBudget{budget("b-c1")}},
				{Type: squadType, ID: "s1", Name: "s1", RateLimitID: str("rl-s1"), Budgets: []tables.TableBudget{budget("b-s1")}},
			},
			VirtualKeys:  []tables.TableVirtualKey{key("k1"), key("k2")},
			ModelConfigs: []tables.TableModelConfig{{ID: "mc1", ModelName: "gpt-4o", BudgetIDs: []string{"b-mc"}, RateLimitID: str("rl-b")}},
		}
	}
	edits := map[string]func(g *configstore.GovernanceConfig){
		"rate limit edited": func(g *configstore.GovernanceConfig) { g.RateLimits[0].TokenMaxLimit = schemas.Ptr(int64(2000)) },
		"team relinked and a budget dropped": func(g *configstore.GovernanceConfig) {
			g.Entities[0].Name, g.Entities[0].RateLimitID, g.Entities[0].Budgets = "t1-edited", str("rl-a"), []tables.TableBudget{budget("b-t1-new")}
		},
		"key edited and its provider config budget dropped": func(g *configstore.GovernanceConfig) {
			g.VirtualKeys[0].Description = "edited"
			g.VirtualKeys[0].Budgets[0].MaxLimit = 200
			g.VirtualKeys[0].ProviderConfigs[0].Budgets = []tables.TableBudget{budget("b-pc-k1-new")}
		},
		// Removing a provider config deletes its budget by cascade, a row only the stored provider configs name.
		"key's provider config removed": func(g *configstore.GovernanceConfig) {
			g.VirtualKeys[0].Description = "edited"
			g.VirtualKeys[0].ProviderConfigs = g.VirtualKeys[0].ProviderConfigs[:1]
		},
		// Dropping openai deletes the budget and rate limit seeded directly on its provider config
		// (deleteUndeclaredBudgets, DeleteVirtualKeyProviderConfig): rows only the stored provider config names.
		"key's openai provider config removed": func(g *configstore.GovernanceConfig) {
			g.VirtualKeys[0].Description = "edited"
			g.VirtualKeys[0].ProviderConfigs = g.VirtualKeys[0].ProviderConfigs[1:]
		},
		// The budget's row names its owner, so it moves from the customer to the team without either changing.
		"budget moved between records": func(g *configstore.GovernanceConfig) {
			g.Budgets[3] = ownedBudget("b-link", schemas.EntityTypeTeam, "t2")
			g.Budgets[3].MaxLimit = 300
		},
		"custom record relinked and a budget dropped": func(g *configstore.GovernanceConfig) {
			g.Entities[4].Name, g.Entities[4].RateLimitID, g.Entities[4].Budgets = "s1-edited", str("rl-e"), []tables.TableBudget{budget("b-s1-new")}
		},
		"model config budgets moved": func(g *configstore.GovernanceConfig) {
			g.ModelConfigs[0].BudgetIDs, g.ModelConfigs[0].RateLimitID = []string{"b-free2"}, str("rl-c")
		},
		"calendar alignment switched on": func(g *configstore.GovernanceConfig) {
			g.Entities[1].Name, g.Entities[1].CalendarAligned = "t2-edited", true
		},
		// A changed budget moves onto k1's tier while k1 itself is unchanged.
		"budget names an unchanged key": func(g *configstore.GovernanceConfig) {
			g.Budgets[4].VirtualKeyID, g.Budgets[4].MaxLimit = str("k1"), 300
		},
		// t3 is governed by an access profile on the second boot, so its stored rate limit is kept.
		"governed team relinked": func(g *configstore.GovernanceConfig) {
			g.Entities[2].Name, g.Entities[2].RateLimitID = "t3-edited", str("rl-d")
		},
	}
	names := make([]string, 0, len(edits))
	for name := range edits {
		names = append(names, name)
	}
	slices.Sort(names)
	edits["everything at once"] = func(g *configstore.GovernanceConfig) {
		for _, name := range names {
			edits[name](g)
		}
		// The two single removals keep anthropic when chained, so both provider configs are dropped here.
		g.VirtualKeys[0].ProviderConfigs = nil
	}
	// Nothing edits k2 or b-free, so default mode must leave them unlocked.
	untouched := map[string][]string{"governance_budgets": {"b-k2", "b-pc-k2", "b-pc2-k2", "b-free"}, "governance_rate_limits": {"rl-k2", "rl-pc-k2"}}

	for name, edit := range edits {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(fmt.Sprintf("%s/source_of_truth=%s", name, mode), func(t *testing.T) {
				usePostgres := usePostgresConfigStore(t)
				dir := createTempDir(t)
				boot := func(gov configstore.GovernanceConfig) *syncedConfig {
					config, log := bootGovernance(t, dir, mode, gov, usePostgres)
					require.Empty(t, log.Fatals(), "the governance sync failed")
					return config
				}
				xmins := func(db *gorm.DB, table string) map[string]string {
					var rows []struct{ ID, Xmin string }
					require.NoError(t, db.Raw("SELECT id, xmin::text AS xmin FROM "+table).Scan(&rows).Error)
					out := make(map[string]string, len(rows))
					for _, r := range rows {
						out[r.ID] = r.Xmin
					}
					return out
				}
				tablesOfLimits := []string{"governance_budgets", "governance_rate_limits"}

				config := boot(v1())
				// Limits held directly by k1's openai provider config, as rows from before the tier migration are.
				db := config.ConfigStore.DB()
				var pcIDs []uint
				require.NoError(t, db.Model(&tables.TableVirtualKeyProviderConfig{}).
					Where("virtual_key_id = ? AND provider = ?", "k1", "openai").Pluck("id", &pcIDs).Error)
				require.Len(t, pcIDs, 1)
				legacyRL := rl("rl-pc-legacy")
				require.NoError(t, db.Create(&legacyRL).Error)
				require.NoError(t, db.Model(&tables.TableVirtualKeyProviderConfig{}).Where("id = ?", pcIDs[0]).
					UpdateColumn("rate_limit_id", "rl-pc-legacy").Error)
				legacyBudget := budget("b-pc-legacy")
				legacyBudget.ProviderConfigID = &pcIDs[0]
				require.NoError(t, db.Create(&legacyBudget).Error)
				before := map[string]map[string]string{}
				for _, table := range tablesOfLimits {
					before[table] = xmins(db, table)
				}
				config.Close(context.Background())

				// Ids the ordered lock takes before the first budget or rate limit write, and ids any row lock
				// takes at any point, which the untouched rows must stay out of.
				var mu sync.Mutex
				locked := map[string]map[string]bool{"governance_budgets": {}, "governance_rate_limits": {}}
				everLocked := map[string]map[string]bool{"governance_budgets": {}, "governance_rate_limits": {}}
				writing := false
				onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
					db := store.DB()
					record := func(tx *gorm.DB) {
						sql := tx.Statement.SQL.String()
						mu.Lock()
						defer mu.Unlock()
						// The ordered lock is raw SQL ("… FROM <table> AS t … FOR UPDATE OF t"), so the table comes
						// from the statement text rather than Statement.Table.
						table := tx.Statement.Table
						if parts := strings.SplitN(sql, " FROM ", 2); table == "" && len(parts) == 2 {
							if fields := strings.Fields(parts[1]); len(fields) > 0 {
								table = fields[0]
							}
						}
						if locked[table] == nil || !strings.Contains(sql, " FOR ") {
							return
						}
						early := strings.Contains(sql, "FOR UPDATE") && strings.Contains(sql, `COLLATE "C"`) && !writing
						for _, v := range tx.Statement.Vars {
							ids, _ := v.([]string)
							if id, ok := v.(string); ok {
								ids = []string{id}
							}
							for _, id := range ids {
								everLocked[table][id] = true
								if early {
									locked[table][id] = true
								}
							}
						}
					}
					markWrite := func(tx *gorm.DB) {
						sql := strings.ToUpper(strings.TrimSpace(tx.Statement.SQL.String()))
						touchesLimits := slices.Contains(tablesOfLimits, tx.Statement.Table) ||
							strings.Contains(sql, "GOVERNANCE_BUDGETS") || strings.Contains(sql, "GOVERNANCE_RATE_LIMITS")
						isWrite := strings.HasPrefix(sql, "UPDATE") || strings.HasPrefix(sql, "DELETE") || strings.HasPrefix(sql, "INSERT")
						if touchesLimits && isWrite {
							mu.Lock()
							writing = true
							mu.Unlock()
						}
					}
					require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:lock_scope", record))
					require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:lock_scope", record))
					require.NoError(t, db.Callback().Create().After("gorm:create").Register("test:lock_scope", markWrite))
					require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:lock_scope", markWrite))
					require.NoError(t, db.Callback().Delete().After("gorm:delete").Register("test:lock_scope", markWrite))
					require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:lock_scope", markWrite))
				})
				t.Cleanup(func() { RegisterConfigStoreReadyHook(nil) })
				if name == "governed team relinked" {
					governance.RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, holderKind, holderID string) (string, error) {
						if holderKind == governance.LegacyLimitHolderTeam && holderID == "t3" {
							return "Finance Cap", nil
						}
						return "", nil
					})
					t.Cleanup(func() { governance.RegisterLegacyLimitGuard(nil) })
				}

				gov := v1()
				edit(&gov)
				config = boot(gov)
				defer config.Close(context.Background())
				RegisterConfigStoreReadyHook(nil)

				for _, table := range tablesOfLimits {
					after := xmins(config.ConfigStore.DB(), table)
					for id, xmin := range before[table] {
						newXmin, kept := after[id]
						if kept && newXmin == xmin {
							continue
						}
						assert.True(t, locked[table][id], "%s %s was %s without the ordered lock", table, id,
							map[bool]string{true: "updated", false: "deleted"}[kept])
					}
					for _, id := range untouched[table] {
						if mode == SourceOfTruthConfigJSON {
							assert.True(t, locked[table][id], "source of truth left %s %s unlocked", table, id)
						} else {
							assert.False(t, everLocked[table][id], "default mode locked untouched %s %s", table, id)
						}
					}
				}
				if name == "governed team relinked" && mode == "" {
					requireRateLimitOwner(t, config, "rl-t3", schemas.EntityTypeTeam, "t3")
				}
				if name == "everything at once" {
					var left int64
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKeyProviderConfig{}).
						Where("virtual_key_id = ?", "k1").Count(&left).Error)
					assert.Zero(t, left, "k1 kept a provider config the file removed")
				}
				if name == "key's openai provider config removed" && mode == "" {
					// The scenario must actually delete the provider config's own rows, or it proves nothing.
					after := xmins(config.ConfigStore.DB(), "governance_budgets")
					assert.NotContains(t, after, "b-pc-legacy")
					assert.NotContains(t, xmins(config.ConfigStore.DB(), "governance_rate_limits"), "rl-pc-legacy")
				}
			})
		}
	}
}

// governTeamByProfile makes the access profile check answer that one team is governed, for the test.
func governTeamByProfile(t *testing.T, teamID string) {
	t.Helper()
	governance.RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, holderKind, holderID string) (string, error) {
		if holderKind == governance.LegacyLimitHolderTeam && holderID == teamID {
			return "Finance Cap", nil
		}
		return "", nil
	})
	t.Cleanup(func() { governance.RegisterLegacyLimitGuard(nil) })
}

// relinkTeamRateLimit makes a team hold rate limit to instead of from the way the API does: the record's row
// first, then the owner of both rate limits, in one transaction.
func relinkTeamRateLimit(db *gorm.DB, teamID, from, to string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE governance_entities SET updated_at = ? WHERE entity_type = 'team' AND id = ?", time.Now(), teamID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE governance_rate_limits SET owner_type = NULL, owner_id = NULL WHERE id = ?", from).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE governance_rate_limits SET owner_type = 'team', owner_id = ? WHERE id = ?", teamID, to).Error
	})
}

// TestPostgres_GovernedOwnerRelinkedDuringTheSyncIsKept: a governed team keeps the rate limit it holds, and
// its row is locked before that rate limit is read. A relink by another writer just after the read then waits
// for the sync and lands after it, instead of being overwritten with what the sync read.
func TestPostgres_GovernedOwnerRelinkedDuringTheSyncIsKept(t *testing.T) {
	usePostgres := usePostgresConfigStore(t)
	dir := createTempDir(t)
	ctx := context.Background()
	rateLimit := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1M")}
	}
	file := func(teamName string) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{rateLimit("r1"), rateLimit("r2")},
			Entities:   []configstore.EntityConfig{{Type: schemas.EntityTypeTeam, ID: "t1", Name: teamName, RateLimitID: schemas.Ptr("r1")}},
		}
	}
	config, log := bootGovernance(t, dir, "", file("t1"), usePostgres)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	governTeamByProfile(t, "t1")
	// Right after the sync reads which rate limit t1 holds, another connection moves t1 to r2. Unlocked, the
	// move commits at once and the sync then writes r1 back; locked, it waits for the sync.
	relinked := make(chan error, 1)
	var once sync.Once
	recordRead := false
	onConfigStoreReady(func(_ context.Context, store configstore.ConfigStore) {
		require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:relink", func(tx *gorm.DB) {
			if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx {
				return
			}
			// The read of the one record, then of the rate limit it holds.
			if _, ok := tx.Statement.Dest.(*tables.TableEntity); ok {
				recordRead = true
				return
			}
			if _, ok := tx.Statement.Dest.(*[]tables.TableRateLimit); !ok || !recordRead {
				return
			}
			once.Do(func() {
				go func() { relinked <- relinkTeamRateLimit(store.DB(), "t1", "r1", "r2") }()
				select {
				case err := <-relinked:
					relinked <- err
				case <-time.After(500 * time.Millisecond):
				}
			})
		}))
	})
	t.Cleanup(func() { RegisterConfigStoreReadyHook(nil) })

	config, log = bootGovernance(t, dir, "", file("t1-edited"), usePostgres)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	select {
	case err := <-relinked:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the relink never ran or never finished")
	}
	team, err := config.ConfigStore.GetEntity(ctx, schemas.EntityTypeTeam, "t1")
	require.NoError(t, err)
	assert.Equal(t, "t1-edited", team.Name, "the sync did not write the team")
	requireRateLimitOwner(t, config, "r2", schemas.EntityTypeTeam, "t1")
	r1, err := config.ConfigStore.GetRateLimit(ctx, "r1")
	require.NoError(t, err)
	assert.Nil(t, r1.OwnerID, "the sync wrote back the rate limit it read before the relink")
}

// TestPostgres_GovernedOwnerLinkChangedAfterTheSnapshotIsReAnchored: a governed team keeps the rate limit it
// holds, read once the team is locked. When another writer changes it after the sync's snapshot and the same
// deploy turns calendar alignment on, the kept rate limit is the one compared after the writes, so its open
// window moves onto the boundary and keeps its usage.
func TestPostgres_GovernedOwnerLinkChangedAfterTheSnapshotIsReAnchored(t *testing.T) {
	usePostgres := usePostgresConfigStore(t)
	dir := createTempDir(t)
	ctx := context.Background()
	rateLimit := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1w")}
	}
	file := func(teamName string, aligned bool) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{rateLimit("r1"), rateLimit("r2")},
			Entities:   []configstore.EntityConfig{{Type: schemas.EntityTypeTeam, ID: "t1", Name: teamName, RateLimitID: schemas.Ptr("r1"), CalendarAligned: aligned}},
		}
	}
	config, log := bootGovernance(t, dir, "", file("t1", false), usePostgres)
	require.Empty(t, log.Fatals())
	boundary := calendarWeekStart(time.Now())
	opened := openedBefore(t, boundary)
	require.NoError(t, config.ConfigStore.DB().Exec(
		"UPDATE governance_rate_limits SET token_current_usage = 40, token_last_reset = ?, created_at = ? WHERE id = ?", opened, opened, "r2").Error)
	config.Close(ctx)

	governTeamByProfile(t, "t1")
	// The sync's snapshot still sees r1: the relink commits after its last read, before anything locks t1.
	var once sync.Once
	onConfigStoreReady(func(_ context.Context, store configstore.ConfigStore) {
		snapshotRead := false
		require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:relink_after_snapshot", func(tx *gorm.DB) {
			if snapshotReadOfRecords(tx) {
				snapshotRead = true
				return
			}
			if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx || !snapshotRead || tx.Statement.Table != (tables.TableGovernanceConfig{}).TableName() {
				return
			}
			once.Do(func() { require.NoError(t, relinkTeamRateLimit(store.DB(), "t1", "r1", "r2")) })
		}))
	})
	t.Cleanup(func() { RegisterConfigStoreReadyHook(nil) })

	config, log = bootGovernance(t, dir, "", file("t1-edited", true), usePostgres)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	skipIfWindowMoved(t, boundary, opened)
	team, err := config.ConfigStore.GetEntity(ctx, schemas.EntityTypeTeam, "t1")
	require.NoError(t, err)
	require.True(t, team.CalendarAligned)
	r2 := requireRateLimitOwner(t, config, "r2", schemas.EntityTypeTeam, "t1")
	assert.EqualValues(t, 40, r2.TokenCurrentUsage)
	assert.True(t, r2.TokenLastReset.Equal(boundary), "r2 was not re-anchored on the week boundary, got %s", r2.TokenLastReset)
}
