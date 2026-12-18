package logstore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetObjectTags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { activeObjectTags.Store(nil) })
}

func fullLogRow() *Log {
	s := func(v string) *string { return &v }
	return &Log{
		Provider:         "openai",
		Model:            "gpt-4o",
		Status:           "success",
		Object:           "chat.completion",
		VirtualKeyID:     s("vk_1"),
		VirtualKeyName:   s("Prod key (EU)"),
		SelectedKeyID:    "sk_1",
		RoutingRuleID:    s("rr_1"),
		ModelRouterID:    s("mr_1"),
		TeamID:           s("team_1"),
		BusinessUnitID:   s("bu_1"),
		Stream:           false,
		Timestamp:        time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		ContentSummary:   "hi",
		SelectedKeyName:  "primary",
		RoutingRuleName:  s("rule"),
		CustomerName:     s("Acme & Co"),
		BusinessUnitName: s("R&D"),
	}
}

func TestObjectTags_DefaultsMatchFixedSet(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(nil, nil))

	assert.Equal(t, map[string]string{
		"provider": "openai", "model": "gpt-4o", "status": "success", "object_type": "chat.completion",
		"virtual_key_id": "vk_1", "selected_key_id": "sk_1", "model_router_id": "mr_1",
		"stream": "false", "has_error": "false", "date": "2026-12-02",
	}, BuildTags(fullLogRow()))

	mcp := BuildMCPToolTags(&MCPToolLog{ToolName: "search", ServerLabel: "web", Status: "error", Timestamp: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
	assert.Equal(t, map[string]string{"tool_name": "search", "server_label": "web", "status": "error", "has_error": "true", "date": "2026-12-02"}, mcp)

	agent := BuildAgentLogTags(&AgentLog{AgentName: "planner", Operation: "send", RecordKind: "call", Status: "success", Timestamp: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
	assert.Equal(t, map[string]string{"agent_name": "planner", "operation": "send", "record_kind": "call", "status": "success", "has_error": "false", "date": "2026-12-02"}, agent)

	relay := BuildRelayLogTags(&RelayLog{RelayName: "github", Kind: "call", Status: "success", Timestamp: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
	assert.Equal(t, map[string]string{"relay_name": "github", "kind": "call", "status": "success", "has_error": "false", "date": "2026-12-02"}, relay)
}

func TestObjectTags_CustomTable(t *testing.T) {
	resetObjectTags(t)
	t.Setenv("BIFROST_TEST_TAG_ENV", "prod")
	var cfg tables.ObjectStorageTags
	require.NoError(t, json.Unmarshal([]byte(`{
		"logs": [
			{"key": "provider", "field": "provider"},
			{"key": "llm_model", "field": "model"},
			{"key": "vk", "field": "virtual_key_name"},
			{"key": "bu", "field": "business_unit_name"},
			{"key": "team", "value": "platform"},
			{"key": "env", "value": "env.BIFROST_TEST_TAG_ENV"}
		]
	}`), &cfg))
	require.NoError(t, ValidateObjectStorageTags(cfg))
	require.NoError(t, ApplyObjectStorageTags(cfg, nil))

	assert.Equal(t, map[string]string{
		"provider": "openai", "llm_model": "gpt-4o", "vk": "Prod key _EU_", "bu": "R_D",
		"team": "platform", "env": "prod",
	}, BuildTags(fullLogRow()))
	// Tables left out keep their defaults.
	assert.Contains(t, BuildMCPToolTags(&MCPToolLog{ToolName: "search", Timestamp: time.Now()}), "tool_name")
}

func TestObjectTags_EmptyTableWritesNoTags(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{tables.ObjectTagTableLogs: {}}, nil))
	assert.Empty(t, BuildTags(fullLogRow()))
}

func TestObjectTags_FieldValueLeftOffWhenEmpty(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(nil, nil))
	tags := BuildTags(&Log{Provider: "openai", Status: "success", Timestamp: time.Now()})
	assert.NotContains(t, tags, "virtual_key_id")
	assert.NotContains(t, tags, "model_router_id")
}

func TestObjectTags_Validation(t *testing.T) {
	field := func(key, f string) tables.ObjectStorageTagSpec {
		return tables.ObjectStorageTagSpec{Key: key, Field: f}
	}
	value := func(key, v string) tables.ObjectStorageTagSpec {
		return tables.ObjectStorageTagSpec{Key: key, Value: schemas.NewSecretVar(v)}
	}
	eleven := make([]tables.ObjectStorageTagSpec, 11)
	for i := range eleven {
		eleven[i] = value(string(rune('a'+i)), "x")
	}
	longKey := make([]byte, 129)
	for i := range longKey {
		longKey[i] = 'k'
	}

	cases := []struct {
		name string
		cfg  tables.ObjectStorageTags
		want string
	}{
		{"unknown table", tables.ObjectStorageTags{"traces": nil}, "unknown table"},
		{"too many tags", tables.ObjectStorageTags{"logs": eleven}, "the limit is 10"},
		{"empty key", tables.ObjectStorageTags{"logs": {field("", "provider")}}, "has no key"},
		{"long key", tables.ObjectStorageTags{"logs": {value(string(longKey), "x")}}, "the limit is 128"},
		{"bad key char", tables.ObjectStorageTags{"logs": {value("cost#center", "x")}}, "contains '#'"},
		{"aws prefix", tables.ObjectStorageTags{"logs": {value("AWS:team", "x")}}, "reserved by AWS"},
		{"duplicate key", tables.ObjectStorageTags{"logs": {field("p", "provider"), field("p", "model")}}, "more than once"},
		{"field and value", tables.ObjectStorageTags{"logs": {{Key: "p", Field: "provider", Value: schemas.NewSecretVar("x")}}}, "set one"},
		{"neither", tables.ObjectStorageTags{"logs": {{Key: "p"}}}, "needs a field or a value"},
		{"unknown field", tables.ObjectStorageTags{"logs": {field("p", "tool_name")}}, `unknown field "tool_name"`},
		{"bad value char", tables.ObjectStorageTags{"logs": {value("team", "a,b")}}, "contains ','"},
		{"unset env", tables.ObjectStorageTags{"logs": {value("env", "env.BIFROST_TEST_TAG_UNSET")}}, "env.BIFROST_TEST_TAG_UNSET is not set"},
		{"vault", tables.ObjectStorageTags{"logs": {{Key: "v", Value: &schemas.SecretVar{SecretType: schemas.SecretTypeVault, Val: "x"}}}}, "vault references"},
		{"supplementary key over the UTF-16 limit", tables.ObjectStorageTags{"logs": {value(strings.Repeat("\U00010400", 65), "x")}}, "the limit is 128"},
		{"supplementary value over the UTF-16 limit", tables.ObjectStorageTags{"logs": {value("team", strings.Repeat("\U00010400", 129))}}, "the limit is 256"},
		{"keys sharing an Azure metadata name", tables.ObjectStorageTags{"logs": {value("a.b", "x"), value("a_b", "y")}}, `"a_b" and "a.b" become the same Azure metadata name`},
		{"keys differing only in case", tables.ObjectStorageTags{"logs": {value("team", "x"), value("Team", "y")}}, `"Team" and "team" become the same Azure metadata name`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateObjectStorageTags(tc.cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestObjectTags_LengthsCountUTF16Positions(t *testing.T) {
	require.NoError(t, ValidateObjectStorageTags(tables.ObjectStorageTags{"logs": {
		{Key: strings.Repeat("\U00010400", 64), Value: schemas.NewSecretVar(strings.Repeat("\U00010400", 128))},
		{Key: strings.Repeat("中", 128), Value: schemas.NewSecretVar(strings.Repeat("中", 256))},
	}}), "64 supplementary letters fill a key and 256 BMP letters fill a value")

	assert.Equal(t, strings.Repeat("中", 100), sanitizeObjectTagValue(strings.Repeat("中", 100)), "a value within the limit is not cut")
	assert.Equal(t, strings.Repeat("中", 256), sanitizeObjectTagValue(strings.Repeat("中", 300)), "BMP letters take one position each")
	assert.Equal(t, strings.Repeat("\U00010400", 128), sanitizeObjectTagValue(strings.Repeat("\U00010400", 200)), "supplementary letters take two")
	assert.Equal(t, strings.Repeat("a", 255), sanitizeObjectTagValue(strings.Repeat("a", 255)+"\U00010400"), "a letter that would straddle the limit is dropped whole")
}

func TestObjectTags_ApplyToleratesUnsetEnv(t *testing.T) {
	resetObjectTags(t)
	cfg := tables.ObjectStorageTags{"logs": {
		{Key: "team", Value: schemas.NewSecretVar("platform")},
		{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_UNSET")},
	}}
	require.NoError(t, ApplyObjectStorageTags(cfg, nil))
	assert.Equal(t, map[string]string{"team": "platform"}, BuildTags(fullLogRow()))
}

// CheckObjectStorageTags is the pre-save check for a config a node may not have every env var for: it
// rejects what Apply would reject and accepts an unset env.VAR, which Apply drops with a warning.
func TestObjectTags_CheckMatchesApply(t *testing.T) {
	resetObjectTags(t)
	unsetEnv := tables.ObjectStorageTags{"logs": {{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_UNSET")}}}
	require.NoError(t, CheckObjectStorageTags(unsetEnv))
	require.Error(t, ValidateObjectStorageTags(unsetEnv), "the save-time check still needs the variable")
	bad := tables.ObjectStorageTags{"logs": {{Key: "tool", Field: "tool_name"}}}
	err := CheckObjectStorageTags(bad)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field "tool_name"`)
	assert.Nil(t, activeObjectTags.Load(), "a check never applies anything")
}

func TestObjectTags_ApplyRejectsBadConfigAndKeepsPrevious(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{"logs": {{Key: "team", Value: schemas.NewSecretVar("platform")}}}, nil))
	require.Error(t, ApplyObjectStorageTags(tables.ObjectStorageTags{"logs": {{Key: "x", Field: "nope"}}}, nil))
	assert.Equal(t, map[string]string{"team": "platform"}, BuildTags(fullLogRow()))
}

func TestObjectTags_CatalogCoversDefaults(t *testing.T) {
	for table, entry := range ObjectStorageTagCatalog() {
		names := make(map[string]bool, len(entry.Fields))
		for _, f := range entry.Fields {
			names[f.Name] = true
		}
		require.NotEmpty(t, entry.Defaults, table)
		assert.LessOrEqual(t, len(entry.Defaults), MaxObjectTagsPerObject, table)
		for _, d := range entry.Defaults {
			assert.True(t, names[d.Field], "%s default %s missing from fields", table, d.Field)
		}
	}
}

func TestHybrid_UploadUsesConfiguredTags(t *testing.T) {
	resetObjectTags(t)
	require.NoError(t, ApplyObjectStorageTags(tables.ObjectStorageTags{"logs": {
		{Key: "provider", Field: "provider"},
		{Key: "team", Value: schemas.NewSecretVar("platform")},
	}}, nil))

	hybrid, _, objStore := newTestHybrid(t)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	ts := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	entry := &Log{ID: "tagged-1", Timestamp: ts, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion", InputHistory: `[{"role":"user","content":"hi"}]`}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, hybrid.CreateIfNotExists(context.Background(), entry))
	waitForUploads(t, func() bool { return objStore.Len() == 1 })

	assert.Equal(t, map[string]string{"provider": "openai", "team": "platform"}, objStore.GetTags(ObjectKey("test", ts, "tagged-1")))
}
