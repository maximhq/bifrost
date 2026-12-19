//go:build !tinygo && !wasm

package codemode_test

import (
	"context"
	"strings"
	"testing"
	"time"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	starlarkcm "github.com/maximhq/bifrost/core/mcp/codemode/starlark"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestCreateToolResponseMessageMarksError pins the CodeMode copy of the tool
// response builder. CodeMode reports its own failures -- unknown server, unknown
// tool, ambiguous filename, failed sandbox execution -- as ordinary result text,
// so without the marker the model reads a lookup failure as a successful answer.
func TestCreateToolResponseMessageMarksError(t *testing.T) {
	id := "call_1"
	name := "readToolFile"
	toolCall := schemas.ChatAssistantMessageToolCall{
		ID: &id,
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      &name,
			Arguments: `{"path":"servers/missing.pyi"}`,
		},
	}

	failed := codemode.CreateToolResponseMessage(toolCall, "No server found matching 'missing'", true)
	if failed.ChatToolMessage == nil {
		t.Fatal("expected ChatToolMessage to be attached")
	}
	if failed.ChatToolMessage.IsError == nil || !*failed.ChatToolMessage.IsError {
		t.Fatal("a CodeMode failure must set IsError true")
	}

	ok := codemode.CreateToolResponseMessage(toolCall, "def read_file(path: str) -> str", false)
	if ok.ChatToolMessage == nil {
		t.Fatal("expected ChatToolMessage to be attached")
	}
	if ok.ChatToolMessage.IsError != nil {
		t.Fatalf("a successful CodeMode result must leave IsError nil, got %v", *ok.ChatToolMessage.IsError)
	}
}

func TestHandleExecuteToolCodeBudgetResults(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(nil, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, tc := range []struct {
		code, message string
		failed        bool
	}{
		{"result = len([0] * 200000000)", "resource limit", true},
		{"result = []\nresult.append(result)", "nesting limit", true},
		{"result = 1 << 128\nfor i in range(6):\n    result *= result", "integer exceeds size limit", true},
		{"result = 42", "Return value: 42", false},
		// Print output carries the same label whether the run succeeds or fails.
		{"print(\"before\")\nresult = 1", "Print output:\nbefore", false},
		{"print(\"before\")\nfail(\"stop\")", "Print output:\nbefore", true},
	} {
		args, err := schemas.MarshalSorted(map[string]string{"code": tc.code})
		if err != nil {
			t.Fatal(err)
		}
		call := schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("budget"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("executeToolCode"), Arguments: string(args)}}
		msg, err := mode.HandleExecuteToolCode(ctx, call)
		if err != nil {
			t.Fatal(err)
		}
		if msg.ChatToolMessage == nil || msg.Content == nil || msg.Content.ContentStr == nil {
			t.Fatalf("missing tool response: %+v", msg)
		}
		if failed := msg.IsError != nil && *msg.IsError; failed != tc.failed {
			t.Fatalf("is_error=%v for %s", failed, tc.code)
		}
		if !strings.Contains(*msg.Content.ContentStr, tc.message) {
			t.Fatalf("expected %q in %q", tc.message, *msg.Content.ContentStr)
		}
	}
}

// TestHandleExecuteToolCodeMarksSandboxErrors covers the caller that decides what to
// hand createToolResponseMessage. A sandbox run that raises produces a non-nil
// result.Errors, and that is a tool failure: without the marker the provider receives
// the traceback as an ordinary tool result and the model reads it as a real answer.
func TestHandleExecuteToolCodeMarksSandboxErrors(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelTool,
		ToolExecutionTimeout: time.Second,
	}, nil)
	mode.SetClientManagerForTest(&testClientManager{})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	id := "call_err"
	name := "executeToolCode"
	toolCall := schemas.ChatAssistantMessageToolCall{
		ID: &id,
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name: &name,
			// Raises at runtime inside the sandbox: undefined name.
			Arguments: `{"code":"result = definitely_not_defined + 1"}`,
		},
	}

	msg, err := mode.HandleExecuteToolCode(ctx, toolCall)
	if err != nil {
		t.Fatalf("handleExecuteToolCode returned a transport error: %v", err)
	}
	if msg == nil || msg.ChatToolMessage == nil {
		t.Fatal("expected a tool response message")
	}
	if msg.ChatToolMessage.IsError == nil || !*msg.ChatToolMessage.IsError {
		t.Fatalf("a failed sandbox execution must set IsError true, got %v content=%v",
			msg.ChatToolMessage.IsError, msg.Content)
	}
}
