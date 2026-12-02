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
			Entities: []configstore.EntityConfig{
				{Type: tables.EntityTypeCustomer, ID: "customer-1", Name: "Customer " + suffix},
				{Type: tables.EntityTypeTeam, ID: "team-1", Name: "Team " + suffix, Parents: customerParent("customer-1")},
			},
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

// TestValidateEntityConfigsDropsWhatCannotBeApplied checks that a type without a valid slug or
// attachment, a record without a type or name, a record declared twice and a parent without an id are
// dropped with a warning, and that a budget id declared on two records stays with the first.
func TestValidateEntityConfigsDropsWhatCannotBeApplied(t *testing.T) {
	gov := &configstore.GovernanceConfig{
		EntityTypes: []configstore.EntityTypeConfig{
			{Slug: "region", Name: "Region", Attachment: tables.EntityAttachmentEntities, MemberTypes: []string{tables.EntityTypeTeam}},
			{Slug: "Bad Slug", Name: "Bad", Attachment: tables.EntityAttachmentUsers},
			{Slug: "desk", Name: "Desk", Attachment: tables.EntityAttachmentUsers, MemberTypes: []string{tables.EntityTypeTeam}},
			{Slug: "region", Name: "Region again", Attachment: tables.EntityAttachmentEntities},
		},
		Entities: []configstore.EntityConfig{
			{Type: tables.EntityTypeTeam, ID: "a", Name: "A", Budgets: []tables.TableBudget{{ID: "shared"}, {ID: "own-a"}},
				Parents: []configstore.EntityParentConfig{{Type: tables.EntityTypeCustomer}, {Type: "region", ID: "emea"}}},
			{Type: tables.EntityTypeTeam, ID: "b", Name: "B", Budgets: []tables.TableBudget{{ID: "shared"}, {ID: "own-b"}}},
			{Type: tables.EntityTypeTeam, ID: "a", Name: "A twice"},
			{Type: "", ID: "untyped", Name: "Untyped"},
			{Type: tables.EntityTypeTeam, ID: "nameless"},
		},
	}
	var warnings []string
	validateEntityConfigs(gov, func(format string, args ...any) { warnings = append(warnings, format) })

	require.Len(t, gov.EntityTypes, 1)
	assert.Equal(t, "region", gov.EntityTypes[0].Slug)
	require.Len(t, gov.Entities, 2)
	assert.Equal(t, []configstore.EntityParentConfig{{Type: "region", ID: "emea"}}, gov.Entities[0].Parents, "a parent without an id is dropped")
	assert.Equal(t, []tables.TableBudget{{ID: "shared"}, {ID: "own-a"}}, gov.Entities[0].Budgets)
	assert.Equal(t, []tables.TableBudget{{ID: "own-b"}}, gov.Entities[1].Budgets, "the shared budget stays with the first record")
	assert.Len(t, warnings, 8)
}

// TestRecordInlineBudgetsSkipAnUnnamedBudget checks that an inline budget without an id is skipped
// and the others are owned by the record.
func TestRecordInlineBudgetsSkipAnUnnamedBudget(t *testing.T) {
	initTestLogger()
	budgets := recordInlineBudgets(configstore.EntityConfig{Type: "region", ID: "emea", Budgets: []tables.TableBudget{{ID: "b1"}, {MaxLimit: 3}}})
	require.Len(t, budgets, 1)
	require.NotNil(t, budgets[0].OwnerType)
	assert.Equal(t, "region", *budgets[0].OwnerType)
	assert.Equal(t, "emea", *budgets[0].OwnerID)
}

// TestConfigSyncAppliesEntityTypesAndRecordsOfAnyType checks that config.json creates custom types in
// any declaration order, writes records of those types with their parents, refuses a later change to
// a stored type's attachment, and applies a record's content-logging decision and its removal.
func TestConfigSyncAppliesEntityTypesAndRecordsOfAnyType(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	declare := func(divisionAttachment, deskContent string) string {
		return `{
			"entity_types": [
				{"slug": "division", "name": "Division", "attachment": "` + divisionAttachment + `", "member_types": ["department"]},
				{"slug": "department", "name": "Department", "attachment": "entities", "member_types": ["team"]}
			],
			"entities": [
				{"type": "division", "id": "div-1", "name": "Products"},
				{"type": "department", "id": "dept-1", "name": "Research", "parents": [{"type": "division", "id": "div-1", "primary": true}]},
				{"type": "team", "id": "team-1", "name": "ML", "parents": [{"type": "department", "id": "dept-1", "primary": true}]` + deskContent + `}
			]
		}`
	}

	writeGovernanceConfig(t, dir, declare("entities", `, "disable_content_logging": true`))
	first, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	division, err := first.ConfigStore.GetEntityType(ctx, "division")
	require.NoError(t, err, "a type naming one declared after it is still created")
	assert.Equal(t, []string{"department"}, division.ParsedMemberTypes)
	links, err := first.ConfigStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: "department", ChildID: "dept-1"})
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "div-1", links[0].ParentID)
	team, err := first.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
	require.NoError(t, err)
	require.NotNil(t, team.DisableContentLogging)
	assert.True(t, *team.DisableContentLogging)
	first.Close(ctx)

	writeGovernanceConfig(t, dir, declare("users", ``))
	second, err := LoadConfig(ctx, dir)
	require.NoError(t, err, "a refused type declaration does not stop the boot")
	defer second.Close(ctx)
	division, err = second.ConfigStore.GetEntityType(ctx, "division")
	require.NoError(t, err)
	assert.Equal(t, tables.EntityAttachmentEntities, division.Attachment, "a stored type's attachment does not change from the file")
	team, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
	require.NoError(t, err)
	assert.Nil(t, team.DisableContentLogging, "removing the decision from the file makes the record inherit again")
}

// TestSourceOfTruthPrunesOnlyTheTypesTheFileSpeaksFor checks that, under source_of_truth config.json,
// a record of a type the file declares records of is deleted when the file stops declaring it, while
// records of types the file does not mention stay.
func TestSourceOfTruthPrunesOnlyTheTypesTheFileSpeaksFor(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	writeGovernanceConfig(t, dir, `{"entities": [
		{"type": "customer", "id": "cust-1", "name": "Acme"},
		{"type": "team", "id": "team-old", "name": "Old"}
	]}`)
	first, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	first.Close(ctx)

	createConfigFile(t, dir, func() *ConfigData {
		data := makeConfigDataWithProvidersAndDir(nil, dir)
		data.SourceOfTruth = SourceOfTruthConfigJSON
		data.Governance = &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{{Type: tables.EntityTypeTeam, ID: "team-new", Name: "New"}}}
		return data
	}())
	second, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	defer second.Close(ctx)
	_, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-old")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "a team the file no longer declares is deleted")
	_, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-new")
	assert.NoError(t, err)
	_, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeCustomer, "cust-1")
	assert.NoError(t, err, "a customer stays: the file no longer speaks for customers")
}

// TestConfigSyncKeepsSpendWhenARecordIsCalendarAligned checks that switching a record's calendar
// alignment on from config.json moves its open budget window onto the calendar boundary and keeps
// the spend, and that a budget the record stops declaring is deleted.
func TestConfigSyncKeepsSpendWhenARecordIsCalendarAligned(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	declare := func(aligned bool, budgets string) string {
		return `{"entities": [{"type": "team", "id": "team-1", "name": "T", "calendar_aligned": ` + map[bool]string{true: "true", false: "false"}[aligned] + `, "budgets": [` + budgets + `]}]}`
	}
	monthly := `{"id": "team-monthly", "max_limit": 100, "reset_duration": "1M"}`
	daily := `{"id": "team-daily", "max_limit": 10, "reset_duration": "1d"}`
	writeGovernanceConfig(t, dir, declare(false, monthly+","+daily))
	first, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	// A rolling window that opened before this month's boundary, with spend in it.
	opened := time.Now().UTC().AddDate(0, 0, -20)
	require.NoError(t, first.ConfigStore.DB().Model(&tables.TableBudget{}).Where("id = ?", "team-monthly").
		UpdateColumns(map[string]any{"last_reset": opened, "current_usage": 42.0}).Error)
	first.Close(ctx)

	writeGovernanceConfig(t, dir, declare(true, monthly))
	second, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	defer second.Close(ctx)
	budget, err := second.ConfigStore.GetBudget(ctx, "team-monthly")
	require.NoError(t, err)
	assert.Equal(t, 42.0, budget.CurrentUsage, "the spend in the open window is kept")
	expected := tables.TableBudget{ResetDuration: "1M", LastReset: opened, IsCalendarAligned: true}
	if expected.AdoptCalendarAlignment(time.Now()) {
		assert.True(t, budget.LastReset.After(opened), "the window's last reset moves onto the calendar boundary")
	}
	_, err = second.ConfigStore.GetBudget(ctx, "team-daily")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "a budget the record stops declaring is deleted")
}

// TestConfigSyncMovesABudgetBetweenRecords checks that a budget the file moves from one record to
// another keeps its row and its spend, now owned by the record that declares it, whatever order the
// two records appear in.
func TestConfigSyncMovesABudgetBetweenRecords(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	for _, order := range []string{"giver first", "taker first"} {
		t.Run(order, func(t *testing.T) {
			dir := createTempDir(t)
			budget := `{"id": "shared", "max_limit": 100, "reset_duration": "1M"}`
			records := func(giver, taker string) string {
				a := `{"type": "team", "id": "team-a", "name": "A", "budgets": [` + giver + `]}`
				b := `{"type": "team", "id": "team-b", "name": "B", "budgets": [` + taker + `]}`
				if order == "taker first" {
					a, b = b, a
				}
				return `{"entities": [` + a + `, ` + b + `]}`
			}
			writeGovernanceConfig(t, dir, records(budget, ""))
			first, err := LoadConfig(ctx, dir)
			require.NoError(t, err)
			require.NoError(t, first.ConfigStore.DB().Model(&tables.TableBudget{}).Where("id = ?", "shared").
				UpdateColumn("current_usage", 7.0).Error)
			first.Close(ctx)

			writeGovernanceConfig(t, dir, records("", budget))
			second, err := LoadConfig(ctx, dir)
			require.NoError(t, err)
			defer second.Close(ctx)
			moved, err := second.ConfigStore.GetBudget(ctx, "shared")
			require.NoError(t, err, "the moved budget is not deleted")
			require.NotNil(t, moved.OwnerID)
			assert.Equal(t, "team-b", *moved.OwnerID)
			assert.Equal(t, 7.0, moved.CurrentUsage, "its spend is kept")
		})
	}
}
