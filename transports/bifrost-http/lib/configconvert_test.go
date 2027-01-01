package lib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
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

// TestRetiredConfigFieldsNameEveryRetiredField checks that every retired section and owner field a
// file still uses is found.
func TestRetiredConfigFieldsNameEveryRetiredField(t *testing.T) {
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"governance": `+retiredOrganizationJSON+`}`), &doc))
	assert.ElementsMatch(t, []string{
		"governance.teams", "governance.customers",
		"governance.virtual_keys[0].team_id", "governance.virtual_keys[0].customer_id",
		"governance.virtual_keys[1].owner_type", "governance.virtual_keys[1].owner_id",
		"governance.budgets[1].team_id", "governance.budgets[3].business_unit_id",
	}, RetiredConfigFields(doc))

	var current map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"governance": {"entities": {"team": [{"id": "t", "name": "T"}]},
		"virtual_keys": [{"id": "k", "name": "k", "owner": {"type": "team", "id": "t"}}]}}`), &current))
	assert.Empty(t, RetiredConfigFields(current), "a file in the current shape uses nothing retired")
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

// warningLogger keeps what was logged at Warn.
type warningLogger struct {
	schemas.Logger
	warnings []string
}

// Warn keeps the message.
func (l *warningLogger) Warn(format string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

// captureWarnings routes the package's warnings to the returned logger for the test.
func captureWarnings(t *testing.T) *warningLogger {
	t.Helper()
	initTestLogger()
	saved := logger
	l := &warningLogger{Logger: saved}
	SetLogger(l)
	t.Cleanup(func() { SetLogger(saved) })
	return l
}

// TestLoadConfigLoadsTheRetiredOrganization checks that a file in the retired shape boots to the same
// records, links and owners as its converted form, leaves the file alone, warns once naming what it
// converted and dropped, and hands the converted document to whoever reads the file again.
func TestLoadConfigLoadsTheRetiredOrganization(t *testing.T) {
	warnings := captureWarnings(t)
	ctx := context.Background()
	load := func(convert bool) (*Config, string) {
		dir := createTempDir(t)
		writeGovernanceConfig(t, dir, retiredOrganizationJSON)
		path := filepath.Join(dir, "config.json")
		if convert {
			var stdout, stderr bytes.Buffer
			require.NoError(t, RunConvertConfig(path, path, &stdout, &stderr))
		}
		config, err := LoadConfig(ctx, dir)
		require.NoError(t, err)
		t.Cleanup(func() { config.Close(ctx) })
		return config, path
	}
	converted, _ := load(true)
	warnings.warnings = nil
	retired, path := load(false)
	assert.Equal(t, storedOrganization(t, converted.ConfigStore), storedOrganization(t, retired.ConfigStore))

	var deprecations []string
	for _, w := range warnings.warnings {
		if strings.Contains(w, "deprecated fields") {
			deprecations = append(deprecations, w)
		}
	}
	require.Len(t, deprecations, 1)
	for _, want := range []string{"governance.teams", "governance.customers", "governance.virtual_keys[0].team_id", "ignored-budget", ConvertConfigCommand} {
		assert.Contains(t, deprecations[0], want)
	}

	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), `"teams"`, "the file is not rewritten")
	var reread map[string]any
	require.NoError(t, json.Unmarshal([]byte(retired.GetRawConfigString()), &reread))
	assert.Empty(t, RetiredConfigFields(reread))
}

// TestRetiredConfigKeepsDashboardEdits checks that a row stored under the hash of the retired shape
// keeps its dashboard edits while the file stays as it was, in the retired shape and once converted,
// that a real change to the file still applies, and that a file that is the source of truth wins.
func TestRetiredConfigKeepsDashboardEdits(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	const file = `{
		"customers": [{"id": "acme", "name": "Acme", "budget_id": "acme-monthly"}],
		"teams": [{"id": "platform", "name": "Platform", "customer_id": "acme", "budgets": [{"id": "pb", "max_limit": 12, "reset_duration": "1M"}]}],
		"budgets": [{"id": "acme-monthly", "max_limit": 1000, "reset_duration": "1M"}, {"id": "daily", "max_limit": 5, "reset_duration": "1d", "team_id": "platform"}]
	}`
	boot := func(dir, governance string, top map[string]any) {
		writeGovernanceConfig(t, dir, governance)
		path := filepath.Join(dir, "config.json")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		for k, v := range top {
			doc[k] = v
		}
		data, err = json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		config, err := LoadConfig(ctx, dir)
		require.NoError(t, err)
		config.Close(ctx)
	}
	// edited boots the file, then leaves the rows as a dashboard edit made before the upgrade does.
	edited := func() string {
		dir := createTempDir(t)
		boot(dir, file, nil)
		withStore(t, dir, func(store configstore.ConfigStore) {
			for id, e := range map[string]configstore.EntityConfig{
				"acme": {Type: "customer", ID: "acme", Name: "Acme"},
				"platform": {Type: "team", ID: "platform", Name: "Platform", Parents: []configstore.EntityParentConfig{{Type: "customer", ID: "acme", Primary: true}},
					Budgets: []tables.TableBudget{{ID: "pb"}}},
			} {
				listed := map[string][]string{"acme": {"acme-monthly"}}[id]
				hashes, err := configstore.RetiredEntityHashes(e, listed)
				require.NoError(t, err)
				require.NoError(t, store.DB().Model(&tables.TableEntity{EntityType: e.Type, ID: id}).
					UpdateColumns(map[string]any{"name": e.Name + " (edited)", "config_hash": hashes[1]}).Error)
			}
			hash, err := configstore.GenerateBudgetHash(tables.TableBudget{ID: "daily", MaxLimit: 5, ResetDuration: "1d"})
			require.NoError(t, err)
			require.NoError(t, store.DB().Model(&tables.TableBudget{ID: "daily"}).UpdateColumns(map[string]any{"max_limit": 77, "config_hash": hash}).Error)
		})
		return dir
	}
	state := func(dir string) []string {
		var out []string
		withStore(t, dir, func(store configstore.ConfigStore) {
			for _, r := range [][2]string{{"customer", "acme"}, {"team", "platform"}} {
				e, err := store.GetEntity(ctx, r[0], r[1])
				require.NoError(t, err)
				out = append(out, e.Name)
			}
			var b tables.TableBudget
			require.NoError(t, store.DB().First(&b, "id = ?", "daily").Error)
			out = append(out, strconv.FormatFloat(b.MaxLimit, 'f', -1, 64))
		})
		return out
	}
	kept := []string{"Acme (edited)", "Platform (edited)", "77"}

	dir := edited()
	boot(dir, file, nil)
	assert.Equal(t, kept, state(dir), "an unchanged file keeps the edits")
	boot(dir, file, nil)
	assert.Equal(t, kept, state(dir), "and keeps them on the boots after")
	converted, _, err := ConvertConfig([]byte(`{"governance": ` + file + `}`))
	require.NoError(t, err)
	var doc struct{ Governance json.RawMessage }
	require.NoError(t, json.Unmarshal(converted, &doc))
	boot(dir, string(doc.Governance), nil)
	assert.Equal(t, kept, state(dir), "converting the file is not a change")
	boot(dir, strings.Replace(strings.Replace(file, `"Platform"`, `"Platform 2"`, 1), `"max_limit": 5`, `"max_limit": 6`, 1), nil)
	assert.Equal(t, []string{"Acme (edited)", "Platform 2", "6"}, state(dir), "a changed entry applies, and only it")

	dir = edited()
	boot(dir, file, map[string]any{"source_of_truth": "config.json"})
	assert.Equal(t, []string{"Acme", "Platform", "5"}, state(dir))
}

// withStore opens the SQLite config store a boot left in dir.
func withStore(t *testing.T, dir string, use func(configstore.ConfigStore)) {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")}}, logger)
	require.NoError(t, err)
	defer store.Close(context.Background())
	use(store)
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

// TestConfigSchemaAcceptsTheRetiredOrganization checks that config.schema.json accepts a file in the
// retired shape, marks each retired field deprecated and still refuses a key with two owners.
func TestConfigSchemaAcceptsTheRetiredOrganization(t *testing.T) {
	schema := loadLocalSchema(t)
	validate := func(key string) error {
		return ValidateConfigSchema([]byte(`{"governance": {
			"customers": [{"id": "acme", "name": "Acme", "budget_id": "b1", "rate_limit_id": "r1"}],
			"teams": [{"id": "platform", "name": "Platform", "customer_id": "acme", "source_id": "grp", "disable_content_logging": true}],
			"business_units": [{"id": "emea", "name": "EMEA", "budgets": [{"id": "b4", "max_limit": 1, "reset_duration": "1M"}], "team_ids": ["platform"]}],
			"budgets": [
				{"id": "b1", "max_limit": 1, "reset_duration": "1M"},
				{"id": "b2", "max_limit": 1, "reset_duration": "1M", "team_id": "platform"},
				{"id": "b3", "max_limit": 1, "reset_duration": "1M", "customer_id": "acme"}
			],
			"rate_limits": [{"id": "r1", "request_max_limit": 1, "request_reset_duration": "1h"}],
			"virtual_keys": [`+key+`]
		}}`), schema)
	}
	for _, owner := range []string{`"team_id": "platform"`, `"customer_id": "acme"`, `"business_unit_id": "emea"`, `"team_id": "platform", "customer_id": ""`} {
		require.NoError(t, validate(`{"id": "k", "name": "k", "value": "sk-bf-k", `+owner+`}`), owner)
	}
	require.Error(t, validate(`{"id": "k", "name": "k", "value": "sk-bf-k", "team_id": "platform", "customer_id": "acme"}`))

	var doc map[string]any
	require.NoError(t, json.Unmarshal(schema, &doc))
	governance := doc["properties"].(map[string]any)["governance"].(map[string]any)["properties"].(map[string]any)
	for _, section := range []string{"teams", "customers", "business_units"} {
		assert.Equal(t, true, governance[section].(map[string]any)["deprecated"], section)
	}
	for section, fields := range map[string][]string{
		"virtual_keys": {"team_id", "customer_id", "business_unit_id"},
		"budgets":      {"team_id", "customer_id", "business_unit_id"},
	} {
		properties := governance[section].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
		for _, field := range fields {
			assert.Equal(t, true, properties[field].(map[string]any)["deprecated"], "%s.%s", section, field)
		}
	}
}

// TestHelmRendersTheRetiredOrganization renders the chart with values in the retired shape and checks
// that they reach config.json under the names the gateway converts.
func TestHelmRendersTheRetiredOrganization(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	render := func(key string) ([]byte, error) {
		values := filepath.Join(t.TempDir(), "values.yaml")
		require.NoError(t, os.WriteFile(values, []byte(`
image: {tag: v1}
bifrost:
  encryptionKey: test-encryption-key
  governance:
    budgets:
      - {id: b1, max_limit: 10, reset_duration: 1M, team_id: platform}
      - {id: b2, max_limit: 10, reset_duration: 1M, customer_id: acme}
      - {id: b3, max_limit: 10, reset_duration: 1M, business_unit_id: emea}
    customers: [{id: acme, name: Acme}]
    teams: [{id: platform, name: Platform, customer_id: acme}]
    businessUnits: [{id: emea, name: EMEA, teamIds: [platform]}]
    virtualKeys:
      - `+key+`
`), 0o600))
		return exec.Command(helm, "template", "x", filepath.Join(repoRoot(t), "helm-charts", "bifrost"), "-f", values).CombinedOutput()
	}
	for _, owner := range []string{"team_id: platform", "customer_id: acme", "business_unit_id: emea"} {
		out, err := render("{id: k, name: k, value: sk-bf-k, " + owner + "}")
		require.NoError(t, err, "%s", out)
		start := bytes.Index(out, []byte(`"governance":`))
		require.Positive(t, start)
		var governance map[string]any
		require.NoError(t, json.NewDecoder(bytes.NewReader(out[start+len(`"governance":`):])).Decode(&governance))

		field, id, _ := strings.Cut(owner, ": ")
		key := governance["virtual_keys"].([]any)[0].(map[string]any)
		assert.Equal(t, id, key[field])
		assert.Equal(t, "acme", governance["teams"].([]any)[0].(map[string]any)["customer_id"])
		assert.Len(t, governance["customers"], 1)
		assert.Equal(t, []any{"platform"}, governance["business_units"].([]any)[0].(map[string]any)["team_ids"])
		assert.Equal(t, "platform", governance["budgets"].([]any)[0].(map[string]any)["team_id"])
		assert.NotEmpty(t, RetiredConfigFields(map[string]any{"governance": governance}), "the gateway converts these")
	}
	_, err = render("{id: k, name: k, value: sk-bf-k, team_id: platform, customer_id: acme}")
	require.Error(t, err, "a key has one owner")
}
