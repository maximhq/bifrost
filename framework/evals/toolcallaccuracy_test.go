package evals

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolCallAccuracy_MaximCases runs the cases ported from Maxim's
// toolCallAccuracy.test.ts and expects the score Maxim asserts for each.
func TestToolCallAccuracy_MaximCases(t *testing.T) {
	data, err := os.ReadFile("testdata/toolcallaccuracy.json")
	require.NoError(t, err)
	var fixture struct {
		ToolSets []json.RawMessage `json:"tool_sets"`
		Cases    []struct {
			Name     string          `json:"name"`
			ToolSet  int             `json:"tool_set"`
			Actual   json.RawMessage `json:"actual"`
			Expected json.RawMessage `json:"expected"`
			Score    float64         `json:"score"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	require.Len(t, fixture.Cases, 45)

	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
				VariableExpectedToolCalls: string(c.Expected),
				VariableToolCalls:         string(c.Actual),
				VariableTools:             string(fixture.ToolSets[c.ToolSet]),
			}})
			require.NoError(t, err)
			require.NotNil(t, result.Score.Number)
			assert.Equal(t, c.Score, *result.Score.Number, "expected %s\nactual %s\nreasoning:\n%s", c.Expected, c.Actual, result.Reasoning)
		})
	}
}

func runToolCallAccuracy(t *testing.T, expected, actual, tools string) (float64, string) {
	t.Helper()
	variables := map[string]string{VariableExpectedToolCalls: expected, VariableToolCalls: actual}
	if tools != "" {
		variables[VariableTools] = tools
	}
	result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: variables})
	require.NoError(t, err)
	require.NotNil(t, result.Score.Number)
	return *result.Score.Number, result.Reasoning
}

func TestToolCallAccuracy_EmptyLists(t *testing.T) {
	score, reasoning := runToolCallAccuracy(t, "[]", " [] ", "")
	assert.Equal(t, 1.0, score, "nothing expected and nothing called")
	assert.Contains(t, reasoning, "without making any tool calls")

	score, _ = runToolCallAccuracy(t, `[{"name":"a","arguments":{}}]`, "null", "")
	assert.Equal(t, 0.0, score, "calls were expected and none were made")

	score, reasoning = runToolCallAccuracy(t, "[]", `[{"name":"a","arguments":{}}]`, "")
	assert.Equal(t, 0.0, score)
	assert.Contains(t, reasoning, "No tool calls were expected")

	score, _ = runToolCallAccuracy(t, `[{"name":"a","arguments":{}}]`, "not json", "")
	assert.Equal(t, 0.0, score, "unreadable actual calls count as no calls, as in Maxim")

	// An empty list or object with whitespace inside is still empty.
	for _, pair := range [][2]string{{"[]", "[ ]"}, {"[\n]", "[]"}, {"{ }", "null"}} {
		score, reasoning = runToolCallAccuracy(t, pair[0], pair[1], "")
		assert.Equal(t, 1.0, score, "%q vs %q: %s", pair[0], pair[1], reasoning)
	}
	score, _ = runToolCallAccuracy(t, "[ ]", `[{"name":"x"}]`, "")
	assert.Equal(t, 0.0, score, "nothing expected, a call made")
}

func TestToolCallAccuracy_ProviderFormats(t *testing.T) {
	expected := `[{"name":"get_weather","arguments":{"city":"Paris"}}]`
	for name, actual := range map[string]string{
		"openai":           `[{"id":"1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]`,
		"anthropic":        `[{"type":"tool_use","id":"1","name":"get_weather","input":{"city":"Paris"}}]`,
		"bedrock":          `[{"toolUse":{"toolUseId":"1","name":"get_weather","input":{"city":"Paris"}}}]`,
		"arguments string": `[{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}]`,
		"single object":    `{"name":"get_weather","arguments":{"city":"Paris"}}`,
	} {
		score, reasoning := runToolCallAccuracy(t, expected, actual, "")
		assert.Equal(t, 1.0, score, "%s: %s", name, reasoning)
	}
}

// Without tool definitions Maxim compares the two lists as plain JSON, so the
// grammar is never read. Bifrost reads the grammar either way and compares each
// call's arguments by equality.
func TestToolCallAccuracy_GrammarWorksWithoutSchemas(t *testing.T) {
	expected := `[{"inAnyOrder":[{"name":"a","arguments":{"x":1}},{"name":"b","arguments":{}}]},{"anyOne":[{"name":"c","arguments":{}},{"name":"d","arguments":{}}]}]`
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"b","arguments":{}},{"name":"a","arguments":{"x":1}},{"name":"d","arguments":{}}]`, "")
	assert.Equal(t, 1.0, score, reasoning)

	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"b","arguments":{}},{"name":"a","arguments":{"x":2}},{"name":"d","arguments":{}}]`, "")
	assert.Equal(t, 0.0, score, "without a schema, arguments must be equal")
	assert.Contains(t, reasoning, `"a"`)
}

func TestToolCallAccuracy_ToolDefinitionFormats(t *testing.T) {
	expected := `[{"name":"search","arguments":{"query":"Paris Hotels"}}]`
	actual := `[{"name":"search","arguments":{"query":"paris-hotels"}}]`
	schema := `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`
	for name, tools := range map[string]string{
		"openai":             `[{"type":"function","function":{"name":"search","parameters":` + schema + `}}]`,
		"flat":               `[{"name":"search","parameters":` + schema + `}]`,
		"anthropic":          `[{"name":"search","input_schema":` + schema + `}]`,
		"schema as a string": `[{"name":"search","parameters":` + string(mustJSON(t, schema)) + `}]`,
	} {
		score, reasoning := runToolCallAccuracy(t, expected, actual, tools)
		assert.Equal(t, 1.0, score, "%s: a string argument is compared after normalizing\n%s", name, reasoning)
	}
	score, _ := runToolCallAccuracy(t, expected, actual, "")
	assert.Equal(t, 0.0, score, "without the schema the two strings differ")
}

// A nested object's required properties are checked also when its schema lists no
// properties, and a null value counts as missing, as at the top level.
func TestToolCallAccuracy_NestedRequiredWithoutProperties(t *testing.T) {
	tools := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object","required":["id"]}}}}]`
	expected := `[{"name":"save","arguments":{"item":{}}}]`
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{}}}]`, tools)
	assert.Equal(t, 0.0, score, reasoning)
	assert.Contains(t, reasoning, `required parameter "item.id" is missing`)
	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"id":null}}}]`, tools)
	assert.Equal(t, 0.0, score, "a null required value is missing: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"id":1}}}]`, tools)
	assert.Equal(t, 1.0, score, reasoning)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}

func TestToolCallAccuracy_ExpectedCallsCanUseVariables(t *testing.T) {
	result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"get_weather","arguments":{"city":"{{city}}"}}]`,
		VariableToolCalls:         `[{"name":"get_weather","arguments":{"city":"Paris"}}]`,
		"city":                    "Paris",
	}})
	require.NoError(t, err)
	assert.Equal(t, 1.0, *result.Score.Number)
}

func TestToolCallAccuracy_VariablesInsideStringsAreEscaped(t *testing.T) {
	result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"search","arguments":{"q":"{{query}}"}}]`,
		VariableToolCalls:         `[{"name":"search","arguments":{"q":"say \"hello\" \\ bye"}}]`,
		"query":                   `say "hello" \ bye`,
	}})
	require.NoError(t, err, "a value with quotes and backslashes inside a JSON string must be escaped")
	assert.Equal(t, 1.0, *result.Score.Number)

	result, err = toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"s","arguments":{{args}}}]`,
		VariableToolCalls:         `[{"name":"s","arguments":{"q":"x"}}]`,
		"args":                    `{"q":"x"}`,
	}})
	require.NoError(t, err, "a placeholder outside a string stays a raw JSON fragment")
	assert.Equal(t, 1.0, *result.Score.Number)
}

func TestToolCallAccuracy_BadInputIsAnError(t *testing.T) {
	_, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":`,
		VariableToolCalls:         `[{"name":"a","arguments":{}}]`,
	}})
	require.Error(t, err, "expected calls that are not JSON cannot be scored")

	_, err = toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"tool":"a"}]`,
		VariableToolCalls:         `[{"name":"a","arguments":{}}]`,
	}})
	require.Error(t, err, "an element that is neither a call nor a block is rejected")
}

func TestToolCallAccuracy_InCatalog(t *testing.T) {
	entry, ok := CatalogEntryFor(BuiltinToolCallAccuracy)
	require.True(t, ok)
	assert.Equal(t, EvaluatorTypeStatistical, entry.Type)
	assert.Equal(t, CategoryAgent, entry.Category)
	assert.Equal(t, []string{VariableExpectedToolCalls, VariableToolCalls}, entry.Variables)
	assert.Equal(t, []string{VariableTools}, entry.OptionalVariables)
	assert.False(t, entry.NeedsEmbedding)
}

// An inAnyOrder block holding an anyOne block whose branch is two calls lets that branch
// take both calls, and deeper nesting counts the calls each block takes.
func TestToolCallAccuracy_InAnyOrderWithMultiCallBranches(t *testing.T) {
	expected := `[{"inAnyOrder":[{"anyOne":[[{"name":"a","arguments":{}},{"name":"b","arguments":{}}]]}]}]`
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"a","arguments":{}},{"name":"b","arguments":{}}]`, "")
	assert.Equal(t, 1.0, score, reasoning)

	nested := `[{"inAnyOrder":[{"name":"c","arguments":{}},{"inAnyOrder":[{"anyOne":[[{"name":"a","arguments":{}},{"name":"b","arguments":{}}]]},{"name":"d","arguments":{}}]}]}]`
	score, reasoning = runToolCallAccuracy(t, nested, `[{"name":"d","arguments":{}},{"name":"a","arguments":{}},{"name":"b","arguments":{}},{"name":"c","arguments":{}}]`, "")
	assert.Equal(t, 1.0, score, reasoning)
	score, reasoning = runToolCallAccuracy(t, nested, `[{"name":"a","arguments":{}},{"name":"c","arguments":{}},{"name":"b","arguments":{}},{"name":"d","arguments":{}}]`, "")
	assert.Equal(t, 0.0, score, "a branch's calls come one after another: %s", reasoning)
}

// Expectations that overlap are matched as a set: a call that fits both does not go to the
// first one when only the second one has another call to take.
func TestToolCallAccuracy_InAnyOrderMatchesOverlappingExpectations(t *testing.T) {
	tools := `[{"name":"f","parameters":{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}}}}]`
	expected := `[{"inAnyOrder":[{"name":"f","arguments":{"x":1}},{"name":"f","arguments":{"x":1,"y":2}}]}]`
	for _, actual := range []string{
		`[{"name":"f","arguments":{"x":1,"y":2}},{"name":"f","arguments":{"x":1,"y":3}}]`,
		`[{"name":"f","arguments":{"x":1,"y":3}},{"name":"f","arguments":{"x":1,"y":2}}]`,
	} {
		score, reasoning := runToolCallAccuracy(t, expected, actual, tools)
		assert.Equal(t, 1.0, score, "%s: %s", actual, reasoning)
	}
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"f","arguments":{"x":1,"y":3}},{"name":"f","arguments":{"x":1,"y":3}}]`, tools)
	assert.Equal(t, 0.0, score, reasoning)
	assert.Contains(t, reasoning, "no tool call satisfied")
}

// allocatedBy returns the bytes fn allocates.
func allocatedBy(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A failed block explains itself once: the nested blocks it searched do not each build
// the diagnostics of their own failure, which doubled the work at every level of nesting.
func TestToolCallAccuracy_DeepNestingFailsInLinearWork(t *testing.T) {
	expected := `{"name":"a","arguments":{}}`
	for range 20 {
		expected = `{"inAnyOrder":[` + expected + `]}`
	}
	var score float64
	var reasoning string
	allocated := allocatedBy(func() {
		score, reasoning = runToolCallAccuracy(t, "["+expected+"]", `[{"name":"b","arguments":{}}]`, "")
	})
	assert.Equal(t, 0.0, score, reasoning)
	assert.Contains(t, reasoning, "no tool call satisfied")
	assert.Less(t, allocated, uint64(1<<20), "20 levels of nesting allocated %d bytes", allocated)
}

// The one-to-one matching of a flat block compares every expected call with every actual
// call without writing a note for each pair; only the block's result is explained.
func TestToolCallAccuracy_FlatBlockBuildsNoNotePerPair(t *testing.T) {
	calls := make([]string, 500)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"name":"f","arguments":{"i":%d}}`, i)
	}
	expected := `[{"inAnyOrder":[` + strings.Join(calls, ",") + `]}]`
	slices.Reverse(calls)
	actual := "[" + strings.Join(calls, ",") + "]"
	var score float64
	var reasoning string
	allocated := allocatedBy(func() { score, reasoning = runToolCallAccuracy(t, expected, actual, "") })
	assert.Equal(t, 1.0, score, reasoning)
	assert.Less(t, allocated, uint64(32<<20), "250,000 comparisons allocated %d bytes", allocated)
}

// The matcher stops when the evaluation's context ends and reports that as an error, not
// as a score of 0.
func TestToolCallAccuracy_StopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := toolCallAccuracyEvaluator{}.Evaluate(ctx, Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"inAnyOrder":[{"name":"a","arguments":{}},{"name":"b","arguments":{}}]}]`,
		VariableToolCalls:         `[{"name":"b","arguments":{}},{"name":"a","arguments":{}}]`,
	}})
	require.ErrorIs(t, err, context.Canceled)
}

// endsAfterChecks is a context whose Err answers nil for its first n reads and
// context.Canceled after that.
type endsAfterChecks struct {
	context.Context
	n int
}

func (c *endsAfterChecks) Err() error {
	if c.n > 0 {
		c.n--
		return nil
	}
	return context.Canceled
}

// A context that ends once the fit matrix of a flat block is built still stops the
// one-to-one assignment that follows, which for identical calls is the costly part.
func TestToolCallAccuracy_StopsWhenTheContextEndsDuringAssignment(t *testing.T) {
	const calls = 200
	call := `{"name":"same","arguments":{}}`
	actual := "[" + strings.TrimSuffix(strings.Repeat(call+",", calls), ",") + "]"
	// The matrix reads the context once per matcherCheckEvery pairs; a few reads more
	// cover the steps before it.
	reads := calls*calls/matcherCheckEvery + 10
	_, err := toolCallAccuracyEvaluator{}.Evaluate(&endsAfterChecks{Context: context.Background(), n: reads}, Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"inAnyOrder":` + actual + `}]`,
		VariableToolCalls:         actual,
	}})
	require.ErrorIs(t, err, context.Canceled)
}
