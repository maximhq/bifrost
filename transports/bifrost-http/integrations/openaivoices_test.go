package integrations

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type openAIVoiceTestAccount struct {
	openAISpeechTestAccount
	policy *schemas.PassthroughPolicy
}

func (a openAIVoiceTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	config, err := a.openAISpeechTestAccount.GetConfigForProvider(p)
	if err == nil {
		config.Passthrough = a.policy
	}
	return config, err
}

// Verify the official resource routes reuse raw passthrough, including unknown
// fields, error bodies and provider-level route permission, with no list API.
// 中文：验证官方路径复用原始透传，保留未知字段、错误正文及供应商权限，不伪造列表。
func TestOpenAIVoiceRoutes(t *testing.T) {
	type hit struct {
		method, path, authorization, body string
	}
	hits := make(chan hit, 8)
	const created = `{ "object":"audio.voice", "id":"voice_test", "name":"Tutor", "future": {"field":true} }`
	const deleted = `{ "id":"voice_test", "deleted":true, "future":42 }`
	const upstreamError = `{ "error": {"message":"Voice not found","future":123} }`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- hit{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, created)
		} else if r.URL.Path == "/v1/audio/voices/voice_test" {
			_, _ = io.WriteString(w, deleted)
		} else {
			w.Header().Set("X-Request-ID", "voice-error-id")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, upstreamError)
		}
	}))
	defer server.Close()

	account := openAIVoiceTestAccount{
		openAISpeechTestAccount: openAISpeechTestAccount{baseURL: server.URL},
		policy: &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{"POST"}, Path: "/v1/audio/voices"},
			{Methods: []string{"DELETE"}, Path: "/v1/audio/voices/voice_*"},
		}},
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewNoOpLogger()})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	r := router.New()
	NewOpenAIVoiceRouter(client, &mockHandlerStore{}, nil, bifrost.NewNoOpLogger()).RegisterRoutes(r)

	send := func(method, path, body string, status int, want string) {
		t.Helper()
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(method)
		ctx.Request.SetRequestURI(path)
		ctx.Request.Header.SetContentType("application/json")
		ctx.Request.SetBodyString(body)
		r.Handler(&ctx)
		require.Equal(t, status, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
		if want != "" {
			require.Equal(t, want, string(ctx.Response.Body()))
		}
		if status == http.StatusNotFound && want != "" {
			require.Equal(t, "voice-error-id", string(ctx.Response.Header.Peek("X-Request-ID")))
		}
	}
	const prompt = `{ "type":"prompt", "name":"Tutor", "prompt":"Warm", "model":"2026-10-08", "future":1 }`
	for _, path := range []string{"/v1/audio/voices", "/openai/v1/audio/voices"} {
		send(http.MethodPost, path, prompt, http.StatusOK, created)
		require.Equal(t, hit{"POST", "/v1/audio/voices", "Bearer sk-test", prompt}, <-hits)
	}
	send(http.MethodDelete, "/openai/v1/audio/voices/voice_test", "", http.StatusOK, deleted)
	require.Equal(t, hit{"DELETE", "/v1/audio/voices/voice_test", "Bearer sk-test", ""}, <-hits)
	send(http.MethodDelete, "/v1/audio/voices/voice_missing", "", http.StatusNotFound, upstreamError)
	require.Equal(t, hit{"DELETE", "/v1/audio/voices/voice_missing", "Bearer sk-test", ""}, <-hits)
	send(http.MethodDelete, "/v1/audio/voices/not_allowed", "", http.StatusForbidden, "")
	send(http.MethodGet, "/v1/audio/voices", "", http.StatusMethodNotAllowed, "")
	require.Empty(t, hits)
}
