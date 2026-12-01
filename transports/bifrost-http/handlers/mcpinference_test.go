package handlers

import (
	"context"
	"sync"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	coremcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// refusalRecordingMCPManager is the client's MCP manager reduced to the refusal recorder; every
// other method is left unimplemented because a refused tool execution never reaches it.
type refusalRecordingMCPManager struct {
	coremcp.MCPManagerInterface
	mu       sync.Mutex
	recorded []recordedMCPRefusal
}

func (m *refusalRecordingMCPManager) RecordAuthenticationRefusal(ctx *schemas.BifrostContext, toolName string, refusal schemas.AuthenticationRefusal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recorded = append(m.recorded, recordedMCPRefusal{toolName: toolName, refusal: refusal, values: snapshotRefusalContext(ctx)})
}

func (m *refusalRecordingMCPManager) take() []recordedMCPRefusal {
	m.mu.Lock()
	defer m.mu.Unlock()
	recorded := m.recorded
	m.recorded = nil
	return recorded
}

func TestMCPToolExecute_RecordsAuthenticationRefusals(t *testing.T) {
	SetLogger(&mockLogger{})
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsSpanTestAccount{},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	recorder := &refusalRecordingMCPManager{}
	client.MCPManager = recorder
	t.Cleanup(func() {
		client.MCPManager = nil
		client.Shutdown()
	})
	h, err := NewMCPInferenceHandler(client, libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t)}, libtest.Settings{Client: &configstore.ClientConfig{}}))
	require.NoError(t, err)
	chain := WithAuthenticationRefusalObserver(refusalTestMiddlewares(), 1, h.AuthenticationRefusalMiddleware())
	handler := lib.ChainMiddlewares(h.executeTool, chain...)
	execute := func(format, body string, headers map[string]string) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		uri := "/v1/mcp/tool/execute"
		if format != "" {
			uri += "?format=" + format
		}
		ctx.Request.SetRequestURI(uri)
		ctx.Request.Header.SetContentType("application/json")
		ctx.Request.Header.Set("x-request-id", "req-execute-refusal")
		for name, value := range headers {
			ctx.Request.Header.Set(name, value)
		}
		ctx.Request.SetBodyString(body)
		handler(ctx)
		return ctx
	}
	refuse := map[string]string{"x-test-early-refuse": "1"}
	chatBody := `{"id":"call-1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"secret argument\"}"}}`
	responsesBody := `{"type":"function_call","call_id":"call-1","name":"echo","arguments":"{\"text\":\"secret argument\"}"}`

	for _, tc := range []struct {
		name, format, body string
	}{
		{"default format reads the chat tool name", "", chatBody},
		{"chat format reads the chat tool name", "chat", chatBody},
		{"responses format reads the responses tool name", "responses", responsesBody},
		{"format is matched case-insensitively", "Responses", responsesBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := execute(tc.format, tc.body, refuse)
			require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
			assert.Equal(t, "refused upstream", string(ctx.Response.Body()))
			recorded := recorder.take()
			require.Len(t, recorded, 1)
			assert.Equal(t, "echo", recorded[0].toolName)
			assert.Equal(t, schemas.AuthenticationRefusal{Status: fasthttp.StatusUnauthorized, Reason: schemas.AuthenticationRefusalAuthenticationRefused}, recorded[0].refusal)
			assert.Equal(t, "req-execute-refusal", recorded[0].values[schemas.BifrostContextKeyRequestID])
			assert.Equal(t, "trace-refusal", recorded[0].values[schemas.BifrostContextKeyTraceID])
			for _, key := range identityKeys {
				assert.Nil(t, recorded[0].values[key], key)
			}
		})
	}

	for _, tc := range []struct {
		name, format, body string
	}{
		{"a chat body under the responses format names no tool", "responses", chatBody},
		{"a responses body under the chat format names no tool", "chat", responsesBody},
		{"an unknown format names no tool", "other", chatBody},
		{"a body without a tool name names no tool", "chat", `{"function":{"arguments":"{}"}}`},
	} {
		t.Run(tc.name+" and is not recorded", func(t *testing.T) {
			ctx := execute(tc.format, tc.body, refuse)
			require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
			assert.Empty(t, recorder.take())
		})
	}

	t.Run("an admitted execution is not recorded", func(t *testing.T) {
		// The handler marks the request admitted before anything else, so whatever it answers
		// afterwards (here a 400 for an unknown format) is the pipeline's to record.
		ctx := execute("other", chatBody, nil)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Empty(t, recorder.take())
	})

}
