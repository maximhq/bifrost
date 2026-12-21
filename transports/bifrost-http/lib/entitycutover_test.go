package lib

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedRetiredOrganization puts two customers and three teams with a budget each into dir's database in the
// retired shape, as an upgraded server finds them.
func seedRetiredOrganization(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, &testLogger{})
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close(ctx)) }()
	db := store.DB()
	// The template database has booted once, so the cutover is recorded there.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = 'entity_cutover_v1'").Error)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, row := range []any{
		&tables.LegacyCustomer{ID: "acme", Name: "Acme", CreatedAt: at, UpdatedAt: at},
		&tables.LegacyCustomer{ID: "globex", Name: "Globex", CreatedAt: at, UpdatedAt: at},
		&tables.LegacyTeam{ID: "payments", Name: "Payments", CustomerID: new("acme"), CreatedAt: at, UpdatedAt: at},
		&tables.LegacyTeam{ID: "retired", Name: "Retired", CustomerID: new("acme"), CreatedAt: at, UpdatedAt: at},
		&tables.LegacyTeam{ID: "search", Name: "Search", CreatedAt: at, UpdatedAt: at},
	} {
		require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(row).Error)
	}
	for budget, holder := range map[string]struct{ team, window string }{"b-moved": {"payments", "1d"}, "b-retired": {"retired", "1M"}, "b-search": {"search", "1M"}} {
		require.NoError(t, db.Create(&tables.TableBudget{ID: budget, MaxLimit: 50, ResetDuration: holder.window, LastReset: time.Now(), CurrentUsage: 7}).Error)
		require.NoError(t, db.Exec("UPDATE governance_budgets SET team_id = ? WHERE id = ?", holder.team, budget).Error)
	}
}

// TestSQLite_UpgradeWithAChangedConfigJSON upgrades a database with a config.json changed in the same
// deploy: a budget moves to another team, its team moves to another customer and a third team is gone. The
// file wins over what was copied, only source_of_truth config.json removes the undeclared team, and a
// restart changes nothing.
func TestSQLite_UpgradeWithAChangedConfigJSON(t *testing.T) {
	const governance = `{"entities": {
		"customer": [{"id": "acme", "name": "Acme"}, {"id": "globex", "name": "Globex"}],
		"team": [
			{"id": "payments", "name": "Payments", "parents": [{"type": "customer", "id": "globex", "primary": true}]},
			{"id": "search", "name": "Search", "budgets": [
				{"id": "b-search", "max_limit": 50, "reset_duration": "1M"},
				{"id": "b-moved", "max_limit": 50, "reset_duration": "1d"}
			]}
		]
	}}`
	record := func(entityType, id, name string) string {
		return "record " + entityType + ":" + id + " " + name + " rl= calendar=no content=inherit"
	}
	declared := []string{
		"budget b-moved owner=team:search", "budget b-search owner=team:search",
		"link team:payments in customer:globex primary=yes",
		record("customer", "acme", "Acme"), record("customer", "globex", "Globex"),
		record("team", "payments", "Payments"), record("team", "search", "Search"),
	}
	undeclared := []string{"budget b-retired owner=team:retired", "link team:retired in customer:acme primary=yes", record("team", "retired", "Retired")}

	for sourceOfTruth, want := range map[string][]string{
		SourceOfTruthConfigJSON: declared,
		SourceOfTruthSplit:      append(append([]string{}, declared...), undeclared...),
	} {
		t.Run(sourceOfTruth, func(t *testing.T) {
			ctx := context.Background()
			initTestLogger()
			dir := createTempDir(t)
			seedRetiredOrganization(t, dir)
			writeOrganization(t, dir, sourceOfTruth, governance)
			for boot := 1; boot <= 2; boot++ {
				config, err := LoadConfig(ctx, dir)
				require.NoError(t, err, "boot %d", boot)
				got := storedOrganization(t, config.ConfigStore)
				var moved tables.TableBudget
				require.NoError(t, config.ConfigStore.DB().Take(&moved, "id = ?", "b-moved").Error)
				config.Close(ctx)
				assert.ElementsMatch(t, want, got, "boot %d", boot)
				assert.EqualValues(t, 7, moved.CurrentUsage, "boot %d: the moved budget keeps its spend", boot)
			}
		})
	}
}
