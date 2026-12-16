package freequota

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func testGuard(t *testing.T) (*Guard, *time.Time) {
	c := ledgerConfig(t)
	c.Models["gpt-5.6-luna"] = Model{Pool: "small", ChatInputCeiling: 20}
	now := c.StartAtUTC.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	now = c.StartAtUTC
	return &Guard{config: c, ledger: l}, &now
}
func quotaRequest(path, body string) schemas.OpenAIQuotaRequest {
	return schemas.OpenAIQuotaRequest{URL: "https://api.openai.com/v1/" + path, Method: "POST", KeyID: "key-test", Body: []byte(body)}
}
func TestGuardAllFourInferenceModes(t *testing.T) {
	for _, path := range []string{"chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(path+"/"+map[bool]string{false: "unary", true: "stream"}[stream], func(t *testing.T) {
				g, _ := testGuard(t)
				m := map[string]any{"model": "gpt-5.6-luna", "stream": stream}
				if path == "responses" {
					m["input"] = "hi"
				} else {
					m["messages"] = []any{map[string]any{"role": "user", "content": "hi"}}
				}
				raw, err := json.Marshal(m)
				require.NoError(t, err)
				counts := 0
				body, a, bErr := g.Reserve(t.Context(), quotaRequest(path, string(raw)), func(context.Context, []byte) (int64, error) { counts++; return 20, nil })
				require.Nil(t, bErr)
				require.NotNil(t, a)
				var out map[string]any
				require.NoError(t, json.Unmarshal(body, &out))
				field := "max_completion_tokens"
				if path == "responses" {
					field = "max_output_tokens"
					require.Equal(t, 1, counts)
				} else {
					require.Zero(t, counts)
				}
				require.EqualValues(t, 10, out[field])
				require.NoError(t, a.Settle(20, 2))
			})
		}
	}
}

func TestGuardRejectsUnverifiedRequestsBeforeCounting(t *testing.T) {
	bodies := []string{
		`{"model":"other","input":"hi"}`,
		`{"model":"gpt-5.6-luna","input":"hi","service_tier":"priority"}`,
		`{"model":"gpt-5.6-luna","input":"hi","tools":[{"type":"web_search"}]}`,
		`{"model":"gpt-5.6-luna","input":"hi","previous_response_id":"resp_x"}`,
		`{"model":"gpt-5.6-luna","model":"other","input":"hi"}`,
		`{"model":"gpt-5.6-luna","input":[{"role":"user","content":[{"type":"input_image","image_url":"x"}]}]}`,
		`{"model":"gpt-5.6-luna","input":"hi","max_output_tokens":-1}`,
		`{"model":"gpt-5.6-luna","input":"hi","max_output_tokens":1.5}`,
		`{"model":"gpt-5.6-luna","input":"hi","background":true}`,
		`{"model":"gpt-5.6-luna","input":[{"id":"msg_stored"}]}`,
	}
	for _, body := range bodies {
		t.Run(body, func(t *testing.T) {
			g, _ := testGuard(t)
			_, a, e := g.Reserve(t.Context(), quotaRequest("responses", body), func(context.Context, []byte) (int64, error) {
				t.Fatal("rejected request reached counter")
				return 0, nil
			})
			require.NotNil(t, e)
			require.Nil(t, a)
			require.NotNil(t, e.AllowFallbacks)
			require.False(t, *e.AllowFallbacks)
		})
	}
}

func TestGuardRefusesWrongKeyAndQuotaCrossing(t *testing.T) {
	g, _ := testGuard(t)
	r := quotaRequest("responses", `{"model":"gpt-5.6-luna","input":"hi"}`)
	r.KeyID = "unverified"
	_, _, e := g.Reserve(t.Context(), r, nil)
	require.NotNil(t, e)
	r.KeyID = "key-test"
	_, a, e := g.Reserve(t.Context(), r, func(context.Context, []byte) (int64, error) { return 990, nil })
	require.NotNil(t, e)
	require.Nil(t, a)
}

func TestGuardNormalizesAutomaticTierWithoutChangingInput(t *testing.T) {
	g, _ := testGuard(t)
	r := quotaRequest("responses", `{"model":"gpt-5.6-luna","input":"hi","service_tier":"auto"}`)
	body, a, e := g.Reserve(t.Context(), r, func(_ context.Context, body []byte) (int64, error) {
		var wire map[string]any
		require.NoError(t, json.Unmarshal(body, &wire))
		require.Equal(t, "default", wire["service_tier"])
		require.Equal(t, "hi", wire["input"])
		return 20, nil
	})
	require.Nil(t, e)
	require.NotEmpty(t, body)
	require.NotNil(t, a)
}

func TestGuardCountsStatelessReasoningHistory(t *testing.T) {
	g, _ := testGuard(t)
	r := quotaRequest("responses", `{"model":"gpt-5.6-luna","input":[{"role":"user","content":"hi"},{"type":"reasoning","id":"rs_test","summary":[],"encrypted_content":"opaque"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"include":["reasoning.encrypted_content"],"tools":[],"tool_choice":"none"}`)
	called := false
	_, a, e := g.Reserve(t.Context(), r, func(_ context.Context, body []byte) (int64, error) {
		called = true
		require.Contains(t, string(body), `"encrypted_content":"opaque"`)
		return 20, nil
	})
	require.Nil(t, e)
	require.True(t, called)
	require.NotNil(t, a)
}

// OpenAI's complimentary-token offer excludes tool use: a tool definition, a
// forced tool choice, or a tool call or result replayed in history would bill
// the paid balance while the ledger counted it as free.
func TestGuardRefusesToolUseBeforeCounting(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"responses", `{"model":"gpt-5.6-luna","input":"hi","tools":[{"type":"function","name":"local","parameters":{"type":"object"}}]}`},
		{"responses", `{"model":"gpt-5.6-luna","input":"hi","tool_choice":"required"}`},
		{"responses", `{"model":"gpt-5.6-luna","input":[{"type":"function_call","call_id":"call1","name":"local","arguments":"{}"}]}`},
		{"responses", `{"model":"gpt-5.6-luna","input":[{"type":"function_call_output","call_id":"call1","output":"ok"}]}`},
		{"chat/completions", `{"model":"gpt-5.6-luna","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"local"}}]}`},
		{"chat/completions", `{"model":"gpt-5.6-luna","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"local","arguments":"{}"}}]}]}`},
		{"chat/completions", `{"model":"gpt-5.6-luna","messages":[{"role":"tool","tool_call_id":"call1","content":"ok"}]}`},
		{"chat/completions", `{"model":"gpt-5.6-luna","messages":[{"role":"assistant","content":null,"function_call":{"name":"local","arguments":"{}"}}]}`},
	} {
		t.Run(tc.body, func(t *testing.T) {
			g, _ := testGuard(t)
			_, a, e := g.Reserve(t.Context(), quotaRequest(tc.path, tc.body), func(context.Context, []byte) (int64, error) {
				t.Fatal("tool use reached the counter")
				return 0, nil
			})
			require.NotNil(t, e)
			require.Nil(t, a)
		})
	}
}
