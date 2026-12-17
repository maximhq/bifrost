package sarvam_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestSarvamChatV2WireCompatibility(t *testing.T) {
	var path string
	var body struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		Messages        []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"test","object":"chat.completion","model":"sarvam-105b","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	provider := newSarvamDecisionProvider(t, server.URL)
	text1, text2, effort := "Reply briefly.", "Use one word.", "none"
	request := &schemas.BifrostChatRequest{Provider: schemas.Sarvam, Model: "sarvam-105b", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleDeveloper, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeText, Text: &text1}, {Type: schemas.ChatContentBlockTypeText, Text: &text2}}}}}, Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: &effort}}}
	_, err := provider.ChatCompletion(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), schemas.Key{Value: *schemas.NewSecretVar("test")}, request)
	require.Nil(t, err)
	require.Equal(t, "/v2/chat/completions", path)
	require.Equal(t, "sarvam-105b", body.Model)
	require.Equal(t, "none", body.ReasoningEffort)
	require.Len(t, body.Messages, 1)
	require.Equal(t, "system", body.Messages[0].Role)
	require.JSONEq(t, `"Reply briefly.\nUse one word."`, string(body.Messages[0].Content))
}
