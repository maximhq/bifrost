package evals

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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

	score, reasoning = runToolCallAccuracy(t, "[]", "not json", "")
	assert.Equal(t, 1.0, score, "unreadable actual calls count as no calls, so nothing was called: %s", reasoning)
	assert.Contains(t, reasoning, "without making any tool calls")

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

func TestToolCallAccuracy_ClosedNestedObjectRejectsExtraKeys(t *testing.T) {
	closed := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object","properties":{},"additionalProperties":false}}}}]`
	expected := `[{"name":"save","arguments":{"item":{}}}]`
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{}}}]`, closed)
	assert.Equal(t, 1.0, score, "an empty object fits a closed schema: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"extra":1}}}]`, closed)
	assert.Equal(t, 0.0, score, "a closed object permits no other key: %s", reasoning)
	assert.Contains(t, reasoning, "extra")

	open := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object"}}}}]`
	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"extra":1}}}]`, open)
	assert.Equal(t, 1.0, score, "an open object keeps accepting extra keys: %s", reasoning)
}

func TestToolCallAccuracy_RequiredWithoutProperties(t *testing.T) {
	tools := `[{"name":"save","parameters":{"type":"object","required":["id"]}}]`
	score, reasoning := runToolCallAccuracy(t, `[{"name":"save","arguments":{}}]`, `[{"name":"save","arguments":{"id":1}}]`, tools)
	assert.Equal(t, 1.0, score, "a schema that lists only required keys accepts them: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{}}]`, `[{"name":"save","arguments":{}}]`, tools)
	assert.Equal(t, 0.0, score, reasoning)
	assert.Contains(t, reasoning, `required parameter "id" is missing`)
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{}}]`, `[{"name":"save","arguments":{"id":null}}]`, tools)
	assert.Equal(t, 0.0, score, "a null required value is missing: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{"id":2}}]`, `[{"name":"save","arguments":{"id":1}}]`, tools)
	assert.Equal(t, 0.0, score, "an expected value still has to match: %s", reasoning)

	declared := `[{"name":"save","parameters":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}}]`
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{"id":1}}]`, `[{"name":"save","arguments":{"id":1,"extra":true}}]`, declared)
	assert.Equal(t, 0.0, score, "a schema that declares properties still rejects extra keys: %s", reasoning)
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

// A context that has ended answers with its error on the paths that never reach the
// matcher too, and a rendered expectation that is empty reads as no calls expected.
func TestToolCallAccuracy_CancelledContextAndRenderedEmptyExpectation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, pair := range [][2]string{{"[]", "[]"}, {"[]", `[{"name":"a"}]`}, {`[{"name":"a","arguments":{}}]`, "[]"}} {
		_, err := toolCallAccuracyEvaluator{}.Evaluate(ctx, Input{Variables: map[string]string{
			VariableExpectedToolCalls: pair[0], VariableToolCalls: pair[1],
		}})
		require.ErrorIs(t, err, context.Canceled, "%s vs %s", pair[0], pair[1])
	}

	for _, rendered := range []string{"{}", "[]"} {
		result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
			VariableExpectedToolCalls: "{{expected}}", VariableToolCalls: "[]", "expected": rendered,
		}})
		require.NoError(t, err, rendered)
		require.NotNil(t, result.Score.Number)
		assert.Equal(t, 1.0, *result.Score.Number, "an expectation that renders as %s expects no calls: %s", rendered, result.Reasoning)
	}
	score, _ := runToolCallAccuracy(t, "[]", `[{"name":"a","arguments":{}}]`, "")
	assert.Equal(t, 0.0, score, "a live context still scores a call that was not expected")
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

// A context that ends while a nested block is being searched stops the search at the
// next element, not only at the evaluation's entry or in a flat block's assignment.
func TestToolCallAccuracy_NestedBlockStopsWhenTheContextEnds(t *testing.T) {
	const expectedText = `[{"inAnyOrder":[{"anyOne":[{"name":"a","arguments":{}}]},{"anyOne":[{"name":"b","arguments":{}}]}]}]`
	const actualText = `[{"name":"b","arguments":{}},{"name":"a","arguments":{}}]`
	var expectedJSON, actualJSON any
	require.NoError(t, json.Unmarshal([]byte(expectedText), &expectedJSON))
	require.NoError(t, json.Unmarshal([]byte(actualText), &actualJSON))
	expected, err := parseToolCallElements(expectedJSON)
	require.NoError(t, err)
	actual, err := parseActualToolCalls(actualJSON)
	require.NoError(t, err)

	// The outer block's step is the one before a context read, so the first read falls on
	// an element inside it.
	m := toolCallMatcher{ctx: &endsAfterChecks{Context: context.Background()}, steps: matcherCheckEvery - 1}
	require.False(t, m.sequence(actual, expected))
	require.ErrorIs(t, m.err, context.Canceled)
	assert.Less(t, m.steps, 2*matcherCheckEvery)

	score, reasoning := runToolCallAccuracy(t, expectedText, actualText, "")
	assert.Equal(t, 1.0, score, "a live context matches the calls: %s", reasoning)
}

// An element that sets both block operators is ambiguous: neither validator may pick one
// and drop the other.
func TestToolCallAccuracy_RejectsElementWithBothBlockOperators(t *testing.T) {
	both := `[{"inAnyOrder":[],"anyOne":[{"name":"a"}]}]`
	require.Error(t, ValidToolCallsShape(both))
	_, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: both, VariableToolCalls: "[]",
	}})
	require.Error(t, err)
	require.NoError(t, ValidToolCallsShape(`[{"inAnyOrder":[{"name":"a"}]}]`))
	require.NoError(t, ValidToolCallsShape(`[{"anyOne":[{"name":"a"}]}]`))
}

// An element is one call or one block: a call that also sets a block operator would have
// its call silently dropped.
func TestToolCallAccuracy_RejectsElementThatIsACallAndABlock(t *testing.T) {
	for _, both := range []string{
		`[{"name":"charge","arguments":{},"inAnyOrder":[]}]`,
		`[{"function":{"name":"charge"},"anyOne":[{"name":"a"}]}]`,
	} {
		require.Error(t, ValidToolCallsShape(both), both)
		_, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
			VariableExpectedToolCalls: both, VariableToolCalls: `[{"name":"a","arguments":{}}]`,
		}})
		require.Error(t, err, both)
	}
	require.NoError(t, ValidToolCallsShape(`[{"name":"charge","arguments":{}}]`))
	require.NoError(t, ValidToolCallsShape(`[{"inAnyOrder":[{"name":"charge"}]}]`))
}

// Only JSON whitespace may sit inside an empty expectation; U+00A0 is not JSON whitespace.
func TestToolCallAccuracy_EmptyExpectationUsesJSONWhitespace(t *testing.T) {
	require.Error(t, ValidToolCallsShape("[ ]"))
	_, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: "[ ]", VariableToolCalls: "[]",
	}})
	require.Error(t, err)
	require.NoError(t, ValidToolCallsShape("[ ]"))
	require.NoError(t, ValidToolCallsShape("[\n]"))
}

func TestToolCallAccuracy_AdditionalPropertiesKeyword(t *testing.T) {
	call := `[{"name":"save","arguments":{}}]`
	extra := `[{"name":"save","arguments":{"extra":1}}]`

	open := `[{"name":"save","parameters":{"type":"object","additionalProperties":true,"properties":{"id":{"type":"integer"}}}}]`
	score, reasoning := runToolCallAccuracy(t, call, extra, open)
	assert.Equal(t, 1.0, score, "an explicit true accepts extra arguments: %s", reasoning)
	nestedOpen := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object","additionalProperties":true,"properties":{"id":{"type":"integer"}}}}}}]`
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{"item":{}}}]`, `[{"name":"save","arguments":{"item":{"extra":1}}}]`, nestedOpen)
	assert.Equal(t, 1.0, score, "an object argument with an explicit true accepts extra keys: %s", reasoning)

	unlisted := `[{"name":"save","parameters":{"type":"object","properties":{"id":{"type":"integer"}}}}]`
	score, reasoning = runToolCallAccuracy(t, call, extra, unlisted)
	assert.Equal(t, 0.0, score, "no keyword keeps rejecting extra arguments: %s", reasoning)

	closedNoProperties := `[{"name":"save","parameters":{"type":"object","additionalProperties":false}}]`
	score, reasoning = runToolCallAccuracy(t, call, extra, closedNoProperties)
	assert.Equal(t, 0.0, score, "a closed schema without properties rejects extra arguments: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, call, call, closedNoProperties)
	assert.Equal(t, 1.0, score, "no arguments fit a closed schema: %s", reasoning)
	onlyRequired := `[{"name":"save","parameters":{"type":"object","required":["id"]}}]`
	score, reasoning = runToolCallAccuracy(t, call, `[{"name":"save","arguments":{"id":1}}]`, onlyRequired)
	assert.Equal(t, 1.0, score, "a schema that only names required keys stays open: %s", reasoning)
}

func TestToolCallAccuracy_ExplicitNullForOptionalParameter(t *testing.T) {
	tools := `[{"name":"save","parameters":{"type":"object","properties":{"x":{"type":"null"}}}}]`
	call := `[{"name":"save","arguments":{"x":null}}]`
	score, reasoning := runToolCallAccuracy(t, call, call, tools)
	assert.Equal(t, 1.0, score, "a present null equals an expected null: %s", reasoning)
	score, reasoning = runToolCallAccuracy(t, call, `[{"name":"save","arguments":{}}]`, tools)
	assert.Equal(t, 0.0, score, "an absent key is still missing: %s", reasoning)
	typed := `[{"name":"save","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}]`
	score, reasoning = runToolCallAccuracy(t, `[{"name":"save","arguments":{"x":"a"}}]`, call, typed)
	assert.Equal(t, 0.0, score, "a null does not match an expected string: %s", reasoning)
}

func TestToolCallAccuracy_NullTypedParameterRejectsNonNull(t *testing.T) {
	tools := `[{"name":"save","parameters":{"type":"object","properties":{"x":{"type":"null"}}}}]`
	call := `[{"name":"save","arguments":{"x":1}}]`
	score, reasoning := runToolCallAccuracy(t, call, call, tools)
	assert.Equal(t, 0.0, score, "a non-null value does not fit a null schema: %s", reasoning)
	nested := `[{"name":"save","parameters":{"type":"object","properties":{"o":{"type":"object","properties":{"y":{"type":"null"}}}}}}]`
	nestedCall := `[{"name":"save","arguments":{"o":{"y":2}}}]`
	score, reasoning = runToolCallAccuracy(t, nestedCall, nestedCall, nested)
	assert.Equal(t, 0.0, score, "the check covers nested fields: %s", reasoning)
}

func TestToolCallAccuracy_EmptyNestedPropertiesStaysStrict(t *testing.T) {
	tools := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object","properties":{}}}}}]`
	expected := `[{"name":"save","arguments":{"item":{}}}]`
	score, reasoning := runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"extra":1}}}]`, tools)
	assert.Equal(t, 0.0, score, "a declared empty properties map lists no extra keys: %s", reasoning)
	open := `[{"name":"save","parameters":{"type":"object","properties":{"item":{"type":"object","properties":{},"additionalProperties":true}}}}]`
	score, reasoning = runToolCallAccuracy(t, expected, `[{"name":"save","arguments":{"item":{"extra":1}}}]`, open)
	assert.Equal(t, 1.0, score, "an explicit additionalProperties true keeps accepting them: %s", reasoning)
}

func TestToolCallAccuracy_PartiallyDecodedActualCallsScoreAsNoCalls(t *testing.T) {
	score, reasoning := runToolCallAccuracy(t, `[{"name":"save","arguments":{"x":0}}]`, `[{"name":"save","arguments":{"x":1e400}}]`, "")
	assert.Equal(t, 0.0, score, "a number that overflows is unreadable, not the zero the decoder leaves behind: %s", reasoning)
}

// toolCallList joins calls into a JSON list.
func toolCallList(calls ...string) string {
	return "[" + strings.Join(calls, ",") + "]"
}

// namedCall is a call to name with no arguments.
func namedCall(name string) string {
	return fmt.Sprintf(`{"name":%q,"arguments":{}}`, name)
}

// An inAnyOrder block with nested blocks holds at most maxInAnyOrderElements elements: a
// longer one is refused when saved and is an evaluator error, not a score of 0.
func TestToolCallAccuracy_NestedBlockOverLimitIsAnError(t *testing.T) {
	calls := make([]string, maxInAnyOrderElements)
	for i := range calls {
		calls[i] = namedCall(fmt.Sprintf("f%d", i))
	}
	over := `[{"inAnyOrder":[` + strings.Join(calls, ",") + `,{"inAnyOrder":[]}]}]`
	err := ValidToolCallsShape(over)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 16")
	_, err = toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: over, VariableToolCalls: toolCallList(calls...),
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 16")

	within := `[{"inAnyOrder":[` + strings.Join(calls[1:], ",") + `,{"inAnyOrder":[` + calls[0] + `]}]}]`
	require.NoError(t, ValidToolCallsShape(within))
	score, reasoning := runToolCallAccuracy(t, within, toolCallList(calls...), "")
	assert.Equal(t, 1.0, score, reasoning)
}

// A nested block that can end at more than one place keeps every one of them, so the
// elements after it are tried from each.
func TestToolCallAccuracy_InAnyOrderTriesEveryEndpoint(t *testing.T) {
	a, b := namedCall("a"), namedCall("b")
	expected := `[{"inAnyOrder":[{"anyOne":[[` + a + `],[` + b + `]]},{"anyOne":[[` + a + `],[` + b + `,` + a + `]]}]},` + a + `]`
	score, reasoning := runToolCallAccuracy(t, expected, toolCallList(a, b, a), "")
	assert.Equal(t, 1.0, score, reasoning)
	score, reasoning = runToolCallAccuracy(t, expected, toolCallList(a, b, a, b), "")
	assert.Equal(t, 0.0, score, reasoning)
}

// Empty alternatives of an anyOne block are one choice, to make no call, however many
// there are and whatever other alternatives sit beside them, as Maxim reads an anyOne block
// whose alternatives are all empty.
func TestToolCallAccuracy_EmptyAnyOneAlternatives(t *testing.T) {
	x := namedCall("x")
	for _, expected := range []string{
		`[{"anyOne":[[],[]]},` + x + `]`,
		`[{"anyOne":[[],[],[` + namedCall("a") + `]]},` + x + `]`,
		`[{"anyOne":[[]]},` + x + `]`,
		`[{"anyOne":[]},` + x + `]`,
	} {
		score, reasoning := runToolCallAccuracy(t, expected, toolCallList(x), "")
		assert.Equal(t, 1.0, score, "%s: %s", expected, reasoning)
	}
	score, reasoning := runToolCallAccuracy(t, `[{"anyOne":[[],[],[`+x+`]]},{"inAnyOrder":[]}]`, "[]", "")
	assert.Equal(t, 1.0, score, reasoning)
}

// A placeholder inside a string of arguments given as a JSON string is escaped for both
// layers, so a value with quotes and backslashes keeps the inner document valid.
func TestToolCallAccuracy_VariablesInsideStringEncodedArgumentsAreEscaped(t *testing.T) {
	result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"search","arguments":"{\"q\":\"{{query}}\"}"}]`,
		VariableToolCalls:         `[{"name":"search","arguments":{"q":"say \"hello\" \\ bye"}}]`,
		"query":                   `say "hello" \ bye`,
	}})
	require.NoError(t, err)
	assert.Equal(t, 1.0, *result.Score.Number, result.Reasoning)

	result, err = toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"search","arguments":"{\"q\":{{query}}}"}]`,
		VariableToolCalls:         `[{"name":"search","arguments":{"q":"say \"hello\""}}]`,
		"query":                   `"say \"hello\""`,
	}})
	require.NoError(t, err, "a placeholder outside the inner strings is escaped once, for the outer string")
	assert.Equal(t, 1.0, *result.Score.Number, result.Reasoning)
}

// A plain string value keeps its quotes as text, so a placeholder between them is escaped
// once and a value with a quote decodes to itself.
func TestToolCallAccuracy_VariablesBetweenQuotesInAPlainStringAreEscapedOnce(t *testing.T) {
	result, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
		VariableExpectedToolCalls: `[{"name":"search","arguments":{"q":"say \"{{term}}\""}}]`,
		VariableToolCalls:         `[{"name":"search","arguments":{"q":"say \"a\"b\""}}]`,
		"term":                    `a"b`,
	}})
	require.NoError(t, err)
	assert.Equal(t, 1.0, *result.Score.Number, result.Reasoning)
}

// Blocks that take no calls beside each nested level do not make the search of the level
// below run once per order of every level above it.
func TestToolCallAccuracy_ZeroWidthSiblingsFailInLinearWork(t *testing.T) {
	expected := namedCall("a")
	for range 25 {
		expected = `{"inAnyOrder":[` + expected + `,{"inAnyOrder":[]}]}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var result Result
	var err error
	allocated := allocatedBy(func() {
		result, err = toolCallAccuracyEvaluator{}.Evaluate(ctx, Input{Variables: map[string]string{
			VariableExpectedToolCalls: "[" + expected + "]", VariableToolCalls: toolCallList(namedCall("b")),
		}})
	})
	require.NoError(t, err)
	assert.Equal(t, 0.0, *result.Score.Number, result.Reasoning)
	assert.Less(t, allocated, uint64(1<<20), "25 levels allocated %d bytes", allocated)
}

// A placeholder outside a string, which the evaluator fills in with a JSON fragment, is
// read by the validator. A dataset cell has to be valid JSON first, so a save never
// hands it an unquoted placeholder.
func TestValidToolCallsShapeAcceptsUnquotedPlaceholders(t *testing.T) {
	require.NoError(t, ValidToolCallsShape(`[{"name":"f","arguments":{{args}}}]`))
	require.NoError(t, ValidToolCallsShape(`[{{call}}]`))
	require.NoError(t, ValidToolCallsShape(`{{calls}}`))
	require.Error(t, ValidToolCallsShape(`[{"name":"f","arguments":{{args}}`))
	require.Error(t, ValidToolCallsShape(`[{"tool":"f","arguments":{{args}}}]`))
}

// Arguments given as a string are checked as JSON unless they hold a complete placeholder
// to fill in: an unterminated brace pair is not one.
func TestValidToolCallsShapeChecksEncodedArgumentsWithoutAPlaceholder(t *testing.T) {
	require.Error(t, ValidToolCallsShape(`[{"name":"f","arguments":"{{"}]`))
	require.NoError(t, ValidToolCallsShape(`[{"name":"f","arguments":"{\"q\":\"{{query}}\"}"}]`))
	require.NoError(t, ValidToolCallsShape(`[{"name":"f","arguments":"{\"q\":1}"}]`))
}

// One evaluation reads at most maxToolCallsPerSide calls on each side.
func TestToolCallAccuracy_RejectsTooManyCalls(t *testing.T) {
	calls := make([]string, maxToolCallsPerSide+1)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"name":"f","arguments":{"i":%d}}`, i)
	}
	over, limit := toolCallList(calls...), toolCallList(calls[:maxToolCallsPerSide]...)
	err := ValidToolCallsShape(`[{"inAnyOrder":` + over + `}]`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 1000")
	for _, pair := range [][2]string{{`[{"inAnyOrder":` + over + `}]`, limit}, {limit, over}} {
		_, err := toolCallAccuracyEvaluator{}.Evaluate(context.Background(), Input{Variables: map[string]string{
			VariableExpectedToolCalls: pair[0], VariableToolCalls: pair[1],
		}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at most 1000")
	}
	require.NoError(t, ValidToolCallsShape(`[{"inAnyOrder":`+limit+`}]`))
	score, reasoning := runToolCallAccuracy(t, `[{"inAnyOrder":`+limit+`}]`, limit, "")
	assert.Equal(t, 1.0, score, reasoning)
}

// An expected number given as a string is read as JavaScript's Number() reads it.
func TestToolCallAccuracy_NumericStringsFollowJavaScript(t *testing.T) {
	tools := `[{"name":"f","parameters":{"type":"object","properties":{"n":{"type":"number"}}}}]`
	for _, c := range []struct {
		expected string
		actual   string
		score    float64
	}{
		{`"0x10"`, "16", 1}, {`"0X10"`, "16", 1}, {`"0b10000"`, "16", 1}, {`"0o20"`, "16", 1},
		{`"0x1p4"`, "16", 0}, {`"1_6"`, "16", 0}, {`"-0x10"`, "-16", 0},
		{`"16"`, "16", 1}, {`" 16 "`, "16", 1}, {`"1e3"`, "1000", 1}, {`".5"`, "0.5", 1}, {`""`, "0", 1},
		{`"inf"`, "1e308", 0}, {`"nan"`, "0", 0}, {`"Infinity"`, "1e308", 0},
	} {
		expected := `[{"name":"f","arguments":{"n":` + c.expected + `}}]`
		actual := `[{"name":"f","arguments":{"n":` + c.actual + `}}]`
		score, reasoning := runToolCallAccuracy(t, expected, actual, tools)
		assert.Equal(t, c.score, score, "%s vs %s: %s", c.expected, c.actual, reasoning)
	}
	assert.True(t, math.IsInf(toolNumber("Infinity"), 1))
	assert.True(t, math.IsInf(toolNumber("-Infinity"), -1))
	assert.True(t, math.IsNaN(toolNumber("infinity")))
}

// A call the model made with arguments that are not a JSON object is a wrong call, which
// scores 0, not an evaluator error.
func TestToolCallAccuracy_MalformedActualArgumentsScoreZero(t *testing.T) {
	score, reasoning := runToolCallAccuracy(t, `[{"name":"f","arguments":{}}]`, `[{"name":"f","arguments":"{bad"}]`, "")
	assert.Equal(t, 0.0, score, reasoning)
	assert.Contains(t, reasoning, "not a JSON object")
	score, reasoning = runToolCallAccuracy(t, `[{"inAnyOrder":[{"name":"f","arguments":{}},{"name":"g","arguments":{}}]}]`, `[{"name":"g","arguments":[1]},{"name":"f","arguments":{}}]`, "")
	assert.Equal(t, 0.0, score, reasoning)
}

// The one-to-one matching of a flat block compares pairs against a schema without writing
// the reason each pair differs.
func TestToolCallAccuracy_FlatBlockWithSchemaBuildsNoReasonPerPair(t *testing.T) {
	calls := make([]string, 500)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"name":"f","arguments":{"s":"v%d"}}`, i)
	}
	expected := `[{"inAnyOrder":[` + strings.Join(calls, ",") + `]}]`
	slices.Reverse(calls)
	actual := "[" + strings.Join(calls, ",") + "]"
	tools := `[{"name":"f","parameters":{"type":"object","properties":{"s":{"type":"string"}}}}]`
	var score float64
	var reasoning string
	allocated := allocatedBy(func() { score, reasoning = runToolCallAccuracy(t, expected, actual, tools) })
	assert.Equal(t, 1.0, score, reasoning)
	assert.Less(t, allocated, uint64(8<<20), "250,000 comparisons against a schema allocated %d bytes", allocated)
}

// A block whose only member is ambiguous at the end of the transcript fails with the
// ambiguity named, not with a claim that every member fit.
func TestToolCallAccuracy_ZeroWidthAmbiguousMemberIsNotReportedAsFitting(t *testing.T) {
	score, reasoning := runToolCallAccuracy(t,
		`[{"inAnyOrder":[{"anyOne":[{"inAnyOrder":[]},{"anyOne":[]}]}]}]`, `[]`, "")
	assert.Equal(t, 0.0, score)
	assert.NotContains(t, reasoning, "each element fits")
	assert.Contains(t, reasoning, "no tool call satisfied")
}
