package routers

import (
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func applyYAML(t *testing.T, in string, p *plan) string {
	t.Helper()
	doc, err := parseYAMLDocument([]byte(in))
	require.NoError(t, err)
	if p.moved == nil {
		p.moved = map[int]int{}
	}
	out, err := doc.apply(p)
	require.NoError(t, err)
	return string(out)
}

// TestYAMLDocumentApply pins the edits on a values file: the two keys go with the comment written
// on them, the governance block goes when nothing else is left in it, routers are added to a list
// written with its dashes at the key's indentation or indented, to a list written inline, or as
// bifrost's last key, and a declared router's priority is rewritten in place.
func TestYAMLDocumentApply(t *testing.T) {
	router := []configstore.ModelRouter{conditionalRouter("rr-1", 0)}
	item := []string{
		"- id: rr-1",
		"  name: rr-1",
		"  mode: conditional",
		"  targets:",
		"    - provider: openai",
		"      model: gpt-4o",
		"      weight: 1",
		"  routing:",
		"    enabled: true",
		"    scope: global",
		"    priority: 0",
	}
	indented := func(n int) string {
		pad := strings.Repeat(" ", n)
		lines := make([]string, len(item))
		for i, line := range item {
			lines[i] = pad + line
		}
		return strings.Join(lines, "\n")
	}

	t.Run("governance left empty, routers added as bifrost's last key", func(t *testing.T) {
		in := "bifrost:\n  appDir: /app/data\n\n  # Rules.\n  governance:\n    # The rules.\n    routingRules:\n      - name: a\n        cel_expression: \"true\"\n    complexityAnalyzerConfig: null\n\n  # Client settings.\n  client:\n    enableLogging: true\n"
		want := "bifrost:\n  appDir: /app/data\n\n  # Client settings.\n  client:\n    enableLogging: true\n  modelRouters:\n" + indented(4) + "\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{routers: router}))
	})

	t.Run("appended to a list whose dashes sit at the key's indentation, with a priority moved", func(t *testing.T) {
		in := "bifrost:\n  governance:\n    budgets: []\n    routingRules: []\n  modelRouters:\n  - id: old\n    routing:\n      scope: global\n      priority: 0 # first\n  client: {}\n"
		want := "bifrost:\n  governance:\n    budgets: []\n  modelRouters:\n  - id: old\n    routing:\n      scope: global\n      priority: 3 # first\n" + indented(2) + "\n  client: {}\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{routers: router, moved: map[int]int{0: 3}}))
	})

	t.Run("written again from an inline list", func(t *testing.T) {
		in := "bifrost:\n  governance:\n    routingRules: [{name: a}]\n    budgets: []\n  modelRouters: []\n"
		want := "bifrost:\n  governance:\n    budgets: []\n  modelRouters:\n" + indented(4) + "\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{routers: router}))
	})

	t.Run("windows line endings are kept", func(t *testing.T) {
		in := "bifrost:\r\n  governance:\r\n    routingRules: []\r\n    budgets: []\r\n"
		out := applyYAML(t, in, &plan{})
		assert.Equal(t, "bifrost:\r\n  governance:\r\n    budgets: []\r\n", out)
	})

	t.Run("four-space indentation", func(t *testing.T) {
		in := "bifrost:\n    governance:\n        routingRules: []\n"
		out := applyYAML(t, in, &plan{routers: router})
		var values struct {
			Bifrost struct {
				ModelRouters []map[string]any `yaml:"modelRouters"`
			} `yaml:"bifrost"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(out), &values))
		require.Len(t, values.Bifrost.ModelRouters, 1)
		assert.Equal(t, "rr-1", values.Bifrost.ModelRouters[0]["id"])
		assert.Contains(t, out, "    modelRouters:\n        - id: rr-1\n          name: rr-1\n")
	})
}

// TestYAMLDocumentRemovesTierBoundaries pins the removal of a declared router's tier_boundaries:
// the key's lines go, with the rest of the file as written, whether it sits inside a router, opens
// one (its "- " moves to the next key) or ends the list; a router written inline is refused.
func TestYAMLDocumentRemovesTierBoundaries(t *testing.T) {
	t.Run("inside a router, and on one line", func(t *testing.T) {
		in := "bifrost:\n  modelRouters:\n    - id: a\n      tier_boundaries:\n        simple_medium: 0.2\n        medium_complex: 0.4\n      name: A\n" +
			"    - id: b\n      name: B\n      tier_boundaries: {simple_medium: 0.2, medium_complex: 0.4}\n  client: {}\n"
		want := "bifrost:\n  modelRouters:\n    - id: a\n      name: A\n    - id: b\n      name: B\n  client: {}\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{tierBoundaries: []int{0, 1}}))
	})

	t.Run("opening a router", func(t *testing.T) {
		in := "bifrost:\n  modelRouters:\n    - tier_boundaries:\n        simple_medium: 0.2\n        medium_complex: 0.4\n      id: a\n      name: A\n"
		want := "bifrost:\n  modelRouters:\n    - id: a\n      name: A\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{tierBoundaries: []int{0}}))
	})

	t.Run("ending the list, before a comment on the next key", func(t *testing.T) {
		in := "bifrost:\n  modelRouters:\n    - id: a\n      tier_boundaries:\n        simple_medium: 0.2\n        medium_complex: 0.4\n\n  # Client.\n  client: {}\n"
		want := "bifrost:\n  modelRouters:\n    - id: a\n\n  # Client.\n  client: {}\n"
		assert.Equal(t, want, applyYAML(t, in, &plan{tierBoundaries: []int{0}}))
	})

	t.Run("a router written inline", func(t *testing.T) {
		doc, err := parseYAMLDocument([]byte("bifrost:\n  modelRouters:\n    - {id: a, tier_boundaries: {simple_medium: 0.2, medium_complex: 0.4}}\n"))
		require.NoError(t, err)
		_, err = doc.apply(&plan{moved: map[int]int{}, tierBoundaries: []int{0}})
		require.ErrorContains(t, err, "written inline")
	})
}

// TestParseYAMLDocument pins what is read from a values file: the rules and settings as config.json
// would get them from the chart, and the declared routers' routing.
func TestParseYAMLDocument(t *testing.T) {
	doc, err := parseYAMLDocument([]byte(`bifrost:
  governance:
    routingRules:
      - id: rr-1
        name: a
        cel_expression: model == "x"
        fallbacks: [openai/gpt-4o]
        targets:
          - provider: openai
            weight: 0.5
    complexityAnalyzerConfig:
      keywords:
        simple_keywords: [hi]
  modelRouters:
    - id: x
      routing: {scope: global, priority: 2}
`))
	require.NoError(t, err)
	decl := doc.declared()
	require.Len(t, decl.rules, 1)
	assert.Equal(t, `model == "x"`, decl.rules[0].CelExpression)
	assert.Equal(t, 0.5, decl.rules[0].Targets[0].Weight)
	require.NotNil(t, decl.complexity)
	assert.Equal(t, []string{"hi"}, decl.complexity.Keywords.SimpleKeywords)
	require.Len(t, decl.routers, 1)
	assert.Equal(t, 2, decl.routers[0].routing.Priority)
	assert.Nil(t, decl.store, "a values file names no store")

	doc, err = parseYAMLDocument([]byte("image:\n  tag: v1\n"))
	require.NoError(t, err)
	assert.False(t, doc.declared().hasRoutingRules)
}

// TestYAMLDocumentAddsAnOmittedPriority pins that a moved router whose routing omits its priority
// gets one, under a routing written in block form or inline.
func TestYAMLDocumentAddsAnOmittedPriority(t *testing.T) {
	in := "bifrost:\n  governance:\n    routingRules: []\n    budgets: []\n  modelRouters:\n" +
		"    - id: block\n      routing:\n        enabled: true\n        scope: global\n" +
		"    - {id: inline, routing: {enabled: true, scope: global}}\n"
	out := applyYAML(t, in, &plan{moved: map[int]int{0: 4, 1: 5}})
	assert.Contains(t, out, "        scope: global\n        priority: 4\n")
	assert.Contains(t, out, "    - {id: inline, routing: {enabled: true, scope: global, priority: 5}}\n")
}

func TestYAMLDocumentPreservesPreviousPriorities(t *testing.T) {
	in := `bifrost:
  governance:
    routingRules: []
  modelRouters:
    - id: block
      routing:
        priority: 0
        cel_expression: |
          model == "start"
    - {id: inline, routing: {scope: global, priority: 1}}
`
	out := applyYAML(t, in, &plan{moved: map[int]int{0: 4, 1: 5}, previousPriority: map[int]int{0: 0, 1: 1}})
	assert.Contains(t, out, "      migration: {previous_priority: 0}")
	assert.Contains(t, out, "{migration: {previous_priority: 1}, id: inline")
}

// TestYAMLDocumentAddsAPriorityAboveTheRoutersAppended pins that a priority added under the routing
// of the list's last router stays with that router when the new routers are appended after it.
func TestYAMLDocumentAddsAPriorityAboveTheRoutersAppended(t *testing.T) {
	in := "bifrost:\n  governance:\n    routingRules: []\n  modelRouters:\n" +
		"    - id: old\n      routing:\n        enabled: true\n        scope: global\n" +
		"  client: {}\n"
	out := applyYAML(t, in, &plan{routers: []configstore.ModelRouter{conditionalRouter("rr-1", 0)}, moved: map[int]int{0: 1}})
	assert.Contains(t, out, "    - id: old\n      routing:\n        enabled: true\n        scope: global\n        priority: 1\n    - id: rr-1\n")
	assert.True(t, strings.HasSuffix(out, "        priority: 0\n  client: {}\n"), out)
}

// TestYAMLDocumentRewritesAPriorityAfterWideCharacters pins that a priority is found by byte, not
// by the character column the parser gives, so text such as "café" before it on the line moves
// nothing, and that two priorities on one line are both rewritten.
func TestYAMLDocumentRewritesAPriorityAfterWideCharacters(t *testing.T) {
	in := "bifrost:\n  governance:\n    routingRules: []\n    budgets: []\n  modelRouters:\n" +
		"    - {id: café, name: café, mode: conditional, routing: {enabled: true, scope: global, priority: 0}}\n" +
		"  other: [{id: é, routing: {priority: 1}}]\n"
	out := applyYAML(t, in, &plan{moved: map[int]int{0: 7}})
	assert.Contains(t, out, "    - {id: café, name: café, mode: conditional, routing: {enabled: true, scope: global, priority: 7}}\n")
}

// TestYAMLDocumentKeepsTheMovesOfAnInlineList pins that an inline list written again in block form
// carries its routers' moved priorities and keeps the comment on its line.
func TestYAMLDocumentKeepsTheMovesOfAnInlineList(t *testing.T) {
	in := "bifrost:\n  governance:\n    routingRules: []\n    budgets: []\n" +
		"  modelRouters: [{id: old, routing: {scope: global, priority: 0}}]  # declared here\n"
	out := applyYAML(t, in, &plan{routers: []configstore.ModelRouter{conditionalRouter("rr-1", 0)}, moved: map[int]int{0: 1}})
	assert.Contains(t, out, "  modelRouters: # declared here\n    - id: old\n      routing:\n        scope: global\n        priority: 1\n    - id: rr-1\n")
}

// TestYAMLDocumentKeepsTheRestOfAnInlineGovernance pins that removing the keys from a governance
// mapping written inline keeps every other key of it.
func TestYAMLDocumentKeepsTheRestOfAnInlineGovernance(t *testing.T) {
	in := "bifrost:\n  governance: {budgets: [{id: b, max_limit: 10, reset_duration: 1M}], routingRules: []}\n  client: {}\n"
	out := applyYAML(t, in, &plan{})
	var values struct {
		Bifrost struct {
			Governance map[string]any `yaml:"governance"`
		} `yaml:"bifrost"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(out), &values))
	assert.Equal(t, map[string]any{"budgets": []any{map[string]any{"id": "b", "max_limit": 10, "reset_duration": "1M"}}}, values.Bifrost.Governance)
	assert.Contains(t, out, "  client: {}\n")
}

func TestHelmRoleScopeAndComments(t *testing.T) {
	in := `bifrost:
  governance:
    # Role for support
    roles:
      - name: support
        entity_dac:
          Routers: all-data
          RoutingRules: team-data
        permissions:
          - resource: RoutingRules # Keep support access
            operation: View
          - resource: Routers
            operation: View
    routingRules: []
`
	doc, err := parseYAMLDocument([]byte(in))
	require.NoError(t, err)
	out, err := doc.apply(&plan{roles: planRoles(doc.decl.roles)})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(out), "# Role for support"))
	require.Contains(t, string(out), "Routers: team-data")
	require.Contains(t, string(out), "resource: Routers # Keep support access")
	require.Equal(t, 1, strings.Count(string(out), "operation: View"))
	require.NotContains(t, string(out), "RoutingRules")
}

// TestYAMLDocumentMergesMigration covers both in-place edits and the rewrite
// of an inline list when the migration adds another router.
func TestYAMLDocumentMergesMigration(t *testing.T) {
	for _, tc := range []struct {
		name, routers string
		appendRouter  bool
	}{
		{"block", `
    - id: old
      migration:
        chain_group: split # keep
      routing: {priority: 2}`, false},
		{"flow", " [{id: old, migration: {chain_group: split, previous_priority: 9}, routing: {priority: 2}}]", false},
		{"inline rewrite", " [{id: old, migration: {chain_group: split}, routing: {priority: 2}}]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &plan{moved: map[int]int{0: 4}, previousPriority: map[int]int{0: 2}}
			if tc.appendRouter {
				p.routers = []configstore.ModelRouter{conditionalRouter("new", 0)}
			}
			out := applyYAML(t, "bifrost:\n  modelRouters:"+tc.routers+"\n", p)
			assert.Equal(t, 1, strings.Count(out, "migration:"))
			assert.Contains(t, out, "chain_group: split")
			assert.Contains(t, out, "previous_priority: 2")
			if strings.Contains(tc.routers, "# keep") {
				assert.Contains(t, out, "chain_group: split # keep")
			}
		})
	}
}

// TestYAMLDocumentKeepsMultilineRouting checks that priority edits leave
// complete literal and flow values intact, including internal blank lines.
func TestYAMLDocumentKeepsMultilineRouting(t *testing.T) {
	in := `bifrost:
  modelRouters:
    - id: block
      routing:
        priority: 0
        cel_expression: |
          model == "x" ||

          model == "y"
    - id: omitted
      routing:
        cel_expression: |
          model == "a" ||

          model == "b"
    - id: flow
      routing: {
        priority: 1, enabled: true
    }
  client: {}
`
	out := applyYAML(t, in, &plan{moved: map[int]int{0: 4, 1: 6, 2: 5}, previousPriority: map[int]int{0: 0, 1: 0, 2: 1}})
	assert.Contains(t, out, "          model == \"x\" ||\n\n          model == \"y\"\n      migration: {previous_priority: 0}\n    - id: omitted")
	assert.Contains(t, out, "          model == \"b\"\n        priority: 6\n      migration: {previous_priority: 0}\n    - id: flow")
	assert.Contains(t, out, "        priority: 5, enabled: true\n    }\n      migration: {previous_priority: 1}\n  client: {}")
}
