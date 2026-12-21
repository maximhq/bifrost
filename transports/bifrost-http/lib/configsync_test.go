package lib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

// squadType is an entity type only the test's config.json defines, so records of a custom type go through
// the same checks as teams and customers.
const squadType = "squad"

// squadTypeConfig declares squadType, whose records hold people.
func squadTypeConfig() configstore.EntityTypeConfig {
	return configstore.EntityTypeConfig{Slug: squadType, Name: "Squad", Attachment: tables.EntityAttachmentUsers}
}

// onConfigStoreReady runs fn with the store the next boots open, before config.json's governance is written.
func onConfigStoreReady(fn func(ctx context.Context, store configstore.ConfigStore)) {
	RegisterConfigStoreReadyHook(func(ctx context.Context, config *Config) error {
		fn(ctx, config.ConfigStore)
		return nil
	})
}

// syncedConfig is a loaded config with the governance section the sync left for the rest of the boot,
// which LoadConfig lets go of once the live store is loaded.
type syncedConfig struct {
	*Config
	governance *configstore.GovernanceConfig
}

// loadSyncedConfig runs LoadConfig and keeps the governance memory it had when the live store loaded.
func loadSyncedConfig(t *testing.T, dir string) *syncedConfig {
	t.Helper()
	synced := &syncedConfig{}
	RegisterLiveStoreLoadHook(func(_ context.Context, config *Config) error {
		synced.governance = config.boot.governance
		return nil
	})
	defer RegisterLiveStoreLoadHook(nil)
	config, err := LoadConfig(context.Background(), dir)
	require.NoError(t, err)
	synced.Config = config
	return synced
}

// openAIProvider is the providers section with one OpenAI key named key-1.
func openAIProvider() map[string]providerFileEntry {
	return map[string]providerFileEntry{
		"openai": {Keys: []schemas.Key{{ID: "key-1", Name: "key-1", Value: *schemas.NewSecretVar("sk-test"), Weight: 1}}},
	}
}

// bootGovernance writes config.json with this governance section and loads it, returning the config and
// the boot's logger, which records the Fatal a failed sync reports.
func bootGovernance(t *testing.T, dir, sourceOfTruth string, governance configstore.GovernanceConfig, edit func(*ConfigData), rewrite ...func([]byte) []byte) (*syncedConfig, *testLogger) {
	t.Helper()
	log := initTestLogger()
	providers := openAIProvider()
	providers["anthropic"] = providerFileEntry{Keys: []schemas.Key{{ID: "key-2", Name: "key-2", Value: *schemas.NewSecretVar("sk-test-2"), Weight: 1}}}
	configData := makeConfigDataWithProvidersAndDir(providers, dir)
	configData.SourceOfTruth = sourceOfTruth
	configData.Governance = &governance
	if edit != nil {
		edit(configData)
	}
	createConfigFile(t, dir, configData)
	for _, fn := range rewrite {
		path := filepath.Join(dir, "config.json")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, fn(raw), 0644))
	}
	config := loadSyncedConfig(t, dir)
	// A boot a failed assertion aborts never reaches the test's own Close. Close is not safe to repeat,
	// and it always closes the store, so a store that still answers was never closed.
	t.Cleanup(func() {
		if config.ConfigStore == nil {
			return
		}
		if sqlDB, err := config.ConfigStore.DB().DB(); err == nil && sqlDB.Ping() == nil {
			config.Close(context.Background())
		}
	})
	return config, log
}

// requireMemoryMatchesStore fails when the live store, loaded after the sync, does not hold what the
// config store does.
func requireMemoryMatchesStore(t *testing.T, config *syncedConfig) {
	t.Helper()
	stored, err := config.ConfigStore.GetGovernanceConfig(context.Background())
	require.NoError(t, err)
	if stored == nil {
		stored = &configstore.GovernanceConfig{}
	}
	live := config.LiveStore.Collections
	assert.Equal(t, len(stored.VirtualKeys), liveRecordCount(live.VirtualKeys), "virtual keys in the live store")
	assert.Equal(t, len(stored.Records), liveRecordCount(live.Entities), "records in the live store")
	assert.Equal(t, len(stored.Budgets), liveRecordCount(live.Budgets), "budgets in the live store")
	assert.Equal(t, len(stored.RateLimits), liveRecordCount(live.RateLimits), "rate limits in the live store")
	assert.Equal(t, len(stored.ModelConfigs), liveRecordCount(live.ModelConfigs), "model configs in the live store")
}

// liveRecordCount counts the records a live-store collection holds.
func liveRecordCount[T any](collection *livestore.Collection[T]) int {
	n := 0
	collection.Range(func(*T) bool { n++; return true })
	return n
}

// governanceRowsWithUpdatedAt lists every governance row as "table/id@updated_at" so two boots can be
// compared row for row, timestamps included.
func governanceRowsWithUpdatedAt(t *testing.T, config *syncedConfig) []string {
	t.Helper()
	db := config.ConfigStore.DB()
	var rows []string
	for table, id := range map[string]string{
		"governance_virtual_keys":  "id",
		"governance_entities":      "entity_type || ':' || id",
		"governance_budgets":       "id",
		"governance_rate_limits":   "id",
		"governance_model_configs": "id",
	} {
		var got []struct {
			RowID     string
			UpdatedAt time.Time
		}
		require.NoError(t, db.Table(table).Select(id+" AS row_id, updated_at").Scan(&got).Error)
		for _, row := range got {
			rows = append(rows, table+"/"+row.RowID+"@"+row.UpdatedAt.UTC().Format(time.RFC3339Nano))
		}
	}
	// Provider configs carry no updated_at, so their ids stand for them.
	var providerConfigs []struct{ RowID, Holder string }
	require.NoError(t, db.Table("governance_virtual_key_provider_configs").
		Select("CAST(id AS TEXT) AS row_id, virtual_key_id || '/' || provider AS holder").Scan(&providerConfigs).Error)
	for _, pc := range providerConfigs {
		rows = append(rows, "governance_virtual_key_provider_configs/"+pc.RowID+"@"+pc.Holder)
	}
	slices.Sort(rows)
	return rows
}

// governanceSummary renders what a governance sync writes, leaving out generated record ids and timestamps
// so two syncs of the same file compare equal.
func governanceSummary(gov *configstore.GovernanceConfig) []string {
	if gov == nil {
		return nil
	}
	recordNames := map[string]string{}
	for _, record := range gov.Entities {
		recordNames[record.ID] = record.Name
	}
	named := func(id *string) string {
		if id == nil {
			return "-"
		}
		if name, ok := recordNames[*id]; ok {
			return name
		}
		return *id
	}
	owner := func(ownerType, ownerID *string) string {
		if ownerType == nil {
			return "-"
		}
		if *ownerType == "model_config" {
			return *ownerType // its ID is generated, so it differs between two syncs
		}
		return *ownerType + "/" + named(ownerID)
	}
	budgets := func(rows []tables.TableBudget) []string {
		out := make([]string, 0, len(rows))
		for _, b := range rows {
			out = append(out, fmt.Sprintf("%s max=%v reset=%s usage=%v hash=%s owner=%s vk=%s pc=%v",
				b.ID, b.MaxLimit, b.ResetDuration, b.CurrentUsage, b.ConfigHash, owner(b.OwnerType, b.OwnerID), named(b.VirtualKeyID), b.ProviderConfigID != nil))
		}
		slices.Sort(out)
		return out
	}
	var out []string
	for _, line := range budgets(gov.Budgets) {
		out = append(out, "budget "+line)
	}
	for _, record := range gov.Entities {
		out = append(out, fmt.Sprintf("%s %s hash-set=%v calendar=%v budgets=%d", record.Type, record.Name, record.ConfigHash != "", record.CalendarAligned, len(record.Budgets)))
		out = append(out, fmt.Sprintf("%s %s hash=%s parents=%v budgets=%v", record.Type, record.Name, record.ConfigHash, record.Parents, budgets(record.Budgets)))
	}
	for _, vk := range gov.VirtualKeys {
		providers := make([]string, 0, len(vk.ProviderConfigs))
		for _, pc := range vk.ProviderConfigs {
			providers = append(providers, fmt.Sprintf("%s models=%v budgets=%v", pc.Provider, pc.AllowedModels, budgets(pc.Budgets)))
		}
		slices.Sort(providers)
		out = append(out, fmt.Sprintf("vk %s name=%s hash=%s owner=%s calendar=%v budgets=%v providers=%v mcp=%d",
			vk.ID, vk.Name, vk.ConfigHash, owner(vk.OwnerType, vk.OwnerID), vk.CalendarAligned, budgets(vk.Budgets), providers, len(vk.MCPConfigs)))
	}
	slices.Sort(out)
	return out
}

// snapshotReadOfRecords reports whether a query is the read of every record a sync attempt starts with,
// inside its transaction.
func snapshotReadOfRecords(tx *gorm.DB) bool {
	if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx {
		return false
	}
	_, readsRecords := tx.Statement.Dest.(*[]tables.TableEntity)
	return readsRecords
}

// TestSQLite_GovernanceSyncRetriesTransactionConflicts: a deadlock or serialization failure aborts the
// sync's transaction on Postgres, so the sync runs again from an untouched copy of the file and a fresh
// store read. Any other error, or the last failed attempt, stays fatal. The error is injected with a
// gorm callback because SQLite never raises one.
func TestSQLite_GovernanceSyncRetriesTransactionConflicts(t *testing.T) {
	inlineBudget := func(id string) []tables.TableBudget {
		return []tables.TableBudget{{ID: id, MaxLimit: 10, ResetDuration: "1M"}}
	}
	governanceFile := func() *configstore.GovernanceConfig {
		return &configstore.GovernanceConfig{
			Budgets:     []tables.TableBudget{{ID: "file-budget", MaxLimit: 100, ResetDuration: "1d"}},
			EntityTypes: []configstore.EntityTypeConfig{squadTypeConfig()},
			// A record without an id is given one by the merge, and its hash must still be the file's as
			// written. A legacy calendar flag is promoted to its record at parse time, so a retry must
			// promote it again.
			Entities: []configstore.EntityConfig{
				{Type: schemas.EntityTypeTeam, ID: "team-1", Name: "Team One", Budgets: []tables.TableBudget{{ID: "team-budget", MaxLimit: 10, ResetDuration: "1M",
					CalendarAlignedInput: schemas.Ptr(true)}}},
				{Type: schemas.EntityTypeTeam, Name: "Team Two"},
				{Type: schemas.EntityTypeCustomer, ID: "customer-1", Name: "Customer One", Budgets: inlineBudget("customer-budget")},
				{Type: squadType, ID: "squad-1", Name: "Squad One", Budgets: inlineBudget("squad-budget")},
			},
			VirtualKeys: []tables.TableVirtualKey{{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: schemas.Ptr(true),
				Budgets: inlineBudget("vk-budget"),
				ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{Provider: "openai", Weight: ptrFloat64(1), AllowedModels: []string{"*"},
					Budgets: inlineBudget("pc-budget")}}}},
		}
	}
	for _, tc := range []struct {
		name      string
		failures  int
		err       error
		wantFatal bool
	}{
		{name: "clean import", failures: 0},
		{name: "deadlock retried", failures: 2, err: errors.New("ERROR: deadlock detected (SQLSTATE 40P01)")},
		{name: "serialization failure retried", failures: 1, err: errors.New("ERROR: could not serialize access (SQLSTATE 40001)")},
		{name: "conflict on every attempt is fatal", failures: governanceSyncAttempts, err: errors.New("ERROR: deadlock detected (SQLSTATE 40P01)"), wantFatal: true},
		{name: "key deleted by another replica retried", failures: 1, err: fmt.Errorf("virtual key vk-x was deleted after the sync read the store: %w", errGovernanceStoreChanged)},
		{name: "other errors are not retried", failures: 1, err: errors.New("disk full"), wantFatal: true},
	} {
		for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+sourceOfTruth, func(t *testing.T) {
				readEveryEntityType(t)
				recorder := &testLogger{}
				SetLogger(recorder)
				defer initTestLogger()
				writeFile := func(dir string) {
					configData := makeConfigDataWithProvidersAndDir(openAIProvider(), dir)
					configData.SourceOfTruth = sourceOfTruth
					configData.Governance = governanceFile()
					createConfigFile(t, dir, configData)
				}
				tempDir := createTempDir(t)
				writeFile(tempDir)

				ctx := context.Background()
				// The same file synced on its first attempt, for the retried sync to match.
				var baselineStore, baselineMemory []string
				if !tc.wantFatal {
					baselineDir := createTempDir(t)
					writeFile(baselineDir)
					baseline := loadSyncedConfig(t, baselineDir)
					require.Empty(t, recorder.fatals)
					stored, err := baseline.ConfigStore.GetGovernanceConfig(ctx)
					require.NoError(t, err)
					baselineStore, baselineMemory = governanceSummary(stored), governanceSummary(baseline.governance)
					baseline.Close(ctx)
				}

				// Installed only after the baseline closed, so the baseline cannot use up the injected failures.
				// Fails the last budget insert of each attempt, after the attempt has edited its copy of the file;
				// creates counts every attempt at it, failed or not.
				creates, failures := 0, 0
				onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
					require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register("test:fail_sync", func(tx *gorm.DB) {
						if tx.Statement.Table != "governance_budgets" || tx.Statement.Schema == nil {
							return
						}
						if budget, ok := tx.Statement.Dest.(*tables.TableBudget); ok && budget.ID == "pc-budget" {
							creates++
							if failures < tc.failures {
								failures++
								_ = tx.AddError(tc.err)
							}
						}
					}))
				})
				defer RegisterConfigStoreReadyHook(nil)

				config := loadSyncedConfig(t, tempDir)
				if tc.wantFatal {
					config.Close(ctx)
					require.Len(t, recorder.fatals, 1)
					assert.Contains(t, recorder.fatals[0], tc.err.Error())
					// A conflict on every attempt uses all of them; any other error is not retried.
					assert.Equal(t, tc.failures, failures)
					if configstore.IsRetryableTransactionError(tc.err) {
						assert.Equal(t, governanceSyncAttempts, creates, "a conflict on every attempt must use every attempt")
					} else {
						assert.Equal(t, 1, creates, "a non-retryable error must not be retried")
					}
					return
				}
				assert.Empty(t, recorder.fatals)
				assert.Equal(t, tc.failures, failures)
				// One create per attempt: the clean import succeeds first time, a recovery once after its failures.
				assert.Equal(t, tc.failures+1, creates)
				for _, id := range []string{"file-budget", "team-budget", "customer-budget", "squad-budget", "vk-budget", "pc-budget"} {
					exists, _ := countBudget(t, config.Config, id)
					assert.True(t, exists, "budget %s was not written by the retry", id)
				}
				stored, err := config.ConfigStore.GetGovernanceConfig(ctx)
				require.NoError(t, err)
				assert.Equal(t, baselineStore, governanceSummary(stored), "the retried sync stored something a first-attempt sync does not")
				assert.Equal(t, baselineMemory, governanceSummary(config.governance), "the retried sync left memory unlike a first-attempt sync")
				assert.Contains(t, baselineStore, "team Team One hash-set=true calendar=true budgets=1", "the legacy calendar flag was not promoted")
				var before tables.TableEntity
				require.NoError(t, config.ConfigStore.DB().Where("name = ?", "Team Two").First(&before).Error)
				config.Close(ctx)

				// The same file again changes nothing.
				config = loadSyncedConfig(t, tempDir)
				defer config.Close(ctx)
				var after tables.TableEntity
				require.NoError(t, config.ConfigStore.DB().Where("name = ?", "Team Two").First(&after).Error)
				assert.Equal(t, before.ID, after.ID)
				assert.Equal(t, before.ConfigHash, after.ConfigHash)
				// Source of truth rewrites every declared row on each boot.
				if sourceOfTruth == "" {
					assert.True(t, before.UpdatedAt.Equal(after.UpdatedAt), "the retried sync stored a hash the next boot does not match")
				}
				assert.Empty(t, recorder.fatals)
			})
		}
	}
}

// TestSQLite_GovernanceKeyReferenceConflictsAreRetried: the provider_key_name lookup runs on every attempt,
// so a serialization failure there is retried like one in the merge, while a missing key stays fatal at once.
func TestSQLite_GovernanceKeyReferenceConflictsAreRetried(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keyName   string
		wantFatal string
		lookups   int
	}{
		{name: "conflict in the lookup is retried", keyName: "key-1", lookups: 2},
		{name: "missing key is fatal", keyName: "missing-key", wantFatal: "provider key not found", lookups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &testLogger{}
			SetLogger(recorder)
			defer initTestLogger()
			tempDir := createTempDir(t)
			configData := makeConfigDataWithProvidersAndDir(openAIProvider(), tempDir)
			configData.Governance = &configstore.GovernanceConfig{PricingOverrides: []tables.TablePricingOverride{{
				ID: "po-1", Name: "po", ScopeKind: "provider_key", ProviderKeyName: schemas.Ptr(tc.keyName), MatchType: "exact", Pattern: "gpt-4o",
				RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest}, PricingPatchJSON: `{"input_cost_per_token":0.1}`,
			}}}
			createConfigFile(t, tempDir, configData)

			// Only the name lookup selects key_id alone; its first run fails as Postgres would under contention.
			lookups := 0
			onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:fail_key_lookup", func(tx *gorm.DB) {
					if _, ok := tx.Statement.Dest.(*tables.TableKey); !ok || !slices.Equal(tx.Statement.Selects, []string{"key_id"}) {
						return
					}
					lookups++
					if lookups == 1 && tc.wantFatal == "" {
						_ = tx.AddError(errors.New("ERROR: could not serialize access (SQLSTATE 40001)"))
					}
				}))
			})
			defer RegisterConfigStoreReadyHook(nil)

			ctx := context.Background()
			config, err := LoadConfig(ctx, tempDir)
			require.NoError(t, err)
			defer config.Close(ctx)
			assert.Equal(t, tc.lookups, lookups)
			if tc.wantFatal != "" {
				require.Len(t, recorder.fatals, 1)
				assert.Contains(t, recorder.fatals[0], tc.wantFatal)
				return
			}
			assert.Empty(t, recorder.fatals)
			stored, err := config.ConfigStore.GetGovernanceConfig(ctx)
			require.NoError(t, err)
			require.Len(t, stored.PricingOverrides, 1)
			require.NotNil(t, stored.PricingOverrides[0].ProviderKeyID)
			assert.Equal(t, "key-1", *stored.PricingOverrides[0].ProviderKeyID)
		})
	}
}

// recordKinds are the record types the limit tests run over: the two built in, and one the file defines.
var recordKinds = []string{schemas.EntityTypeTeam, schemas.EntityTypeCustomer, squadType}

// governanceWithRecord is a governance section holding one record, with its type declared when it is a
// custom one.
func governanceWithRecord(record configstore.EntityConfig, budgets []tables.TableBudget, rateLimits []tables.TableRateLimit) configstore.GovernanceConfig {
	gov := configstore.GovernanceConfig{Entities: []configstore.EntityConfig{record}, Budgets: budgets, RateLimits: rateLimits}
	if record.Type == squadType {
		gov.EntityTypes = []configstore.EntityTypeConfig{squadTypeConfig()}
	}
	return gov
}

// requireBudgetOwner reads a budget and checks which record it belongs to.
func requireBudgetOwner(t *testing.T, config *syncedConfig, id, ownerType, ownerID string) tables.TableBudget {
	t.Helper()
	var budget tables.TableBudget
	require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", id).Error, "budget %s", id)
	require.NotNil(t, budget.OwnerType, "budget %s lost its owner", id)
	require.NotNil(t, budget.OwnerID, "budget %s lost its owner", id)
	assert.Equal(t, ownerType+":"+ownerID, *budget.OwnerType+":"+*budget.OwnerID, "owner of budget %s", id)
	return budget
}

// requireRateLimitOwner reads a rate limit and checks which record it belongs to.
func requireRateLimitOwner(t *testing.T, config *syncedConfig, id, ownerType, ownerID string) tables.TableRateLimit {
	t.Helper()
	var rateLimit tables.TableRateLimit
	require.NoError(t, config.ConfigStore.DB().First(&rateLimit, "id = ?", id).Error, "rate limit %s", id)
	require.NotNil(t, rateLimit.OwnerType, "rate limit %s lost its owner", id)
	require.NotNil(t, rateLimit.OwnerID, "rate limit %s lost its owner", id)
	assert.Equal(t, ownerType+":"+ownerID, *rateLimit.OwnerType+":"+*rateLimit.OwnerID, "owner of rate limit %s", id)
	return rateLimit
}

// TestSQLite_RecordBudgetsSurviveRestarts: a record with an inline budget that also owns a
// governance.budgets entry keeps both on every restart, whatever the order their ids are written in.
func TestSQLite_RecordBudgetsSurviveRestarts(t *testing.T) {
	for _, entityType := range recordKinds {
		for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(entityType+"/source_of_truth="+sourceOfTruth, func(t *testing.T) {
				readEveryEntityType(t)
				tempDir := createTempDir(t)
				for boot := 1; boot <= 3; boot++ {
					config, log := bootGovernance(t, tempDir, sourceOfTruth, governanceWithRecord(
						configstore.EntityConfig{Type: entityType, ID: "r-1", Name: "Record 1", Budgets: []tables.TableBudget{{ID: "b-inline", MaxLimit: 50, ResetDuration: "1M"}}},
						[]tables.TableBudget{{ID: "b-listed", MaxLimit: 50, ResetDuration: "1M", OwnerType: schemas.Ptr(entityType), OwnerID: schemas.Ptr("r-1")}}, nil), nil)
					require.Empty(t, log.Fatals(), "boot %d", boot)
					for _, id := range []string{"b-listed", "b-inline"} {
						requireBudgetOwner(t, config, id, entityType, "r-1")
					}
					config.Close(context.Background())
				}
			})
		}
	}
}

// TestSQLite_RecordEditKeepsItsBudgets: editing a record keeps every budget the file gives it, inline or by
// owner on a governance.budgets entry, with its spend, on every later boot too.
func TestSQLite_RecordEditKeepsItsBudgets(t *testing.T) {
	for _, entityType := range recordKinds {
		for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(entityType+"/source_of_truth="+sourceOfTruth, func(t *testing.T) {
				readEveryEntityType(t)
				tempDir := createTempDir(t)
				ctx := context.Background()
				declare := func(name string) configstore.GovernanceConfig {
					return governanceWithRecord(
						configstore.EntityConfig{Type: entityType, ID: "r-1", Name: name, Budgets: []tables.TableBudget{{ID: "b-inline", MaxLimit: 50, ResetDuration: "1M"}}},
						[]tables.TableBudget{{ID: "b-listed", MaxLimit: 50, ResetDuration: "1M", OwnerType: schemas.Ptr(entityType), OwnerID: schemas.Ptr("r-1")}}, nil)
				}
				config, log := bootGovernance(t, tempDir, sourceOfTruth, declare("Record 1"), nil)
				require.Empty(t, log.Fatals())
				require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_budgets SET current_usage = 7").Error)
				config.Close(ctx)

				for boot := 2; boot <= 3; boot++ {
					config, log := bootGovernance(t, tempDir, sourceOfTruth, declare("Record 1 renamed"), nil)
					require.Empty(t, log.Fatals(), "boot %d", boot)
					for _, id := range []string{"b-inline", "b-listed"} {
						budget := requireBudgetOwner(t, config, id, entityType, "r-1")
						assert.EqualValues(t, 7, budget.CurrentUsage, "boot %d: budget %s lost its spend", boot, id)
					}
					config.Close(ctx)
				}
			})
		}
	}
}

// TestSQLite_RateLimitEditKeepsItsRecord: a record names its rate limit by rate_limit_id, so changing only
// the limit's numbers in governance.rate_limits leaves the record holding it, on every later boot too.
func TestSQLite_RateLimitEditKeepsItsRecord(t *testing.T) {
	for _, entityType := range recordKinds {
		for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(entityType+"/source_of_truth="+sourceOfTruth, func(t *testing.T) {
				readEveryEntityType(t)
				tempDir := createTempDir(t)
				ctx := context.Background()
				declare := func(tokens int64) configstore.GovernanceConfig {
					return governanceWithRecord(configstore.EntityConfig{Type: entityType, ID: "r-1", Name: "Record 1", RateLimitID: schemas.Ptr("rl")}, nil,
						[]tables.TableRateLimit{{ID: "rl", TokenMaxLimit: &tokens, TokenResetDuration: schemas.Ptr("1M")}})
				}
				config, log := bootGovernance(t, tempDir, sourceOfTruth, declare(1000), nil)
				require.Empty(t, log.Fatals())
				requireRateLimitOwner(t, config, "rl", entityType, "r-1")
				require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_rate_limits SET token_current_usage = 7").Error)
				config.Close(ctx)

				for boot := 2; boot <= 3; boot++ {
					config, log := bootGovernance(t, tempDir, sourceOfTruth, declare(2000), nil)
					require.Empty(t, log.Fatals(), "boot %d", boot)
					rateLimit := requireRateLimitOwner(t, config, "rl", entityType, "r-1")
					require.NotNil(t, rateLimit.TokenMaxLimit)
					assert.EqualValues(t, 2000, *rateLimit.TokenMaxLimit)
					assert.EqualValues(t, 7, rateLimit.TokenCurrentUsage, "boot %d lost the usage", boot)
					config.Close(ctx)
				}
			})
		}
	}
}

// TestSQLite_SourceOfTruthConfigJSON_DroppedHolderLimitsMoveToARecord: a budget and a rate limit the file
// moves from a virtual key or model config it drops onto a record are the record's once the prune deletes
// the old holder, with their usage.
func TestSQLite_SourceOfTruthConfigJSON_DroppedHolderLimitsMoveToARecord(t *testing.T) {
	budget := []tables.TableBudget{{ID: "moved-budget", MaxLimit: 10, ResetDuration: "1M"}}
	rateLimit := []tables.TableRateLimit{{ID: "moved-rl", TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1M")}}
	for holder, before := range map[string]configstore.GovernanceConfig{
		"virtual key": {RateLimits: rateLimit, VirtualKeys: []tables.TableVirtualKey{{ID: "vk-old", Name: "old", Value: *schemas.NewSecretVar("sk-bf-old"),
			IsActive: schemas.Ptr(true), RateLimitID: schemas.Ptr("moved-rl"), Budgets: budget}}},
		"model config": {RateLimits: rateLimit, Budgets: budget, ModelConfigs: []tables.TableModelConfig{{ID: "mc-old", ModelName: "gpt-4o",
			RateLimitID: schemas.Ptr("moved-rl"), BudgetIDs: []string{"moved-budget"}}}},
	} {
		for _, entityType := range recordKinds {
			t.Run(holder+" to "+entityType, func(t *testing.T) {
				readEveryEntityType(t)
				tempDir := createTempDir(t)
				ctx := context.Background()
				config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, before, nil)
				require.Empty(t, log.Fatals())
				require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_budgets SET current_usage = 7").Error)
				require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_rate_limits SET token_current_usage = 7").Error)
				config.Close(ctx)

				config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, governanceWithRecord(
					configstore.EntityConfig{Type: entityType, ID: "r-1", Name: "Record 1", RateLimitID: schemas.Ptr("moved-rl"), Budgets: budget}, nil, rateLimit), nil)
				defer config.Close(ctx)
				require.Empty(t, log.Fatals())
				moved := requireBudgetOwner(t, config, "moved-budget", entityType, "r-1")
				assert.EqualValues(t, 7, moved.CurrentUsage, "the moved budget lost its spend")
				assert.Nil(t, moved.ModelConfigID, "the moved budget still names its old holder")
				movedRateLimit := requireRateLimitOwner(t, config, "moved-rl", entityType, "r-1")
				assert.EqualValues(t, 7, movedRateLimit.TokenCurrentUsage, "the moved rate limit lost its usage")
			})
		}
	}
}

// TestReparseFileGovernanceMatchesFirstParse: a retried sync re-parses config.json's governance section
// and gets what the first attempt started from, though loading has since rewritten what the first parse
// read: the MCP client a version 1 key is backfilled with was rejected, the provider map was rebuilt, the
// admin password was hashed in place and the failed attempt edited its copy.
func TestReparseFileGovernanceMatchesFirstParse(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	store := createTestSQLiteConfigStore(t, t.TempDir())
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	require.NoError(t, store.CreateProviderKey(ctx, schemas.OpenAI, schemas.Key{
		ID: "k-openai-prod", Name: "OpenAI Prod", Value: *schemas.NewSecretVar("sk-o"), Models: schemas.WhiteList{"*"}, Weight: 1,
	}))
	config := &Config{ConfigStore: store}
	raw := []byte(`{"version":1,
		"providers":{"openai":{"keys":[{"name":"OpenAI Prod","value":"sk-o","weight":1}]}},
		"mcp":{"client_configs":[{"name":"rejected-client","connection_type":"http"}]},
		"governance":{
			"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"plain-secret"},
			"budgets":[{"id":"linked","max_limit":10,"reset_duration":"1M","calendar_aligned":true,"owner_type":"customer","owner_id":"cust-1"}],
			"entities":{
				"customer":[{"id":"cust-1","name":"Cust"}],
				"team":[{"id":"team-1","name":"Team","budgets":[{"id":"team-b","max_limit":5,"reset_duration":"1d","calendar_aligned":true}]}],
				"squad":[{"id":"squad-1","name":"Squad"}]},
			"virtual_keys":[{"id":"vk-1","name":"vk-1","value":"sk-bf-vk-1"}],
			"pricing_overrides":[{"id":"po-1","name":"po","scope_kind":"provider_key","provider_key_name":"OpenAI Prod",
				"match_type":"exact","pattern":"gpt-4o"}]}}`)

	var configData ConfigData
	require.NoError(t, json.Unmarshal(raw, &configData))
	var warnings []string
	prepareGovernance(&configData, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	dropUnreadEntityTypes(configData.Governance, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	require.Len(t, warnings, 1, "an entity type this build does not read warns once")
	require.NoError(t, resolveGovernanceKeyReferences(ctx, config, configData.Governance))
	first := configData.Governance

	// What the first parse and a correct re-parse both give.
	vk := first.VirtualKeys[0]
	require.Len(t, vk.ProviderConfigs, 1)
	assert.Equal(t, "openai", vk.ProviderConfigs[0].Provider)
	require.Len(t, vk.MCPConfigs, 1)
	assert.Equal(t, "rejected-client", vk.MCPConfigs[0].MCPClientName)
	require.Len(t, first.Entities, 2, "the unread type's record was not dropped")
	for _, record := range first.Entities {
		assert.True(t, record.CalendarAligned, "%s", record.Key())
	}
	assert.Equal(t, "k-openai-prod", *first.PricingOverrides[0].ProviderKeyID)
	expected, err := reparseFileGovernance(configData.governanceInputs, first.AuthConfig)
	require.NoError(t, err)
	dropUnreadEntityTypes(expected, func(string, ...any) {})
	require.NoError(t, resolveGovernanceKeyReferences(ctx, config, expected))
	require.Equal(t, first, expected)

	// Loading moves on: the admin password is hashed in place, the MCP client is rejected, the providers
	// are rebuilt, and a failed sync attempt edits the section.
	hashed, err := encrypt.Hash("plain-secret")
	require.NoError(t, err)
	first.AuthConfig.AdminPassword = preserveSecretVar(first.AuthConfig.AdminPassword, hashed)
	configData.MCP.ClientConfigs = nil
	configData.Providers = map[string]configstore.ProviderConfig{"anthropic": {}}
	first.Entities[0].ConfigHash = "edited"
	first.Budgets[0].CurrentUsage = 3
	first.VirtualKeys[0].ProviderConfigs = nil

	again, err := reparseFileGovernance(configData.governanceInputs, first.AuthConfig)
	require.NoError(t, err)
	dropUnreadEntityTypes(again, func(string, ...any) {})
	require.NoError(t, resolveGovernanceKeyReferences(ctx, config, again))
	assert.Same(t, first.AuthConfig, again.AuthConfig, "the retry must keep the hashed auth config")
	assert.True(t, isPasswordHash(again.AuthConfig.AdminPassword.GetValue()), "the retry brought back the plaintext password")
	expected.AuthConfig = first.AuthConfig
	assert.Equal(t, expected, again)
	assert.Len(t, warnings, 1, "a retry must not warn again")

	_, err = reparseFileGovernance(newFileGovernanceInputs([]byte(`{"governance":null}`), &ConfigData{Version: 2}), nil)
	assert.Error(t, err, "a file without a governance section has nothing to retry with")
}

// TestReparseFileGovernanceMergesDuplicateSections: encoding/json merges two "governance" objects into
// the one field, so a retry must re-parse to both sections' entries, not only the last object's.
func TestReparseFileGovernanceMergesDuplicateSections(t *testing.T) {
	initTestLogger()
	raw := []byte(`{"version":2,
		"governance":{"budgets":[{"id":"b-1","max_limit":10,"reset_duration":"1d"}]},
		"governance":{"rate_limits":[{"id":"rl-1","request_max_limit":5,"request_reset_duration":"1m"}],
			"entities":{"team":[{"id":"team-1","name":"Team"}]}}}`)
	var configData ConfigData
	require.NoError(t, json.Unmarshal(raw, &configData))
	prepareGovernance(&configData, func(string, ...any) {})
	first := configData.Governance
	require.Len(t, first.Budgets, 1, "the first object's budgets were not merged")
	require.Len(t, first.RateLimits, 1)
	require.Len(t, first.Entities, 1)

	again, err := reparseFileGovernance(configData.governanceInputs, first.AuthConfig)
	require.NoError(t, err)
	assert.Equal(t, first, again, "a retry must re-parse both governance objects")
}

// TestFileGovernanceInputsFollowFieldBinding: encoding/json binds "Governance" to the governance field, so
// that spelling must be prepared on the first parse and kept for retries exactly like the lowercase key.
func TestFileGovernanceInputsFollowFieldBinding(t *testing.T) {
	initTestLogger()
	prepared := func(key string) (*configstore.GovernanceConfig, *configstore.GovernanceConfig) {
		raw := []byte(`{"version":1,
			"providers":{"openai":{"keys":[{"name":"OpenAI Prod","value":"sk-o","weight":1}]}},
			"` + key + `":{
				"entities":{"team":[{"id":"team-1","name":"Team","budgets":[{"id":"team-b","max_limit":5,"reset_duration":"1d","calendar_aligned":true}]}]},
				"virtual_keys":[{"id":"vk-1","name":"vk-1","value":"sk-bf-vk-1","provider_configs":[]}]}}`)
		var configData ConfigData
		require.NoError(t, json.Unmarshal(raw, &configData))
		require.NotNil(t, configData.Governance, key)
		inputs := configData.governanceInputs
		require.NotNil(t, inputs, "%s: the file was not kept for retries", key)
		// The first parse is prepared from the decoded config alone, never from the kept bytes.
		configData.governanceInputs = nil
		prepareGovernance(&configData, func(string, ...any) {})
		again, err := reparseFileGovernance(inputs, configData.Governance.AuthConfig)
		require.NoError(t, err)
		return configData.Governance, again
	}
	lower, lowerAgain := prepared("governance")
	upper, upperAgain := prepared("Governance")

	require.Len(t, upper.Entities, 1)
	assert.True(t, upper.Entities[0].CalendarAligned, "the legacy calendar flag was not promoted")
	require.Len(t, upper.VirtualKeys[0].ProviderConfigs, 1, "the version 1 key was not backfilled")
	assert.Equal(t, "openai", upper.VirtualKeys[0].ProviderConfigs[0].Provider)
	assert.Equal(t, lower, upper)
	assert.Equal(t, lowerAgain, upperAgain)
	assert.Equal(t, upper, upperAgain, "a retry must re-prepare the section the same way")
}

// TestGovernanceSyncRetryDelayIsJittered: 100ms doubling per attempt, within ±50%.
func TestGovernanceSyncRetryDelayIsJittered(t *testing.T) {
	for attempt := 1; attempt < governanceSyncAttempts; attempt++ {
		base := 100 * time.Millisecond << (attempt - 1)
		seen := map[time.Duration]bool{}
		for range 50 {
			delay := governanceSyncRetryDelay(attempt)
			assert.GreaterOrEqual(t, delay, base/2)
			assert.Less(t, delay, base+base/2)
			seen[delay] = true
		}
		assert.Greater(t, len(seen), 1, "attempt %d: every delay was the same, so there is no jitter", attempt)
	}
}

// boolToInt is 1 for true.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// governanceRowIDs lists the ids of the virtual keys, model configs, budgets (top level and inline) and
// rate limits in a governance config, each sorted, for comparing one snapshot with another.
func governanceRowIDs(governance *configstore.GovernanceConfig) map[string][]string {
	ids := map[string][]string{"virtual keys": {}, "model configs": {}, "budgets": {}, "rate limits": {}}
	if governance == nil {
		return ids
	}
	for _, vk := range governance.VirtualKeys {
		ids["virtual keys"] = append(ids["virtual keys"], vk.ID)
	}
	for _, mc := range governance.ModelConfigs {
		ids["model configs"] = append(ids["model configs"], mc.ID)
	}
	// Budgets inline on a key or provider config count too: a boot can hold them there instead.
	budgets := map[string]bool{}
	addBudgets := func(list []tables.TableBudget) {
		for _, budget := range list {
			if !budgets[budget.ID] {
				budgets[budget.ID] = true
				ids["budgets"] = append(ids["budgets"], budget.ID)
			}
		}
	}
	addBudgets(governance.Budgets)
	for _, vk := range governance.VirtualKeys {
		addBudgets(vk.Budgets)
		for _, pc := range vk.ProviderConfigs {
			addBudgets(pc.Budgets)
		}
	}
	for _, rateLimit := range governance.RateLimits {
		ids["rate limits"] = append(ids["rate limits"], rateLimit.ID)
	}
	for kind := range ids {
		sort.Strings(ids[kind])
	}
	return ids
}

// TestSQLite_GovernanceMemoryComesFromTheStore: after the sync commits, memory is loaded from the store,
// so it carries what the writer derives (the tiers holding a key's inline limits) and nothing a
// prune removed.
func TestSQLite_GovernanceMemoryComesFromTheStore(t *testing.T) {
	requestMax := int64(5)
	requestDur := "1m"
	governance := func(withOldKey bool) configstore.GovernanceConfig {
		g := configstore.GovernanceConfig{
			Budgets:     []tables.TableBudget{{ID: "file-budget", MaxLimit: 100, ResetDuration: "1d"}},
			RateLimits:  []tables.TableRateLimit{{ID: "file-rl", RequestMaxLimit: &requestMax, RequestResetDuration: &requestDur}},
			EntityTypes: []configstore.EntityTypeConfig{squadTypeConfig()},
			Entities: []configstore.EntityConfig{
				{Type: schemas.EntityTypeTeam, ID: "team-1", Name: "Team One", Parents: customerParent("customer-1"),
					Budgets: []tables.TableBudget{{ID: "team-budget", MaxLimit: 10, ResetDuration: "1M"}}},
				{Type: schemas.EntityTypeCustomer, ID: "customer-1", Name: "Customer One", RateLimitID: schemas.Ptr("file-rl")},
				{Type: squadType, ID: "squad-1", Name: "Squad One", Budgets: []tables.TableBudget{{ID: "squad-budget", MaxLimit: 10, ResetDuration: "1M"}}},
			},
			VirtualKeys: []tables.TableVirtualKey{{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: schemas.Ptr(true),
				Budgets: []tables.TableBudget{{ID: "vk-budget", MaxLimit: 10, ResetDuration: "1M"}},
				ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{Provider: "openai", Weight: ptrFloat64(1), AllowedModels: []string{"*"},
					Budgets: []tables.TableBudget{{ID: "pc-budget", MaxLimit: 10, ResetDuration: "1M"}}}}}},
		}
		if withOldKey {
			g.VirtualKeys = append(g.VirtualKeys, tables.TableVirtualKey{ID: "vk-old", Name: "vk-old", Value: *schemas.NewSecretVar("sk-bf-vk-old"), IsActive: schemas.Ptr(true),
				Budgets: []tables.TableBudget{{ID: "vk-old-budget", MaxLimit: 10, ResetDuration: "1M"}}})
		}
		return g
	}
	for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+sourceOfTruth, func(t *testing.T) {
			readEveryEntityType(t)
			tempDir := createTempDir(t)
			ctx := context.Background()
			var previous []string
			for boot, withOldKey := range []bool{true, false, false} {
				config, log := bootGovernance(t, tempDir, sourceOfTruth, governance(withOldKey), nil)
				require.Empty(t, log.Fatals(), "boot %d", boot+1)
				requireMemoryMatchesStore(t, config)
				stored, err := config.ConfigStore.GetGovernanceConfig(ctx)
				require.NoError(t, err)
				ids := governanceRowIDs(stored)
				assert.Contains(t, ids["virtual keys"], "vk-1")
				// The key's tiers are rows the writer derived; memory has them because it is the store's.
				var tiers int64
				require.NoError(t, config.ConfigStore.DB().Model(&tables.TableModelConfig{}).Where("scope = ? AND scope_id = ?", tables.ModelConfigScopeVirtualKey, "vk-1").Count(&tiers).Error)
				assert.EqualValues(t, 2, tiers)
				assert.Len(t, ids["model configs"], 2+boolToInt(withOldKey || sourceOfTruth == ""))
				if sourceOfTruth == SourceOfTruthConfigJSON && !withOldKey {
					assert.NotContains(t, ids["virtual keys"], "vk-old", "boot %d", boot+1)
				}
				rows := governanceRowsWithUpdatedAt(t, config)
				if boot == 2 && sourceOfTruth == "" {
					assert.Equal(t, previous, rows, "the same file again changed rows")
				}
				previous = rows
				config.Close(ctx)
			}
		})
	}
}

// TestSQLite_SourceOfTruthConfigJSON_PruneRollsBackWithTheWrites: the prune runs in the sync's
// transaction, so when it fails, the writes made before it are rolled back with its deletes.
func TestSQLite_SourceOfTruthConfigJSON_PruneRollsBackWithTheWrites(t *testing.T) {
	key := func(id string) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}
	}
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{key("vk-old"), key("vk-kept")},
		Budgets:     []tables.TableBudget{{ID: "old-budget", MaxLimit: 10, ResetDuration: "1M"}},
	}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	// The last statement of the prune, deleting the undeclared old-budget, fails with a non-retryable
	// error. Only that delete fails, so vk-old's own cleanup goes through and its delete is really made.
	var injected bool
	oldKeyRows := int64(-1)
	onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
		require.NoError(t, store.DB().Callback().Delete().After("gorm:delete").Register("test:fail_prune", func(tx *gorm.DB) {
			if tx.Statement.Table != "governance_budgets" || !slices.Contains(tx.Statement.Vars, any("old-budget")) {
				return
			}
			injected = true
			// Read through the sync's own transaction: the key delete must already be made, or the
			// rollback assertion below proves nothing.
			if err := tx.Session(&gorm.Session{NewDB: true}).Model(&tables.TableVirtualKey{}).Where("id = ?", "vk-old").Count(&oldKeyRows).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			_ = tx.AddError(errors.New("injected prune failure"))
		}))
	})
	defer RegisterConfigStoreReadyHook(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{key("vk-kept"), key("vk-new")},
		Budgets:     []tables.TableBudget{{ID: "new-budget", MaxLimit: 10, ResetDuration: "1M"}},
	}, nil)
	require.Len(t, log.Fatals(), 1)
	assert.Contains(t, log.Fatals()[0], "injected prune failure")
	require.True(t, injected, "the old-budget delete was never reached")
	assert.Zero(t, oldKeyRows, "vk-old was not deleted before the failing budget delete")

	var keys []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Order("id").Pluck("id", &keys).Error)
	assert.Equal(t, []string{"vk-kept", "vk-old"}, keys, "the key delete or the key create survived the rollback")
	var budgets []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Order("id").Pluck("id", &budgets).Error)
	assert.Equal(t, []string{"old-budget"}, budgets, "the budget write survived the rollback")
}

// TestSQLite_SourceOfTruthConfigJSON_ReplacementKeyTakesTheDroppedKeysValueOrName: a key given a new id in
// config.json while keeping its value or name replaces the stored one, which is deleted before
// the insert that would hit the unique value or name.
func TestSQLite_SourceOfTruthConfigJSON_ReplacementKeyTakesTheDroppedKeysValueOrName(t *testing.T) {
	for _, tc := range []struct{ name, newName, newValue string }{
		{"same value", "team-b", "sk-bf-same"},
		{"same name", "team-a", "sk-bf-other"},
		{"same value and name", "team-a", "sk-bf-same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTestLogger()
			tempDir := createTempDir(t)
			ctx := context.Background()
			config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
				{ID: "vk-old", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-same"), IsActive: schemas.Ptr(true)},
			}}, nil)
			require.Empty(t, log.Fatals())
			config.Close(ctx)

			config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
				{ID: "vk-new", Name: tc.newName, Value: *schemas.NewSecretVar(tc.newValue), IsActive: schemas.Ptr(true)},
			}}, nil)
			defer config.Close(ctx)
			require.Empty(t, log.Fatals(), "the sync failed, which stops startup")
			var stored []tables.TableVirtualKey
			require.NoError(t, config.ConfigStore.DB().Find(&stored).Error)
			require.Len(t, stored, 1)
			assert.Equal(t, "vk-new", stored[0].ID)
			assert.Equal(t, tc.newName, stored[0].Name)
			assert.Equal(t, tc.newValue, stored[0].Value.GetValue())
		})
	}
}

// TestSQLite_SourceOfTruthConfigJSON_GuardedKeyIsNotDeletedEarly: a key the prune guard protects stays,
// as the prune leaves it.
func TestSQLite_SourceOfTruthConfigJSON_GuardedKeyIsNotDeletedEarly(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-guarded", Name: "guarded", Value: *schemas.NewSecretVar("sk-bf-guarded"), IsActive: schemas.Ptr(true)},
		{ID: "vk-dropped", Name: "dropped", Value: *schemas.NewSecretVar("sk-bf-dropped"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	RegisterVirtualKeyPruneGuard(func(context.Context, configstore.ConfigStore, *gorm.DB, []string) (map[string]bool, error) {
		return map[string]bool{"vk-guarded": true}, nil
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-new", Name: "dropped", Value: *schemas.NewSecretVar("sk-bf-dropped"), IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Order("id").Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-guarded", "vk-new"}, ids)
}

// TestSQLite_SourceOfTruthConfigJSON_DroppedKeyModelConfigMovesBeforeThePrune: a dropped key no file entry
// collides with is pruned after the writes, so a model config the file moves off it to a kept key, still
// linking a rate limit only the store holds, survives. Deleting the key up front would
// cascade to the model config and its rate limit.
func TestSQLite_SourceOfTruthConfigJSON_DroppedKeyModelConfigMovesBeforeThePrune(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	key := func(id string) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}
	}
	modelConfig := func(scopeID string) tables.TableModelConfig {
		return tables.TableModelConfig{ID: "mc-m", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeVirtualKey,
			ScopeID: schemas.Ptr(scopeID), RateLimitID: schemas.Ptr("rl-r")}
	}
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		RateLimits:   []tables.TableRateLimit{{ID: "rl-r", TokenMaxLimit: schemas.Ptr(int64(100)), TokenResetDuration: schemas.Ptr("1h")}},
		VirtualKeys:  []tables.TableVirtualKey{key("vk-old"), key("vk-keep")},
		ModelConfigs: []tables.TableModelConfig{modelConfig("vk-old")},
	}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	// The file has no rate_limits section, so the prune leaves rl-r, which only the store holds.
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys:  []tables.TableVirtualKey{key("vk-keep")},
		ModelConfigs: []tables.TableModelConfig{modelConfig("vk-keep")},
	}, nil, func(raw []byte) []byte {
		out, err := sjson.DeleteBytes(raw, "governance.rate_limits")
		require.NoError(t, err)
		return out
	})
	defer config.Close(ctx)
	require.Empty(t, log.Fatals(), "the sync failed, which stops startup")
	var mc tables.TableModelConfig
	require.NoError(t, config.ConfigStore.DB().First(&mc, "id = ?", "mc-m").Error)
	require.NotNil(t, mc.ScopeID)
	assert.Equal(t, "vk-keep", *mc.ScopeID)
	require.NotNil(t, mc.RateLimitID)
	assert.Equal(t, "rl-r", *mc.RateLimitID)
	_, err := config.ConfigStore.GetRateLimit(ctx, "rl-r")
	assert.NoError(t, err, "the model config's rate limit was deleted")
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-keep"}, ids, "the dropped key was not pruned")
}

// TestSQLite_SourceOfTruthConfigJSON_SkippedRenameDoesNotDeleteTheDroppedKeyEarly: a file entry whose value
// is a secret reference that does not resolve is not written, so its name takes nothing from the dropped key.
// The key is pruned after the writes, and the model config the file moves off it keeps its rate limit.
func TestSQLite_SourceOfTruthConfigJSON_SkippedRenameDoesNotDeleteTheDroppedKeyEarly(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	key := func(id string) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}
	}
	modelConfig := func(scopeID string) tables.TableModelConfig {
		return tables.TableModelConfig{ID: "mc-m", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeVirtualKey,
			ScopeID: schemas.Ptr(scopeID), RateLimitID: schemas.Ptr("rl-r")}
	}
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		RateLimits:   []tables.TableRateLimit{{ID: "rl-r", TokenMaxLimit: schemas.Ptr(int64(100)), TokenResetDuration: schemas.Ptr("1h")}},
		VirtualKeys:  []tables.TableVirtualKey{key("vk-old"), key("vk-keep")},
		ModelConfigs: []tables.TableModelConfig{modelConfig("vk-old")},
	}, nil)
	require.Empty(t, log.Fatals())
	require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_rate_limits SET token_current_usage = 40 WHERE id = ?", "rl-r").Error)
	config.Close(ctx)

	// vk-keep takes vk-old's name with a value from an unset variable; rl-r is left to the store.
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys:  []tables.TableVirtualKey{key("vk-keep")},
		ModelConfigs: []tables.TableModelConfig{modelConfig("vk-keep")},
	}, nil, func(raw []byte) []byte {
		out, err := sjson.DeleteBytes(raw, "governance.rate_limits")
		require.NoError(t, err)
		out, err = sjson.SetBytes(out, "governance.virtual_keys.0.name", "vk-old")
		require.NoError(t, err)
		out, err = sjson.SetBytes(out, "governance.virtual_keys.0.value", "env.BIFROST_TEST_UNSET_RENAMED_VK_VALUE")
		require.NoError(t, err)
		return out
	})
	defer config.Close(ctx)
	require.Empty(t, log.Fatals(), "the sync failed, which stops startup")
	var mc tables.TableModelConfig
	require.NoError(t, config.ConfigStore.DB().First(&mc, "id = ?", "mc-m").Error)
	require.NotNil(t, mc.ScopeID)
	assert.Equal(t, "vk-keep", *mc.ScopeID)
	require.NotNil(t, mc.RateLimitID)
	assert.Equal(t, "rl-r", *mc.RateLimitID)
	rl, err := config.ConfigStore.GetRateLimit(ctx, "rl-r")
	require.NoError(t, err, "the model config's rate limit was deleted")
	assert.EqualValues(t, 40, rl.TokenCurrentUsage, "the moved model config's rate limit lost its usage")
	var keys []tables.TableVirtualKey
	require.NoError(t, config.ConfigStore.DB().Find(&keys).Error)
	require.Len(t, keys, 1, "the dropped key was not pruned")
	assert.Equal(t, "vk-keep", keys[0].ID)
	assert.Equal(t, "vk-keep", keys[0].Name, "the skipped rename was written")
}

// TestSQLite_SourceOfTruthConfigJSON_DroppedKeyBudgetMovedInlineKeepsUsage: a dropped key no file entry
// collides with keeps its budget until the writes move it to a kept key, so the budget keeps its spend.
func TestSQLite_SourceOfTruthConfigJSON_DroppedKeyBudgetMovedInlineKeepsUsage(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	budget := []tables.TableBudget{{ID: "moved-budget", MaxLimit: 10, ResetDuration: "1M"}}
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-old", Name: "old", Value: *schemas.NewSecretVar("sk-bf-old"), IsActive: schemas.Ptr(true), Budgets: budget},
		{ID: "vk-keep", Name: "keep", Value: *schemas.NewSecretVar("sk-bf-keep"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_budgets SET current_usage = 7 WHERE id = ?", "moved-budget").Error)
	config.Close(ctx)

	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-keep", Name: "keep", Value: *schemas.NewSecretVar("sk-bf-keep"), IsActive: schemas.Ptr(true), Budgets: budget},
	}}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	var got tables.TableBudget
	require.NoError(t, config.ConfigStore.DB().First(&got, "id = ?", "moved-budget").Error)
	assert.EqualValues(t, 7, got.CurrentUsage, "the moved budget lost its spend")
	require.NotNil(t, got.ModelConfigID, "the moved budget has no owner")
	var tier tables.TableModelConfig
	require.NoError(t, config.ConfigStore.DB().First(&tier, "id = ?", *got.ModelConfigID).Error)
	assert.Equal(t, tables.ModelConfigScopeVirtualKey, tier.Scope)
	require.NotNil(t, tier.ScopeID)
	assert.Equal(t, "vk-keep", *tier.ScopeID, "the moved budget is not on vk-keep's tier")
	assert.Equal(t, tables.ModelConfigAllModels, tier.ModelName)
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-keep"}, ids, "the dropped key was not pruned")
}

// TestSQLite_DefaultMode_ReplacementKeyWithTheStoredValueStillFails: without source of truth the file
// deletes nothing, so the stored key keeps its value and the new key collides.
func TestSQLite_DefaultMode_ReplacementKeyWithTheStoredValueStillFails(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, "", configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-old", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-same"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	config, log = bootGovernance(t, tempDir, "", configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-new", Name: "team-b", Value: *schemas.NewSecretVar("sk-bf-same"), IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Len(t, log.Fatals(), 1)
	assert.Contains(t, log.Fatals()[0], "failed to create virtual key vk-new")
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-old"}, ids)
}

// TestSQLite_SourceOfTruthConfigJSON_EarlyKeyDeleteRollsBackWithTheSync: a failure later in the sync, after
// the replacement key is written, rolls back the delete of the dropped key along with the replacement's create.
func TestSQLite_SourceOfTruthConfigJSON_EarlyKeyDeleteRollsBackWithTheSync(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{{ID: "vk-old", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-same"), IsActive: schemas.Ptr(true),
			Budgets: []tables.TableBudget{{ID: "vk-old-budget", MaxLimit: 10, ResetDuration: "1M"}}}},
		Budgets: []tables.TableBudget{{ID: "old-budget", MaxLimit: 10, ResetDuration: "1M"}},
	}, nil)
	require.Empty(t, log.Fatals())
	require.NoError(t, config.ConfigStore.DB().Exec("UPDATE governance_budgets SET current_usage = 7 WHERE id = ?", "vk-old-budget").Error)
	config.Close(ctx)

	// A budget delete fails only once vk-new is written in the transaction: the prune's delete of the
	// undeclared budget, not the early delete of vk-old, which runs before any key is written.
	firedAfterReplacement := false
	onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
		require.NoError(t, store.DB().Callback().Delete().Before("gorm:delete").Register("test:fail_late", func(tx *gorm.DB) {
			if tx.Statement.Table != "governance_budgets" {
				return
			}
			var n int64
			row := tx.Statement.ConnPool.QueryRowContext(tx.Statement.Context, "SELECT COUNT(*) FROM governance_virtual_keys WHERE id = ?", "vk-new")
			if row.Scan(&n) == nil && n == 1 {
				firedAfterReplacement = true
				_ = tx.AddError(errors.New("injected late failure"))
			}
		}))
	})
	defer RegisterConfigStoreReadyHook(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{{ID: "vk-new", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-same"), IsActive: schemas.Ptr(true)}},
	}, nil)
	defer config.Close(ctx)
	require.True(t, firedAfterReplacement, "the failure hit before the replacement key was written")
	require.Len(t, log.Fatals(), 1)
	assert.Contains(t, log.Fatals()[0], "injected late failure")
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-old"}, ids, "the early delete or the replacement survived the rollback")
	var budget tables.TableBudget
	require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", "vk-old-budget").Error, "vk-old's budget was not restored")
	assert.EqualValues(t, 7, budget.CurrentUsage)
}

// TestSQLite_SourceOfTruthConfigJSON_KeyMatchedByNameIsNotDeletedEarly: an entry without an id takes the
// stored key of its name, so that key is not a dropped key and keeps its id
// and value.
func TestSQLite_SourceOfTruthConfigJSON_KeyMatchedByNameIsNotDeletedEarly(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-old", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-old"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{Name: "team-a", IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	var stored []tables.TableVirtualKey
	require.NoError(t, config.ConfigStore.DB().Find(&stored).Error)
	require.Len(t, stored, 1)
	assert.Equal(t, "vk-old", stored[0].ID)
	assert.Equal(t, "sk-bf-old", stored[0].Value.GetValue(), "the key's value changed, so its credential stops working")
}

// TestSQLite_SourceOfTruthConfigJSON_NameAdoptedKeyIsNotSentToTheGuard: a key an entry without an id
// keeps by name is not dropped, so the guard is never asked about it, and a guard that would protect it
// does not keep the budget, rate limit and tier the file removes from it.
func TestSQLite_SourceOfTruthConfigJSON_NameAdoptedKeyIsNotSentToTheGuard(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	requestMax, requestDur := int64(5), "1m"
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		RateLimits: []tables.TableRateLimit{{ID: "rl-r", RequestMaxLimit: &requestMax, RequestResetDuration: &requestDur}},
		VirtualKeys: []tables.TableVirtualKey{{ID: "vk-a", Name: "team-a", Value: *schemas.NewSecretVar("sk-bf-a"), IsActive: schemas.Ptr(true),
			RateLimitID: schemas.Ptr("rl-r"), Budgets: []tables.TableBudget{{ID: "vk-a-budget", MaxLimit: 10, ResetDuration: "1M"}}}},
	}, nil)
	require.Empty(t, log.Fatals())
	var tiers int64
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableModelConfig{}).Where("scope_id = ?", "vk-a").Count(&tiers).Error)
	require.NotZero(t, tiers, "the key's limits were not written to a tier")
	config.Close(ctx)

	var asked []string
	RegisterVirtualKeyPruneGuard(func(_ context.Context, _ configstore.ConfigStore, _ *gorm.DB, ids []string) (map[string]bool, error) {
		asked = append(asked, ids...)
		protected := make(map[string]bool, len(ids)+1)
		for _, id := range ids {
			protected[id] = true
		}
		protected["vk-a"] = true
		return protected, nil
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	// The file keeps team-a by name and removes all of its limits.
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{{Name: "team-a", IsActive: schemas.Ptr(true)}},
	}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	assert.NotContains(t, asked, "vk-a", "the guard was asked about a key the file keeps by name")

	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-a"}, ids)
	_, err := config.ConfigStore.GetBudget(ctx, "vk-a-budget")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "the removed budget was kept")
	_, err = config.ConfigStore.GetRateLimit(ctx, "rl-r")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "the removed rate limit was kept")
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableModelConfig{}).Where("scope_id = ?", "vk-a").Count(&tiers).Error)
	assert.Zero(t, tiers, "the removed limits' tier was kept")
}

// TestSQLite_KeyGuardAnswerAsksOnlyNewCandidates: the prune asks the guard again only about keys the
// start of the sync did not, and keeps the earlier answer for the rest.
func TestSQLite_KeyGuardAnswerAsksOnlyNewCandidates(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	store := createTestSQLiteConfigStore(t, t.TempDir())
	var calls [][]string
	RegisterVirtualKeyPruneGuard(func(_ context.Context, _ configstore.ConfigStore, _ *gorm.DB, ids []string) (map[string]bool, error) {
		calls = append(calls, slices.Clone(ids))
		return map[string]bool{"vk-a": true, "vk-c": true}, nil
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	answer := &virtualKeyGuardAnswer{}
	require.NoError(t, store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		answer.resolve(ctx, store, tx, []string{"vk-a", "vk-b"})
		answer.resolve(ctx, store, tx, []string{"vk-a", "vk-b"})
		answer.resolve(ctx, store, tx, []string{"vk-b", "vk-c"})
		return nil
	}))
	assert.Equal(t, [][]string{{"vk-a", "vk-b"}, {"vk-c"}}, calls)
	assert.Equal(t, map[string]bool{"vk-a": true, "vk-c": true}, answer.protected)
}

// TestSQLite_SourceOfTruthConfigJSON_KeyGuardIsAskedOncePerSync: the early delete and the prune share one
// guard answer, so a sync that drops keys queries the guard once, with every dropped key.
func TestSQLite_SourceOfTruthConfigJSON_KeyGuardIsAskedOncePerSync(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-guarded", Name: "guarded", Value: *schemas.NewSecretVar("sk-bf-guarded"), IsActive: schemas.Ptr(true)},
		{ID: "vk-dropped", Name: "dropped", Value: *schemas.NewSecretVar("sk-bf-dropped"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	var calls [][]string
	RegisterVirtualKeyPruneGuard(func(_ context.Context, _ configstore.ConfigStore, _ *gorm.DB, ids []string) (map[string]bool, error) {
		calls = append(calls, slices.Sorted(slices.Values(ids)))
		return map[string]bool{"vk-guarded": true}, nil
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-new", Name: "dropped", Value: *schemas.NewSecretVar("sk-bf-dropped"), IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	assert.Equal(t, [][]string{{"vk-dropped", "vk-guarded"}}, calls)
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Order("id").Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-guarded", "vk-new"}, ids)
}

// TestSQLite_SourceOfTruthConfigJSON_ProtectedCollidingKeyIsKept: the guard's answer reaches the early
// delete, so a protected key whose name the file reuses is not deleted. The replacement then collides with
// it, the sync fails and rolls back, and the protected key is kept.
func TestSQLite_SourceOfTruthConfigJSON_ProtectedCollidingKeyIsKept(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-guarded", Name: "guarded", Value: *schemas.NewSecretVar("sk-bf-guarded"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	RegisterVirtualKeyPruneGuard(func(context.Context, configstore.ConfigStore, *gorm.DB, []string) (map[string]bool, error) {
		return map[string]bool{"vk-guarded": true}, nil
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-new", Name: "guarded", Value: *schemas.NewSecretVar("sk-bf-new"), IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Len(t, log.Fatals(), 1, "the replacement did not collide with the protected key")
	assert.Contains(t, log.Fatals()[0], "failed to create virtual key vk-new")
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-guarded"}, ids, "the protected key was deleted or the replacement written")
}

// TestSQLite_SourceOfTruthConfigJSON_KeyGuardErrorKeepsEveryKey: a failing guard protects every dropped key
// in both the early delete and the prune, and its error is logged once.
func TestSQLite_SourceOfTruthConfigJSON_KeyGuardErrorKeepsEveryKey(t *testing.T) {
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-a", Name: "a", Value: *schemas.NewSecretVar("sk-bf-a"), IsActive: schemas.Ptr(true)},
		{ID: "vk-b", Name: "b", Value: *schemas.NewSecretVar("sk-bf-b"), IsActive: schemas.Ptr(true)},
	}}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	calls := 0
	RegisterVirtualKeyPruneGuard(func(context.Context, configstore.ConfigStore, *gorm.DB, []string) (map[string]bool, error) {
		calls++
		return nil, errors.New("guard unavailable")
	})
	defer RegisterVirtualKeyPruneGuard(nil)
	config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
		{ID: "vk-c", Name: "c", Value: *schemas.NewSecretVar("sk-bf-c"), IsActive: schemas.Ptr(true)},
	}}, nil)
	defer config.Close(ctx)
	require.Empty(t, log.Fatals())
	assert.Equal(t, 1, calls)
	guardErrors := 0
	for _, msg := range log.Errors() {
		if strings.Contains(msg, "failed to resolve protected virtual keys") {
			guardErrors++
		}
	}
	assert.Equal(t, 1, guardErrors, "the guard error was not logged exactly once")
	var ids []string
	require.NoError(t, config.ConfigStore.DB().Model(&tables.TableVirtualKey{}).Order("id").Pluck("id", &ids).Error)
	assert.Equal(t, []string{"vk-a", "vk-b", "vk-c"}, ids)
}

// TestSQLite_SourceOfTruthConfigJSON_PruneKeepsALimitAModelConfigAddedInTheSameSync: the prune's
// keep-set reads the snapshot plus this sync's adds, so a rate limit the file no longer declares but a
// model config it adds now still links is kept, and later boots keep the link.
func TestSQLite_SourceOfTruthConfigJSON_PruneKeepsALimitAModelConfigAddedInTheSameSync(t *testing.T) {
	rateLimit := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, RequestMaxLimit: schemas.Ptr(int64(5)), RequestResetDuration: schemas.Ptr("1m")}
	}
	initTestLogger()
	tempDir := createTempDir(t)
	ctx := context.Background()
	config, log := bootGovernance(t, tempDir, "", configstore.GovernanceConfig{
		RateLimits: []tables.TableRateLimit{rateLimit("rl-1"), rateLimit("rl-2")},
	}, nil)
	require.Empty(t, log.Fatals())
	config.Close(ctx)

	declared := configstore.GovernanceConfig{
		RateLimits: []tables.TableRateLimit{rateLimit("rl-2")},
		ModelConfigs: []tables.TableModelConfig{{ID: "mc-project", Scope: tables.ModelConfigScopeProject, ScopeID: schemas.Ptr("project-1"),
			ModelName: "gpt-4o", RateLimitID: schemas.Ptr("rl-1")}},
	}
	for boot := 2; boot <= 3; boot++ {
		config, log = bootGovernance(t, tempDir, SourceOfTruthConfigJSON, declared, nil)
		require.Empty(t, log.Fatals(), "boot %d failed", boot)
		var rateLimits []string
		require.NoError(t, config.ConfigStore.DB().Model(&tables.TableRateLimit{}).Order("id").Pluck("id", &rateLimits).Error)
		assert.Equal(t, []string{"rl-1", "rl-2"}, rateLimits, "boot %d pruned the rate limit the added model config links", boot)
		var modelConfig tables.TableModelConfig
		require.NoError(t, config.ConfigStore.DB().First(&modelConfig, "id = ?", "mc-project").Error)
		require.NotNil(t, modelConfig.RateLimitID, "boot %d left the model config without its rate limit", boot)
		assert.Equal(t, "rl-1", *modelConfig.RateLimitID)
		requireMemoryMatchesStore(t, config)
		config.Close(ctx)
	}
}

// TestSQLite_GovernanceMemoryAuthConfigFollowsTheStore: once the store holds governance, the in-memory auth
// config is the stored one; the file's is used only on the first import. An incomplete file auth config,
// which loadAuthConfig does not save, must not reach memory.
func TestSQLite_GovernanceMemoryAuthConfigFollowsTheStore(t *testing.T) {
	tempDir := createTempDir(t)
	declare := func(auth *configstore.AuthConfig) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{AuthConfig: auth, Budgets: []tables.TableBudget{{ID: "b", MaxLimit: 50, ResetDuration: "1M"}}}
	}
	config, log := bootGovernance(t, tempDir, "", declare(nil), nil)
	require.Empty(t, log.Fatals())
	config.Close(context.Background())

	config, log = bootGovernance(t, tempDir, "", declare(&configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin")}), nil)
	defer config.Close(context.Background())
	require.Empty(t, log.Fatals())
	require.NotNil(t, config.governance)
	assert.Nil(t, config.governance.AuthConfig, "an auth config the store does not hold reached memory")
}

// bootCalendarGovernance boots once from the given governance section and returns the loaded config.
func bootCalendarGovernance(t *testing.T, dir, sourceOfTruth string, gov configstore.GovernanceConfig) *syncedConfig {
	t.Helper()
	config, log := bootGovernance(t, dir, sourceOfTruth, gov, nil)
	require.Empty(t, log.Fatals(), "the governance sync failed")
	return config
}

// calendarMonthStart is the UTC start of the month t falls in, the boundary a monthly aligned window adopts.
func calendarMonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// calendarWeekStart is the UTC Monday t falls in, the boundary a weekly aligned window adopts.
func calendarWeekStart(t time.Time) time.Time {
	return tables.GetCalendarPeriodStart("1w", t, tables.QuarterStartNotApplicable)
}

// openedBefore is a rolling week opened just before boundary and still open now, so switching alignment
// on re-anchors it rather than leaving an overdue window to the reset sweep. The boot reads the wall
// clock, so these fixtures are weekly: the gap back to Monday is always shorter than the rolling week,
// where a 30-day month cannot reach back to the 1st on the 31st.
func openedBefore(t *testing.T, boundary time.Time) time.Time {
	t.Helper()
	opened := boundary.Add(-time.Second)
	skipIfWindowMoved(t, boundary, opened)
	return opened
}

// skipIfWindowMoved skips when the run reached the next Monday or the fixture's rolling week ran out,
// which can only happen in the last second before the boundary.
func skipIfWindowMoved(t *testing.T, boundary, opened time.Time) {
	t.Helper()
	if now := time.Now(); !calendarWeekStart(now).Equal(boundary) || now.Sub(opened) >= 7*24*time.Hour {
		t.Skip("the run reached the next week boundary")
	}
}

// TestSQLite_CalendarAlignedSwitchedOnKeepsSpend: config.json switching calendar_aligned on moves each
// open window onto the calendar boundary, as the API does, so the next reset sweep keeps its spend.
func TestSQLite_CalendarAlignedSwitchedOnKeepsSpend(t *testing.T) {
	week := "1w"
	tokenMax := int64(1000)
	weekly := func(id string) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 100, ResetDuration: week}
	}
	rateLimit := tables.TableRateLimit{ID: "rl", TokenMaxLimit: &tokenMax, TokenResetDuration: &week}
	type calendarCase struct {
		name    string
		declare func(aligned bool, suffix string) configstore.GovernanceConfig
		budgets []string
	}
	cases := []calendarCase{
		{"virtual key", func(aligned bool, suffix string) configstore.GovernanceConfig {
			return configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit},
				VirtualKeys: []tables.TableVirtualKey{{ID: "k", Name: "k", Description: suffix, Value: *schemas.NewSecretVar("sk-bf-k"), IsActive: schemas.Ptr(true),
					CalendarAligned: aligned, RateLimitID: schemas.Ptr("rl"), Budgets: []tables.TableBudget{weekly("b-key")},
					ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{Provider: "openai", Weight: ptrFloat64(1), AllowedModels: []string{"*"}, Budgets: []tables.TableBudget{weekly("b-pc")}}}}}}
		}, []string{"b-key", "b-pc"}},
		{"model config", func(aligned bool, suffix string) configstore.GovernanceConfig {
			model := "gpt-4o"
			if suffix != "" {
				model = "gpt-4o-mini"
			}
			return configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit}, Budgets: []tables.TableBudget{weekly("b")},
				ModelConfigs: []tables.TableModelConfig{{ID: "mc", ModelName: model, CalendarAligned: aligned, RateLimitID: schemas.Ptr("rl"), BudgetIDs: []string{"b"}}}}
		}, []string{"b"}},
	}
	for _, entityType := range recordKinds {
		cases = append(cases, calendarCase{entityType, func(aligned bool, suffix string) configstore.GovernanceConfig {
			return governanceWithRecord(configstore.EntityConfig{Type: entityType, ID: "r", Name: "r" + suffix, CalendarAligned: aligned,
				RateLimitID: schemas.Ptr("rl"), Budgets: []tables.TableBudget{weekly("b")}}, nil, []tables.TableRateLimit{rateLimit})
		}, []string{"b"}})
	}
	for _, tc := range cases {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			for _, alignedBefore := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/source_of_truth=%s/aligned_before=%t", tc.name, mode, alignedBefore), func(t *testing.T) {
					readEveryEntityType(t)
					dir := createTempDir(t)
					ctx := context.Background()
					boundary := calendarWeekStart(time.Now())
					opened := openedBefore(t, boundary)
					config := bootCalendarGovernance(t, dir, mode, tc.declare(alignedBefore, ""))
					db := config.ConfigStore.DB()
					for _, id := range tc.budgets {
						require.NoError(t, db.Exec("UPDATE governance_budgets SET current_usage = 7, last_reset = ?, created_at = ? WHERE id = ?", opened, opened, id).Error)
					}
					require.NoError(t, db.Exec("UPDATE governance_rate_limits SET token_current_usage = 7, token_last_reset = ?, created_at = ? WHERE id = 'rl'", opened, opened).Error)
					config.Close(ctx)

					// Another field changes too, so default mode rewrites the owner from the file.
					config = bootCalendarGovernance(t, dir, mode, tc.declare(true, "-edited"))
					defer config.Close(ctx)
					skipIfWindowMoved(t, boundary, opened)
					want := boundary
					if alignedBefore {
						// Already aligned: nothing switched on, so the windows are left as they were.
						want = opened
					}
					for _, id := range tc.budgets {
						var budget tables.TableBudget
						require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", id).Error)
						assert.EqualValues(t, 7, budget.CurrentUsage, "%s lost its usage", id)
						assert.True(t, budget.LastReset.Equal(want), "%s: last_reset %s, want %s", id, budget.LastReset, want)
					}
					var rl tables.TableRateLimit
					require.NoError(t, config.ConfigStore.DB().First(&rl, "id = ?", "rl").Error)
					assert.EqualValues(t, 7, rl.TokenCurrentUsage)
					assert.True(t, rl.TokenLastReset.Equal(want), "rate limit: token_last_reset %s, want %s", rl.TokenLastReset, want)
					if alignedBefore {
						return
					}
					// The governance store reads the live store boot filled; its sweep must find nothing due.
					store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), config.ConfigStore, config.LiveStore, nil)
					require.NoError(t, err)
					defer store.Close()
					resets := store.ResetExpiredBudgetsInMemory(ctx, false, tc.budgets...)
					skipIfWindowMoved(t, boundary, opened)
					assert.Empty(t, resets, "the reset sweep cleared the budgets")
				})
			}
		}
	}
}

// TestSQLite_CalendarAlignedLimitsMovedOntoAlignedOwnersKeepSpend: a budget or rate limit the sync moves
// onto an aligned owner becomes calendar-aligned without that owner's flag switching, so it is re-anchored
// too: an old-style key limit moved onto the key's new limits model config, a stored rate limit declared
// onto a key switched on, and a budget listed by an already-aligned model config.
func TestSQLite_CalendarAlignedLimitsMovedOntoAlignedOwnersKeepSpend(t *testing.T) {
	week := "1w"
	tokenMax := int64(1000)
	rateLimit := func(id string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenMaxLimit: &tokenMax, TokenResetDuration: &week}
	}
	weekly := func(id string) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 100, ResetDuration: week}
	}
	key := func(aligned bool, rateLimitID *string, budgets []tables.TableBudget, pcs []tables.TableVirtualKeyProviderConfig) tables.TableVirtualKey {
		return tables.TableVirtualKey{ID: "k", Name: "k", Value: *schemas.NewSecretVar("sk-bf-k"), IsActive: schemas.Ptr(true),
			CalendarAligned: aligned, RateLimitID: rateLimitID, Budgets: budgets, ProviderConfigs: pcs}
	}
	openai := func(rateLimitID *string, budgets []tables.TableBudget) []tables.TableVirtualKeyProviderConfig {
		return []tables.TableVirtualKeyProviderConfig{{Provider: "openai", Weight: ptrFloat64(1), AllowedModels: []string{"*"}, RateLimitID: rateLimitID, Budgets: budgets}}
	}
	cases := []struct {
		name       string
		before     configstore.GovernanceConfig
		seed       func(t *testing.T, db *gorm.DB)
		after      configstore.GovernanceConfig
		budgets    []string
		rateLimits []string
	}{
		{
			// Rows from before key limits lived on model configs: the budget names the key directly.
			name:   "old-style key budget and rate limit",
			before: configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(false, nil, nil, nil)}},
			seed: func(t *testing.T, db *gorm.DB) {
				require.NoError(t, db.Exec("DELETE FROM governance_model_configs WHERE scope_id = 'k'").Error)
				require.NoError(t, db.Exec("INSERT INTO governance_budgets (id, max_limit, reset_duration, current_usage, last_reset, created_at, updated_at, virtual_key_id) VALUES ('b', 100, '1w', 0, ?, ?, ?, 'k')", time.Now(), time.Now(), time.Now()).Error)
				require.NoError(t, db.Exec("UPDATE governance_virtual_keys SET rate_limit_id = 'rl' WHERE id = 'k'").Error)
			},
			after:      configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(true, schemas.Ptr("rl"), []tables.TableBudget{weekly("b")}, nil)}},
			budgets:    []string{"b"},
			rateLimits: []string{"rl"},
		},
		{
			name:   "old-style provider config budget and rate limit",
			before: configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(false, nil, nil, openai(nil, nil))}},
			seed: func(t *testing.T, db *gorm.DB) {
				require.NoError(t, db.Exec("DELETE FROM governance_model_configs WHERE scope_id = 'k'").Error)
				var pcID uint
				require.NoError(t, db.Raw("SELECT id FROM governance_virtual_key_provider_configs WHERE virtual_key_id = 'k' AND provider = 'openai'").Scan(&pcID).Error)
				require.NoError(t, db.Exec("INSERT INTO governance_budgets (id, max_limit, reset_duration, current_usage, last_reset, created_at, updated_at, provider_config_id) VALUES ('b', 100, '1w', 0, ?, ?, ?, ?)", time.Now(), time.Now(), time.Now(), pcID).Error)
				require.NoError(t, db.Exec("UPDATE governance_virtual_key_provider_configs SET rate_limit_id = 'rl' WHERE id = ?", pcID).Error)
			},
			after:      configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(true, nil, nil, openai(schemas.Ptr("rl"), []tables.TableBudget{weekly("b")}))}},
			budgets:    []string{"b"},
			rateLimits: []string{"rl"},
		},
		{
			name:       "stored rate limit declared onto a key switched on",
			before:     configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(false, nil, nil, nil)}},
			after:      configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{rateLimit("rl")}, VirtualKeys: []tables.TableVirtualKey{key(true, schemas.Ptr("rl"), nil, nil)}},
			rateLimits: []string{"rl"},
		},
		{
			name: "budget listed by an already-aligned model config",
			before: configstore.GovernanceConfig{Budgets: []tables.TableBudget{weekly("b")},
				ModelConfigs: []tables.TableModelConfig{{ID: "mc", ModelName: "gpt-4o", CalendarAligned: true}}},
			after: configstore.GovernanceConfig{Budgets: []tables.TableBudget{weekly("b")},
				ModelConfigs: []tables.TableModelConfig{{ID: "mc", ModelName: "gpt-4o", CalendarAligned: true, BudgetIDs: []string{"b"}}}},
			budgets: []string{"b"},
		},
	}
	for _, tc := range cases {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+mode, func(t *testing.T) {
				initTestLogger()
				dir := createTempDir(t)
				ctx := context.Background()
				boundary := calendarWeekStart(time.Now())
				opened := openedBefore(t, boundary)
				config := bootCalendarGovernance(t, dir, mode, tc.before)
				db := config.ConfigStore.DB()
				if tc.seed != nil {
					tc.seed(t, db)
				}
				for _, id := range tc.budgets {
					require.NoError(t, db.Exec("UPDATE governance_budgets SET current_usage = 7, last_reset = ?, created_at = ? WHERE id = ?", opened, opened, id).Error)
				}
				for _, id := range tc.rateLimits {
					require.NoError(t, db.Exec("UPDATE governance_rate_limits SET token_current_usage = 7, token_last_reset = ?, created_at = ? WHERE id = ?", opened, opened, id).Error)
				}
				config.Close(ctx)

				config = bootCalendarGovernance(t, dir, mode, tc.after)
				defer config.Close(ctx)
				skipIfWindowMoved(t, boundary, opened)
				for _, id := range tc.budgets {
					var budget tables.TableBudget
					require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", id).Error)
					assert.EqualValues(t, 7, budget.CurrentUsage, "%s lost its usage", id)
					assert.True(t, budget.LastReset.Equal(boundary), "%s: last_reset %s, want %s", id, budget.LastReset, boundary)
				}
				for _, id := range tc.rateLimits {
					var rl tables.TableRateLimit
					require.NoError(t, config.ConfigStore.DB().First(&rl, "id = ?", id).Error)
					assert.EqualValues(t, 7, rl.TokenCurrentUsage, "%s lost its usage", id)
					assert.True(t, rl.TokenLastReset.Equal(boundary), "%s: token_last_reset %s, want %s", id, rl.TokenLastReset, boundary)
				}
			})
		}
	}
}

// TestSQLite_CalendarAlignedLimitPassLeavesOthersAlone: the per-limit check re-anchors only what became
// aligned: the limits of a team that stays rolling and a budget created in this sync keep their windows, and
// a limit the prune deletes is skipped.
func TestSQLite_CalendarAlignedLimitPassLeavesOthersAlone(t *testing.T) {
	week := "1w"
	tokenMax := int64(1000)
	weekly := func(id string) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 100, ResetDuration: week}
	}
	declare := func(alignedOn bool, extra bool) configstore.GovernanceConfig {
		suffix := ""
		if alignedOn {
			suffix = "-edited"
		}
		gov := configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{{ID: "rl-on", TokenMaxLimit: &tokenMax, TokenResetDuration: &week},
				{ID: "rl-rolling", TokenMaxLimit: &tokenMax, TokenResetDuration: &week}},
			Entities: []configstore.EntityConfig{
				{Type: schemas.EntityTypeTeam, ID: "t-on", Name: "t-on" + suffix, CalendarAligned: alignedOn, RateLimitID: schemas.Ptr("rl-on"), Budgets: []tables.TableBudget{weekly("b-on")}},
				{Type: schemas.EntityTypeTeam, ID: "t-rolling", Name: "t-rolling" + suffix, RateLimitID: schemas.Ptr("rl-rolling"), Budgets: []tables.TableBudget{weekly("b-rolling")}},
			},
		}
		if !alignedOn {
			gov.Entities[0].Budgets = append(gov.Entities[0].Budgets, weekly("b-dropped"))
		}
		if extra {
			// On the rolling team, so its window is the creation time, not a calendar start.
			gov.Entities[1].Budgets = append(gov.Entities[1].Budgets, weekly("b-new"))
		}
		return gov
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			dir := createTempDir(t)
			ctx := context.Background()
			boundary := calendarWeekStart(time.Now())
			opened := openedBefore(t, boundary)
			config := bootCalendarGovernance(t, dir, mode, declare(false, false))
			db := config.ConfigStore.DB()
			require.NoError(t, db.Exec("UPDATE governance_budgets SET current_usage = 7, last_reset = ?, created_at = ?", opened, opened).Error)
			require.NoError(t, db.Exec("UPDATE governance_rate_limits SET token_current_usage = 7, token_last_reset = ?, created_at = ?", opened, opened).Error)
			config.Close(ctx)

			startedAt := time.Now()
			config = bootCalendarGovernance(t, dir, mode, declare(true, true))
			defer config.Close(ctx)
			skipIfWindowMoved(t, boundary, opened)
			read := func(id string) tables.TableBudget {
				var b tables.TableBudget
				require.NoError(t, config.ConfigStore.DB().First(&b, "id = ?", id).Error)
				return b
			}
			assert.True(t, read("b-on").LastReset.Equal(boundary), "the switched-on team's budget was not re-anchored")
			assert.True(t, read("b-rolling").LastReset.Equal(opened), "a budget that stays rolling was moved")
			created := read("b-new")
			assert.True(t, created.CreatedAt.After(startedAt.Add(-time.Minute)), "b-new was not created in this sync")
			assert.False(t, created.LastReset.Equal(boundary), "a budget created this sync was re-anchored")
			for id, want := range map[string]time.Time{"rl-on": boundary, "rl-rolling": opened} {
				var rl tables.TableRateLimit
				require.NoError(t, config.ConfigStore.DB().First(&rl, "id = ?", id).Error)
				assert.EqualValues(t, 7, rl.TokenCurrentUsage, "%s lost its usage", id)
				assert.True(t, rl.TokenLastReset.Equal(want), "%s: token_last_reset %s, want %s", id, rl.TokenLastReset, want)
			}
			if mode == SourceOfTruthConfigJSON {
				var count int64
				require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Where("id = ?", "b-dropped").Count(&count).Error)
				assert.Zero(t, count, "the prune kept the dropped budget")
			}
		})
	}
}

// readsRecordAlignment reports whether a statement reads which limits belong to calendar-aligned records.
func readsRecordAlignment(tx *gorm.DB) bool {
	_, inTx := tx.Statement.ConnPool.(gorm.TxCommitter)
	return inTx && strings.Contains(tx.Statement.SQL.String(), "governance_entities.calendar_aligned")
}

// TestSQLite_CalendarAlignedSwitchedOnAfterAnAPIWriteBeforeTheLockIsReAnchored: the sync decides what
// switched on from the rows it locks, not from its snapshot, so an API write turning the team off between
// the snapshot read and the locked alignment read still ends with the file's switch re-anchored. A write
// after the locked read cannot happen on Postgres: the row stays locked until commit.
func TestSQLite_CalendarAlignedSwitchedOnAfterAnAPIWriteBeforeTheLockIsReAnchored(t *testing.T) {
	dir := createTempDir(t)
	ctx := context.Background()
	team := func() configstore.GovernanceConfig {
		return configstore.GovernanceConfig{Entities: []configstore.EntityConfig{{Type: schemas.EntityTypeTeam, ID: "t", Name: "t", CalendarAligned: true,
			Budgets: []tables.TableBudget{{ID: "b", MaxLimit: 100, ResetDuration: "1w"}}}}}
	}
	config := bootCalendarGovernance(t, dir, SourceOfTruthConfigJSON, team())
	config.Close(ctx)

	boundary := calendarWeekStart(time.Now())
	opened := openedBefore(t, boundary)
	injected, alignmentReadAfterInjection := false, false
	onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
		require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:api_turns_alignment_off", func(tx *gorm.DB) {
			if readsRecordAlignment(tx) {
				alignmentReadAfterInjection = alignmentReadAfterInjection || injected
				return
			}
			if injected || !snapshotReadOfRecords(tx) {
				return
			}
			// Right after the sync's snapshot read, an API write turns the team rolling.
			injected = true
			_, err := tx.Statement.ConnPool.ExecContext(tx.Statement.Context, "UPDATE governance_entities SET calendar_aligned = ? WHERE entity_type = 'team' AND id = 't'", false)
			require.NoError(t, err)
			_, err = tx.Statement.ConnPool.ExecContext(tx.Statement.Context, "UPDATE governance_budgets SET current_usage = 7, last_reset = ?, created_at = ? WHERE id = ?", opened, opened, "b")
			require.NoError(t, err)
		}))
	})
	defer RegisterConfigStoreReadyHook(nil)
	config = bootCalendarGovernance(t, dir, SourceOfTruthConfigJSON, team())
	defer config.Close(ctx)
	require.True(t, injected, "the snapshot read was not seen")
	require.True(t, alignmentReadAfterInjection, "the locked alignment read did not run after the API write")
	skipIfWindowMoved(t, boundary, opened)
	var budget tables.TableBudget
	require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", "b").Error)
	assert.EqualValues(t, 7, budget.CurrentUsage)
	assert.True(t, budget.LastReset.Equal(boundary), "last_reset %s, want %s", budget.LastReset, boundary)
}

// TestSQLite_CalendarAlignedSwitchedOnLeavesAnOverdueWindowToTheSweep: a rolling window that already ran
// out before the calendar boundary (every node down when it closed) is not carried into the new period
// when the same boot switches alignment on. The reset sweep clears it onto the boundary instead.
func TestSQLite_CalendarAlignedSwitchedOnLeavesAnOverdueWindowToTheSweep(t *testing.T) {
	month := "1M"
	tokenMax := int64(1000)
	declare := func(aligned bool, suffix string) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{{ID: "rl", TokenMaxLimit: &tokenMax, TokenResetDuration: &month}},
			Entities: []configstore.EntityConfig{{Type: schemas.EntityTypeTeam, ID: "t", Name: "t" + suffix, CalendarAligned: aligned, RateLimitID: schemas.Ptr("rl"),
				Budgets: []tables.TableBudget{{ID: "b", MaxLimit: 100, ResetDuration: month}}}},
		}
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			dir := createTempDir(t)
			ctx := context.Background()
			boundary := calendarMonthStart(time.Now())
			// Its rolling month closed ten days before the boundary.
			overdue := boundary.Add(-40 * 24 * time.Hour)
			config := bootCalendarGovernance(t, dir, mode, declare(false, ""))
			db := config.ConfigStore.DB()
			require.NoError(t, db.Exec("UPDATE governance_budgets SET current_usage = 7, last_reset = ?, created_at = ? WHERE id = 'b'", overdue, overdue).Error)
			require.NoError(t, db.Exec("UPDATE governance_rate_limits SET token_current_usage = 7, token_last_reset = ?, created_at = ? WHERE id = 'rl'", overdue, overdue).Error)
			config.Close(ctx)

			// Another field changes too, so default mode rewrites the team from the file.
			config = bootCalendarGovernance(t, dir, mode, declare(true, "-edited"))
			defer config.Close(ctx)
			var budget tables.TableBudget
			require.NoError(t, config.ConfigStore.DB().First(&budget, "id = ?", "b").Error)
			assert.True(t, budget.LastReset.Equal(overdue), "an overdue budget was re-anchored: last_reset %s", budget.LastReset)
			var rl tables.TableRateLimit
			require.NoError(t, config.ConfigStore.DB().First(&rl, "id = ?", "rl").Error)
			assert.True(t, rl.TokenLastReset.Equal(overdue), "an overdue rate limit was re-anchored: token_last_reset %s", rl.TokenLastReset)

			store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), config.ConfigStore, config.LiveStore, nil)
			require.NoError(t, err)
			defer store.Close()
			resets := store.ResetExpiredBudgetsInMemory(ctx, false, "b")
			if !calendarMonthStart(time.Now()).Equal(boundary) {
				t.Skip("the run crossed a month boundary")
			}
			require.Len(t, resets, 1, "the reset sweep left last period's spend in place")
			assert.Zero(t, resets[0].CurrentUsage)
			assert.True(t, resets[0].LastReset.Equal(boundary), "reset onto %s, want %s", resets[0].LastReset, boundary)
		})
	}
}

// TestSQLite_CalendarAlignmentReadOnlyWhenGovernanceChanges: a boot whose governance matches the store
// writes nothing, so nothing can switch on and the calendar pass runs no query. A changed boot does.
func TestSQLite_CalendarAlignmentReadOnlyWhenGovernanceChanges(t *testing.T) {
	dir := createTempDir(t)
	ctx := context.Background()
	month := "1M"
	tokenMax := int64(1000)
	declare := func(name string) configstore.GovernanceConfig {
		return configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{{ID: "rl", TokenMaxLimit: &tokenMax, TokenResetDuration: &month}},
			Entities: []configstore.EntityConfig{{Type: schemas.EntityTypeTeam, ID: "t", Name: name, CalendarAligned: true, RateLimitID: schemas.Ptr("rl"),
				Budgets: []tables.TableBudget{{ID: "b", MaxLimit: 100, ResetDuration: month}}}},
		}
	}
	config := bootCalendarGovernance(t, dir, "", declare("t"))
	config.Close(ctx)

	queries := 0
	onConfigStoreReady(func(ctx context.Context, store configstore.ConfigStore) {
		require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:count_calendar_reads", func(tx *gorm.DB) {
			if readsRecordAlignment(tx) {
				queries++
			}
		}))
	})
	defer RegisterConfigStoreReadyHook(nil)

	config = bootCalendarGovernance(t, dir, "", declare("t"))
	config.Close(ctx)
	assert.Zero(t, queries, "an unchanged boot read calendar alignment")

	config = bootCalendarGovernance(t, dir, "", declare("t-edited"))
	config.Close(ctx)
	assert.NotZero(t, queries, "a changed boot did not read calendar alignment, so the count proves nothing")
}

// TestGovernanceSyncLockSet: in default mode the sync locks only the limits it writes and those its
// changed owners held, so running nodes' usage dumps don't wait on untouched rows. Under source of
// truth it locks everything, since it rewrites and prunes everything.
func TestGovernanceSyncLockSet(t *testing.T) {
	str := func(s string) *string { return &s }
	pc := uint(7)
	budgetOf := func(id, ownerType, ownerID string) tables.TableBudget {
		return tables.TableBudget{ID: id, OwnerType: &ownerType, OwnerID: &ownerID}
	}
	rateLimitOf := func(id, ownerType, ownerID string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, OwnerType: &ownerType, OwnerID: &ownerID}
	}
	team := func(id string, rateLimitID *string) configstore.EntityConfig {
		return configstore.EntityConfig{Type: schemas.EntityTypeTeam, ID: id, RateLimitID: rateLimitID}
	}
	// A fresh snapshot per case, since the diff below overwrites entries in place.
	storedFixture := func() *configstore.GovernanceConfig {
		rateLimits := []tables.TableRateLimit{
			rateLimitOf("rl-team", schemas.EntityTypeTeam, "t"), rateLimitOf("rl-other", schemas.EntityTypeTeam, "t-other"),
			rateLimitOf("rl-cust", schemas.EntityTypeCustomer, "c"), rateLimitOf("rl-squad", squadType, "t"),
		}
		for _, id := range []string{"rl-key", "rl-pc", "rl-tier", "rl-free", "rl-new", "rl-prov", "rl-k2"} {
			rateLimits = append(rateLimits, tables.TableRateLimit{ID: id})
		}
		return &configstore.GovernanceConfig{
			Budgets: []tables.TableBudget{
				budgetOf("b-team", schemas.EntityTypeTeam, "t"), budgetOf("b-other-team", schemas.EntityTypeTeam, "t-other"),
				budgetOf("b-cust", schemas.EntityTypeCustomer, "c"), budgetOf("b-squad", squadType, "t"),
				{ID: "b-pc", ProviderConfigID: &pc}, {ID: "b-tier", ModelConfigID: str("tier")}, {ID: "b-standalone"},
				{ID: "b-prov"}, {ID: "b-k2-tier", ModelConfigID: str("tier-k2")},
			},
			RateLimits: rateLimits,
			// The squad shares the team's id, so owners are told apart by type and id together.
			Entities: []configstore.EntityConfig{team("t", str("rl-team")), team("t-other", str("rl-other")),
				{Type: schemas.EntityTypeCustomer, ID: "c", RateLimitID: str("rl-cust")}, {Type: squadType, ID: "t", RateLimitID: str("rl-squad")}},
			VirtualKeys: []tables.TableVirtualKey{
				{ID: "k", RateLimitID: str("rl-key"), ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{ID: pc, VirtualKeyID: "k", Provider: "openai", RateLimitID: str("rl-pc")}}},
				{ID: "k2", RateLimitID: str("rl-k2")},
			},
			ModelConfigs: []tables.TableModelConfig{
				{ID: "tier", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: str("k"), RateLimitID: str("rl-tier")},
				{ID: "tier-k2", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: str("k2")},
			},
			Providers: []tables.TableProvider{{Name: "openai", BudgetID: str("b-prov"), RateLimitID: str("rl-prov")}},
		}
	}
	file := &configstore.GovernanceConfig{Budgets: []tables.TableBudget{{ID: "b-file-only"}}}

	// diff mirrors syncGovernanceConfig: a changed owner's snapshot entry becomes the file's row, and its
	// stored row goes to before.
	diff := func(changed *configstore.GovernanceConfig) (stored, before *configstore.GovernanceConfig) {
		stored, before = storedFixture(), &configstore.GovernanceConfig{}
		for _, row := range changed.Entities {
			if j := slices.IndexFunc(stored.Entities, func(s configstore.EntityConfig) bool { return s.Key() == row.Key() }); j >= 0 {
				before.Entities = append(before.Entities, stored.Entities[j])
				stored.Entities[j] = row
			}
		}
		for _, row := range changed.VirtualKeys {
			if j := slices.IndexFunc(stored.VirtualKeys, func(s tables.TableVirtualKey) bool { return s.ID == row.ID }); j >= 0 {
				before.VirtualKeys = append(before.VirtualKeys, stored.VirtualKeys[j])
				stored.VirtualKeys[j] = row
			}
		}
		for _, row := range changed.ModelConfigs {
			if j := slices.IndexFunc(stored.ModelConfigs, func(s tables.TableModelConfig) bool { return s.ID == row.ID }); j >= 0 {
				before.ModelConfigs = append(before.ModelConfigs, stored.ModelConfigs[j])
				stored.ModelConfigs[j] = row
			}
		}
		for _, row := range changed.Providers {
			if j := slices.IndexFunc(stored.Providers, func(s tables.TableProvider) bool { return s.Name == row.Name }); j >= 0 {
				before.Providers = append(before.Providers, stored.Providers[j])
				stored.Providers[j] = row
			}
		}
		for _, row := range changed.Budgets {
			if j := slices.IndexFunc(stored.Budgets, func(s tables.TableBudget) bool { return s.ID == row.ID }); j >= 0 {
				stored.Budgets[j] = row
			}
		}
		return stored, before
	}
	lockedIDs := func(sot bool, changed *configstore.GovernanceConfig, preserved []string) ([]string, []string) {
		stored, before := diff(changed)
		return governanceSyncLockSet(sot, stored, file, changed, before, preserved)
	}

	cases := []struct {
		name                string
		changed             *configstore.GovernanceConfig
		preserved           []string
		budgets, rateLimits []string
	}{
		{name: "nothing changed", changed: &configstore.GovernanceConfig{}},
		{name: "one rate limit", changed: &configstore.GovernanceConfig{RateLimits: []tables.TableRateLimit{{ID: "rl-free"}}},
			rateLimits: []string{"rl-free"}},
		{name: "standalone budget", changed: &configstore.GovernanceConfig{Budgets: []tables.TableBudget{{ID: "b-standalone", MaxLimit: 5}}},
			budgets: []string{"b-standalone"}},
		// The rate limit it held before the diff and the one it names now.
		{name: "team relinked", changed: &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{team("t", str("rl-new"))}},
			budgets: []string{"b-team"}, rateLimits: []string{"rl-new", "rl-team"}},
		{name: "customer", changed: &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{{Type: schemas.EntityTypeCustomer, ID: "c"}}},
			budgets: []string{"b-cust"}, rateLimits: []string{"rl-cust"}},
		{name: "custom type record", changed: &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{{Type: squadType, ID: "t",
			RateLimit: &tables.TableRateLimit{ID: "rl-inline"}, Budgets: []tables.TableBudget{{ID: "b-inline"}}}}},
			budgets: []string{"b-inline", "b-squad"}, rateLimits: []string{"rl-inline", "rl-squad"}},
		// The file's row names no provider config id; the stored one does, with its budget and rate limit.
		{name: "virtual key with provider config and tier", changed: &configstore.GovernanceConfig{VirtualKeys: []tables.TableVirtualKey{
			{ID: "k", ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{Provider: "openai"}}}}},
			budgets: []string{"b-pc", "b-tier"}, rateLimits: []string{"rl-key", "rl-pc", "rl-tier"}},
		// The budget write rewrites the key's tier, so the unchanged key's limits come along.
		{name: "changed budget naming an unchanged key", changed: &configstore.GovernanceConfig{Budgets: []tables.TableBudget{{ID: "b-new", VirtualKeyID: str("k")}}},
			budgets: []string{"b-new", "b-pc", "b-tier"}, rateLimits: []string{"rl-key", "rl-pc", "rl-tier"}},
		{name: "changed budget naming an unchanged key's provider config", changed: &configstore.GovernanceConfig{Budgets: []tables.TableBudget{{ID: "b-new", ProviderConfigID: &pc}}},
			budgets: []string{"b-new", "b-pc", "b-tier"}, rateLimits: []string{"rl-key", "rl-pc", "rl-tier"}},
		{name: "provider", changed: &configstore.GovernanceConfig{Providers: []tables.TableProvider{{Name: "openai", BudgetID: str("b-standalone")}}},
			budgets: []string{"b-prov", "b-standalone"}, rateLimits: []string{"rl-prov"}},
		// A governed record keeps the rate limit it holds in the store, whatever the file says.
		{name: "access-profile-governed owner keeps its rate limit", changed: &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{team("t-other", nil)}},
			preserved: []string{"rl-preserved"}, budgets: []string{"b-other-team"}, rateLimits: []string{"rl-other", "rl-preserved"}},
		// A link is locked as written and trimmed: validators trim it, but a writer may use it raw.
		{name: "padded link ids lock both forms", changed: &configstore.GovernanceConfig{ModelConfigs: []tables.TableModelConfig{{ID: "mc-new",
			BudgetIDs: []string{" b-standalone "}, RateLimitID: str(" rl-free ")}}},
			budgets: []string{" b-standalone ", "b-standalone"}, rateLimits: []string{" rl-free ", "rl-free"}},
		// A row declared padded is stored padded, so its lock must name it as written.
		{name: "padded row ids are not trimmed", changed: &configstore.GovernanceConfig{Budgets: []tables.TableBudget{{ID: " b-padded "}},
			RateLimits: []tables.TableRateLimit{{ID: " rl-padded "}}},
			budgets: []string{" b-padded "}, rateLimits: []string{" rl-padded "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			budgets, rateLimits := lockedIDs(false, tc.changed, tc.preserved)
			assert.ElementsMatch(t, tc.budgets, budgets)
			assert.ElementsMatch(t, tc.rateLimits, rateLimits)
		})
	}
	t.Run("source of truth locks everything", func(t *testing.T) {
		budgets, rateLimits := lockedIDs(true, &configstore.GovernanceConfig{}, nil)
		assert.ElementsMatch(t, []string{"b-team", "b-other-team", "b-cust", "b-squad", "b-pc", "b-tier", "b-standalone", "b-prov", "b-k2-tier", "b-file-only"}, budgets)
		assert.ElementsMatch(t, []string{"rl-team", "rl-other", "rl-cust", "rl-squad", "rl-key", "rl-pc", "rl-tier", "rl-free", "rl-new", "rl-prov", "rl-k2"}, rateLimits)
	})
}
