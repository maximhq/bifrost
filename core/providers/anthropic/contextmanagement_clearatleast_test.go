package anthropic

import (
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

// clear_tool_uses_20250919 takes a clear_at_least minimum. The field was tagged
// clear_at_last, so a parsed /anthropic/v1/messages request lost it on the way to
// Anthropic and tool results were cleared even when the clear freed too little (#10460).
func TestContextManagementClearToolUses_KeepsClearAtLeast(t *testing.T) {
	body := `{"model":"claude-sonnet-5-5","max_tokens":1024,` +
		`"messages":[{"role":"user","content":"hi"}],` +
		`"context_management":{"edits":[{"type":"clear_tool_uses_20250919",` +
		`"trigger":{"type":"input_tokens","value":15000},` +
		`"keep":{"type":"tool_uses","value":2},` +
		`"clear_at_least":{"type":"input_tokens","value":35000}}]}}`

	var req AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if req.ContextManagement == nil || len(req.ContextManagement.Edits) != 1 {
		t.Fatalf("expected one context management edit, got %+v", req.ContextManagement)
	}

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	outgoing, err := ToAnthropicResponsesRequest(ctx, req.ToBifrostResponsesRequest(ctx))
	if err != nil {
		t.Fatalf("convert request: %v", err)
	}
	if outgoing.ContextManagement == nil {
		t.Fatalf("expected context_management on the outgoing request")
	}
	encoded, err := sonic.Marshal(outgoing.ContextManagement)
	if err != nil {
		t.Fatalf("marshal context_management: %v", err)
	}
	var decoded struct {
		Edits []map[string]any `json:"edits"`
	}
	if err := sonic.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode outgoing context_management %s: %v", encoded, err)
	}
	if len(decoded.Edits) != 1 {
		t.Fatalf("expected one outgoing edit, got %s", encoded)
	}
	minimum, ok := decoded.Edits[0]["clear_at_least"].(map[string]any)
	if !ok {
		t.Fatalf("expected clear_at_least in the outgoing edit, got %s", encoded)
	}
	if minimum["type"] != "input_tokens" || minimum["value"] != float64(35000) {
		t.Fatalf("unexpected outgoing clear_at_least: %s", encoded)
	}
	if _, stale := decoded.Edits[0]["clear_at_last"]; stale {
		t.Fatalf("outgoing edit must not carry clear_at_last: %s", encoded)
	}
}
