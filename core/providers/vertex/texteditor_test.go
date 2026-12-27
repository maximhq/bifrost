package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Haiku 5.5 rejects text_editor_20250124, so every Claude route on Vertex must send
// text_editor_20250728 as the client sent it (#11602).
func TestVertexHaiku55KeepsTextEditorVersion(t *testing.T) {
	const (
		model        = "claude-haiku-5-5"
		tools        = `[{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}]`
		messagesBody = `{"model":"claude-haiku-5-5","max_tokens":64,"tools":` + tools + `,"messages":[{"role":"user","content":"hi"}]}`
	)
	chatInput := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}

	routes := map[string]func(*testing.T, *schemas.BifrostContext, *VertexProvider, schemas.Key) *schemas.BifrostError{
		"messages": func(t *testing.T, ctx *schemas.BifrostContext, provider *VertexProvider, key schemas.Key) *schemas.BifrostError {
			var ingress anthropic.AnthropicMessageRequest
			require.NoError(t, json.Unmarshal([]byte(messagesBody), &ingress))
			request := ingress.ToBifrostResponsesRequest(ctx)
			request.Provider, request.Model = schemas.Vertex, model
			_, bifrostErr := provider.Responses(ctx, key, request)
			return bifrostErr
		},
		"responses": func(t *testing.T, ctx *schemas.BifrostContext, provider *VertexProvider, key schemas.Key) *schemas.BifrostError {
			request := &schemas.BifrostResponsesRequest{Provider: schemas.Vertex, Model: model, Params: &schemas.ResponsesParameters{}}
			require.NoError(t, json.Unmarshal([]byte(`[{"role":"user","content":"hi"}]`), &request.Input))
			require.NoError(t, json.Unmarshal([]byte(tools), &request.Params.Tools))
			_, bifrostErr := provider.Responses(ctx, key, request)
			return bifrostErr
		},
		"chat completions": func(t *testing.T, ctx *schemas.BifrostContext, provider *VertexProvider, key schemas.Key) *schemas.BifrostError {
			request := &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: model, Input: chatInput, Params: &schemas.ChatParameters{}}
			require.NoError(t, json.Unmarshal([]byte(tools), &request.Params.Tools))
			_, bifrostErr := provider.ChatCompletion(ctx, key, request)
			return bifrostErr
		},
		"raw body": func(t *testing.T, ctx *schemas.BifrostContext, provider *VertexProvider, key schemas.Key) *schemas.BifrostError {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			_, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
				Provider: schemas.Vertex, Model: model, Input: chatInput, RawRequestBody: []byte(messagesBody),
			})
			return bifrostErr
		},
	}
	for name, send := range routes {
		t.Run(name, func(t *testing.T) {
			type sent struct{ path, body string }
			received := make(chan sent, 1)
			provider, key := vertexOpenAIEndpointTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				received <- sent{r.URL.Path, string(data)}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			bifrostErr := send(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), provider, key)
			require.Nil(t, bifrostErr)

			call := <-received
			assert.Contains(t, call.path, "/publishers/anthropic/models/claude-haiku-5-5:rawPredict")
			assert.JSONEq(t, tools, gjson.Get(call.body, "tools").Raw, "body=%s", call.body)
		})
	}
}
