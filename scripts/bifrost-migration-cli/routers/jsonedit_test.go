package routers

import (
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func conditionalRouter(id string, priority int) configstore.ModelRouter {
	return configstore.ModelRouter{ID: id, Name: id, Mode: tables.ModelRouterModeConditional,
		Targets: []tables.TableModelRouterTarget{{Provider: strPtr("openai"), Model: strPtr("gpt-4o"), Weight: 1}},
		Routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: priority}}
}

func strPtr(s string) *string { return &s }

// TestDeleteJSONKey pins that a key is removed with its value and one comma, wherever it sits, and
// nothing else changes.
func TestDeleteJSONKey(t *testing.T) {
	cases := map[string]struct{ in, path, want string }{
		"first":  {`{"a": {"x": 1, "y": 2}}`, "a.x", `{"a": {"y": 2}}`},
		"middle": {`{"a": {"x": 1, "y": [1, 2], "z": 3}}`, "a.y", `{"a": {"x": 1, "z": 3}}`},
		"last":   {"{\n  \"a\": 1,\n  \"b\": {\n    \"c\": true\n  }\n}\n", "b", "{\n  \"a\": 1\n}\n"},
		"only":   {"{\n  \"g\": {\n    \"r\": []\n  }\n}", "g.r", "{\n  \"g\": {}\n}"},
		"absent": {`{"a": 1}`, "b", `{"a": 1}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, string(deleteJSONKey([]byte(tc.in), tc.path)))
		})
	}
}

// TestJSONDocumentApply pins the edits on files written with two spaces, four spaces, tabs and on
// one line: the rules and settings go, the governance object goes when it is left empty, routers
// are added to a list that exists or as a new last key, at the file's own indentation.
func TestJSONDocumentApply(t *testing.T) {
	routers := []configstore.ModelRouter{conditionalRouter("rr-1", 0)}
	cases := map[string]struct {
		in    string
		moved map[int]int
		want  string
	}{
		"two spaces, a new model_routers key, governance left empty": {
			in: "{\n  \"client\": {\"x\": 1},\n  \"governance\": {\n    \"routing_rules\": [],\n    \"complexity_analyzer_config\": null\n  }\n}\n",
			want: "{\n  \"client\": {\"x\": 1},\n  \"model_routers\": [\n    {\n      \"id\": \"rr-1\",\n      \"name\": \"rr-1\",\n      \"mode\": \"conditional\",\n" +
				"      \"targets\": [\n        {\n          \"provider\": \"openai\",\n          \"model\": \"gpt-4o\",\n          \"weight\": 1\n        }\n      ],\n" +
				"      \"routing\": {\n        \"enabled\": true,\n        \"scope\": \"global\",\n        \"priority\": 0\n      }\n    }\n  ]\n}\n",
		},
		"four spaces, appended to an existing list whose router moves": {
			in: "{\n    \"governance\": {\n        \"budgets\": [],\n        \"routing_rules\": [{\"id\": \"rr-1\"}]\n    },\n" +
				"    \"model_routers\": [\n        {\"id\": \"old\", \"routing\": {\"scope\": \"global\", \"priority\": 0}}\n    ]\n}",
			moved: map[int]int{0: 1},
			want: "{\n    \"governance\": {\n        \"budgets\": []\n    },\n" +
				"    \"model_routers\": [\n        {\"id\": \"old\", \"routing\": {\"scope\": \"global\", \"priority\": 1}},\n" +
				"        {\n            \"id\": \"rr-1\",\n            \"name\": \"rr-1\",\n            \"mode\": \"conditional\",\n" +
				"            \"targets\": [\n                {\n                    \"provider\": \"openai\",\n                    \"model\": \"gpt-4o\",\n                    \"weight\": 1\n                }\n            ],\n" +
				"            \"routing\": {\n                \"enabled\": true,\n                \"scope\": \"global\",\n                \"priority\": 0\n            }\n        }\n    ]\n}",
		},
		"one line": {
			in:   `{"governance":{"routing_rules":[{"id":"rr-1"}]},"model_routers":[]}`,
			want: `{"model_routers":[{"id":"rr-1","name":"rr-1","mode":"conditional","targets":[{"provider":"openai","model":"gpt-4o","weight":1}],"routing":{"enabled":true,"scope":"global","priority":0}}]}`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			doc, err := parseJSONDocument([]byte(tc.in))
			require.NoError(t, err)
			moved := tc.moved
			if moved == nil {
				moved = map[int]int{}
			}
			out, err := doc.apply(&plan{routers: routers, moved: moved})
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(out))
		})
	}

	t.Run("tabs", func(t *testing.T) {
		doc, err := parseJSONDocument([]byte("{\n\t\"governance\": {\n\t\t\"routing_rules\": []\n\t},\n\t\"model_routers\": []\n}"))
		require.NoError(t, err)
		out, err := doc.apply(&plan{routers: routers, moved: map[int]int{}})
		require.NoError(t, err)
		assert.Contains(t, string(out), "\t\"model_routers\": [\n\t\t{\n\t\t\t\"id\": \"rr-1\",")
		assert.NotContains(t, string(out), "governance")
	})
}

// TestParseJSONDocument pins what is read from config.json.
// TestJSONDocumentRemovesTierBoundaries pins that a declared router's tier_boundaries is removed
// with the comma beside it and every other byte kept, and that a null one, which declares nothing,
// is left.
func TestJSONDocumentRemovesTierBoundaries(t *testing.T) {
	in := "{\n  \"model_routers\": [\n    {\"id\": \"a\", \"tier_boundaries\": {\"simple_medium\": 0.2, \"medium_complex\": 0.4}, \"name\": \"A\"},\n" +
		"    {\"id\": \"b\", \"name\": \"B\", \"tier_boundaries\": {\"simple_medium\": 0.3, \"medium_complex\": 0.6}},\n    {\"id\": \"c\", \"tier_boundaries\": null}\n  ]\n}\n"
	doc, err := parseJSONDocument([]byte(in))
	require.NoError(t, err)
	var setting []bool
	for _, router := range doc.declared().routers {
		setting = append(setting, router.tierBoundaries)
	}
	assert.Equal(t, []bool{true, true, false}, setting)
	out, err := doc.apply(&plan{moved: map[int]int{}, tierBoundaries: []int{0, 1}})
	require.NoError(t, err)
	want := "{\n  \"model_routers\": [\n    {\"id\": \"a\", \"name\": \"A\"},\n    {\"id\": \"b\", \"name\": \"B\"},\n    {\"id\": \"c\", \"tier_boundaries\": null}\n  ]\n}\n"
	assert.Equal(t, want, string(out))
}

func TestParseJSONDocument(t *testing.T) {
	doc, err := parseJSONDocument([]byte(`{
		"config_store": {"enabled": false},
		"governance": {"routing_rules": [{"id": "rr-1", "name": "a", "cel_expression": "true", "fallbacks": ["openai/gpt-4o"]}], "complexity_analyzer_config": null},
		"model_routers": [{"id": "x", "routing": {"scope": "global", "priority": 3}}, {"id": "y"}]
	}`))
	require.NoError(t, err)
	decl := doc.declared()
	assert.True(t, decl.hasRoutingRules)
	assert.True(t, decl.hasComplexity)
	assert.Nil(t, decl.complexity)
	require.Len(t, decl.rules, 1)
	assert.Equal(t, []string{"openai/gpt-4o"}, tables.RoutingFallbackStrings(decl.rules[0].ParsedFallbacks))
	require.Len(t, decl.routers, 2)
	assert.Equal(t, 3, decl.routers[0].routing.Priority)
	assert.Nil(t, decl.routers[1].routing)
	assert.True(t, decl.storeDisabled)

	_, err = parseJSONDocument([]byte(`[1]`))
	require.Error(t, err)
	_, err = parseJSONDocument([]byte(`{"a":`))
	require.Error(t, err)
}

// TestJSONDocumentAddsAnOmittedPriority pins that a moved router whose routing omits its priority,
// which is read as 0, gets one: on its own line when the routing spans lines, inline when it is on
// one line.
func TestJSONDocumentAddsAnOmittedPriority(t *testing.T) {
	in := "{\n  \"governance\": {\n    \"routing_rules\": []\n  },\n  \"model_routers\": [\n" +
		"    {\"id\": \"inline\", \"routing\": {\"enabled\": true, \"scope\": \"global\"}},\n" +
		"    {\n      \"id\": \"spread\",\n      \"routing\": {\n        \"enabled\": true,\n        \"scope\": \"global\"\n      }\n    },\n" +
		"    {\"id\": \"empty\", \"routing\": {}}\n  ]\n}\n"
	doc, err := parseJSONDocument([]byte(in))
	require.NoError(t, err)
	out, err := doc.apply(&plan{moved: map[int]int{0: 4, 1: 5, 2: 6}})
	require.NoError(t, err)
	assert.Contains(t, string(out), `{"id": "inline", "routing": {"enabled": true, "scope": "global", "priority": 4}},`)
	assert.Contains(t, string(out), "        \"scope\": \"global\",\n        \"priority\": 5\n      }")
	assert.Contains(t, string(out), `{"id": "empty", "routing": {"priority": 6}}`)
}

// TestJSONDocumentMergesMigration checks the raw keys too, since a JSON decoder
// can silently discard all but the last occurrence of a duplicate key.
func TestJSONDocumentMergesMigration(t *testing.T) {
	for _, migration := range []string{`{"chain_group":"split"}`, `{"chain_group":"split","previous_priority":9}`} {
		in := `{"model_routers":[{"id":"old","migration":` + migration + `,"routing":{"priority":2}}]}`
		doc, err := parseJSONDocument([]byte(in))
		require.NoError(t, err)
		out, err := doc.apply(&plan{moved: map[int]int{0: 4}, previousPriority: map[int]int{0: 2}})
		require.NoError(t, err)
		assert.Equal(t, `{"model_routers":[{"id":"old","migration":{"chain_group":"split","previous_priority":2},"routing":{"priority":4}}]}`, string(out))
	}
}

func TestSpliceReplacesTheRangeInACopy(t *testing.T) {
	data := []byte(`{"a":1,"b":2}`)
	for _, tc := range []struct {
		name       string
		start, end int
		insert     string
		want       string
	}{
		{"replace", 5, 6, "10", `{"a":10,"b":2}`},
		{"delete", 6, 12, "", `{"a":1}`},
		{"insert", 12, 12, `,"c":3`, `{"a":1,"b":2,"c":3}`},
		{"whole", 0, len(data), "{}", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := splice(data, tc.start, tc.end, []byte(tc.insert))
			assert.Equal(t, tc.want, string(got))
			assert.Equal(t, `{"a":1,"b":2}`, string(data), "splice leaves its input as it was")
		})
	}
}

func BenchmarkSplice(b *testing.B) {
	data := []byte(strings.Repeat(`{"name":"router","priority":1},`, 512))
	insert := []byte(`{"name":"added","priority":2},`)
	mid := len(data) / 2
	b.ReportAllocs()
	for b.Loop() {
		_ = splice(data, mid, mid+10, insert)
	}
}
