package evals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// BuiltinToolCallAccuracy is the catalog key of the tool call accuracy metric.
const BuiltinToolCallAccuracy = "tool_call_accuracy"

// Variables the tool call accuracy metric reads.
const (
	VariableExpectedToolCalls = "expected_tool_calls" // what should have been called, in the grammar below
	VariableToolCalls         = "tool_calls"          // what the model called
	VariableTools             = "tools"               // optional: the tool definitions, with their JSON schemas
)

// Keywords of the expected calls grammar. They keep Maxim's spelling, so a dataset
// exported from Maxim scores the same here.
const (
	toolCallsInAnyOrder = "inAnyOrder"
	toolCallsAnyOne     = "anyOne"
)

// toolCall is one call: a function name and its arguments.
// A call the model made whose arguments are not a JSON object is malformed: it is kept
// with its name, and matches no expected call.
type toolCall struct {
	name      string
	args      map[string]any
	malformed bool
}

// toolCallElement is one element of the expected calls: a call, an inAnyOrder block
// or an anyOne block. Blocks nest.
type toolCallElement struct {
	call       *toolCall
	inAnyOrder []toolCallElement
	anyOne     [][]toolCallElement
	block      string // "", toolCallsInAnyOrder or toolCallsAnyOne
}

// toolCallAccuracyEvaluator is a port of Maxim's ToolsCallingAccuracyEvaluator, which
// follows the Berkeley Function Calling Leaderboard rules. The score is 1 when the
// calls the model made satisfy the whole expected sequence with nothing left over,
// and 0 otherwise.
type toolCallAccuracyEvaluator struct{}

// RequiredVariables names the variables every row must give: the expected and the actual calls.
func (toolCallAccuracyEvaluator) RequiredVariables() []string {
	return []string{VariableExpectedToolCalls, VariableToolCalls}
}

// jsonWhitespace are the characters JSON allows between tokens. strings.TrimSpace also
// removes U+00A0 and other Unicode spaces, which a JSON decoder rejects.
const jsonWhitespace = " \t\r\n"

// emptyToolCalls reports whether a variable holds no calls at all: nothing, null, or an
// empty list or object, with any JSON whitespace inside the brackets.
func emptyToolCalls(raw string) bool {
	trimmed := strings.Trim(raw, jsonWhitespace)
	switch trimmed {
	case "", "null":
		return true
	}
	if len(trimmed) < 2 {
		return false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	if (first != '[' || last != ']') && (first != '{' || last != '}') {
		return false
	}
	return strings.Trim(trimmed[1:len(trimmed)-1], jsonWhitespace) == ""
}

// Evaluate scores the model's tool calls against the expected ones. A context that has
// ended is an error, never a score, including on the paths that do not reach the matcher.
func (e toolCallAccuracyEvaluator) Evaluate(ctx context.Context, in Input) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result, err := e.evaluate(ctx, in)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return result, nil
}

// evaluate reads both sides, renders the expected calls as a template and matches them.
func (toolCallAccuracyEvaluator) evaluate(ctx context.Context, in Input) (Result, error) {
	expectedRaw := in.Variables[VariableExpectedToolCalls]
	actualRaw := in.Variables[VariableToolCalls]
	expectedEmpty, actualEmpty := emptyToolCalls(expectedRaw), emptyToolCalls(actualRaw)
	if expectedEmpty && actualEmpty {
		return Result{Score: NumberScore(1), Reasoning: "The model completed the task without making any tool calls, as expected."}, nil
	}

	// A tool_calls document that cannot be read counts as no calls, as in Maxim. A call in
	// it whose arguments cannot be read is a wrong call.
	var actualJSON any
	if !actualEmpty {
		if err := json.Unmarshal([]byte(actualRaw), &actualJSON); err != nil {
			// The decoder keeps what it read before the error, which is not what was sent.
			actualJSON = nil
		}
	}
	actual, err := parseActualToolCalls(actualJSON)
	if err != nil {
		return Result{}, err
	}
	if len(actual) > maxToolCallsPerSide {
		return Result{}, fmt.Errorf("tool_calls has %d calls; at most %d are supported", len(actual), maxToolCallsPerSide)
	}
	// No calls against a real expectation still goes through the matcher below: an
	// expectation can allow making no call, with an empty block or an empty alternative.
	noCallsExpected := func() Result {
		if len(actual) == 0 {
			return Result{Score: NumberScore(1), Reasoning: "The model completed the task without making any tool calls, as expected."}
		}
		return Result{Score: NumberScore(0), Reasoning: fmt.Sprintf("No tool calls were expected, but the model made %d.", len(actual))}
	}
	if expectedEmpty {
		return noCallsExpected(), nil
	}

	// The expected calls may refer to other variables of the row, as in Maxim.
	expectedText := compileTemplate(expectedRaw).renderJSON(in)
	if emptyToolCalls(expectedText) {
		return noCallsExpected(), nil
	}
	var expectedJSON any
	if err := json.Unmarshal([]byte(expectedText), &expectedJSON); err != nil {
		return Result{}, fmt.Errorf("expected_tool_calls is not valid JSON after variables were filled in: %w", err)
	}
	expected, err := parseToolCallElements(expectedJSON)
	if err != nil {
		return Result{}, fmt.Errorf("expected_tool_calls: %w", err)
	}
	if n := countToolCalls(expected); n > maxToolCallsPerSide {
		return Result{}, fmt.Errorf("expected_tool_calls has %d calls; at most %d are supported", n, maxToolCallsPerSide)
	}
	schemas, err := parseToolSchemas(in.Variables[VariableTools])
	if err != nil {
		return Result{}, err
	}

	matcher := toolCallMatcher{ctx: ctx, schemas: schemas}
	matched := matcher.sequence(actual, expected)
	if matcher.err != nil {
		return Result{}, matcher.err
	}
	if matched {
		return Result{Score: NumberScore(1), Reasoning: matcher.reasoning("All expected tool calls matched.")}, nil
	}
	return Result{Score: NumberScore(0), Reasoning: matcher.reasoning("The tool calls did not match what was expected.")}, nil
}

// ---------------------------------------------------------------------------
// Parsing
// ---------------------------------------------------------------------------

// ValidToolCallsShape checks that an expected_tool_calls value has the shape Tool Call
// Accuracy reads: empty, one element, or a list of elements, where an element is an object
// and an inAnyOrder or anyOne block holds a list of elements, within the evaluator's limits
// on calls and on the elements of a block with nested blocks. It checks the shape only:
// arguments given as a string may be a template that becomes JSON once variables are filled
// in, and a placeholder outside a string, which the evaluator fills in with a JSON fragment,
// is read as one call. The validator reads that unquoted form, but a dataset cell must be
// valid JSON before it reaches the validator, so only quoted placeholders arrive from a save.
func ValidToolCallsShape(raw string) error {
	if emptyToolCalls(raw) {
		return nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		rendered, templated := renderPlaceholdersAsCalls(raw)
		if !templated || json.Unmarshal([]byte(rendered), &decoded) != nil {
			return fmt.Errorf("expected_tool_calls is not valid JSON: %w", err)
		}
	}
	if err := toolCallElementsShape(decoded); err != nil {
		return err
	}
	if n := countExpectedCalls(decoded); n > maxToolCallsPerSide {
		return fmt.Errorf("expected_tool_calls has %d calls; at most %d are supported", n, maxToolCallsPerSide)
	}
	return nil
}

// placeholderCall stands in for each placeholder when an expectation is checked before its
// variables are known: outside a string it is a call, which fits wherever an element or an
// arguments object goes, and inside a string it keeps the placeholder braces the string
// arguments check skips.
const placeholderCall = `{"name":"{{placeholder}}"}`

// renderPlaceholdersAsCalls fills every placeholder of raw with placeholderCall, the way the
// evaluator fills in variables. It reports false when raw has no placeholder.
func renderPlaceholdersAsCalls(raw string) (string, bool) {
	t := compileTemplate(raw)
	if len(t.names) == 0 {
		return "", false
	}
	variables := make(map[string]string, len(t.names))
	for _, name := range t.names {
		variables[name] = placeholderCall
	}
	return t.renderJSON(Input{Variables: variables}), true
}

// countExpectedCalls counts the calls of a decoded expectation through every block and
// every anyOne alternative.
func countExpectedCalls(v any) int {
	switch value := v.(type) {
	case []any:
		n := 0
		for _, item := range value {
			n += countExpectedCalls(item)
		}
		return n
	case map[string]any:
		if list, ok := value[toolCallsInAnyOrder].([]any); ok {
			return countExpectedCalls(list)
		}
		if list, ok := value[toolCallsAnyOne].([]any); ok {
			return countExpectedCalls(list)
		}
		return 1
	}
	return 0
}

// countToolCalls counts the calls of parsed elements through every block and every anyOne
// alternative.
func countToolCalls(elements []toolCallElement) int {
	n := 0
	for i := range elements {
		switch element := &elements[i]; element.block {
		case toolCallsInAnyOrder:
			n += countToolCalls(element.inAnyOrder)
		case toolCallsAnyOne:
			for _, branch := range element.anyOne {
				n += countToolCalls(branch)
			}
		default:
			n++
		}
	}
	return n
}

// isBlockObject reports whether a decoded element is an inAnyOrder or anyOne block.
func isBlockObject(v any) bool {
	object, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, inAnyOrder := object[toolCallsInAnyOrder]
	_, anyOne := object[toolCallsAnyOne]
	return inAnyOrder || anyOne
}

// errNestedBlockTooLong is the error for an inAnyOrder block with nested blocks and more
// elements than maxInAnyOrderElements.
var errNestedBlockTooLong = fmt.Errorf("an %s block with nested blocks may hold at most %d elements", toolCallsInAnyOrder, maxInAnyOrderElements)

// toolCallElementsShape checks a list of elements, or one element on its own.
func toolCallElementsShape(v any) error {
	if v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	for _, item := range list {
		if err := toolCallElementShape(item); err != nil {
			return err
		}
	}
	return nil
}

// toolCallElementShape checks one element: a call or a block.
func toolCallElementShape(v any) error {
	object, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("an element must be an object, got %s", describeJSON(v))
	}
	if err := checkOneBlockOperator(object); err != nil {
		return err
	}
	if raw, ok := object[toolCallsInAnyOrder]; ok {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("%s must hold a list", toolCallsInAnyOrder)
		}
		if len(list) > maxInAnyOrderElements && slices.ContainsFunc(list, isBlockObject) {
			return errNestedBlockTooLong
		}
		return toolCallElementsShape(list)
	}
	if raw, ok := object[toolCallsAnyOne]; ok {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("%s must hold a list", toolCallsAnyOne)
		}
		// The same two forms parseToolCallElement reads: a list of sequences, or a list of elements.
		nested := len(list) > 0
		if nested {
			_, nested = list[0].([]any)
		}
		for _, item := range list {
			if !nested {
				if err := toolCallElementShape(item); err != nil {
					return err
				}
				continue
			}
			sequence, ok := item.([]any)
			if !ok {
				return fmt.Errorf("every alternative of %s must be a list when the first one is", toolCallsAnyOne)
			}
			if err := toolCallElementsShape(sequence); err != nil {
				return err
			}
		}
		return nil
	}
	// A plain call, read the way parseToolCall reads it. Arguments given as a string must
	// decode to an object, unless they hold a template placeholder that is filled in later.
	name, arguments, hasArguments := toolCallParts(object)
	if name == "" {
		return errToolCallNeedsName
	}
	if hasArguments && arguments != nil {
		switch value := arguments.(type) {
		case map[string]any:
		case string:
			if len(compileTemplate(value).names) > 0 {
				return nil
			}
			var decoded any
			if err := json.Unmarshal([]byte(value), &decoded); err != nil {
				return fmt.Errorf("the arguments of %q are not valid JSON", name)
			}
			if _, ok := decoded.(map[string]any); !ok {
				return fmt.Errorf("the arguments of %q must be an object, got %s", name, describeJSON(decoded))
			}
		default:
			return fmt.Errorf("the arguments of %q must be an object, got %s", name, describeJSON(arguments))
		}
	}
	return nil
}

// parseToolCallElements reads a list of elements, or one element on its own.
func parseToolCallElements(v any) ([]toolCallElement, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	elements := make([]toolCallElement, 0, len(list))
	for _, item := range list {
		element, err := parseToolCallElement(item)
		if err != nil {
			return nil, err
		}
		elements = append(elements, element)
	}
	return elements, nil
}

// checkOneBlockOperator rejects an element that is not exactly one call or one block: one
// that sets both inAnyOrder and anyOne, or names a call beside a block. The readers pick
// one and would silently drop the other.
func checkOneBlockOperator(object map[string]any) error {
	_, inAnyOrder := object[toolCallsInAnyOrder]
	_, anyOne := object[toolCallsAnyOne]
	if inAnyOrder && anyOne {
		return fmt.Errorf("an element cannot set both %s and %s", toolCallsInAnyOrder, toolCallsAnyOne)
	}
	if inAnyOrder || anyOne {
		block := toolCallsInAnyOrder
		if anyOne {
			block = toolCallsAnyOne
		}
		if name, _, _ := toolCallParts(object); name != "" {
			return fmt.Errorf("an element cannot be both a call to %q and a %s block", name, block)
		}
	}
	return nil
}

// parseToolCallElement reads one element of the expected calls: a call or a block.
func parseToolCallElement(v any) (toolCallElement, error) {
	object, ok := v.(map[string]any)
	if !ok {
		return toolCallElement{}, fmt.Errorf("an element must be an object, got %s", describeJSON(v))
	}
	if err := checkOneBlockOperator(object); err != nil {
		return toolCallElement{}, err
	}
	if raw, ok := object[toolCallsInAnyOrder]; ok {
		list, ok := raw.([]any)
		if !ok {
			return toolCallElement{}, fmt.Errorf("%s must hold a list", toolCallsInAnyOrder)
		}
		elements, err := parseToolCallElements(list)
		if err != nil {
			return toolCallElement{}, err
		}
		if len(elements) > maxInAnyOrderElements && !onlyCalls(elements) {
			return toolCallElement{}, errNestedBlockTooLong
		}
		return toolCallElement{block: toolCallsInAnyOrder, inAnyOrder: elements}, nil
	}
	if raw, ok := object[toolCallsAnyOne]; ok {
		list, ok := raw.([]any)
		if !ok {
			return toolCallElement{}, fmt.Errorf("%s must hold a list", toolCallsAnyOne)
		}
		element := toolCallElement{block: toolCallsAnyOne, anyOne: make([][]toolCallElement, 0, len(list))}
		// A list of lists gives each alternative as a sequence. A plain list makes each
		// item an alternative of one element.
		nested := len(list) > 0
		if nested {
			_, nested = list[0].([]any)
		}
		for _, item := range list {
			var branch []toolCallElement
			var err error
			if nested {
				sequence, ok := item.([]any)
				if !ok {
					return toolCallElement{}, fmt.Errorf("every alternative of %s must be a list when the first one is", toolCallsAnyOne)
				}
				branch, err = parseToolCallElements(sequence)
			} else {
				var single toolCallElement
				single, err = parseToolCallElement(item)
				branch = []toolCallElement{single}
			}
			if err != nil {
				return toolCallElement{}, err
			}
			element.anyOne = append(element.anyOne, branch)
		}
		return element, nil
	}
	call, err := parseToolCall(object)
	if err != nil {
		return toolCallElement{}, err
	}
	return toolCallElement{call: call}, nil
}

var errToolCallNeedsName = errors.New(`a tool call needs a name: use {"name": "function_name", "arguments": {}}, or the OpenAI, Anthropic or Bedrock tool call shape`)

// toolCallParts reads the name and arguments of a call in the plain, OpenAI, Anthropic
// or Bedrock shape.
func toolCallParts(object map[string]any) (name string, arguments any, hasArguments bool) {
	name, _ = object["name"].(string)
	arguments, hasArguments = object["arguments"]
	if function, ok := object["function"].(map[string]any); ok { // OpenAI
		name, _ = function["name"].(string)
		arguments, hasArguments = function["arguments"]
	} else if use, ok := object["toolUse"].(map[string]any); ok { // Bedrock
		name, _ = use["name"].(string)
		arguments, hasArguments = use["input"]
	} else if input, ok := object["input"]; ok && !hasArguments { // Anthropic
		arguments, hasArguments = input, true
	}
	return name, arguments, hasArguments
}

// parseToolCall reads a call in the plain, OpenAI, Anthropic or Bedrock shape.
func parseToolCall(object map[string]any) (*toolCall, error) {
	name, arguments, hasArguments := toolCallParts(object)
	if name == "" {
		return nil, errToolCallNeedsName
	}
	call := &toolCall{name: name, args: map[string]any{}}
	if !hasArguments || arguments == nil {
		return call, nil
	}
	if text, ok := arguments.(string); ok {
		var decoded any
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return nil, fmt.Errorf("the arguments of %q are not valid JSON", name)
		}
		arguments = decoded
	}
	args, ok := arguments.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the arguments of %q must be an object", name)
	}
	call.args = args
	return call, nil
}

// errToolCallsHoldBlock is the error for a block among the calls the model made.
var errToolCallsHoldBlock = errors.New("tool_calls must be a list of calls; inAnyOrder and anyOne belong in expected_tool_calls")

// parseActualToolCalls reads the calls the model made: a list of calls, or one call on its
// own. A call whose arguments are not a JSON object is kept as malformed, since it is a
// wrong call, not one the evaluator cannot score; a call without a name and a block are
// errors.
func parseActualToolCalls(v any) ([]toolCall, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	calls := make([]toolCall, 0, len(list))
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool_calls: an element must be an object, got %s", describeJSON(item))
		}
		if isBlockObject(object) {
			return nil, errToolCallsHoldBlock
		}
		call, err := parseToolCall(object)
		if err != nil {
			name, _, _ := toolCallParts(object)
			if name == "" {
				return nil, fmt.Errorf("tool_calls: %w", err)
			}
			call = &toolCall{name: name, malformed: true}
		}
		calls = append(calls, *call)
	}
	return calls, nil
}

// parseToolSchemas reads the tool definitions into a map of function name to its
// parameter schema. It accepts the OpenAI, plain, Anthropic and Bedrock shapes.
func parseToolSchemas(raw string) (map[string]map[string]any, error) {
	if emptyToolCalls(raw) {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, fmt.Errorf("tools is not valid JSON: %w", err)
	}
	list, ok := decoded.([]any)
	if !ok {
		list = []any{decoded}
	}
	schemas := make(map[string]map[string]any, len(list))
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if function, ok := object["function"].(map[string]any); ok {
			object = function
		} else if spec, ok := object["toolSpec"].(map[string]any); ok {
			object = spec
		}
		name, _ := object["name"].(string)
		if name == "" {
			continue
		}
		var schema any
		for _, key := range []string{"parameters", "input_schema", "inputSchema"} {
			if value, ok := object[key]; ok {
				schema = value
				break
			}
		}
		if wrapped, ok := schema.(map[string]any); ok {
			if inner, ok := wrapped["json"].(map[string]any); ok && wrapped["type"] == nil { // Bedrock
				schema = inner
			}
		}
		if text, ok := schema.(string); ok {
			var parsed any
			if err := json.Unmarshal([]byte(text), &parsed); err != nil {
				continue // an unreadable schema means the function is compared without one
			}
			schema = parsed
		}
		if parameters, ok := schema.(map[string]any); ok {
			schemas[name] = parameters
		}
	}
	return schemas, nil
}

// ---------------------------------------------------------------------------
// Matching
// ---------------------------------------------------------------------------

// toolCallMatcher walks the expected elements against the actual calls and records
// why each one matched or did not. While quiet is above zero it records nothing: a search
// whose notes are thrown away (an order tried, a pair compared for the one-to-one
// matching, the diagnostics of a nested block) does not format them. It checks ctx every
// matcherCheckEvery steps and, once ctx has ended, fails every match and keeps the error.
type toolCallMatcher struct {
	ctx     context.Context
	schemas map[string]map[string]any
	notes   []string
	quiet   int
	steps   int
	err     error
	// ends holds, for a block already matched from a position, every position it can end
	// at. A block is matched from the same position by many searches (each order of each
	// block around it); a search that keeps no notes reads it from here.
	ends map[toolCallStart][]int
}

// toolCallStart is a block of the parsed expectation and a position in the actual calls.
// The parsed elements are not copied while one evaluation runs, so the pointer names one
// block.
type toolCallStart struct {
	element *toolCallElement
	at      int
}

// matcherCheckEvery is how many element and pair comparisons run between two reads of
// the matcher's context.
const matcherCheckEvery = 1024

// stopped counts one step and reports whether the matcher's context has ended.
func (m *toolCallMatcher) stopped() bool {
	if m.err != nil {
		return true
	}
	if m.steps%matcherCheckEvery == 0 && m.ctx != nil {
		m.err = m.ctx.Err()
	}
	m.steps++
	return m.err != nil
}

// silently runs fn with notes off.
func (m *toolCallMatcher) silently(fn func()) {
	m.quiet++
	defer func() { m.quiet-- }()
	fn()
}

// note records why a comparison matched or failed, unless the matcher is quiet.
func (m *toolCallMatcher) note(ok bool, format string, args ...any) {
	if m.quiet > 0 {
		return
	}
	prefix := "FAIL: "
	if ok {
		prefix = "ok: "
	}
	m.notes = append(m.notes, prefix+fmt.Sprintf(format, args...))
}

// reasoning joins the summary and the notes into the result's reasoning.
func (m *toolCallMatcher) reasoning(summary string) string {
	var b strings.Builder
	b.WriteString(summary)
	for _, note := range m.notes {
		b.WriteByte('\n')
		b.WriteString(note)
	}
	return b.String()
}

// sequence matches the top-level expected elements in order. Every actual call must
// be used: an extra call fails the match. An element that can end at several positions
// is followed from each of them.
func (m *toolCallMatcher) sequence(actual []toolCall, expected []toolCallElement) bool {
	positions := []int{0}
	for i := range expected {
		element := &expected[i]
		if element.call != nil && positions[0] >= len(actual) {
			m.note(false, "element %d: expected a call to %q, but the model made no more tool calls", i+1, element.call.name)
			return false
		}
		if positions = m.advance(actual, element, positions); len(positions) == 0 {
			return false
		}
	}
	if !slices.Contains(positions, len(actual)) {
		next := positions[len(positions)-1]
		names := make([]string, 0, len(actual)-next)
		for _, call := range actual[next:] {
			names = append(names, strconv.Quote(call.name))
		}
		m.note(false, "the model made %d tool call(s) that were not expected: %s", len(actual)-next, strings.Join(names, ", "))
		return false
	}
	return true
}

// advance matches an element from each position the elements before it can end at, which
// are sorted, and returns every position it can end at in turn, sorted and distinct. From
// one position the element explains itself; from several it is searched without notes and
// only a failure is explained.
func (m *toolCallMatcher) advance(actual []toolCall, element *toolCallElement, positions []int) []int {
	if len(positions) == 1 {
		return m.element(actual, element, positions[0])
	}
	var ends []int
	m.silently(func() {
		for _, at := range positions {
			ends = append(ends, m.element(actual, element, at)...)
		}
	})
	if len(ends) == 0 {
		m.note(false, "no place the elements before it can end at lets %s match", describeToolCallElement(*element))
		return nil
	}
	slices.Sort(ends)
	return slices.Compact(ends)
}

// element matches one element from start and returns every position it can end at, sorted
// and distinct, or none when it does not match. The positions a block returns are shared
// with the matcher's cache, so callers do not change them.
func (m *toolCallMatcher) element(actual []toolCall, element *toolCallElement, start int) []int {
	if m.stopped() {
		return nil
	}
	if element.call != nil {
		if start >= len(actual) {
			m.note(false, "expected a call to %q, but the model made no more tool calls", element.call.name)
			return nil
		}
		if m.call(actual[start], *element.call) {
			return []int{start + 1}
		}
		return nil
	}
	key := toolCallStart{element: element, at: start}
	if ends, known := m.ends[key]; known && m.quiet > 0 {
		return ends
	}
	var ends []int
	switch element.block {
	case toolCallsInAnyOrder:
		ends = m.inAnyOrder(actual, element.inAnyOrder, start)
	case toolCallsAnyOne:
		ends = m.anyOne(actual, element.anyOne, start)
	}
	// A search the context ended is no answer, so it is not kept.
	if m.err == nil {
		if m.ends == nil {
			m.ends = make(map[toolCallStart][]int)
		}
		m.ends[key] = ends
	}
	return ends
}

// call compares one actual call with one expected call.
func (m *toolCallMatcher) call(actual, expected toolCall) bool {
	if actual.name != expected.name {
		m.note(false, "function name mismatch: expected %q, got %q", expected.name, actual.name)
		return false
	}
	if actual.malformed {
		m.note(false, "%q: the model's arguments are not a JSON object", expected.name)
		return false
	}
	schema, known := m.schemas[expected.name]
	if !known {
		if !reflect.DeepEqual(actual.args, expected.args) {
			m.note(false, "%q: arguments differ (compared by equality, no schema for this function)", expected.name)
			return false
		}
		m.note(true, "%q matched (compared by equality, no schema for this function)", expected.name)
		return true
	}
	before := len(m.notes)
	ok := m.parameters(actual.args, expected.args, schema, expected.name)
	if ok {
		m.notes = m.notes[:before]
		m.note(true, "%q matched", expected.name)
	}
	return ok
}

// inAnyOrder matches a block whose elements may come in any order: from start, each
// element takes the calls it needs, one element after another, and the block takes
// what its elements took together. Every assignment is tried, so an element that also
// fits a call another element needs does not keep it from that element, and a nested
// block takes as many calls as the branch or the elements it matched take. It returns
// every position the block can end at.
func (m *toolCallMatcher) inAnyOrder(actual []toolCall, expected []toolCallElement, start int) []int {
	if len(expected) == 0 {
		return []int{start}
	}
	least := 0
	for _, element := range expected {
		least += minToolCalls(element)
	}
	if len(actual)-start < least {
		m.note(false, "inAnyOrder block needs %d tool call(s), but only %d were left", least, max(len(actual)-start, 0))
		return nil
	}
	before := len(m.notes)
	var ends []int
	if onlyCalls(expected) {
		if m.assignCalls(actual[start:start+len(expected)], expected) {
			ends = []int{start + len(expected)}
		}
	} else {
		ends = m.orderElements(actual, expected, start)
	}
	m.notes = m.notes[:before]
	if len(ends) == 0 {
		// Inside a search that throws its notes away, the reason is not worked out.
		if m.quiet > 0 || m.err != nil {
			return nil
		}
		for i := range expected {
			if !m.fitsSomewhere(actual, &expected[i], start) {
				m.note(false, "inAnyOrder block: no tool call satisfied %s", describeToolCallElement(expected[i]))
				return nil
			}
		}
		m.note(false, "inAnyOrder block: each element fits a tool call, but no order of the %d element(s) fits the calls together", len(expected))
		return nil
	}
	if len(ends) == 1 {
		m.note(true, "inAnyOrder block matched %d tool call(s)", ends[0]-start)
	} else {
		m.note(true, "inAnyOrder block matched, taking %d to %d tool call(s)", ends[0]-start, ends[len(ends)-1]-start)
	}
	return ends
}

// onlyCalls reports whether every element is a single call.
func onlyCalls(elements []toolCallElement) bool {
	for _, element := range elements {
		if element.call == nil {
			return false
		}
	}
	return true
}

// minToolCalls is the fewest actual calls an element can take.
func minToolCalls(element toolCallElement) int {
	switch element.block {
	case toolCallsInAnyOrder:
		n := 0
		for _, inner := range element.inAnyOrder {
			n += minToolCalls(inner)
		}
		return n
	case toolCallsAnyOne:
		least := -1
		for _, branch := range element.anyOne {
			n := 0
			for _, inner := range branch {
				n += minToolCalls(inner)
			}
			if least < 0 || n < least {
				least = n
			}
		}
		return max(least, 0)
	}
	return 1
}

// assignCalls matches expected calls to the calls of window one to one, in any order, by
// augmenting paths: an expected call that fits a call already given to another one takes
// it when that other one can move to a call it also fits. The search counts its steps like
// the fit matrix does, so it stops once the matcher's context ends.
func (m *toolCallMatcher) assignCalls(window []toolCall, expected []toolCallElement) bool {
	fits := make([][]bool, len(expected))
	m.silently(func() {
		for i, element := range expected {
			fits[i] = make([]bool, len(window))
			for j := range window {
				if m.stopped() {
					return
				}
				fits[i][j] = m.call(window[j], *element.call)
			}
		}
	})
	if m.err != nil {
		return false
	}
	owner := make([]int, len(window)) // the expected call holding each actual call, or -1
	for j := range owner {
		owner[j] = -1
	}
	var take func(i int, seen []bool) bool
	take = func(i int, seen []bool) bool {
		for j := range window {
			if m.stopped() {
				return false
			}
			if !fits[i][j] || seen[j] {
				continue
			}
			seen[j] = true
			if owner[j] < 0 || take(owner[j], seen) {
				owner[j] = i
				return true
			}
		}
		return false
	}
	for i := range expected {
		if !take(i, make([]bool, len(window))) {
			return false
		}
	}
	return m.err == nil
}

// maxToolCallsPerSide bounds the calls one evaluation reads on each side: the expected
// calls, counted through every block, and the calls the model made. It bounds the fit
// matrix of a flat inAnyOrder block, which compares every expected call with every actual
// call, and so the work of one evaluation.
const maxToolCallsPerSide = 1000

// maxInAnyOrderElements bounds an inAnyOrder block that holds nested blocks, whose orders
// are searched one by one. Parsing refuses a longer one.
const maxInAnyOrderElements = 16

// orderElements tries the orders of a block that holds nested blocks: each element in turn
// takes the calls it needs from where the previous one stopped. A state (the elements
// placed and the position reached) is searched once. It returns every position the block
// can end at, sorted.
func (m *toolCallMatcher) orderElements(actual []toolCall, expected []toolCallElement, start int) []int {
	type state struct {
		placed uint32
		at     int
	}
	seen := make(map[state]struct{})
	all := uint32(1)<<len(expected) - 1
	var ends []int
	var place func(placed uint32, at int)
	place = func(placed uint32, at int) {
		key := state{placed, at}
		if _, known := seen[key]; known || m.err != nil {
			return
		}
		seen[key] = struct{}{}
		if placed == all {
			ends = append(ends, at)
			return
		}
		for i := range expected {
			if placed&(1<<i) != 0 {
				continue
			}
			var next []int
			m.silently(func() { next = m.element(actual, &expected[i], at) })
			for _, end := range next {
				place(placed|1<<i, end)
			}
		}
	}
	place(0, start)
	slices.Sort(ends) // each end is reached once, as its state is searched once
	return ends
}

// fitsSomewhere reports whether an element matches from some position at or after start,
// the end of the transcript included, so a failed block can name the element nothing
// satisfied. An element that takes no call matches only where the matcher accepts it.
func (m *toolCallMatcher) fitsSomewhere(actual []toolCall, element *toolCallElement, start int) bool {
	fits := false
	m.silently(func() {
		for at := start; at <= len(actual) && !fits; at++ {
			fits = len(m.element(actual, element, at)) > 0
		}
	})
	return fits
}

// anyOne matches a block of alternatives. Exactly one must match: two matching
// alternatives make the expectation ambiguous, which fails. Empty alternatives are one
// choice, to make no call, however many the block lists, and a block with no alternatives
// takes no call. It returns every position the matching alternative can end at.
func (m *toolCallMatcher) anyOne(actual []toolCall, branches [][]toolCallElement, start int) []int {
	if len(branches) == 0 {
		return []int{start}
	}
	firstEmpty := slices.IndexFunc(branches, func(branch []toolCallElement) bool { return len(branch) == 0 })
	repeatsEmpty := func(i int) bool { return len(branches[i]) == 0 && i != firstEmpty }
	before := len(m.notes)
	for i := range branches {
		if repeatsEmpty(i) {
			continue
		}
		ends := m.branch(actual, branches[i], start)
		if len(ends) == 0 {
			continue
		}
		for j := i + 1; j < len(branches); j++ {
			if repeatsEmpty(j) {
				continue
			}
			var other []int
			m.silently(func() { other = m.branch(actual, branches[j], start) })
			if len(other) > 0 {
				m.notes = m.notes[:before]
				m.note(false, "anyOne block is ambiguous: alternatives %d and %d both match", i+1, j+1)
				return nil
			}
		}
		m.notes = m.notes[:before]
		m.note(true, "anyOne block matched alternative %d", i+1)
		return ends
	}
	m.note(false, "anyOne block: none of the %d alternatives matched", len(branches))
	return nil
}

// branch matches one alternative of an anyOne block: its elements, in order. It returns
// every position the alternative can end at.
func (m *toolCallMatcher) branch(actual []toolCall, branch []toolCallElement, start int) []int {
	positions := []int{start}
	for i := range branch {
		if positions = m.advance(actual, &branch[i], positions); len(positions) == 0 {
			return nil
		}
	}
	return positions
}

// describeToolCallElement names an element in a note.
func describeToolCallElement(element toolCallElement) string {
	switch element.block {
	case toolCallsInAnyOrder:
		return fmt.Sprintf("a nested inAnyOrder block of %d element(s)", len(element.inAnyOrder))
	case toolCallsAnyOne:
		return fmt.Sprintf("an anyOne block of %d alternative(s)", len(element.anyOne))
	}
	return fmt.Sprintf("the call to %q", element.call.name)
}

// ---------------------------------------------------------------------------
// Argument comparison
// ---------------------------------------------------------------------------

// schemaProperties returns the schema's properties and whether it lists any.
func schemaProperties(schema map[string]any) (map[string]any, bool) {
	properties, ok := schema["properties"].(map[string]any)
	return properties, ok
}

// schemaIsClosed reports whether the schema sets additionalProperties to false.
func schemaIsClosed(schema map[string]any) bool {
	allowed, isBool := schema["additionalProperties"].(bool)
	return isBool && !allowed
}

// schemaAllowsExtra reports whether the schema sets additionalProperties to true, which
// accepts keys that properties does not list. An absent keyword keeps the strict reading.
func schemaAllowsExtra(schema map[string]any) bool {
	allowed, isBool := schema["additionalProperties"].(bool)
	return isBool && allowed
}

// schemaRequired returns the names the schema marks as required.
func schemaRequired(schema map[string]any) []string {
	list, _ := schema["required"].([]any)
	required := make([]string, 0, len(list))
	for _, item := range list {
		if name, ok := item.(string); ok {
			required = append(required, name)
		}
	}
	return required
}

// parameters compares a call's arguments against the expected ones, with the
// function's schema. Only arguments named in the expected call are compared, but
// every required parameter must be present and no argument may be outside the schema.
// A comparison that keeps no notes stops at the first difference and builds no reason.
func (m *toolCallMatcher) parameters(actual, expected map[string]any, schema map[string]any, function string) bool {
	properties, hasProperties := schemaProperties(schema)
	ok := true
	for _, name := range schemaRequired(schema) {
		value, present := actual[name]
		switch {
		case !present:
			if m.quiet > 0 {
				return false
			}
			m.note(false, "%q: required parameter %q is missing", function, name)
			ok = false
		case value == nil:
			if m.quiet > 0 {
				return false
			}
			m.note(false, "%q: required parameter %q is null", function, name)
			ok = false
		}
	}
	if !hasProperties {
		// A schema that lists no properties, as one that only names required keys,
		// has no key to reject unless it closes the object: the expected arguments are
		// compared as given.
		if schemaIsClosed(schema) {
			for name := range actual {
				if m.quiet > 0 {
					return false
				}
				m.note(false, "%q: parameter %q is not in the function's schema", function, name)
				ok = false
			}
		}
		for name, want := range expected {
			got, present := actual[name]
			if !present {
				if m.quiet > 0 {
					return false
				}
				m.note(false, "%q: parameter %q is missing", function, name)
				ok = false
			} else if !reflect.DeepEqual(got, want) {
				if m.quiet > 0 {
					return false
				}
				m.note(false, "%q: parameter %q differs from the expected value", function, name)
				ok = false
			}
		}
		return ok
	}
	if !schemaAllowsExtra(schema) {
		for name := range actual {
			if _, defined := properties[name]; !defined {
				if m.quiet > 0 {
					return false
				}
				m.note(false, "%q: parameter %q is not in the function's schema", function, name)
				ok = false
			}
		}
	}
	for name, want := range expected {
		paramSchema, defined := properties[name]
		if !defined && !schemaAllowsExtra(schema) {
			if m.quiet > 0 {
				return false
			}
			m.note(false, "%q: expected parameter %q is not in the function's schema", function, name)
			ok = false
			continue
		}
		got, present := actual[name]
		if !present {
			if m.quiet > 0 {
				return false
			}
			m.note(false, "%q: parameter %q is missing", function, name)
			ok = false
			continue
		}
		typed, _ := paramSchema.(map[string]any)
		if reason := compareToolArgument(got, want, typed, name, m.quiet == 0); reason != "" {
			if m.quiet > 0 {
				return false
			}
			m.note(false, "%q: %s", function, reason)
			ok = false
		}
	}
	return ok
}

// toolArgumentMismatch is the reason a comparison gives when it is not asked to describe it.
const toolArgumentMismatch = "the argument does not match"

// keyPath names a key under path in a reason; without describe it builds nothing.
func keyPath(describe bool, path, key string) string {
	if !describe {
		return ""
	}
	return path + "." + key
}

// indexPath names an array element under path in a reason; without describe it builds
// nothing.
func indexPath(describe bool, path string, i int) string {
	if !describe {
		return ""
	}
	return fmt.Sprintf("%s[%d]", path, i)
}

// toolStringNoise are the characters a string argument is compared without.
const toolStringNoise = ",./-_*^"

// normalizeToolString folds a string argument for comparison: case, white space and
// toolStringNoise do not count.
func normalizeToolString(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) || strings.ContainsRune(toolStringNoise, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// toolNumber reads an expected value as a number the way JavaScript's Number() does
// for the cases that occur in JSON.
func toolNumber(v any) float64 {
	switch value := v.(type) {
	case float64:
		return value
	case string:
		return jsNumber(value)
	case bool:
		if value {
			return 1
		}
		return 0
	case nil:
		return 0
	}
	return math.NaN()
}

// jsNumber reads text as JavaScript's Number() does: surrounding white space is ignored,
// empty text is 0, an unsigned 0x, 0o or 0b prefix gives a hexadecimal, octal or binary
// integer, and only Infinity spells an infinity. Forms Go reads and JavaScript does not
// (hexadecimal floats, underscores, inf, nan) are not numbers.
func jsNumber(value string) float64 {
	text := strings.TrimSpace(value)
	switch text {
	case "":
		return 0
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(text) > 2 && text[0] == '0' {
		base := 0
		switch text[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			digits := text[2:]
			if strings.ContainsAny(digits, "_+-") {
				return math.NaN()
			}
			// A value past 64 bits is still a number in JavaScript; it is read through
			// big-integer parsing's float form.
			number, err := strconv.ParseUint(digits, base, 64)
			if err != nil {
				if errors.Is(err, strconv.ErrRange) {
					return parseBigInteger(digits, base)
				}
				return math.NaN()
			}
			return float64(number)
		}
	}
	lower := strings.ToLower(text)
	if strings.ContainsAny(text, "xXpP_") || strings.Contains(lower, "inf") || strings.Contains(lower, "nan") {
		return math.NaN()
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return number
}

// parseBigInteger reads digits in base as a float64, for an integer past 64 bits. Digits
// that are not valid in base give NaN.
func parseBigInteger(digits string, base int) float64 {
	number, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return math.NaN()
	}
	f, _ := new(big.Float).SetInt(number).Float64()
	return f
}

// describeJSON names the JSON type of a decoded value in a message.
func describeJSON(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case float64:
		return "a number"
	case bool:
		return "a boolean"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// compareToolArgument compares one argument by its schema type and returns why it
// does not match, or "" when it does. A nil schema compares by equality. Without describe
// the reason is toolArgumentMismatch and no path or message is built, for a comparison
// whose reason nobody reads.
func compareToolArgument(actual, expected any, schema map[string]any, path string, describe bool) string {
	differs := func() string {
		if reflect.DeepEqual(actual, expected) {
			return ""
		}
		if !describe {
			return toolArgumentMismatch
		}
		return fmt.Sprintf("parameter %q differs from the expected value", path)
	}
	if schema == nil {
		return differs()
	}
	kind, _ := schema["type"].(string)
	switch kind {
	case "null":
		if actual != nil || expected != nil {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q must be null", path)
		}
		return ""
	case "string":
		want, ok := expected.(string)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: the expected value is %s, but the schema says string", path, describeJSON(expected))
		}
		got, ok := actual.(string)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q must be a string, got %s", path, describeJSON(actual))
		}
		if normalizeToolString(got) != normalizeToolString(want) {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: expected %q, got %q", path, want, got)
		}
		return ""
	case "number", "integer":
		want := toolNumber(expected)
		if math.IsNaN(want) {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: the expected value is not a number", path)
		}
		if kind == "integer" && want != math.Trunc(want) {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: the expected value is not an integer", path)
		}
		got, ok := actual.(float64)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q must be a %s, got %s", path, kind, describeJSON(actual))
		}
		if kind == "integer" {
			if got != math.Trunc(got) {
				if !describe {
					return toolArgumentMismatch
				}
				return fmt.Sprintf("parameter %q must be an integer, got %v", path, got)
			}
			if got != want {
				if !describe {
					return toolArgumentMismatch
				}
				return fmt.Sprintf("parameter %q: expected %v, got %v", path, want, got)
			}
			return ""
		}
		if math.Abs(got-want) >= 1e-9 {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: expected %v, got %v", path, want, got)
		}
		return ""
	case "boolean":
		want, ok := expected.(bool)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: the expected value is %s, but the schema says boolean", path, describeJSON(expected))
		}
		got, ok := actual.(bool)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q must be a boolean, got %s", path, describeJSON(actual))
		}
		if got != want {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: expected %v, got %v", path, want, got)
		}
		return ""
	case "array":
		want, ok := expected.([]any)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: the expected value is %s, but the schema says array", path, describeJSON(expected))
		}
		got, ok := actual.([]any)
		if !ok {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q must be an array, got %s", path, describeJSON(actual))
		}
		if len(got) != len(want) {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q: expected %d element(s), got %d", path, len(want), len(got))
		}
		items, _ := schema["items"].(map[string]any)
		for i := range got {
			if reason := compareToolArgument(got[i], want[i], items, indexPath(describe, path, i), describe); reason != "" {
				return reason
			}
		}
		return ""
	case "object":
		return compareToolObject(actual, expected, schema, path, describe)
	}
	return differs()
}

// compareToolObject compares an object argument by its schema, as compareToolArgument does.
func compareToolObject(actual, expected any, schema map[string]any, path string, describe bool) string {
	want, ok := expected.(map[string]any)
	if !ok {
		if !describe {
			return toolArgumentMismatch
		}
		return fmt.Sprintf("parameter %q: the expected value is %s, but the schema says object", path, describeJSON(expected))
	}
	got, ok := actual.(map[string]any)
	if !ok {
		if !describe {
			return toolArgumentMismatch
		}
		return fmt.Sprintf("parameter %q must be an object, got %s", path, describeJSON(actual))
	}
	// Required properties are checked before the no-properties fallback, so a schema that
	// lists only required keys still enforces them. A null value is missing, as at the top level.
	for _, key := range schemaRequired(schema) {
		value, present := got[key]
		switch {
		case !present:
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("required parameter %q is missing", keyPath(describe, path, key))
		case value == nil:
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("required parameter %q is null", keyPath(describe, path, key))
		}
	}
	properties, hasProperties := schemaProperties(schema)
	if !hasProperties {
		// An object the schema closes permits no key that its properties do not list.
		if schemaIsClosed(schema) {
			for key := range got {
				if _, listed := properties[key]; !listed {
					if !describe {
						return toolArgumentMismatch
					}
					return fmt.Sprintf("parameter %q is not in the function's schema", keyPath(describe, path, key))
				}
			}
		}
		for key, value := range want {
			other, present := got[key]
			if !present {
				if !describe {
					return toolArgumentMismatch
				}
				return fmt.Sprintf("parameter %q is missing", keyPath(describe, path, key))
			}
			if !reflect.DeepEqual(other, value) {
				if !describe {
					return toolArgumentMismatch
				}
				return fmt.Sprintf("parameter %q differs from the expected value", keyPath(describe, path, key))
			}
		}
		return ""
	}
	allowsExtra := schemaAllowsExtra(schema)
	for key := range got {
		if _, defined := properties[key]; !defined && !allowsExtra {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q is not in the function's schema", keyPath(describe, path, key))
		}
	}
	for key, value := range want {
		keySchema, defined := properties[key]
		if !defined && !allowsExtra {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("expected parameter %q is not in the function's schema", keyPath(describe, path, key))
		}
		other, present := got[key]
		if !present {
			if !describe {
				return toolArgumentMismatch
			}
			return fmt.Sprintf("parameter %q is missing", keyPath(describe, path, key))
		}
		typed, _ := keySchema.(map[string]any)
		if reason := compareToolArgument(other, value, typed, keyPath(describe, path, key), describe); reason != "" {
			return reason
		}
	}
	return ""
}
