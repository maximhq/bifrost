package lib

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

// TestConfigSyncKeepsParentsAttachedElsewhere checks that applying a changed record again, and applying
// the file as the source of truth, leaves a customer attached outside the file, and removes only the
// parents the file itself declared and dropped.
func TestConfigSyncKeepsParentsAttachedElsewhere(t *testing.T) {
	for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+sourceOfTruth, func(t *testing.T) {
			initTestLogger()
			ctx := context.Background()
			tempDir := createTempDir(t)
			declare := func(name string, parents ...configstore.EntityParentConfig) {
				configData := makeConfigDataWithProvidersAndDir(nil, tempDir)
				configData.SourceOfTruth = sourceOfTruth
				configData.Governance = &configstore.GovernanceConfig{Entities: []configstore.EntityConfig{
					{Type: tables.EntityTypeCustomer, ID: "main", Name: "Main"},
					{Type: tables.EntityTypeCustomer, ID: "second", Name: "Second"},
					{Type: tables.EntityTypeCustomer, ID: "attached", Name: "Attached"},
					{Type: tables.EntityTypeTeam, ID: "team-1", Name: name, Parents: parents},
				}}
				createConfigFile(t, tempDir, configData)
			}
			parentsOf := func(config *Config) []string {
				links, err := config.ConfigStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-1"})
				require.NoError(t, err)
				var ids []string
				for _, l := range links {
					ids = append(ids, l.ParentID)
				}
				return ids
			}

			declare("v1", configstore.EntityParentConfig{Type: tables.EntityTypeCustomer, ID: "main", Primary: true},
				configstore.EntityParentConfig{Type: tables.EntityTypeCustomer, ID: "second"})
			config1, err := LoadConfig(ctx, tempDir)
			require.NoError(t, err)
			require.NoError(t, config1.ConfigStore.UpsertEntityLink(ctx, &tables.TableEntityLink{ChildType: tables.EntityTypeTeam, ChildID: "team-1",
				ParentType: tables.EntityTypeCustomer, ParentID: "attached"}))
			require.ElementsMatch(t, []string{"main", "second", "attached"}, parentsOf(config1))
			config1.Close(ctx)

			declare("v2")
			config2, err := LoadConfig(ctx, tempDir)
			require.NoError(t, err)
			defer config2.Close(ctx)
			assert.Equal(t, []string{"attached"}, parentsOf(config2))
		})
	}
}

// TestConfigSyncLimitsEveryRecordNamingOneRateLimit checks that two teams naming one rate limit are both
// limited, the second by a copy it keeps when the file is applied again.
func TestConfigSyncLimitsEveryRecordNamingOneRateLimit(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	tempDir := createTempDir(t)
	declare := func(name string, maxTokens int64) {
		configData := makeConfigDataWithProvidersAndDir(nil, tempDir)
		configData.Governance = &configstore.GovernanceConfig{
			RateLimits: []tables.TableRateLimit{{ID: "rl-1", TokenMaxLimit: &maxTokens, TokenResetDuration: new("1h")}},
			Entities: []configstore.EntityConfig{
				{Type: tables.EntityTypeTeam, ID: "a", Name: "A " + name, RateLimitID: new("rl-1")},
				{Type: tables.EntityTypeTeam, ID: "b", Name: "B " + name, RateLimitID: new("rl-1")},
			},
		}
		createConfigFile(t, tempDir, configData)
	}
	check := func(maxTokens int64) {
		config, err := LoadConfig(ctx, tempDir)
		require.NoError(t, err)
		defer config.Close(ctx)
		var limits []tables.TableRateLimit
		require.NoError(t, config.ConfigStore.DB().Order("owner_id").Find(&limits).Error)
		require.Len(t, limits, 2)
		for i, want := range []struct{ owner, id string }{{"a", "rl-1"}, {"b", tables.RateLimitCopyID("rl-1", tables.EntityTypeTeam, "b")}} {
			assert.Equal(t, want.owner, *limits[i].OwnerID)
			assert.Equal(t, want.id, limits[i].ID)
			assert.Equal(t, maxTokens, *limits[i].TokenMaxLimit)
		}
	}
	declare("v1", 100)
	check(100)
	declare("v2", 200)
	check(200)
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
	readEveryEntityType(t)
	ctx := context.Background()
	dir := createTempDir(t)
	declare := func(divisionAttachment, deskContent string) string {
		return `{
			"entity_types": [
				{"slug": "division", "name": "Division", "attachment": "` + divisionAttachment + `", "member_types": ["department"]},
				{"slug": "department", "name": "Department", "attachment": "entities", "member_types": ["team"]}
			],
			"entities": {
				"division": [{"id": "div-1", "name": "Products"}],
				"department": [{"id": "dept-1", "name": "Research", "parents": [{"type": "division", "id": "div-1", "primary": true}]}],
				"team": [{"id": "team-1", "name": "ML", "parents": [{"type": "department", "id": "dept-1", "primary": true}]` + deskContent + `}]
			}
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

// readEveryEntityType makes the config.json sync read every entity type for the length of the test, as a
// build that registers an ensurer does. Custom types must still be declared in entity_types.
func readEveryEntityType(t *testing.T) {
	t.Helper()
	RegisterConfigEntityTypes(func(context.Context, *gorm.DB, string) error { return nil })
	t.Cleanup(func() { RegisterConfigEntityTypes(nil) })
}

// writeOrganization writes a config.json with the given source of truth and raw governance section.
func writeOrganization(t *testing.T, dir, sourceOfTruth, governance string) {
	t.Helper()
	writeGovernanceConfig(t, dir, governance)
	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var sections map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &sections))
	sections["source_of_truth"], err = json.Marshal(sourceOfTruth)
	require.NoError(t, err)
	data, err = json.Marshal(sections)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestEntitySectionSpeaksForItsType checks, for a built-in and a custom type in both modes, that under
// source_of_truth config.json a present section, empty included, deletes the records it does not declare
// and a missing one deletes nothing, that split mode never deletes, and that a section reaches no other
// type.
func TestEntitySectionSpeaksForItsType(t *testing.T) {
	initTestLogger()
	readEveryEntityType(t)
	ctx := context.Background()
	entityTypes := []string{tables.EntityTypeTeam, tables.EntityTypeCustomer, "region"}
	const stored = `{
		"entity_types": [{"slug": "region", "name": "Region", "attachment": "users"}],
		"entities": {
			"team": [{"id": "team-old", "name": "Old team"}],
			"customer": [{"id": "customer-old", "name": "Old customer"}],
			"region": [{"id": "region-old", "name": "Old region"}]
		}
	}`
	for _, sourceOfTruth := range []string{SourceOfTruthSplit, SourceOfTruthConfigJSON} {
		for _, entityType := range entityTypes {
			for _, tc := range []struct {
				section, entities string
				deletes, creates  bool
			}{
				{section: "present", entities: `{"` + entityType + `": [{"id": "` + entityType + `-new", "name": "New"}]}`, deletes: true, creates: true},
				{section: "empty", entities: `{"` + entityType + `": []}`, deletes: true},
				{section: "missing", entities: `{}`},
			} {
				t.Run(sourceOfTruth+"/"+entityType+"/"+tc.section, func(t *testing.T) {
					dir := createTempDir(t)
					writeOrganization(t, dir, sourceOfTruth, stored)
					first, err := LoadConfig(ctx, dir)
					require.NoError(t, err)
					first.Close(ctx)

					writeOrganization(t, dir, sourceOfTruth, `{"entities": `+tc.entities+`}`)
					second, err := LoadConfig(ctx, dir)
					require.NoError(t, err)
					defer second.Close(ctx)
					exists := func(entityType, id string) bool {
						_, err := second.ConfigStore.GetEntity(ctx, entityType, id)
						if err != nil {
							require.ErrorIs(t, err, configstore.ErrNotFound)
						}
						return err == nil
					}
					wantDeleted := tc.deletes && sourceOfTruth == SourceOfTruthConfigJSON
					assert.Equal(t, !wantDeleted, exists(entityType, entityType+"-old"), "the stored record the file no longer declares")
					assert.Equal(t, tc.creates, exists(entityType, entityType+"-new"), "the record the section declares")
					for _, other := range entityTypes {
						if other != entityType {
							assert.True(t, exists(other, other+"-old"), "%s has no section, so its records stay", other)
						}
					}
				})
			}
		}
	}
}

// TestEntityTypesEntryPrunesNoRecords checks that declaring a type in entity_types without a section in
// entities leaves the type's records alone under source_of_truth config.json.
func TestEntityTypesEntryPrunesNoRecords(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	writeOrganization(t, dir, SourceOfTruthConfigJSON, `{"entities": {"team": [{"id": "team-1", "name": "T"}]}}`)
	first, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	first.Close(ctx)

	writeOrganization(t, dir, SourceOfTruthConfigJSON, `{"entity_types": [{"slug": "team", "name": "Team", "attachment": "users"}]}`)
	second, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	defer second.Close(ctx)
	_, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
	assert.NoError(t, err)
}

// TestEntitiesShapeIsRefusedAtLoad checks that a flat list of records, and a record naming another type
// than its section, stop the load with an error saying what is wrong, and that a record repeating its
// section's type loads.
func TestEntitiesShapeIsRefusedAtLoad(t *testing.T) {
	initTestLogger()
	for _, tc := range []struct{ name, entities, want string }{
		{"flat list", `[{"type": "team", "id": "team-1", "name": "T"}]`, "governance.entities must be an object with one section per entity type"},
		{"another type", `{"team": [{"id": "team-1", "name": "T"}, {"type": "customer", "id": "c-1", "name": "C"}]}`, `governance.entities.team[1] names type "customer"`},
		{"own type", `{"team": [{"type": "team", "id": "team-1", "name": "T"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := createTempDir(t)
			writeGovernanceConfig(t, dir, `{"entities": `+tc.entities+`}`)
			config, err := LoadConfig(ctx, dir)
			if tc.want == "" {
				require.NoError(t, err)
				defer config.Close(ctx)
				_, err = config.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// TestEntityConfigsRoundTripAsSections checks that records are written as one section per type without
// repeating the type, and read back the same.
func TestEntityConfigsRoundTripAsSections(t *testing.T) {
	records := configstore.EntityConfigs{{Type: "customer", ID: "c-1", Name: "C"}, {Type: "team", ID: "t-1", Name: "T"}, {Type: "team", ID: "t-2", Name: "U"}}
	data, err := json.Marshal(records)
	require.NoError(t, err)
	assert.JSONEq(t, `{"customer": [{"id": "c-1", "name": "C"}], "team": [{"id": "t-1", "name": "T"}, {"id": "t-2", "name": "U"}]}`, string(data))
	var read configstore.EntityConfigs
	require.NoError(t, json.Unmarshal(data, &read))
	assert.Equal(t, records, read)
}

// TestTypesTheBuildDoesNotReadAreSkipped checks that a build reading only teams and customers skips the
// other types of a file with one warning each, creates nothing for them, and leaves the stored records of
// those types and the limits they hold alone, even under source_of_truth config.json.
func TestTypesTheBuildDoesNotReadAreSkipped(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	readEveryEntityType(t)
	writeOrganization(t, dir, SourceOfTruthConfigJSON, `{
		"entity_types": [{"slug": "squad", "name": "Squad", "attachment": "users"}],
		"entities": {"squad": [{"id": "squad-old", "name": "Old", "budgets": [{"id": "squad-budget", "max_limit": 5, "reset_duration": "1d"}],
			"rate_limit": {"id": "squad-rl", "request_max_limit": 10, "request_reset_duration": "1m"}}]}
	}`)
	first, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	first.Close(ctx)

	RegisterConfigEntityTypes(nil)
	logs := &bootWarnLogger{}
	SetLogger(logs)
	t.Cleanup(func() { initTestLogger() })
	writeOrganization(t, dir, SourceOfTruthConfigJSON, `{
		"entity_types": [{"slug": "squad", "name": "Renamed", "attachment": "users"}, {"slug": "guild", "name": "Guild", "attachment": "users"}],
		"entities": {"squad": [{"id": "squad-new", "name": "New"}], "team": [{"id": "team-1", "name": "T"}]},
		"budgets": [], "rate_limits": []
	}`)
	second, err := LoadConfig(ctx, dir)
	require.NoError(t, err, "a type the build does not read does not stop the boot")
	defer second.Close(ctx)

	store := second.ConfigStore
	squad, err := store.GetEntityType(ctx, "squad")
	require.NoError(t, err)
	assert.Equal(t, "Squad", squad.Name, "the stored type is not touched")
	_, err = store.GetEntityType(ctx, "guild")
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	_, err = store.GetEntity(ctx, "squad", "squad-old")
	assert.NoError(t, err, "a skipped section deletes nothing")
	_, err = store.GetEntity(ctx, "squad", "squad-new")
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	_, err = store.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
	assert.NoError(t, err, "the sections the build reads still apply")
	budget, err := store.GetBudget(ctx, "squad-budget")
	require.NoError(t, err, "the record keeps its budget though governance.budgets is empty")
	assert.Equal(t, "squad-old", *budget.OwnerID)
	rateLimit, err := store.GetRateLimit(ctx, "squad-rl")
	require.NoError(t, err, "the record keeps its rate limit though governance.rate_limits is empty")
	assert.Equal(t, "squad-old", *rateLimit.OwnerID)

	for _, slug := range []string{"squad", "guild"} {
		named := 0
		for _, warning := range logs.warnings {
			if strings.Contains(warning, `entity type "`+slug+`"`) {
				named++
			}
		}
		assert.Equal(t, 1, named, "one warning names %s", slug)
	}
}

// TestRecordTakesOnlyLimitsTheFileSpeaksFor checks who ends up holding a budget and a rate limit a record
// declares inline when they are already stored: the record takes them when nothing holds them, when their
// owner is declared in the same file, or when this sync deletes their owner. Any other owner keeps them,
// with a warning for each, and the load goes on.
func TestRecordTakesOnlyLimitsTheFileSpeaksFor(t *testing.T) {
	const (
		budget    = `{"id": "shared-budget", "max_limit": 100, "reset_duration": "1M"}`
		rateLimit = `{"id": "shared-rl", "request_max_limit": 10, "request_reset_duration": "1m"}`
		limits    = `"budgets": [` + budget + `], "rate_limit": ` + rateLimit
		taker     = `{"id": "taker", "name": "Taker", ` + limits + `}`
	)
	for _, tc := range []struct {
		name, sourceOfTruth, before, after string
		wantOwner                          string // "" is an owner that is no record
		wantBudgetOwner                    string // the budget's owner where it is not wantOwner
		refused                            bool
	}{
		{name: "held by nothing", sourceOfTruth: SourceOfTruthSplit,
			before: `{"budgets": [` + budget + `], "rate_limits": [` + rateLimit + `]}`,
			after:  `{"entities": {"team": [` + taker + `]}}`, wantOwner: "team:taker"},
		{name: "owner declared in the file", sourceOfTruth: SourceOfTruthSplit,
			before: `{"entities": {"customer": [{"id": "giver", "name": "Giver", ` + limits + `}]}}`,
			after:  `{"entities": {"customer": [{"id": "giver", "name": "Giver"}], "team": [` + taker + `]}}`, wantOwner: "team:taker"},
		{name: "owner outside the file", sourceOfTruth: SourceOfTruthSplit,
			before: `{"entities": {"team": [{"id": "giver", "name": "Giver", ` + limits + `}]}}`,
			after:  `{"entities": {"team": [` + taker + `]}}`, wantOwner: "team:giver", refused: true},
		{name: "key outside the file", sourceOfTruth: SourceOfTruthSplit,
			before: `{"rate_limits": [` + rateLimit + `], "virtual_keys": [{"id": "vk-1", "name": "app", "value": "sk-bf-app", "is_active": true, "budgets": [` + budget + `], "rate_limit_id": "shared-rl"}]}`,
			after:  `{"entities": {"team": [` + taker + `]}}`, wantBudgetOwner: "model_config", refused: true},
		{name: "owner this sync deletes", sourceOfTruth: SourceOfTruthConfigJSON,
			before: `{"entities": {"customer": [{"id": "giver", "name": "Giver", ` + limits + `}]}}`,
			after:  `{"entities": {"customer": [], "team": [` + taker + `]}}`, wantOwner: "team:taker"},
		{name: "owner of a type without a section", sourceOfTruth: SourceOfTruthConfigJSON,
			before: `{"entities": {"customer": [{"id": "giver", "name": "Giver", ` + limits + `}]}}`,
			after:  `{"entities": {"team": [` + taker + `]}}`, wantOwner: "customer:giver", refused: true},
		{name: "owner outside the file, limits listed", sourceOfTruth: SourceOfTruthSplit,
			before: `{"entities": {"customer": [{"id": "giver", "name": "Giver", ` + limits + `}]}}`,
			after: `{"entities": {"team": [{"id": "taker", "name": "Taker", "rate_limit_id": "shared-rl"}]},
				"budgets": [{"id": "shared-budget", "max_limit": 200, "reset_duration": "1M", "owner_type": "team", "owner_id": "taker"}],
				"rate_limits": [{"id": "shared-rl", "request_max_limit": 20, "request_reset_duration": "1m"}]}`,
			wantOwner: "customer:giver", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTestLogger()
			ctx := context.Background()
			dir := createTempDir(t)
			writeOrganization(t, dir, tc.sourceOfTruth, tc.before)
			first, err := LoadConfig(ctx, dir)
			require.NoError(t, err)
			require.NoError(t, first.ConfigStore.DB().Model(&tables.TableBudget{}).Where("id = ?", "shared-budget").
				UpdateColumn("current_usage", 7.0).Error)
			first.Close(ctx)

			logs := &bootWarnLogger{}
			SetLogger(logs)
			t.Cleanup(func() { initTestLogger() })
			writeOrganization(t, dir, tc.sourceOfTruth, tc.after)
			second, err := LoadConfig(ctx, dir)
			require.NoError(t, err, "a limit held by something else does not stop the boot")
			defer second.Close(ctx)

			_, err = second.ConfigStore.GetEntity(ctx, tables.EntityTypeTeam, "taker")
			require.NoError(t, err, "the record itself is created")
			owner := func(ownerType, ownerID *string) string {
				if ownerType == nil || ownerID == nil || *ownerType == "" {
					return ""
				}
				if *ownerType == "model_config" {
					return *ownerType // a key's limits sit on its model config, whose ID is generated
				}
				return *ownerType + ":" + *ownerID
			}
			storedBudget, err := second.ConfigStore.GetBudget(ctx, "shared-budget")
			require.NoError(t, err)
			assert.Equal(t, cmp.Or(tc.wantBudgetOwner, tc.wantOwner), owner(storedBudget.OwnerType, storedBudget.OwnerID))
			assert.Equal(t, 7.0, storedBudget.CurrentUsage, "its spend is kept")
			storedRateLimit, err := second.ConfigStore.GetRateLimit(ctx, "shared-rl")
			require.NoError(t, err)
			assert.Equal(t, tc.wantOwner, owner(storedRateLimit.OwnerType, storedRateLimit.OwnerID))

			for _, limit := range []string{`budget "shared-budget"`, `rate limit "shared-rl"`} {
				warned := slices.ContainsFunc(logs.warnings, func(w string) bool {
					return strings.HasPrefix(w, limit+" belongs to ") && strings.Contains(w, `team "taker" does not take it`)
				})
				assert.Equal(t, tc.refused, warned, "a warning says %s stays with its owner", limit)
			}
		})
	}
}

// TestEditingAListedRateLimitKeepsItsHolder checks that a rate limit whose numbers change in
// governance.rate_limits stays with the record that names it when the record's own entry is unchanged.
func TestEditingAListedRateLimitKeepsItsHolder(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	declare := func(limit string) string {
		return `{"rate_limits": [{"id": "team-rl", "request_max_limit": ` + limit + `, "request_reset_duration": "1m"}],
			"entities": {"team": [{"id": "team-1", "name": "T", "rate_limit_id": "team-rl"}]}}`
	}
	for _, limit := range []string{"10", "20"} {
		writeGovernanceConfig(t, dir, declare(limit))
		config, err := LoadConfig(ctx, dir)
		require.NoError(t, err)
		stored, err := config.ConfigStore.GetRateLimit(ctx, "team-rl")
		require.NoError(t, err)
		config.Close(ctx)
		require.NotNil(t, stored.OwnerID, "limit %s", limit)
		assert.Equal(t, "team-1", *stored.OwnerID)
	}
}

// TestConfigSyncKeepsSpendWhenARecordIsCalendarAligned checks that switching a record's calendar
// alignment on from config.json moves its open budget window onto the calendar boundary and keeps
// the spend, and that a budget the record stops declaring is deleted.
func TestConfigSyncKeepsSpendWhenARecordIsCalendarAligned(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := createTempDir(t)
	declare := func(aligned bool, budgets string) string {
		return `{"entities": {"team": [{"id": "team-1", "name": "T", "calendar_aligned": ` + map[bool]string{true: "true", false: "false"}[aligned] + `, "budgets": [` + budgets + `]}]}}`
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
				a := `{"id": "team-a", "name": "A", "budgets": [` + giver + `]}`
				b := `{"id": "team-b", "name": "B", "budgets": [` + taker + `]}`
				if order == "taker first" {
					a, b = b, a
				}
				return `{"entities": {"team": [` + a + `, ` + b + `]}}`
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
