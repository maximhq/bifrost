//go:build !tinygo && !wasm

package codemode

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

func TestGetCanonicalToolName(t *testing.T) {
	if got := getCanonicalToolName("github", "github-SEARCH_REPOS"); got != "search_repos" {
		t.Fatalf("expected canonical tool name search_repos, got %q", got)
	}

	if got := getCanonicalToolName("math", "math-123Add!"); got != "_123add" {
		t.Fatalf("expected canonical tool name _123add, got %q", got)
	}
}

func TestMatchesToolReferenceSupportsCanonicalAndLegacyNames(t *testing.T) {
	clientName := "github"
	originalToolName := "github-SEARCH_REPOS"

	testCases := []string{
		"search_repos",
		"SEARCH_REPOS",
	}

	for _, toolRef := range testCases {
		if !matchesToolReference(toolRef, clientName, originalToolName) {
			t.Fatalf("expected %q to match %q", toolRef, originalToolName)
		}
	}
}

func TestExtractResultFromResponsesMessage(t *testing.T) {
	t.Run("Extract error from ResponsesMessage", func(t *testing.T) {
		errorMsg := "Tool is not allowed by security policy: dangerous_tool"
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Error: &schemas.ResponsesToolMessageError{ResponsesToolMessageErrorStr: &errorMsg},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err == nil {
			t.Errorf("Expected error, got nil")
		}
		if err.Error() != errorMsg {
			t.Errorf("Expected error message '%s', got '%s'", errorMsg, err.Error())
		}
		if result != nil {
			t.Errorf("Expected nil result when error is present, got %v", result)
		}
	})

	t.Run("Extract string output from ResponsesMessage", func(t *testing.T) {
		outputStr := "success result"
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: &outputStr,
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if result != outputStr {
			t.Errorf("Expected result '%s', got '%v'", outputStr, result)
		}
	})

	t.Run("Extract JSON output from ResponsesMessage", func(t *testing.T) {
		outputStr := `{"status": "success", "data": "test"}`
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: &outputStr,
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}

		resultMap, ok := result.(map[string]interface{})
		if !ok {
			t.Errorf("Expected map, got %T", result)
		}

		if resultMap["status"] != "success" {
			t.Errorf("Expected status 'success', got '%v'", resultMap["status"])
		}
	})

	t.Run("Extract from ResponsesFunctionToolCallOutputBlocks", func(t *testing.T) {
		text1 := "First block"
		text2 := "Second block"
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
						{Text: &text1},
						{Text: &text2},
					},
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}

		expectedResult := "First block\nSecond block"
		if result != expectedResult {
			t.Errorf("Expected result '%s', got '%v'", expectedResult, result)
		}
	})

	t.Run("Extract JSON from ResponsesFunctionToolCallOutputBlocks", func(t *testing.T) {
		jsonText := `{"key": "value"}`
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
						{Text: &jsonText},
					},
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}

		resultMap, ok := result.(map[string]interface{})
		if !ok {
			t.Errorf("Expected map, got %T", result)
		}

		if resultMap["key"] != "value" {
			t.Errorf("Expected key 'value', got '%v'", resultMap["key"])
		}
	})

	t.Run("Handle nil message", func(t *testing.T) {
		result, err := extractResultFromResponsesMessage(nil, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("Expected nil result for nil message, got %v", result)
		}
	})

	t.Run("Handle message without ResponsesToolMessage", func(t *testing.T) {
		msg := &schemas.ResponsesMessage{}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("Expected nil result for message without tool message, got %v", result)
		}
	})

	t.Run("Handle empty error string (should not error)", func(t *testing.T) {
		emptyError := ""
		output := "successful output"
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Error: &schemas.ResponsesToolMessageError{ResponsesToolMessageErrorStr: &emptyError},
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: &output,
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err != nil {
			t.Errorf("Expected no error for empty error string, got: %v", err)
		}
		if result != output {
			t.Errorf("Expected output for empty legacy error string, got %v", result)
		}
	})

	t.Run("Handle empty structured error before output", func(t *testing.T) {
		output := "must not be returned"
		msg := &schemas.ResponsesMessage{
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Error: &schemas.ResponsesToolMessageError{
					ResponsesToolMessageErrorStruct: &schemas.ResponsesToolMessageErrorStruct{},
				},
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: &output,
				},
			},
		}

		result, err := extractResultFromResponsesMessage(msg, 0)
		if err == nil || err.Error() != "tool call returned an error" {
			t.Fatalf("Expected fallback structured error, got result=%v err=%v", result, err)
		}
		if result != nil {
			t.Fatalf("Expected nil result when structured error is present, got %v", result)
		}
	})
}

func TestExtractResultFromChatMessage(t *testing.T) {
	t.Run("Extract string from ChatMessage", func(t *testing.T) {
		content := "test result"
		msg := &schemas.ChatMessage{
			Content: &schemas.ChatMessageContent{
				ContentStr: &content,
			},
		}

		result := extractResultFromChatMessage(msg, 0)
		if result != content {
			t.Errorf("Expected result '%s', got '%v'", content, result)
		}
	})

	t.Run("Extract JSON from ChatMessage", func(t *testing.T) {
		content := `{"status": "ok"}`
		msg := &schemas.ChatMessage{
			Content: &schemas.ChatMessageContent{
				ContentStr: &content,
			},
		}

		result := extractResultFromChatMessage(msg, 0)
		resultMap, ok := result.(map[string]interface{})
		if !ok {
			t.Errorf("Expected map, got %T", result)
		}

		if resultMap["status"] != "ok" {
			t.Errorf("Expected status 'ok', got '%v'", resultMap["status"])
		}
	})

	t.Run("Handle nil ChatMessage", func(t *testing.T) {
		result := extractResultFromChatMessage(nil, 0)
		if result != nil {
			t.Errorf("Expected nil result for nil message, got %v", result)
		}
	})

	t.Run("Handle ChatMessage without Content", func(t *testing.T) {
		msg := &schemas.ChatMessage{}
		result := extractResultFromChatMessage(msg, 0)
		if result != nil {
			t.Errorf("Expected nil result for message without content, got %v", result)
		}
	})
}

// Some servers wrap their JSON payload in a JSON string. One extra decode unwraps an object or
// array; anything else stays what the first decode produced.
func TestDecodeToolResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want interface{}
	}{
		{name: "wrapped object", raw: `"{\"title\":\"Example Domain\"}"`, want: map[string]interface{}{"title": "Example Domain"}},
		{name: "wrapped array", raw: `" [1, 2]"`, want: []interface{}{float64(1), float64(2)}},
		{name: "quoted scalar stays a string", raw: `"123"`, want: "123"},
		{name: "quoted invalid JSON stays a string", raw: `"{not json"`, want: "{not json"},
		{name: "a second wrap is not unwrapped", raw: `"\"{\\\"a\\\":1}\""`, want: `"{\"a\":1}"`},
		{name: "plain text stays as sent", raw: "not json at all", want: "not json at all"},
		{name: "bare object", raw: `{"a":1}`, want: map[string]interface{}{"a": float64(1)}},
		{name: "bare number", raw: `42`, want: float64(42)},
		{name: "bare bool", raw: `true`, want: true},
		{name: "bare null", raw: `null`, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeToolResult(tc.raw)
			gotJSON, _ := sonic.Marshal(got)
			wantJSON, _ := sonic.Marshal(tc.want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("decodeToolResult(%s) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

// validJSONCases are texts gjson.Valid accepts and refuses: the grammar's edges, which validJSON
// must judge the same way.
var validJSONCases = []string{
	``, ` `, `1`, `-`, `-0`, `01`, `1.`, `1.5`, `1e`, `1e+`, `1E-7`, `-1.5e10`, `.5`, `+1`,
	`"a"`, `"\u12"`, `"\u12ab"`, `"\x"`, `"\/"`, `"tab\there"`, "\"raw\ttab\"", `"unterminated`,
	`true`, `tru`, `truex`, `false`, `null`, `nul`, `[]`, `[ ]`, `[1,]`, `[,1]`, `[1 2]`, `[1,[2,[3]]]`,
	`{}`, `{"a":1}`, `{"a" : [1, {"b": null}] }`, `{"a"}`, `{"a":}`, `{a:1}`, `{"a":1,}`, `{"a":1 "b":2}`,
	`[}`, `{]`, `[[]`, `[]]`, `1 2`, ` [1] `, "[1]\n", `{"a":1}x`, `[1]]`,
}

// TestValidJSONAgreesWithGJSON checks validJSON against gjson.Valid on the grammar's edges, with
// and without a depth bound, that the bound reports nesting deeper than it while the scan reads on
// to the end, and that a text nested a million deep is read in full.
func TestValidJSONAgreesWithGJSON(t *testing.T) {
	for _, text := range validJSONCases {
		for _, maxDepth := range []int{0, 1, 2} {
			if valid, _ := validJSON(text, maxDepth); valid != gjson.Valid(text) {
				t.Errorf("validJSON(%q, %d) = %v; gjson.Valid says %v", text, maxDepth, valid, gjson.Valid(text))
			}
		}
		if _, deep := validJSON(text, 0); deep {
			t.Errorf("validJSON(%q, 0) reports deep with no bound", text)
		}
	}
	for text, want := range map[string][2]bool{
		`[[1]]`: {true, false}, `[[[1]]]`: {true, true}, `{"a":{"b":[]}}`: {true, true}, `[[1],[2]]`: {true, false},
		`[[[` + `oops`: {false, true}, `[[[1]]]x`: {false, true}, `[[1]] x`: {false, false},
	} {
		if valid, deep := validJSON(text, 2); valid != want[0] || deep != want[1] {
			t.Errorf("validJSON(%q, 2) = %v, %v; want %v, %v", text, valid, deep, want[0], want[1])
		}
	}
	deep := strings.Repeat("[", 1_000_000) + strings.Repeat("]", 1_000_000)
	if valid, tooDeep := validJSON(deep, 0); !valid || tooDeep {
		t.Fatal("a valid array nested a million deep, read in full")
	}
	if got := decodeToolResultText(deep, 10); got != JSONText(deep) {
		t.Fatalf("JSON nested past the limit is handed over for the engine to refuse: %T", got)
	}
}

// TestDeepTextThatIsNotJSONStaysText checks that text opening more arrays than the depth limit but
// not JSON to its end reaches an engine that decodes JSON as the string itself, as the Starlark
// engine gets it, alone and as one of several blocks.
func TestDeepTextThatIsNotJSONStaysText(t *testing.T) {
	for _, raw := range []string{strings.Repeat("[", 100) + "x", strings.Repeat("[", 100) + strings.Repeat("]", 100) + " trailing"} {
		if got := decodeToolResultText(raw, 10); got != raw {
			t.Errorf("decodeToolResultText(%.20q..., 10) = %T, want the raw string", raw, got)
		}
		if got, want := decodeToolResult(raw), interface{}(raw); got != want {
			t.Errorf("decodeToolResult(%.20q...) = %T, want the raw string", raw, got)
		}
		joined := joinTextBlocks([]string{`{"a":1}`, raw})
		if got := decodeToolResultText(joined, 10); got != joined {
			t.Errorf("a deep block that is not JSON next to a JSON one = %T, want the joined text", got)
		}
	}
	deep := strings.Repeat("[", 100) + strings.Repeat("]", 100)
	joined := joinTextBlocks([]string{`{"a":1}`, deep})
	if got := decodeToolResultText(joined, 10); got != JSONText(joined) || !strings.HasPrefix(joined, "[") {
		t.Errorf("deep JSON blocks join into one array the engine refuses at its limit: %T %.20q", got, joined)
	}
}

// TestValidJSONKeepsOneBitPerLevel checks the scan's memory: a text nested a million deep, alone
// or as one of several blocks, costs about one bit per open level, whatever the depth bound.
func TestValidJSONKeepsOneBitPerLevel(t *testing.T) {
	const depth = 1_000_000
	deep := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	for _, maxDepth := range []int{0, 8} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		valid, _ := validJSON(deep, maxDepth)
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; !valid || allocated > depth/3 {
			t.Errorf("validJSON of a text %d deep (bound %d) allocated %d bytes, want at most %d", depth, maxDepth, allocated, depth/3)
		}
	}
	blocks := []string{deep, deep}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	joined := joinTextBlocks(blocks)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc - uint64(len(joined)); allocated > depth*2/3 {
		t.Errorf("joining two blocks %d deep allocated %d bytes beyond the joined text, want at most %d", depth, allocated, depth*2/3)
	}
}

// FuzzValidJSON checks that validJSON judges any text as gjson.Valid does, with or without a
// depth bound.
func FuzzValidJSON(f *testing.F) {
	for _, text := range validJSONCases {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		for _, maxDepth := range []int{0, 3} {
			if valid, _ := validJSON(text, maxDepth); valid != gjson.Valid(text) {
				t.Fatalf("validJSON(%q, %d) = %v, gjson.Valid says %v", text, maxDepth, valid, gjson.Valid(text))
			}
		}
	})
}

// For an engine that decodes JSON itself the result stays text: the same JSON decodeToolResult
// decodes, a wrapped object or array unwrapped once, and no Go container built.
func TestDecodeToolResultText(t *testing.T) {
	for _, raw := range []string{`"{\"title\":\"Example Domain\"}"`, `" [1, 2]"`, `"123"`, `"{not json"`, `"\"{\\\"a\\\":1}\""`,
		"not json at all", `{"a":1}`, ` {"b": [1, 2]} `, `42`, `true`, `null`, `[1, {"x": "y"}]`} {
		got := decodeToolResultText(raw, 64)
		var asGo interface{}
		switch v := got.(type) {
		case JSONText:
			if err := sonic.Unmarshal([]byte(v), &asGo); err != nil {
				t.Fatalf("%s: not JSON: %v", raw, err)
			}
		case string:
			asGo = v
		default:
			t.Fatalf("%s: built a %T", raw, got)
		}
		gotJSON, _ := sonic.Marshal(asGo)
		wantJSON, _ := sonic.Marshal(decodeToolResult(raw))
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("%s: text decodes to %s, decodeToolResult gives %s", raw, gotJSON, wantJSON)
		}
	}
}

func TestExtractTextFromMCPResponseResultShapes(t *testing.T) {
	limit := schemas.DefaultCodeModeMaxValueBytes
	for _, tc := range []struct {
		name   string
		result *mcp.CallToolResult
		want   string
	}{
		{
			name:   "several JSON blocks become one array",
			result: &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(`{"id":1}`), &mcp.TextContent{Type: "text", Text: `{"id":2}`}}},
			want:   `[{"id":1},{"id":2}]`,
		},
		{
			name:   "mixed blocks are joined with newlines",
			result: &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(`{"id":1}`), mcp.NewTextContent("Found 2 files")}},
			want:   "{\"id\":1}\nFound 2 files",
		},
		{
			name:   "text next to an image keeps its own line",
			result: &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("Found 2 files"), mcp.ImageContent{Data: "AAAA", MIMEType: "image/png"}}},
			want:   "Found 2 files\n[image/png, 3 bytes returned by the tool, not shown]",
		},
		{
			name:   "a single block is passed through",
			result: &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(`{"id":1}`)}},
			want:   `{"id":1}`,
		},
		{
			name: "structured content wins over its text copy",
			result: &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.NewTextContent(`{"title":"from text"}`)},
				StructuredContent: map[string]any{"title": "from structured"},
			},
			want: `{"title":"from structured"}`,
		},
		{
			name: "an error result keeps its text",
			result: &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.NewTextContent("quota exhausted")},
				StructuredContent: map[string]any{"code": 429},
				IsError:           true,
			},
			want: "quota exhausted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := extractTextFromMCPResponse(tc.result, "echo", limit)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("oversized structured content is rejected", func(t *testing.T) {
		result := &mcp.CallToolResult{StructuredContent: map[string]any{"body": strings.Repeat("x", limit)}}
		if _, err := extractTextFromMCPResponse(result, "echo", limit); err == nil {
			t.Fatal("oversized structured content accepted")
		}
	})
}

func TestCodeModeToolResponseSize(t *testing.T) {
	oversized := strings.Repeat("x", schemas.DefaultCodeModeMaxValueBytes+1)
	for _, content := range [][]mcp.Content{
		{mcp.TextContent{Text: oversized}},
		{mcp.ResourceLink{URI: oversized}},
		{&mcp.TextContent{Text: oversized}},
		{mcp.TextContent{Text: oversized[:schemas.DefaultCodeModeMaxValueBytes/2]}, mcp.TextContent{Text: oversized[:schemas.DefaultCodeModeMaxValueBytes/2+1]}},
	} {
		_, err := extractTextFromMCPResponse(&mcp.CallToolResult{Content: content}, "echo", schemas.DefaultCodeModeMaxValueBytes)
		if err == nil {
			t.Fatal("oversized tool response accepted")
		}
	}
	// Media reaches a script as a short placeholder, never as base64, so its size does not count.
	for _, content := range []mcp.Content{mcp.ImageContent{Data: oversized, MIMEType: "image/png"}, mcp.AudioContent{Data: oversized, MIMEType: "audio/wav"}} {
		text, err := extractTextFromMCPResponse(&mcp.CallToolResult{Content: []mcp.Content{content}}, "echo", schemas.DefaultCodeModeMaxValueBytes)
		if err != nil || len(text) > 100 || !strings.Contains(text, "not shown") {
			t.Fatalf("media should become a placeholder, got %q (%v)", text, err)
		}
	}
	// Decoding is charged to the run through the engine's charge, after the value limit.
	charged := 0
	charge := budgetFunc(func(size int) error { charged = size; return errors.New("budget exhausted") })
	if err := chargeToolResult(schemas.MCPCodeModeLimits{}.WithDefaults(), charge, 100); err == nil || charged != 100 {
		t.Fatalf("JSON decoding was not charged to execution budget: charged %d, err %v", charged, err)
	}
	charged = 0
	if err := chargeToolResult(schemas.MCPCodeModeLimits{}.WithDefaults(), charge, schemas.DefaultCodeModeMaxValueBytes+1); err == nil || charged != 0 {
		t.Fatalf("an oversized result must be refused before it is charged: charged %d, err %v", charged, err)
	}
}

func TestCodeModeResourceLink(t *testing.T) {
	link := mcp.ResourceLink{Type: "resource_link", URI: "https://example.com/data", Name: "data"}
	want, err := schemas.MarshalSorted(link)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []mcp.Content{link, &link} {
		got, err := extractTextFromMCPResponse(&mcp.CallToolResult{Content: []mcp.Content{content}}, "echo", schemas.DefaultCodeModeMaxValueBytes)
		if err != nil || got != string(want) {
			t.Fatalf("resource link changed: got=%s err=%v", got, err)
		}
	}
}

// A tool's error text is raised into the script and reaches the model in the reply, so it stays
// bounded and valid UTF-8 however long the server's message is.
func TestCodeModeToolErrorTextIsBounded(t *testing.T) {
	for _, text := range []string{strings.Repeat("x", 100_000), strings.Repeat("é", 2048)} {
		got := truncateDiagnostic(text)
		if len(got) > codeModeDiagnosticBytes || !strings.Contains(got, "truncated") || !utf8.ValidString(got) {
			t.Fatalf("unbounded or invalid error text: %d bytes", len(got))
		}
	}
}

func BenchmarkExtractResultFromChatMessage(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"bare-object", `{"title":"Example Domain","url":"https://example.com","items":[1,2,3]}`},
		{"wrapped-object", `"{\"title\":\"Example Domain\",\"url\":\"https://example.com\",\"items\":[1,2,3]}"`},
		{"plain-text", "Found 3 results for the query, see the attached list"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			msg := &schemas.ChatMessage{Content: &schemas.ChatMessageContent{ContentStr: &tc.text}}
			b.ReportAllocs()
			for b.Loop() {
				_ = extractResultFromChatMessage(msg, 0)
			}
		})
	}
}

const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// An in-process server can hand back a typed struct as structuredContent; the script's
// projection cannot name media beside it, so the collector counts it as withheld.
func TestMediaCollectorCountsMediaBesideTypedStructuredContent(t *testing.T) {
	image := mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}
	result := &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.NewTextContent("page"), image},
		StructuredContent: struct{ Title string }{Title: "page"},
	}
	msg := createToolResponseMessage(schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("typed")}, "page", false)
	msg.SetMCPResult(result, msg.Content)
	collector := &mediaCollector{pending: namedMedia(result)}
	collector.collect(msg)
	if len(collector.blocks) != 0 || collector.withheld != 1 || collector.pending != nil {
		t.Fatalf("collector = %+v, want one withheld block and nothing forwarded", collector)
	}
}

func TestExtractTextFromMCPResponseMediaProjection(t *testing.T) {
	object := map[string]any{"title": "page"}
	result := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.ImageContent{Type: "image", Data: "AAAA", MIMEType: "image/png"},
			mcp.AudioContent{Type: "audio", Data: "AAAA", MIMEType: "audio/wav"},
		},
		StructuredContent: object,
	}
	got, err := extractTextFromMCPResponse(result, "capture", 1024)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"_media":["[image/png, 3 bytes returned by the tool, not shown]","[audio/wav, 3 bytes returned by the tool, not shown]"],"title":"page"}`
	if got != want {
		t.Fatalf("projection = %q, want %q", got, want)
	}
	if _, mutated := object["_media"]; mutated || len(object) != 1 || object["title"] != "page" {
		t.Fatalf("structured content was mutated: %#v", object)
	}
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{name: "non-object", value: []any{"a"}, want: `["a"]`},
		{name: "collision", value: map[string]any{"_media": "server value"}, want: `{"_media":"server value"}`},
		{name: "null map", value: map[string]any(nil), want: `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result.StructuredContent = tc.value
			got, err := extractTextFromMCPResponse(result, "capture", 1024)
			if err != nil || got != tc.want {
				t.Fatalf("projection = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestExtractTextFromMCPResponseStructuredMediaLimits(t *testing.T) {
	for name, content := range map[string][]mcp.Content{
		"count": {
			mcp.ImageContent{Data: "AAAA", MIMEType: "image/png"},
			mcp.ImageContent{Data: "AAAA", MIMEType: "image/png"},
			mcp.ImageContent{Data: "AAAA", MIMEType: "image/png"},
		},
		"placeholder size": {mcp.ImageContent{Data: "AAAA", MIMEType: strings.Repeat("x", 257)}},
	} {
		t.Run(name, func(t *testing.T) {
			result := &mcp.CallToolResult{Content: content, StructuredContent: map[string]any{"ok": true}}
			if _, err := extractTextFromMCPResponse(result, "capture", 256); err == nil {
				t.Fatal("oversized structured media projection accepted")
			}
		})
	}
}

func TestFencedTextOutgrowsBacktickRuns(t *testing.T) {
	// The content is kept as is, a trailing blank line included.
	got := fencedText("x = \"```\"\ny = \"````\"\n", "python")
	want := "`````python\nx = \"```\"\ny = \"````\"\n\n`````"
	if got != want {
		t.Fatalf("fencedText = %q, want %q", got, want)
	}
}

// budgetFunc is a function as the Budget a run charges tool results to.
type budgetFunc func(size int) error

// Charge calls the function.
func (f budgetFunc) Charge(size int) error { return f(size) }

// TestKeepsOpErrorKeepsUpstreamFailuresPrivate checks the rule for a failed call's pipeline error: an
// upstream or connection failure is always kept (and only its public reason shown), whatever error a
// hook returns over it; any other op error is kept only when the pipeline passes it on.
func TestKeepsOpErrorKeepsUpstreamFailuresPrivate(t *testing.T) {
	upstream := &UpstreamError{Server: "srv", Tool: "read", Public: "the upstream call failed", Cause: errors.New("HTTP 500: stack at main.call()\nhost db-7.internal")}
	replaced := func(message string) *schemas.ErrorField {
		return &schemas.ErrorField{Message: message, Error: errors.New(message)}
	}
	for name, tc := range map[string]*schemas.ErrorField{
		"passed through":                  {Message: upstream.Error(), Error: upstream},
		"passed through, own words":       {Message: "Tool access denied by policy", Error: upstream},
		"replaced, whole diagnostic":      replaced("plugin note: " + upstream.Error()),
		"replaced, shortened multiline":   replaced("500 from\ndb-7.internal"),
		"replaced, own words":             replaced("Tool access denied by policy"),
		"replaced, no error, own words":   {Message: "Tool access denied by policy"},
		"replaced, message only, no type": {Message: "note: HTTP 500"},
	} {
		if !keepsOpError(tc, upstream) {
			t.Errorf("%s: keepsOpError(%q) = false, want true", name, tc.Message)
		}
	}
	if !keepsOpError(replaced("plugin note"), connectError("srv", "read", errors.New("dial tcp 10.0.0.7:443: refused"))) {
		t.Error("a connection failure must be kept whatever a hook replaces it with")
	}
	plain := errors.New("denied")
	if !keepsOpError(&schemas.ErrorField{Message: "plugin note", Error: plain}, plain) || keepsOpError(replaced("plugin note: denied"), plain) {
		t.Error("an op error that is not an upstream failure is kept only when passed on")
	}
}
