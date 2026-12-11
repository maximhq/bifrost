package lib

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigSyncKeepsRecordCreationAcrossReapply checks that re-applying an edited config.json team and
// customer updates their name and config hash but keeps when, and by whom, each record was created.
func TestConfigSyncKeepsRecordCreationAcrossReapply(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	tempDir := createTempDir(t)
	declare := func(suffix string) *ConfigData {
		configData := makeConfigDataWithProvidersAndDir(nil, tempDir)
		configData.Governance = &configstore.GovernanceConfig{
			Customers: []configstore.CustomerConfig{{ID: "customer-1", Name: "Customer " + suffix}},
			Teams:     []configstore.TeamConfig{{ID: "team-1", Name: "Team " + suffix, CustomerID: stringPtr("customer-1")}},
		}
		return configData
	}

	createConfigFile(t, tempDir, declare("v1"))
	config1, err := LoadConfig(ctx, tempDir)
	require.NoError(t, err)
	// Backdate both records and give them a creator, as an API write would have.
	createdAt := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	before := map[string]*tables.TableEntity{}
	for _, entityType := range []string{tables.EntityTypeCustomer, tables.EntityTypeTeam} {
		id := entityType + "-1"
		require.NoError(t, config1.ConfigStore.DB().Model(&tables.TableEntity{}).
			Where("entity_type = ? AND id = ?", entityType, id).
			UpdateColumns(map[string]any{"created_at": createdAt, "created_by_user_id": "user-" + entityType}).Error)
		record, err := config1.ConfigStore.GetEntity(ctx, entityType, id)
		require.NoError(t, err)
		require.NotEmpty(t, record.ConfigHash, "%s was applied from config.json", id)
		before[entityType] = record
	}
	config1.Close(ctx)

	createConfigFile(t, tempDir, declare("v2"))
	config2, err := LoadConfig(ctx, tempDir)
	require.NoError(t, err)
	defer config2.Close(ctx)
	for _, entityType := range []string{tables.EntityTypeCustomer, tables.EntityTypeTeam} {
		id := entityType + "-1"
		record, err := config2.ConfigStore.GetEntity(ctx, entityType, id)
		require.NoError(t, err)
		assert.Contains(t, record.Name, "v2", "%s took the edited name", id)
		assert.NotEqual(t, before[entityType].ConfigHash, record.ConfigHash, "%s took the edited hash", id)
		assert.True(t, createdAt.Equal(record.CreatedAt.UTC()), "%s kept created_at: got %s, want %s", id, record.CreatedAt, createdAt)
		require.NotNil(t, record.CreatedByUserID, "%s kept its creator", id)
		assert.Equal(t, "user-"+entityType, *record.CreatedByUserID)
	}

	links, err := config2.ConfigStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-1"})
	require.NoError(t, err)
	require.Len(t, links, 1, "the team keeps one primary link into its customer")
	assert.Equal(t, "customer-1", links[0].ParentID)
	assert.True(t, links[0].IsPrimary)
}
