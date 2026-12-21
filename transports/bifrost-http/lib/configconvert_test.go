package lib

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retiredOrganizationJSON is a governance section in the retired shape: teams and customers, a
// customer's budget_id, a team's customer_id and budget_id, and per-kind owner fields on keys and
// budgets.
const retiredOrganizationJSON = `{
	"customers": [{"id": "acme", "name": "Acme", "budget_id": "acme-monthly", "rate_limit_id": "acme-rl", "calendar_aligned": true, "virtual_key_count": 3}],
	"teams": [
		{"id": "platform", "name": "Platform", "customer_id": "acme", "budget_id": "ignored-budget", "business_unit_id": "bu-1",
			"budgets": [{"id": "platform-monthly", "max_limit": 12.50, "reset_duration": "1M"}], "disable_content_logging": true, "access_profile": "gold"},
		{"id": "solo", "name": "Solo"}
	],
	"budgets": [
		{"id": "acme-monthly", "max_limit": 1000, "reset_duration": "1M"},
		{"id": "platform-daily", "max_limit": 5, "reset_duration": "1d", "team_id": "platform"},
		{"id": "ignored-budget", "max_limit": 1, "reset_duration": "1d"},
		{"id": "unit-budget", "max_limit": 1, "reset_duration": "1d", "business_unit_id": "bu-1"}
	],
	"rate_limits": [{"id": "acme-rl", "request_max_limit": 10, "request_reset_duration": "1m"}],
	"virtual_keys": [
		{"id": "vk-platform", "name": "platform", "value": "sk-bf-platform", "team_id": "platform", "customer_id": "acme"},
		{"id": "vk-acme", "name": "acme", "value": "sk-bf-acme", "owner_type": "customer", "owner_id": "acme"},
		{"id": "vk-free", "name": "free", "value": "sk-bf-free"}
	]
}`

// convertGovernance runs the converter on a document holding only governance and returns the
// converted governance section and the notes.
func convertGovernance(t *testing.T, governance string) (map[string]any, []string) {
	t.Helper()
	out, notes, err := ConvertConfig([]byte(`{"$schema": "https://www.getbifrost.ai/schema", "governance": ` + governance + `}`))
	require.NoError(t, err)
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&doc))
	require.Equal(t, "https://www.getbifrost.ai/schema", doc["$schema"], "fields outside governance are kept")
	return doc["governance"].(map[string]any), notes
}

// TestConvertConfigRewritesTheRetiredOrganization checks that teams and customers become records with
// their ids, budgets, rate limit and settings, a team's customer its primary parent, a customer's
// budget_id the owner of that budget, and per-kind owner fields the key's owner and the budget's
// owner pair, with a note for everything dropped.
func TestConvertConfigRewritesTheRetiredOrganization(t *testing.T) {
	gov, notes := convertGovernance(t, retiredOrganizationJSON)

	assert.NotContains(t, gov, "teams")
	assert.NotContains(t, gov, "customers")
	sections := gov["entities"].(map[string]any)
	require.Len(t, sections, 2)
	assert.Equal(t, []map[string]any{{"id": "acme", "name": "Acme", "rate_limit_id": "acme-rl", "calendar_aligned": true}}, ConfigObjects(sections["customer"]),
		"a customer keeps its rate limit and calendar alignment; its budget_id and read-only counts leave the record")
	teams := ConfigObjects(sections["team"])
	require.Len(t, teams, 2)
	assert.NotContains(t, teams[0], "type", "the section names the type")
	assert.Equal(t, []any{map[string]any{"type": "customer", "id": "acme", "primary": true}}, teams[0]["parents"], "customer_id is the primary parent")
	assert.Equal(t, true, teams[0]["disable_content_logging"])
	assert.Equal(t, "gold", teams[0]["access_profile"])
	budgets := ConfigObjects(teams[0]["budgets"])
	require.Len(t, budgets, 1)
	assert.Equal(t, json.Number("12.50"), budgets[0]["max_limit"], "numbers keep their exact text")
	assert.NotContains(t, teams[0], "budget_id")
	assert.NotContains(t, teams[0], "business_unit_id")
	assert.Equal(t, map[string]any{"id": "solo", "name": "Solo"}, teams[1])

	listed := map[string]map[string]any{}
	for _, b := range ConfigObjects(gov["budgets"]) {
		listed[b["id"].(string)] = b
	}
	assert.Equal(t, "customer", listed["acme-monthly"]["owner_type"], "a customer's budget_id makes it the budget's owner")
	assert.Equal(t, "acme", listed["acme-monthly"]["owner_id"])
	assert.Equal(t, "team", listed["platform-daily"]["owner_type"], "a budget's team_id becomes its owner pair")
	assert.Equal(t, "platform", listed["platform-daily"]["owner_id"])
	assert.NotContains(t, listed["platform-daily"], "team_id")
	assert.NotContains(t, listed["ignored-budget"], "owner_type", "a team's budget_id was never applied, so it gives no ownership")
	assert.NotContains(t, listed["unit-budget"], "business_unit_id")
	assert.NotContains(t, listed["unit-budget"], "owner_type", "a listed budget's business_unit_id was never applied")

	keys := ConfigObjects(gov["virtual_keys"])
	assert.Equal(t, map[string]any{"type": "team", "id": "platform"}, keys[0]["owner"], "the first per-kind owner field wins, team before customer")
	assert.NotContains(t, keys[0], "team_id")
	assert.NotContains(t, keys[0], "customer_id")
	assert.Equal(t, map[string]any{"type": "customer", "id": "acme"}, keys[1]["owner"], "an owner pair becomes owner")
	assert.NotContains(t, keys[1], "owner_type")
	assert.NotContains(t, keys[2], "owner", "a key without an owner keeps none")

	all := strings.Join(notes, "\n")
	for _, dropped := range []string{"budget_id \"ignored-budget\"", "business_unit_id", "customer_id \"acme\""} {
		assert.Contains(t, all, dropped)
	}
	assert.Empty(t, RetiredConfigFields(map[string]any{"governance": gov}), "the converted file uses nothing retired")
}

// TestConvertConfigKeepsAnEmptySectionEmpty checks that an empty retired list becomes an empty section
// of its type, that a list the file never had gives no section, and that both still mean the same once
// the converted file is read.
func TestConvertConfigKeepsAnEmptySectionEmpty(t *testing.T) {
	gov, notes := convertGovernance(t, `{"teams": []}`)
	assert.Equal(t, map[string]any{"team": []any{}}, gov["entities"])
	assert.Empty(t, notes)

	converted, err := json.Marshal(map[string]any{"source_of_truth": "config.json", "governance": gov})
	require.NoError(t, err)
	var data ConfigData
	require.NoError(t, json.Unmarshal(converted, &data))
	assert.True(t, data.entitySectionPresent(schemas.EntityTypeTeam))
	assert.False(t, data.entitySectionPresent(schemas.EntityTypeCustomer))
}

// TestRetiredConfigFieldsNameEveryRetiredField checks that the boot check names each retired section
// and owner field a file still uses, and the converter command.
func TestRetiredConfigFieldsNameEveryRetiredField(t *testing.T) {
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"governance": `+retiredOrganizationJSON+`}`), &doc))
	assert.ElementsMatch(t, []string{
		"governance.teams", "governance.customers",
		"governance.virtual_keys[0].team_id", "governance.virtual_keys[0].customer_id",
		"governance.virtual_keys[1].owner_type", "governance.virtual_keys[1].owner_id",
		"governance.budgets[1].team_id", "governance.budgets[3].business_unit_id",
	}, RetiredConfigFields(doc))

	err := checkRetiredConfigFields(doc, "/app/config.json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/app/config.json")
	assert.Contains(t, err.Error(), "governance.teams")
	assert.Contains(t, err.Error(), ConvertConfigCommand)

	var current map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"governance": {"entities": {"team": [{"id": "t", "name": "T"}]},
		"virtual_keys": [{"id": "k", "name": "k", "owner": {"type": "team", "id": "t"}}]}}`), &current))
	assert.NoError(t, checkRetiredConfigFields(current, "config.json"), "a file in the current shape boots")
}

// TestConvertConfigRunsRegisteredSectionConverters checks that a converter a build registers runs
// after the built-in one, reports its retired fields to the boot check, and adds records through
// ConvertRecords, its budget_id owning the listed budget.
func TestConvertConfigRunsRegisteredSectionConverters(t *testing.T) {
	configSectionConvertersMu.Lock()
	saved := configSectionConverters
	configSectionConvertersMu.Unlock()
	t.Cleanup(func() {
		configSectionConvertersMu.Lock()
		configSectionConverters = saved
		configSectionConvertersMu.Unlock()
	})
	RegisterConfigSectionConverter(ConfigSectionConverter{
		Name: "units",
		Retired: func(doc map[string]any) []string {
			if gov, _ := doc["governance"].(map[string]any); gov != nil && gov["units"] != nil {
				return []string{"governance.units"}
			}
			return nil
		},
		Convert: func(doc map[string]any, note func(string, ...any)) error {
			gov, _ := doc["governance"].(map[string]any)
			ConvertRecords(gov, "units", "unit", nil, nil, note)
			return nil
		},
	})

	retired := `{"teams": [{"id": "t1", "name": "T1"}], "units": [{"id": "u1", "name": "U1", "budget_id": "b1", "colour": "red"}],
		"budgets": [{"id": "b1", "max_limit": 1, "reset_duration": "1d"}]}`
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"governance": `+retired+`}`), &doc))
	assert.Equal(t, []string{"governance.teams", "governance.units"}, RetiredConfigFields(doc), "built-in fields come first, then the registered ones")

	gov, notes := convertGovernance(t, retired)
	assert.Equal(t, map[string]any{
		"team": []any{map[string]any{"id": "t1", "name": "T1"}},
		"unit": []any{map[string]any{"id": "u1", "name": "U1"}},
	}, gov["entities"])
	assert.Equal(t, "unit", ConfigObjects(gov["budgets"])[0]["owner_type"])
	assert.Contains(t, strings.Join(notes, "\n"), "units: unit u1: dropped colour")
}

// TestRunConvertConfigWritesTheConvertedFile checks the -convert-config paths: stdout without -out,
// the named file with it, and the original kept as <in>.bak when the output is the input.
func TestRunConvertConfigWritesTheConvertedFile(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "config.json")
	original := []byte(`{"governance": {"teams": [{"id": "t1", "name": "T1"}]}}`)
	require.NoError(t, os.WriteFile(in, original, 0o600))

	var stdout, stderr bytes.Buffer
	require.NoError(t, RunConvertConfig(in, "", &stdout, &stderr))
	assert.Contains(t, stdout.String(), `"entities"`)

	out := filepath.Join(dir, "converted.json")
	require.NoError(t, RunConvertConfig(in, out, &stdout, &stderr))
	converted, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(converted), `"team": [`)

	require.NoError(t, RunConvertConfig(in, in, &stdout, &stderr))
	backup, err := os.ReadFile(in + ".bak")
	require.NoError(t, err)
	assert.Equal(t, original, backup, "writing over the input keeps the original")
	rewritten, err := os.ReadFile(in)
	require.NoError(t, err)
	assert.NotContains(t, string(rewritten), `"teams"`)

	assert.Error(t, RunConvertConfig(filepath.Join(dir, "missing.json"), "", &stdout, &stderr))
}

// TestConvertConfigArgsFindsTheFlags checks the forms of -convert-config and -out a binary reads
// before its own flag parsing.
func TestConvertConfigArgsFindsTheFlags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		in, out string
		ok      bool
	}{
		{[]string{"-convert-config", "a.json", "-out", "b.json"}, "a.json", "b.json", true},
		{[]string{"--convert-config=a.json"}, "a.json", "", true},
		{[]string{"-app-dir", "/data", "-out=b.json", "-convert-config", "a.json"}, "a.json", "b.json", true},
		{[]string{"-app-dir", "/data", "-port", "8080"}, "", "", false},
		{[]string{"-convert-config"}, "", "", false},
	} {
		in, out, ok := ConvertConfigArgs(tc.args)
		assert.Equal(t, tc.in, in, "%v", tc.args)
		assert.Equal(t, tc.out, out, "%v", tc.args)
		assert.Equal(t, tc.ok, ok, "%v", tc.args)
	}
}

// writeGovernanceConfig writes a config.json with a SQLite config store in dir and the given raw
// governance section.
func writeGovernanceConfig(t *testing.T, dir, governance string) {
	t.Helper()
	createConfigFile(t, dir, makeConfigDataWithProvidersAndDir(nil, dir))
	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var sections map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &sections))
	sections["governance"] = json.RawMessage(governance)
	data, err = json.MarshalIndent(sections, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// TestLoadConfigRefusesTheRetiredOrganization checks that boot fails on a file in the retired shape,
// naming the fields and the converter, before anything is written.
func TestLoadConfigRefusesTheRetiredOrganization(t *testing.T) {
	initTestLogger()
	dir := t.TempDir()
	writeGovernanceConfig(t, dir, retiredOrganizationJSON)
	_, err := LoadConfig(context.Background(), dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "governance.teams")
	assert.Contains(t, err.Error(), "-convert-config")
	_, statErr := os.Stat(filepath.Join(dir, "config.db"))
	assert.True(t, os.IsNotExist(statErr), "no config store is created for a file that cannot boot")
}

// storedOrganization reads what a boot wrote: every record with its parents, budget owners and key
// owners, as comparable strings.
func storedOrganization(t *testing.T, store configstore.ConfigStore) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	records, _, err := store.GetEntities(ctx, configstore.EntitiesQueryParams{WithLimits: true})
	require.NoError(t, err)
	links, err := store.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{})
	require.NoError(t, err)
	for _, r := range records {
		rateLimit := ""
		if r.RateLimit != nil {
			rateLimit = r.RateLimit.ID
		}
		dcl := "inherit"
		if r.DisableContentLogging != nil {
			dcl = map[bool]string{true: "off", false: "on"}[*r.DisableContentLogging]
		}
		out = append(out, "record "+r.EntityType+":"+r.ID+" "+r.Name+" rl="+rateLimit+" calendar="+map[bool]string{true: "yes", false: "no"}[r.CalendarAligned]+" content="+dcl)
	}
	for _, l := range links {
		out = append(out, "link "+l.ChildType+":"+l.ChildID+" in "+l.ParentType+":"+l.ParentID+" primary="+map[bool]string{true: "yes", false: "no"}[l.IsPrimary])
	}
	var budgets []tables.TableBudget
	require.NoError(t, store.DB().Order("id").Find(&budgets).Error)
	for _, b := range budgets {
		owner := ""
		if b.OwnerType != nil && b.OwnerID != nil {
			owner = *b.OwnerType + ":" + *b.OwnerID
		}
		out = append(out, "budget "+b.ID+" owner="+owner)
	}
	var keys []tables.TableVirtualKey
	require.NoError(t, store.DB().Order("id").Find(&keys).Error)
	for _, k := range keys {
		owner := ""
		if k.OwnerType != nil && k.OwnerID != nil {
			owner = *k.OwnerType + ":" + *k.OwnerID
		}
		out = append(out, "key "+k.ID+" owner="+owner)
	}
	sort.Strings(out)
	return out
}

// TestConvertedConfigLoadsTheSameRecords checks that a retired file, once converted, boots to the
// same records, links and owners as the file written by hand in the current shape.
func TestConvertedConfigLoadsTheSameRecords(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	current := `{
		"entities": {
			"customer": [{"id": "acme", "name": "Acme", "rate_limit_id": "acme-rl", "calendar_aligned": true}],
			"team": [
				{"id": "platform", "name": "Platform", "parents": [{"type": "customer", "id": "acme", "primary": true}],
					"budgets": [{"id": "platform-monthly", "max_limit": 12.50, "reset_duration": "1M"}], "disable_content_logging": true, "access_profile": "gold"},
				{"id": "solo", "name": "Solo"}
			]
		},
		"budgets": [
			{"id": "acme-monthly", "max_limit": 1000, "reset_duration": "1M", "owner_type": "customer", "owner_id": "acme"},
			{"id": "platform-daily", "max_limit": 5, "reset_duration": "1d", "owner_type": "team", "owner_id": "platform"},
			{"id": "ignored-budget", "max_limit": 1, "reset_duration": "1d"},
			{"id": "unit-budget", "max_limit": 1, "reset_duration": "1d"}
		],
		"rate_limits": [{"id": "acme-rl", "request_max_limit": 10, "request_reset_duration": "1m"}],
		"virtual_keys": [
			{"id": "vk-platform", "name": "platform", "value": "sk-bf-platform", "owner": {"type": "team", "id": "platform"}},
			{"id": "vk-acme", "name": "acme", "value": "sk-bf-acme", "owner": {"type": "customer", "id": "acme"}},
			{"id": "vk-free", "name": "free", "value": "sk-bf-free"}
		]
	}`
	written := createTempDir(t)
	writeGovernanceConfig(t, written, current)
	byHand, err := LoadConfig(ctx, written)
	require.NoError(t, err)
	defer byHand.Close(ctx)

	convertedDir := createTempDir(t)
	writeGovernanceConfig(t, convertedDir, retiredOrganizationJSON)
	path := filepath.Join(convertedDir, "config.json")
	var stdout, stderr bytes.Buffer
	require.NoError(t, RunConvertConfig(path, path, &stdout, &stderr))
	converted, err := LoadConfig(ctx, convertedDir)
	require.NoError(t, err)
	defer converted.Close(ctx)

	want := storedOrganization(t, byHand.ConfigStore)
	require.Contains(t, want, "link team:platform in customer:acme primary=yes")
	require.Contains(t, want, "key vk-platform owner=team:platform")
	assert.Equal(t, want, storedOrganization(t, converted.ConfigStore))
	_, declared := converted.LiveStore.Collections.Entities.Get(registry.EntityKey(schemas.EntityTypeTeam, "platform"))
	assert.True(t, declared, "the converted records reach the live store")
}
