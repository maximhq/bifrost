//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

func newOutputTestMode(t *testing.T) *StarlarkCodeMode {
	t.Helper()
	mode := NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: time.Second,
	}, nil)
	desc := "Search repositories by query."
	mode.clientManager = &testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"github": {
				Name: "github",
				ExecutionConfig: &schemas.MCPClientConfig{
					Name:             "github",
					IsCodeModeClient: true,
				},
			},
		},
		tools: map[string][]schemas.ChatTool{
			"github": {{Function: &schemas.ChatToolFunction{Name: "search_repos", Description: &desc}}},
		},
	}
	return mode
}

func outputToolCall(t *testing.T, name string, args map[string]interface{}) schemas.ChatAssistantMessageToolCall {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-" + name),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: string(raw)},
	}
}

// replyText returns a reader for a handler's (message, error) pair that fails
// the test unless the handler produced text content.
func replyText(t *testing.T) func(*schemas.ChatMessage, error) string {
	return func(msg *schemas.ChatMessage, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
			t.Fatal("expected tool response content")
		}
		return *msg.Content.ContentStr
	}
}

// unfence returns the body of a reply that must be one Markdown code fence, so
// "#" comment lines are not rendered as headings by Markdown clients.
func unfence(t *testing.T, text, language string) string {
	t.Helper()
	open := "```" + language + "\n"
	if !strings.HasPrefix(text, open) || !strings.HasSuffix(text, "\n```") {
		t.Fatalf("expected a %q code fence, got:\n%s", language, text)
	}
	return strings.TrimSuffix(strings.TrimPrefix(text, open), "\n```")
}

// The header must state the exact number of lines the caller receives, so a
// model that trusts it never paginates past the end or misses the last line.
func TestReadToolFileReportsExactLineCountInFence(t *testing.T) {
	mode := newOutputTestMode(t)
	text := replyText(t)(mode.handleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", map[string]interface{}{"fileName": "servers/github.pyi"})))
	body := unfence(t, text, "python")
	lines := strings.Split(body, "\n")
	if want := fmt.Sprintf("# Total lines: %d (complete)", len(lines)); lines[0] != want {
		t.Fatalf("header = %q, want %q (body has %d lines)", lines[0], want, len(lines))
	}
	if !strings.Contains(body, "def search_repos(") {
		t.Fatalf("expected the tool signature, got:\n%s", body)
	}

	last := len(lines)
	sliced := replyText(t)(mode.handleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", map[string]interface{}{"fileName": "servers/github.pyi", "startLine": last, "endLine": last + 5})))
	if got := unfence(t, sliced, "python"); got != lines[last-1] {
		t.Fatalf("lines %d-%d = %q, want the last line %q", last, last+5, got, lines[last-1])
	}
}

func TestListAndDocsRepliesAreFenced(t *testing.T) {
	mode := newOutputTestMode(t)
	list := replyText(t)(mode.handleListToolFiles(context.Background(), outputToolCall(t, "listToolFiles", map[string]interface{}{})))
	if body := unfence(t, list, "text"); !strings.Contains(body, "github.pyi") {
		t.Fatalf("expected the server file, got:\n%s", body)
	}
	docs := replyText(t)(mode.handleGetToolDocs(context.Background(), outputToolCall(t, "getToolDocs", map[string]interface{}{"server": "github", "tool": "search_repos"})))
	if body := unfence(t, docs, "python"); !strings.Contains(body, "def search_repos(") {
		t.Fatalf("expected the tool docs, got:\n%s", body)
	}
}

func TestFencedTextOutgrowsBacktickRuns(t *testing.T) {
	got := fencedText("x = \"```\"\ny = \"````\"\n\n", "python")
	want := "`````python\nx = \"```\"\ny = \"````\"\n`````"
	if got != want {
		t.Fatalf("fencedText = %q, want %q", got, want)
	}
}

func TestExecuteToolCodeOutputIsCompact(t *testing.T) {
	mode := newOutputTestMode(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	ok := replyText(t)(mode.handleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "result = {\"b\": [1, 2], \"a\": \"x\"}"})))
	if !strings.Contains(ok, "Return value: {\"a\":\"x\",\"b\":[1,2]}") {
		t.Fatalf("expected a compact sorted JSON return value, got:\n%s", ok)
	}

	failed := replyText(t)(mode.handleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "fail(\"stop\")"})))
	if strings.Contains(failed, "Environment:") || !strings.HasSuffix(failed, "\n\nAvailable servers: github") {
		t.Fatalf("expected a one-line server footer, got:\n%s", failed)
	}

	bare := NewStarlarkCodeMode(nil, nil)
	bare.clientManager = &testClientManager{}
	none := replyText(t)(bare.handleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "fail(\"stop\")"})))
	if strings.Contains(none, "Available servers") || strings.Contains(none, "Environment:") {
		t.Fatalf("expected no server footer without servers, got:\n%s", none)
	}
}
