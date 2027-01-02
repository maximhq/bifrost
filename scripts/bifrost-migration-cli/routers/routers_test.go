package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openConfigStore opens the SQLite config store at path as the gateway does, running every
// migration it has not run.
func openConfigStore(t *testing.T, path string) configstore.ConfigStore {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: path},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	return store
}

// openForWriting opens the SQLite file at path to seed it.
func openForWriting(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.New(sqlite.Config{DriverName: "sqlite", DSN: path}), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

// seedRule stores rule as an earlier release stored a rule it loaded: with its targets, and with
// the config hash of the file entry it came from.
func seedRule(t *testing.T, db *gorm.DB, rule tables.TableRoutingRule, fileEntry *tables.TableRoutingRule) {
	t.Helper()
	if fileEntry != nil {
		hash, err := configstore.GenerateRoutingRuleHash(*fileEntry)
		require.NoError(t, err)
		rule.ConfigHash = hash
	}
	targets := rule.Targets
	rule.Targets = nil
	require.NoError(t, db.Create(&rule).Error)
	for _, target := range targets {
		target.RuleID = rule.ID
		require.NoError(t, db.Create(&target).Error)
	}
}

func target(provider, model string, weight float64) tables.TableRoutingTarget {
	return tables.TableRoutingTarget{Provider: &provider, Model: &model, Weight: weight}
}

// configSchema compiles transports/config.schema.json, which the written config.json must meet.
func configSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(file), "..", "..", "..", "transports", "config.schema.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("config.schema.json", doc))
	schema, err := compiler.Compile("config.schema.json")
	require.NoError(t, err)
	return schema
}

// The rules a config.json declared and an earlier release stored. "simple" was declared without an
// id and stored under a random one; "dashboard" was made in the dashboard and is not in the file.
const storedSimpleID = "5f0c9a1e-77b2-4c3e-9d0a-1f2e3d4c5b6a"

const testConfigJSON = `{
  "$schema": "https://www.getbifrost.ai/schema",
  "client": {
    "enable_logging": true,
    "allowed_origins": ["*"]
  },
  "governance": {
    "budgets": [
      { "id": "budget-1", "max_limit": 10, "reset_duration": "1M" }
    ],
    "routing_rules": [
      {
        "id": "rr-support",
        "name": "support",
        "cel_expression": "headers[\"x-app\"] == \"support\"",
        "targets": [ { "provider": "openai", "model": "gpt-4o", "weight": 1 } ],
        "fallbacks": ["anthropic/claude-sonnet-4-5"],
        "priority": 0
      },
      {
        "name": "simple",
        "cel_expression": "complexity_tier == \"SIMPLE\"",
        "targets": [ { "provider": "openai", "model": "gpt-4o-mini", "weight": 1 } ],
        "priority": 1
      },
      {
        "id": "rr-complex",
        "name": "complex",
        "cel_expression": "complexity_tier == \"COMPLEX\"",
        "targets": [ { "provider": "anthropic", "model": "claude-opus-4-1", "weight": 1 } ],
        "priority": 2
      }
    ],
    "complexity_analyzer_config": {
      "keywords": { "simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"] }
    }
  },
  "model_routers": [
    {
      "id": "existing",
      "name": "Existing",
      "mode": "conditional",
      "targets": [ { "provider": "openai", "model": "gpt-4o-mini", "weight": 1 } ],
      "routing": { "enabled": true, "scope": "global", "priority": 0 }
    }
  ]
}
`

const testValuesYAML = `# Values for the production release.
image:
  tag: v1.0.0

bifrost:
  appDir: /app/data

  # Who may spend what.
  governance:
    budgets:
      - id: budget-1
        max_limit: 10
        reset_duration: 1M
    # Routing, before model routers.
    routingRules:
      - id: rr-support
        name: support
        cel_expression: headers["x-app"] == "support"
        targets:
          - provider: openai
            model: gpt-4o
            weight: 1
        fallbacks:
          - anthropic/claude-sonnet-4-5
        priority: 0
      - name: simple
        cel_expression: complexity_tier == "SIMPLE"
        targets:
          - provider: openai
            model: gpt-4o-mini
            weight: 1
        priority: 1
      - id: rr-complex
        name: complex
        cel_expression: complexity_tier == "COMPLEX"
        targets:
          - provider: anthropic
            model: claude-opus-4-1
            weight: 1
        priority: 2
    complexityAnalyzerConfig:
      keywords:
        simple_keywords: [hi]
        medium_keywords: [build]
        complex_keywords: [design a system]

  modelRouters:
    - id: existing
      name: Existing
      mode: conditional
      targets:
        - provider: openai
          model: gpt-4o-mini
          weight: 1
      routing:
        enabled: true
        scope: global
        priority: 0

  # Kept as it is.
  client:
    enableLogging: true
`

// newUpgradeFixture returns a config store an earlier release wrote: the rules the test file
// declares, one rule made in the dashboard, and a router already there, with the migration from
// rules to routers not run yet.
func newUpgradeFixture(t *testing.T) (dir, dbPath string) {
	t.Helper()
	ctx := context.Background()
	dir = t.TempDir()
	dbPath = filepath.Join(dir, "config.db")
	store := openConfigStore(t, dbPath)
	existing := &configstore.ModelRouter{ID: "existing", Name: "Existing", Mode: tables.ModelRouterModeConditional,
		Routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: 0}}
	require.NoError(t, store.CreateModelRouter(ctx, existing))
	require.NoError(t, store.SetModelRouterTargets(ctx, "existing", []tables.TableModelRouterTarget{{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1}}))
	require.NoError(t, store.Close(ctx))

	var file struct {
		Governance struct {
			RoutingRules []tables.TableRoutingRule `json:"routing_rules"`
		} `json:"governance"`
	}
	require.NoError(t, json.Unmarshal([]byte(testConfigJSON), &file))
	db := openForWriting(t, dbPath)
	for _, entry := range file.Governance.RoutingRules {
		entry := normalizeRule(entry)
		rule := entry
		if rule.ID == "" {
			rule.ID = storedSimpleID
		}
		seedRule(t, db, rule, &entry)
	}
	dashboard := tables.TableRoutingRule{ID: "rr-dashboard", Name: "dashboard", Scope: "global", CelExpression: `model == "o3"`, Priority: 3,
		Targets: []tables.TableRoutingTarget{target("openai", "o3-mini", 1)}}
	seedRule(t, db, dashboard, nil)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", configstore.RoutingRulesMigrationName).Error)
	return dir, dbPath
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func runRouters(t *testing.T, opts Options) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), opts, &out, &out), out.String())
	return out.String()
}

// fileRouters reads the model routers a written config.json declares.
func fileRouters(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var file struct {
		ModelRouters []map[string]any `json:"model_routers"`
	}
	require.NoError(t, json.Unmarshal(data, &file))
	return file.ModelRouters
}

// TestRunWritesTheRoutersTheUpgradeMakes runs the command on a config.json and its config store
// before the upgrade, then upgrades the store: every router in the written file is one the upgrade
// stored, with the same id, name, mode, routing, targets and fallbacks, the router already there
// moves where the upgrade moves it, and the file meets config.json's schema. Run again after the
// upgrade, it writes the same routers.
func TestRunWritesTheRoutersTheUpgradeMakes(t *testing.T) {
	ctx := context.Background()
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)

	report := runRouters(t, Options{ConfigPath: input})
	t.Log(report)
	output := filepath.Join(dir, "config.migrated.json")
	written, err := os.ReadFile(output)
	require.NoError(t, err)
	t.Log(string(written))
	original, err := os.ReadFile(input)
	require.NoError(t, err)
	assert.Equal(t, testConfigJSON, string(original), "the input file is not changed")

	var doc any
	require.NoError(t, json.Unmarshal(written, &doc))
	require.NoError(t, configSchema(t).Validate(doc), "the written config.json meets the schema:\n%s", written)
	assert.NotContains(t, string(written), "routing_rules")
	assert.NotContains(t, string(written), "complexity_analyzer_config")
	assert.Contains(t, string(written), "\"client\": {\n    \"enable_logging\": true,\n    \"allowed_origins\": [\"*\"]\n  },", "untouched sections keep their bytes")
	assert.Contains(t, string(written), `"budgets": [`, "the rest of governance is kept")
	assert.Contains(t, report, "REMOVE governance.routing_rules (3 rule(s))")
	assert.Contains(t, report, "1 rule(s) saved in the config store are not in this file")

	routers := fileRouters(t, written)
	require.NotEmpty(t, routers)
	assert.Equal(t, map[string]any{"previous_priority": float64(0)}, routers[0]["migration"])
	ids := make([]string, 0, len(routers))
	for _, router := range routers {
		ids = append(ids, router["id"].(string))
	}
	assert.ElementsMatch(t, []string{"existing", "rr-support", storedSimpleID}, ids, "the dashboard rule's router stays in the store only")

	store := openConfigStore(t, dbPath)
	defer store.Close(ctx)
	upgraded, err := store.GetModelRouters(ctx)
	require.NoError(t, err)
	byID := make(map[string]configstore.ModelRouter, len(upgraded))
	for _, router := range upgraded {
		byID[router.ID] = router
	}
	for _, router := range routers {
		id := router["id"].(string)
		stored, ok := byID[id]
		require.True(t, ok, "router %q is not one the upgrade stored", id)
		var declared configstore.ModelRouter
		data, err := json.Marshal(router)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &declared))
		assert.Equal(t, stored.Name, declared.Name, id)
		assert.Equal(t, tables.NormalizeModelRouterMode(stored.Mode), tables.NormalizeModelRouterMode(declared.Mode), id)
		assert.Equal(t, stored.Routing, declared.Routing, id)
		assert.ElementsMatch(t, describeTargets(stored.Targets), describeTargets(declared.Targets), id)
		if tables.NormalizeModelRouterMode(stored.Mode) == tables.ModelRouterModeClassifier {
			assert.Equal(t, stored.Keywords, declared.Keywords, id)
		}
	}
	assert.Equal(t, []string{storedSimpleID, "rr-complex"}, byID[storedSimpleID].Meta.RoutingRuleIDs, "the two tier rules share one router")

	again := filepath.Join(dir, "again.json")
	report = runRouters(t, Options{ConfigPath: input, OutPath: again})
	assert.Contains(t, report, "has been upgraded already")
	rewritten, err := os.ReadFile(again)
	require.NoError(t, err)
	assert.JSONEq(t, string(written), string(rewritten), "after the upgrade the same routers are written")
}

func describeTargets(targets []tables.TableModelRouterTarget) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		provider, model, key := "", "", ""
		if t.Provider != nil {
			provider = *t.Provider
		}
		if t.Model != nil {
			model = *t.Model
		}
		if t.KeyID != nil {
			key = *t.KeyID
		}
		weight, _ := json.Marshal(t.Weight)
		fallbacks := strings.Join(tables.RoutingFallbackStrings(t.ParsedFallbacks), ",")
		out = append(out, strings.Join([]string{t.Tier, provider, model, key, string(weight), fallbacks}, "|"))
	}
	return out
}

func TestFileOnlyGroupsOnlyPiecesOfOneChainedRule(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, `{"governance":{"routing_rules":[
		{"id":"r","name":"r","priority":0,"chain_rule":true,"cel_expression":"model == 'input' || complexity_tier == 'SIMPLE'","targets":[{"model":"middle","weight":1}]},
		{"id":"next","name":"next","priority":1,"chain_rule":true,"cel_expression":"model == 'middle'","targets":[{"model":"done","weight":1}]}
	]}}`)
	runRouters(t, Options{ConfigPath: input, FileOnly: true})
	data, err := os.ReadFile(filepath.Join(dir, "config.migrated.json"))
	require.NoError(t, err)
	routers := fileRouters(t, data)
	require.Len(t, routers, 3)
	for _, router := range routers[:2] {
		assert.Equal(t, map[string]any{"chain_group": "r"}, router["migration"])
		assert.NotContains(t, router, "meta")
	}
	assert.NotContains(t, routers[2], "migration")
}

// TestRunOnHelmValuesWritesWhatConfigJSONGets runs the command on a values file declaring what the
// config.json above declares, against the same store: it writes the same routers under
// bifrost.modelRouters, removes the two keys, and keeps every comment and blank line it does not
// remove.
func TestRunOnHelmValuesWritesWhatConfigJSONGets(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	configPath := filepath.Join(dir, "config.json")
	writeFile(t, configPath, testConfigJSON)
	valuesPath := filepath.Join(dir, "values.yaml")
	writeFile(t, valuesPath, testValuesYAML)

	runRouters(t, Options{ConfigPath: configPath, ConfigDB: dbPath})
	report := runRouters(t, Options{ValuesPath: valuesPath, ConfigDB: dbPath})
	t.Log(report)
	written, err := os.ReadFile(filepath.Join(dir, "values.migrated.yaml"))
	require.NoError(t, err)
	t.Log(string(written))
	fromConfig, err := os.ReadFile(filepath.Join(dir, "config.migrated.json"))
	require.NoError(t, err)

	var values struct {
		Bifrost struct {
			Governance   map[string]any   `yaml:"governance"`
			ModelRouters []map[string]any `yaml:"modelRouters"`
		} `yaml:"bifrost"`
	}
	require.NoError(t, yaml.Unmarshal(written, &values))
	assert.NotContains(t, values.Bifrost.Governance, "routingRules")
	assert.NotContains(t, values.Bifrost.Governance, "complexityAnalyzerConfig")
	assert.Contains(t, values.Bifrost.Governance, "budgets")

	valuesJSON, err := json.Marshal(values.Bifrost.ModelRouters)
	require.NoError(t, err)
	configJSON, err := json.Marshal(fileRouters(t, fromConfig))
	require.NoError(t, err)
	assert.JSONEq(t, string(configJSON), string(valuesJSON), "the values file gets the routers config.json gets")

	for _, kept := range []string{"# Values for the production release.", "# Who may spend what.", "# Kept as it is.", "image:\n  tag: v1.0.0\n\nbifrost:"} {
		assert.Contains(t, string(written), kept)
	}
	assert.NotContains(t, string(written), "# Routing, before model routers.", "the comment written on a removed key goes with it")
}

// TestRunReportsAndWritesNothingWhenItShouldNot covers the runs that write no file: a file with
// nothing to migrate, a dry run, --print, and --out naming the input.
func TestRunReportsAndWritesNothingWhenItShouldNot(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	output := filepath.Join(dir, "config.migrated.json")

	writeFile(t, input, `{"client": {"enable_logging": true}}`)
	report := runRouters(t, Options{ConfigPath: input})
	assert.Contains(t, report, "nothing to migrate")
	assert.NoFileExists(t, output)

	writeFile(t, input, testConfigJSON)
	report = runRouters(t, Options{ConfigPath: input, DryRun: true})
	assert.Contains(t, report, "dry run: nothing written")
	assert.Contains(t, report, "PLAN rule")
	assert.NoFileExists(t, output)

	var stdout, stderr bytes.Buffer
	require.NoError(t, Run(context.Background(), Options{ConfigPath: input, Print: true}, &stdout, &stderr))
	assert.NoFileExists(t, output)
	var printed []map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &printed), "stdout holds the routers alone:\n%s", stdout.String())
	assert.Len(t, printed, 2, "--print gives only the routers made from the file's rules")
	assert.Contains(t, stderr.String(), "PLAN rule", "the report goes to stderr")

	var out bytes.Buffer
	err := Run(context.Background(), Options{ConfigPath: input, ConfigDB: dbPath, OutPath: input}, &out, &out)
	require.ErrorContains(t, err, "is the input file")
	assert.NotContains(t, out.String(), "PLAN", "the output is refused before anything is read")
	written, readErr := os.ReadFile(input)
	require.NoError(t, readErr)
	assert.Equal(t, testConfigJSON, string(written))
}

// TestRunRemovesTierBoundaries pins that a file whose only removed key is a model router's
// tier_boundaries is written without it, with a REMOVE line, and without reading a config store,
// since it has no rules to match; with rules as well, the key goes with them.
func TestRunRemovesTierBoundaries(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "tiers.json")
	writeFile(t, input, `{
  "config_store": {"enabled": true, "type": "sqlite", "config": {"path": "`+filepath.Join(dir, "missing.db")+`"}},
  "model_routers": [
    {"id": "support", "name": "Support", "tier_boundaries": {"simple_medium": 0.2, "medium_complex": 0.4},
     "keywords": {"simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"]}}
  ]
}`)
	report := runRouters(t, Options{ConfigPath: input})
	assert.Contains(t, report, `REMOVE model_routers[0].tier_boundaries (model router "support")`)
	assert.NotContains(t, report, "config store:", "no rule needs the store")
	written, err := os.ReadFile(filepath.Join(dir, "tiers.migrated.json"))
	require.NoError(t, err)
	routers := fileRouters(t, written)
	require.Len(t, routers, 1)
	assert.NotContains(t, routers[0], "tier_boundaries")
	assert.Equal(t, "support", routers[0]["id"])

	withRules := filepath.Join(dir, "config.json")
	var file map[string]any
	require.NoError(t, json.Unmarshal([]byte(testConfigJSON), &file))
	declared, _ := file["model_routers"].([]any)
	require.NotEmpty(t, declared, "the fixture declares a router")
	first, _ := declared[0].(map[string]any)
	first["tier_boundaries"] = map[string]any{"simple_medium": 0.2, "medium_complex": 0.4}
	data, err := json.MarshalIndent(file, "", "  ")
	require.NoError(t, err)
	writeFile(t, withRules, string(data))
	report = runRouters(t, Options{ConfigPath: withRules, ConfigDB: dbPath})
	assert.Contains(t, report, "REMOVE model_routers[0].tier_boundaries")
	assert.Contains(t, report, "PLAN rule")
	written, err = os.ReadFile(filepath.Join(dir, "config.migrated.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(written), "tier_boundaries")
	assert.NotContains(t, string(written), "routing_rules")
}

// TestRunRefusesToWriteOverTheStore pins that --out cannot name the SQLite store, its write-ahead
// log or shared-memory file, or a link to either, also on a run that reads no store, while any
// other path is written.
func TestRunRefusesToWriteOverTheStore(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)
	before, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	link := filepath.Join(dir, "store-link.db")
	require.NoError(t, os.Symlink(dbPath, link))

	for _, out := range []string{dbPath, link, dbPath + "-wal"} {
		var report bytes.Buffer
		err := Run(context.Background(), Options{ConfigPath: input, OutPath: out}, &report, &report)
		require.ErrorContains(t, err, "a file of the config store", out)
	}

	// A file whose only removed key is a router's tier_boundaries reads no store, but --out still
	// cannot name the store's files, whether --config-db names the store or it is found next to
	// the file.
	tiers := filepath.Join(dir, "tiers.json")
	writeFile(t, tiers, `{"model_routers":[{"id":"support","name":"Support","tier_boundaries":{"simple_medium":0.2,"medium_complex":0.4},`+
		`"keywords":{"simple_keywords":["hi"],"medium_keywords":["build"],"complex_keywords":["design"]}}]}`)
	for _, opts := range []Options{{ConfigPath: tiers, ConfigDB: dbPath}, {ConfigPath: tiers}} {
		for _, out := range []string{dbPath, link, dbPath + "-wal", dbPath + "-shm"} {
			opts.OutPath = out
			var report bytes.Buffer
			err := Run(context.Background(), opts, &report, &report)
			require.ErrorContains(t, err, "a file of the config store", out)
		}
	}
	after, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the store is left as it was")

	runRouters(t, Options{ConfigPath: input, OutPath: filepath.Join(dir, "elsewhere.json")})
	assert.FileExists(t, filepath.Join(dir, "elsewhere.json"))
}

// TestRunWritesWithTheInputsPermissions pins that the written file gets the input's permissions,
// also over an existing file that has looser ones, since it holds the same settings and secrets.
func TestRunWritesWithTheInputsPermissions(t *testing.T) {
	dir, _ := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)
	require.NoError(t, os.Chmod(input, 0o600))
	output := filepath.Join(dir, "config.migrated.json")
	require.NoError(t, os.WriteFile(output, []byte("{}"), 0o644))
	require.NoError(t, os.Chmod(output, 0o644))

	runRouters(t, Options{ConfigPath: input})
	info, err := os.Stat(output)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".tmp", "no temporary file is left behind")
	}
}

// TestRunOnAStoreFromBeforeModelRouters pins that a store written by a release from before model
// routers, which has routing rules and no model_routers table, gets the routers the upgrade makes
// from them, not a file that drops the rules.
func TestRunOnAStoreFromBeforeModelRouters(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	db := openForWriting(t, dbPath)
	require.NoError(t, db.Migrator().DropTable(&tables.TableModelRouterTarget{}, &tables.TableModelRouter{}))
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)

	report := runRouters(t, Options{ConfigPath: input})
	assert.NotContains(t, report, "SKIP")
	written, err := os.ReadFile(filepath.Join(dir, "config.migrated.json"))
	require.NoError(t, err)
	ids := []string{}
	for _, router := range fileRouters(t, written) {
		ids = append(ids, router["id"].(string))
	}
	assert.ElementsMatch(t, []string{"existing", "rr-support", storedSimpleID}, ids)
}

// TestRunKeepsTheStoredRoutersOfAFileThatDeclaresNone pins that a file making config.json the source
// of truth without a model router list gets no list when the config store holds a router the list
// would leave out, which the gateway would then delete, and that it gets one otherwise.
func TestRunKeepsTheStoredRoutersOfAFileThatDeclaresNone(t *testing.T) {
	ctx := context.Background()
	cut := strings.Index(testConfigJSON, ",\n  \"model_routers\"")
	require.Positive(t, cut)
	withoutRouters := testConfigJSON[:cut] + "\n}\n"
	fileOwned := strings.Replace(withoutRouters, "{\n", "{\n  \"source_of_truth\": \"config.json\",\n", 1)
	writtenIDs := func(t *testing.T, path string) []string {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "routing_rules")
		ids := []string{}
		for _, router := range fileRouters(t, data) {
			ids = append(ids, router["id"].(string))
		}
		return ids
	}

	t.Run("config.json source of truth and a router made in the dashboard: no list", func(t *testing.T) {
		dir, dbPath := newUpgradeFixture(t)
		input := filepath.Join(dir, "config.json")
		writeFile(t, input, fileOwned)

		report := runRouters(t, Options{ConfigPath: input})
		output := filepath.Join(dir, "config.migrated.json")
		written, err := os.ReadFile(output)
		require.NoError(t, err)
		assert.NotContains(t, string(written), "model_routers", "a list would make the gateway delete the router made in the dashboard")
		assert.Empty(t, writtenIDs(t, output))
		assert.Contains(t, report, `KEEP the 2 router(s) above in the config store`)
		assert.Contains(t, report, `a list of these alone would make it delete "existing"`)

		var stdout, stderr bytes.Buffer
		require.NoError(t, Run(ctx, Options{ConfigPath: input, Print: true}, &stdout, &stderr))
		assert.Empty(t, stdout.String(), "--print gives nothing to paste")

		store := openConfigStore(t, dbPath)
		require.NoError(t, store.Close(ctx))
		again := filepath.Join(dir, "again.json")
		report = runRouters(t, Options{ConfigPath: input, OutPath: again})
		assert.Contains(t, report, "has been upgraded already")
		assert.Contains(t, report, `a list of these alone would make it delete "existing"`)
		rewritten, err := os.ReadFile(again)
		require.NoError(t, err)
		assert.Equal(t, string(written), string(rewritten), "after the upgrade the file is written the same")
	})

	t.Run("config.json source of truth with only routers made from rules: a list", func(t *testing.T) {
		dir, dbPath := newUpgradeFixture(t)
		db := openForWriting(t, dbPath)
		require.NoError(t, db.Where("router_id = ?", "existing").Delete(&tables.TableModelRouterTarget{}).Error)
		require.NoError(t, db.Where("id = ?", "existing").Delete(&tables.TableModelRouter{}).Error)
		input := filepath.Join(dir, "config.json")
		writeFile(t, input, fileOwned)

		report := runRouters(t, Options{ConfigPath: input})
		assert.NotContains(t, report, "KEEP")
		assert.ElementsMatch(t, []string{"rr-support", storedSimpleID}, writtenIDs(t, filepath.Join(dir, "config.migrated.json")))
	})

	t.Run("split: a list", func(t *testing.T) {
		dir, _ := newUpgradeFixture(t)
		input := filepath.Join(dir, "config.json")
		writeFile(t, input, withoutRouters)

		report := runRouters(t, Options{ConfigPath: input})
		assert.NotContains(t, report, "KEEP")
		assert.ElementsMatch(t, []string{"rr-support", storedSimpleID}, writtenIDs(t, filepath.Join(dir, "config.migrated.json")))
	})

	t.Run("Helm values with config.json as the source of truth: no list", func(t *testing.T) {
		dir, dbPath := newUpgradeFixture(t)
		start := strings.Index(testValuesYAML, "\n  modelRouters:")
		end := strings.Index(testValuesYAML, "\n  # Kept as it is.")
		require.True(t, start > 0 && end > start)
		values := strings.Replace(testValuesYAML[:start]+testValuesYAML[end:], "bifrost:\n", "bifrost:\n  sourceOfTruth: config.json\n", 1)
		input := filepath.Join(dir, "values.yaml")
		writeFile(t, input, values)

		report := runRouters(t, Options{ValuesPath: input, ConfigDB: dbPath})
		written, err := os.ReadFile(filepath.Join(dir, "values.migrated.yaml"))
		require.NoError(t, err)
		assert.NotContains(t, string(written), "modelRouters")
		assert.NotContains(t, string(written), "routingRules")
		assert.Contains(t, report, `add no bifrost.modelRouters to the file`)
	})
}

// TestRunTellsHowToRollBack pins the steps printed after a file is written: with a config store,
// back it up before the new version first starts, since that start changes it, and restore it with
// no gateway running; without one, the input file is all a rollback needs.
func TestRunTellsHowToRollBack(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)
	output := filepath.Join(dir, "config.migrated.json")
	values := filepath.Join(dir, "values.yaml")
	writeFile(t, values, testValuesYAML)
	valuesOut := filepath.Join(dir, "values.migrated.yaml")

	assert.Contains(t, runRouters(t, Options{ConfigPath: input}), "next:\n"+
		"  1. diff "+input+" "+output+"\n"+
		"  2. stop the gateway, and back up its config store (copy "+dbPath+", and its -wal and -shm files if there are any): the new version changes it when it first starts\n"+
		"  3. put "+output+" in its place as config.json and start the new version\n"+
		"     To roll back, stop the new version, restore that backup and "+input+", and start the current version.\n")

	assert.Contains(t, runRouters(t, Options{ValuesPath: values, ConfigDB: dbPath}), "next:\n"+
		"  1. diff "+values+" "+valuesOut+"\n"+
		"  2. back up the config store: the new version changes it when it first starts\n"+
		"     (SQLite: copy config.db with its -wal and -shm files while no gateway pod runs; Postgres: pg_dump)\n"+
		"  3. helm upgrade <release> <chart> --version <new chart version> -f "+valuesOut+"\n"+
		"     The new values need the new chart. To roll back, scale the gateway to 0 pods, restore that backup,\n"+
		"     and run helm rollback <release>.\n")

	assert.Contains(t, runRouters(t, Options{ConfigPath: input, FileOnly: true}), "next:\n"+
		"  1. diff "+input+" "+output+"\n"+
		"  2. stop the gateway, and keep "+input+" for a rollback to the current version\n"+
		"  3. put "+output+" in its place as config.json and start the new version\n")
}

// TestRunPrintTellsWhatToDoByHand pins the steps --print ends its report with: it prints only the
// new routers, so the priorities the MOVE lines give and the keys the REMOVE lines name are set by
// hand, and stdout holds the routers alone.
func TestRunPrintTellsWhatToDoByHand(t *testing.T) {
	dir, _ := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)

	t.Run("with a router to move", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		require.NoError(t, Run(context.Background(), Options{ConfigPath: input, Print: true}, &stdout, &stderr))
		var printed []map[string]any
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &printed), "stdout holds the routers alone:\n%s", stdout.String())
		assert.Contains(t, stderr.String(), `MOVE router "existing": priority 0 -> 4`)
		assert.True(t, strings.HasSuffix(stderr.String(), "\nnext, by hand in "+input+":\n"+
			"  - add the routers printed on stdout to model_routers\n"+
			"  - give each router a MOVE line names the priority it gives, which the routers added need free\n"+
			"  - on each moved router set migration.previous_priority to its old file priority to preserve dashboard edits\n"+
			"  - remove the keys the REMOVE lines name\n"), stderr.String())
	})

	t.Run("with none", func(t *testing.T) {
		simple := filepath.Join(dir, "simple.json")
		writeFile(t, simple, `{"governance": {"routing_rules": [{"id": "rr-1", "name": "a", "cel_expression": "model == \"x\"", "targets": [{"provider": "openai", "model": "gpt-4o", "weight": 1}]}]}}`)
		var stdout, stderr bytes.Buffer
		require.NoError(t, Run(context.Background(), Options{ConfigPath: simple, FileOnly: true, Print: true}, &stdout, &stderr))
		assert.True(t, strings.HasSuffix(stderr.String(), "\nnext, by hand in "+simple+":\n"+
			"  - add the routers printed on stdout to model_routers\n"+
			"  - remove the keys the REMOVE lines name\n"), stderr.String())
	})
}

// TestParseOptions pins the flag combinations the command refuses.
func TestParseOptions(t *testing.T) {
	var sink bytes.Buffer
	_, err := ParseOptions(nil, &sink)
	require.ErrorContains(t, err, "pass --config")
	_, err = ParseOptions([]string{"--config", "a.json", "--values", "b.yaml"}, &sink)
	require.ErrorContains(t, err, "not both")
	_, err = ParseOptions([]string{"--config", "a.json", "--file-only", "--config-db", "x.db"}, &sink)
	require.ErrorContains(t, err, "--file-only")
	opts, err := ParseOptions([]string{"--values", "v.yaml", "--config-db", "postgres://u@h/db", "--dry-run"}, &sink)
	require.NoError(t, err)
	assert.Equal(t, Options{ValuesPath: "v.yaml", ConfigDB: "postgres://u@h/db", DryRun: true}, opts)
	assert.Equal(t, "dir/values.migrated.yaml", migratedPath("dir/values.yaml"))
}

func TestRunMigratesRoutingRoles(t *testing.T) {
	const roles = `[{"name":"editor","dac":"all-data","entity_dac":{"RoutingRules":"team-data","Logs":"own-data"},"permissions":[{"resource":"RoutingRules","operation":"Update"},{"resource":"Routers","operation":"View"},{"resource":"RoutingRules","operation":"View"},{"resource":"Logs","operation":"View"}]}]`
	const want = `[{"name":"editor","dac":"all-data","entity_dac":{"Routers":"team-data","Logs":"own-data"},"permissions":[{"resource":"Routers","operation":"Update"},{"resource":"Routers","operation":"View"},{"resource":"Logs","operation":"View"}]}]`
	for _, helm := range []bool{false, true} {
		dir := t.TempDir()
		input := filepath.Join(dir, "config.json")
		opts := Options{ConfigPath: input}
		content := `{"governance":{"roles":` + roles + `}}`
		if helm {
			input = filepath.Join(dir, "values.yaml")
			opts = Options{ValuesPath: input}
			content = "bifrost:\n  governance:\n    roles: " + roles + "\n  # keep this\n  sourceOfTruth: config.json\n"
		}
		writeFile(t, input, content)
		opts.DryRun = true
		require.Contains(t, runRouters(t, opts), "editor")
		require.NoFileExists(t, migratedPath(input))
		opts.DryRun = false
		opts.Print = true
		var stdout, stderr bytes.Buffer
		require.NoError(t, Run(context.Background(), opts, &stdout, &stderr))
		require.Empty(t, stdout.String())
		require.Contains(t, stderr.String(), "team-data")
		opts.Print = false
		runRouters(t, opts)
		written, err := os.ReadFile(migratedPath(input))
		require.NoError(t, err)
		if helm {
			require.YAMLEq(t, strings.Replace(content, roles, want, 1), string(written))
			require.Contains(t, string(written), "# keep this")
			opts.ValuesPath = migratedPath(input)
		} else {
			require.JSONEq(t, strings.Replace(content, roles, want, 1), string(written))
			opts.ConfigPath = migratedPath(input)
		}
		require.Contains(t, runRouters(t, opts), "nothing to migrate")
	}
}

// The CLI and the Enterprise database migration choose scopes using the
// grants held before the merge, including inherited role defaults.
func TestRunRoleScopesWithStoredRules(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "roles.json")
	const roles = `"roles": [
  {"name":"rules only","dac":"team-data","entity_dac":{"Routers":"all-data"},
   "permissions":[{"resource":"RoutingRules","operation":"View"}]},
  {"name":"both","entity_dac":{"RoutingRules":"team-data","Routers":"business-unit-data"},
   "permissions":[{"resource":"RoutingRules","operation":"View"},{"resource":"Routers","operation":"View"}]},
  {"name":"routers only","entity_dac":{"RoutingRules":"own-data","Routers":"customer-data"},
   "permissions":[{"resource":"Routers","operation":"View"}]},
  {"name":"inherited","dac":"own-data","entity_dac":{"RoutingRules":"all-data"},
   "permissions":[{"resource":"RoutingRules","operation":"View"},{"resource":"Routers","operation":"View"}]}
 ],`
	writeFile(t, input, strings.Replace(testConfigJSON, `"budgets":`, roles+`"budgets":`, 1))
	report := runRouters(t, Options{ConfigPath: input, ConfigDB: dbPath})
	require.Contains(t, report, "PLAN rule")
	migrated, err := os.ReadFile(migratedPath(input))
	require.NoError(t, err)
	require.NotContains(t, string(migrated), "RoutingRules")
	doc, err := parseJSONDocument(migrated)
	require.NoError(t, err)
	require.Len(t, doc.decl.roles, 4)
	for i, want := range []string{"team-data", "own-data", "customer-data", "own-data"} {
		role := doc.decl.roles[i]
		require.Len(t, role.Permissions, 1)
		require.Equal(t, "Routers", role.Permissions[0].Resource)
		got, ok := role.EntityDAC["Routers"]
		if !ok {
			got = role.DAC
		}
		require.Equal(t, want, got, role.Name)
	}
}
