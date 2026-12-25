package bedrock

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// Haiku 5.5 rejects text_editor_20250124, so the InvokeModel body must carry
// text_editor_20250728 as the client sent it (#11602). The deferred tool is what
// moves the request from Converse to InvokeModel.
func TestInvokeModelHaiku55KeepsTextEditorVersion(t *testing.T) {
	const (
		model  = "us.anthropic.claude-haiku-5-5"
		editor = `{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}`
		// Anthropic and Responses tools are flat; Chat Completions nests the function.
		messagesTools  = `[` + editor + `,{"name":"probe","description":"Probe","input_schema":{"type":"object","properties":{}},"defer_loading":true}]`
		responsesTools = `[` + editor + `,{"type":"function","name":"probe","description":"Probe","parameters":{"type":"object","properties":{}},"defer_loading":true}]`
		chatTools      = `[` + editor + `,{"type":"function","function":{"name":"probe","description":"Probe","parameters":{"type":"object","properties":{}}},"defer_loading":true}]`
	)

	routes := map[string]func(*testing.T, *schemas.BifrostContext, *BedrockProvider) *schemas.BifrostError{
		"messages": func(t *testing.T, ctx *schemas.BifrostContext, provider *BedrockProvider) *schemas.BifrostError {
			var ingress anthropic.AnthropicMessageRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"`+model+`","max_tokens":64,"tools":`+messagesTools+`,"messages":[{"role":"user","content":"hi"}]}`), &ingress))
			request := ingress.ToBifrostResponsesRequest(ctx)
			request.Provider, request.Model = schemas.Bedrock, model
			_, bifrostErr := provider.Responses(ctx, testBedrockKey(), request)
			return bifrostErr
		},
		"responses": func(t *testing.T, ctx *schemas.BifrostContext, provider *BedrockProvider) *schemas.BifrostError {
			request := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: model, Params: &schemas.ResponsesParameters{}}
			require.NoError(t, json.Unmarshal([]byte(`[{"role":"user","content":"hi"}]`), &request.Input))
			require.NoError(t, json.Unmarshal([]byte(responsesTools), &request.Params.Tools))
			_, bifrostErr := provider.Responses(ctx, testBedrockKey(), request)
			return bifrostErr
		},
		"chat completions": func(t *testing.T, ctx *schemas.BifrostContext, provider *BedrockProvider) *schemas.BifrostError {
			request := testChatRequest()
			request.Provider, request.Model, request.Params = schemas.Bedrock, model, &schemas.ChatParameters{}
			require.NoError(t, json.Unmarshal([]byte(chatTools), &request.Params.Tools))
			_, bifrostErr := provider.ChatCompletion(ctx, testBedrockKey(), request)
			return bifrostErr
		},
	}
	for name, send := range routes {
		t.Run(name, func(t *testing.T) {
			type sent struct{ path, body string }
			received := make(chan sent, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				received <- sent{r.URL.Path, string(data)}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			t.Cleanup(server.Close)
			provider := newTestProviderWithServer(t, server)
			provider.mantleClient = &fasthttp.Client{
				Dial:                   func(string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) },
				TLSConfig:              &tls.Config{InsecureSkipVerify: true},
				DisablePathNormalizing: true,
			}
			bifrostErr := send(t, testBedrockCtx(), provider)
			require.Nil(t, bifrostErr)

			call := <-received
			assert.Equal(t, "/model/"+model+"/invoke", call.path)
			assert.JSONEq(t, editor, gjson.Get(call.body, "tools.0").Raw, "body=%s", call.body)
		})
	}
}
