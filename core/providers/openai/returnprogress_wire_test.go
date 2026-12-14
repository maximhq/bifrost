package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// return_progress rides the upstream wire only when the request asked for it:
// the typed ChatParameters field marshals under its own name through the
// embedded parameters, and unset keeps it off the wire entirely — strict
// providers never see an unknown parameter they did not opt into.
func TestReturnProgressWireForm(t *testing.T) {
	on := true
	cases := []struct {
		name       string
		set        bool
		wantOnWire bool
	}{
		{"requested", true, true},
		{"not requested", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			params := &schemas.ChatParameters{}
			if tc.set {
				params.ReturnProgress = &on
			}
			result := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: "mlxserve",
				Model:    "qwen/qwen4-35b-a3b",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser}},
				Params:   params,
			})
			if result == nil {
				t.Fatal("expected non-nil result")
			}
			body, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			has := strings.Contains(string(body), `"return_progress":true`)
			if has != tc.wantOnWire {
				t.Errorf("wire form = %s; wantOnWire = %v", body, tc.wantOnWire)
			}
		})
	}
}
