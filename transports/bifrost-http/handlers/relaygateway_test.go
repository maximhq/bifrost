package handlers

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// relayAccount serves the relays it holds by name, as the gateway's account serves the live store's.
type relayAccount struct {
	schemas.Account
	relays []*schemas.RelayConfig
}

// GetConfiguredRelays names the relays the account holds.
func (a relayAccount) GetConfiguredRelays() ([]string, error) {
	names := make([]string, len(a.relays))
	for i, cfg := range a.relays {
		names[i] = cfg.Name
	}
	return names, nil
}

// GetConfigForRelay returns the relay named, or lib.ErrNotFound when the account holds none.
func (a relayAccount) GetConfigForRelay(name string) (*schemas.RelayConfig, error) {
	for _, cfg := range a.relays {
		if cfg.Name == name {
			return cfg, nil
		}
	}
	return nil, lib.ErrNotFound
}

// servingRelays returns a relay manager over a client serving cfgs, loaded from its account as boot
// loads it, with plugins as its relay plugins.
func servingRelays(tb testing.TB, plugins []schemas.RelayPlugin, cfgs ...*schemas.RelayConfig) RelayManager {
	tb.Helper()
	client, err := bifrost.Init(tb.Context(), schemas.BifrostConfig{
		Account:      relayAccount{Account: wsSpanTestAccount{}, relays: cfgs},
		Logger:       bifrost.NewDefaultLogger(schemas.LogLevelError),
		RelayPlugins: plugins,
		RelayConfig:  &schemas.RelaysConfig{},
	})
	require.NoError(tb, err)
	tb.Cleanup(client.Shutdown)
	require.Len(tb, client.RelayNames(), len(cfgs), "every relay compiles")
	return &liveRelayManager{runtime: client}
}

func TestEndpointRequestPath(t *testing.T) {
	cases := []struct {
		in, name, path string
		ok             bool
	}{
		{"/relay/tavily/search", "tavily", "/search", true},
		{"/relay/tavily", "tavily", "/", true},
		{"/relay/tavily/v1/a/b", "tavily", "/v1/a/b", true},
		{"/relay/bad name/x", "", "", false},
		{"/relay//x", "", "", false},
		{"/other/tavily/x", "", "", false},
	}
	for _, tc := range cases {
		name, path, ok := endpointRequestPath(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.name, name, tc.in)
		assert.Equal(t, tc.path, path, tc.in)
	}
}

func TestRelayGatewayHandlerRelays(t *testing.T) {
	var got *http.Request
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream", "yes")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	relays := servingRelays(t, nil, &schemas.RelayConfig{
		Name: "tavily", BaseURL: upstream.URL, SkipRouteCheck: true,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	})
	router, err := NewRelayGatewayHandler(relays, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil)
	require.NoError(t, err)

	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/relay/tavily/search?q=1")
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.Header.Set("Authorization", "Bearer sk-bf-virtual-key")
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-virtual-key")
	ctx.Request.Header.Set("Cookie", "session=1")
	ctx.Request.Header.Set("X-Custom", "kept")
	ctx.Request.SetBodyString(`{"query":"x"}`)
	router.handle(&ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, `{"ok":true}`, string(ctx.Response.Body()))
	assert.Equal(t, "yes", string(ctx.Response.Header.Peek("X-Upstream")))
	require.NotNil(t, got)
	assert.Equal(t, "Bearer sk-endpoint", got.Header.Get("Authorization"), "the caller's virtual key never reaches the upstream")
	assert.Empty(t, got.Header.Get("x-bf-vk"))
	assert.Empty(t, got.Header.Get("Cookie"))
	assert.Equal(t, "kept", got.Header.Get("X-Custom"))
	assert.Equal(t, "/search", got.URL.Path)
	assert.Equal(t, "q=1", got.URL.RawQuery)
	assert.Equal(t, `{"query":"x"}`, gotBody)

	var missing fasthttp.RequestCtx
	missing.Request.SetRequestURI("/relay/unknown/x")
	missing.Request.Header.SetMethod(fasthttp.MethodGet)
	router.handle(&missing)
	assert.Equal(t, 404, missing.Response.StatusCode())

	var traversal fasthttp.RequestCtx
	traversal.Request.SetRequestURI("/relay/tavily/x")
	traversal.Request.Header.SetMethod(fasthttp.MethodGet)
	traversal.URI().SetPathBytes([]byte("/relay/tavily//evil.com/x"))
	router.handle(&traversal)
	require.Equal(t, 200, traversal.Response.StatusCode())
	assert.Equal(t, upstream.Listener.Addr().String(), got.Host, "a doubled slash cannot move the request off the endpoint's host")
	assert.Equal(t, "/evil.com/x", got.URL.Path)
}

// Relay replies and errors carry the Bifrost response headers inference replies carry, errors use
// the shared error envelope, and x-bf-eh-* headers reach the upstream as they do on the inference
// and passthrough paths, without ever replacing the relay's credential.
func TestRelayGatewayHeadersErrorsAndExtraHeaders(t *testing.T) {
	var got *http.Request
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	relays := servingRelays(t, nil, &schemas.RelayConfig{
		Name: "tavily", BaseURL: upstream.URL, SkipRouteCheck: true,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	})
	h, err := NewRelayGatewayHandler(relays, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil)
	require.NoError(t, err)

	var ok fasthttp.RequestCtx
	ok.Request.SetRequestURI("/relay/tavily/search")
	ok.Request.Header.SetMethod(fasthttp.MethodPost)
	ok.Request.Header.Set("x-bf-eh-x-tenant", "acme")
	ok.Request.Header.Set("x-bf-eh-authorization", "Bearer caller-override")
	// What an auth proxy in front of Bifrost adds: never forwarded to a relay's upstream.
	ok.Request.Header.Set("Cf-Access-Jwt-Assertion", "proxy-jwt")
	ok.Request.Header.Set("X-Amzn-Oidc-Data", "oidc")
	ok.Request.Header.Set("X-Forwarded-Access-Token", "proxy-token")
	// Unless the caller names it through x-bf-eh-*.
	ok.Request.Header.Set("x-bf-eh-x-upstream-token", "chosen")
	ok.Request.SetBodyString(`{}`)
	h.handle(&ok)
	require.Equal(t, 200, ok.Response.StatusCode())
	require.NotNil(t, got)
	assert.Equal(t, "acme", got.Header.Get("x-tenant"), "an x-bf-eh-* header reaches the upstream")
	assert.Empty(t, got.Header.Get("Cf-Access-Jwt-Assertion"), "a proxy's identity token never reaches a relay upstream")
	assert.Empty(t, got.Header.Get("X-Amzn-Oidc-Data"))
	assert.Empty(t, got.Header.Get("X-Forwarded-Access-Token"))
	assert.Equal(t, "chosen", got.Header.Get("X-Upstream-Token"), "a sensitive-looking header the caller sends through x-bf-eh-* is forwarded")
	assert.Equal(t, "Bearer sk-endpoint", got.Header.Get("Authorization"), "it never replaces the relay's credential")
	assert.Equal(t, string(schemas.RelayRequest), string(ok.Response.Header.Peek(lib.HeaderBifrostRequestType)))

	var missing fasthttp.RequestCtx
	missing.Request.SetRequestURI("/relay/unknown/x")
	missing.Request.Header.SetMethod(fasthttp.MethodGet)
	h.handle(&missing)
	require.Equal(t, 404, missing.Response.StatusCode())
	assert.Equal(t, string(schemas.RelayRequest), string(missing.Response.Header.Peek(lib.HeaderBifrostRequestType)), "errors carry the request type header too")
	var body schemas.BifrostError
	require.NoError(t, json.Unmarshal(missing.Response.Body(), &body))
	assert.Equal(t, schemas.RelayRequest, body.ExtraFields.RequestType, "the shared error envelope")
}

// Caller headers follow the global header_filter_config the way x-bf-eh-* headers do, except the
// baseline headers that describe the request, which always reach the upstream.
func TestRelayGatewayHonoursHeaderFilter(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	manager := servingRelays(t, nil, &schemas.RelayConfig{
		Name: "tavily", BaseURL: upstream.URL, SkipRouteCheck: true,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	})

	send := func(t *testing.T, filter *configstoreTables.GlobalHeaderFilterConfig, headers map[string]string) http.Header {
		t.Helper()
		got = nil
		h, err := NewRelayGatewayHandler(manager, testWSHandlerStore{matcher: lib.NewHeaderMatcher(filter)}, nil)
		require.NoError(t, err)
		var ctx fasthttp.RequestCtx
		ctx.Request.SetRequestURI("/relay/tavily/search")
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		for k, v := range headers {
			ctx.Request.Header.Set(k, v)
		}
		ctx.Request.SetBodyString(`{}`)
		h.handle(&ctx)
		require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.NotNil(t, got)
		return got
	}
	baseline := map[string]string{
		"Content-Type": "application/json", "Accept": "application/json", "User-Agent": "relay-test/1.0",
		"Accept-Language": "en", "Cache-Control": "no-cache", "If-None-Match": `"v1"`,
	}
	withBaseline := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range baseline {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	assertBaseline := func(t *testing.T, h http.Header) {
		t.Helper()
		for k, v := range baseline {
			assert.Equal(t, v, h.Get(k), "baseline header %s always reaches the upstream", k)
		}
	}

	t.Run("no filter forwards every header", func(t *testing.T) {
		h := send(t, nil, withBaseline(map[string]string{"X-Custom": "kept"}))
		assert.Equal(t, "kept", h.Get("X-Custom"))
		assertBaseline(t, h)
	})

	t.Run("allowlist forwards only listed headers plus the baseline", func(t *testing.T) {
		filter := &configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"x-allowed", "anthropic-*"}}
		h := send(t, filter, withBaseline(map[string]string{
			"X-Allowed": "yes", "Anthropic-Beta": "tools", "X-Blocked": "no", "x-bf-eh-x-blocked-eh": "no",
		}))
		assert.Equal(t, "yes", h.Get("X-Allowed"))
		assert.Equal(t, "tools", h.Get("Anthropic-Beta"), "a wildcard allowlist entry matches")
		assert.Empty(t, h.Get("X-Blocked"), "a header outside the allowlist is dropped")
		assert.Empty(t, h.Get("X-Blocked-Eh"), "x-bf-eh-* headers follow the same allowlist")
		assertBaseline(t, h)
	})

	t.Run("denylist drops listed headers but never the baseline", func(t *testing.T) {
		filter := &configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-blocked", "user-agent", "content-type"}}
		h := send(t, filter, withBaseline(map[string]string{"X-Blocked": "no", "X-Other": "yes"}))
		assert.Empty(t, h.Get("X-Blocked"))
		assert.Equal(t, "yes", h.Get("X-Other"))
		assertBaseline(t, h)
	})

	t.Run("credentials stay dropped even when allowlisted", func(t *testing.T) {
		filter := &configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"*"}}
		h := send(t, filter, map[string]string{"Cookie": "session=1", "Authorization": "Bearer sk-bf-caller"})
		assert.Empty(t, h.Get("Cookie"))
		assert.Equal(t, "Bearer sk-endpoint", h.Get("Authorization"))
	})
}

// A route that matches on a header the allowlist drops never matches, since routes see only what
// the upstream receives.
func TestRelayGatewayRouteHeaderMatcherFollowsHeaderFilter(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	manager := servingRelays(t, nil, &schemas.RelayConfig{
		Name: "tenanted", BaseURL: upstream.URL,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
		Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/search", Headers: map[string]string{"X-Tenant": "acme"}}},
	})
	call := func(filter *configstoreTables.GlobalHeaderFilterConfig) int {
		h, err := NewRelayGatewayHandler(manager, testWSHandlerStore{matcher: lib.NewHeaderMatcher(filter)}, nil)
		require.NoError(t, err)
		var ctx fasthttp.RequestCtx
		ctx.Request.SetRequestURI("/relay/tenanted/search")
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.Header.Set("X-Tenant", "acme")
		ctx.Request.SetBodyString(`{}`)
		h.handle(&ctx)
		return ctx.Response.StatusCode()
	}
	assert.Equal(t, 200, call(nil), "without a filter the header matcher sees X-Tenant")
	assert.Equal(t, 200, call(&configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"x-tenant"}}))
	assert.Equal(t, 404, call(&configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"x-other"}}), "a dropped header cannot select a route")
}

func TestRelayStreamRunsDeferredTransportPostHooks(t *testing.T) {
	var slot atomic.Value
	ran := false
	slot.Store(func() ([]schemas.PluginLogEntry, error) {
		ran = true
		return []schemas.PluginLogEntry{{PluginName: "transport"}}, nil
	})
	logs := runTransportPostHookCompleter(&slot, nil)
	assert.True(t, ran, "the transport post-hooks run once the stream ends")
	assert.Len(t, logs, 1)

	var empty atomic.Value
	assert.Nil(t, runTransportPostHookCompleter(&empty, nil), "no completer published means no transport plugins to run")
}

// serveRelayGatewayHTTP runs the gateway on a real socket, as a relayed stream needs one: the body is
// written by fasthttp after the handler returns, and a heartbeat needs a connection to probe.
func serveRelayGatewayHTTP(t *testing.T, h *RelayGatewayHandler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: h.handle}
	go server.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown() })
	return "http://" + ln.Addr().String()
}

// streamingRelay returns a gateway handler over a client serving one streaming bearer relay named
// name that sends to upstreamURL, with plugins as its relay plugins.
func streamingRelay(t *testing.T, name, upstreamURL string, plugins ...schemas.RelayPlugin) *RelayGatewayHandler {
	t.Helper()
	relays := servingRelays(t, plugins, &schemas.RelayConfig{
		Name: name, BaseURL: upstreamURL,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
		Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}},
	})
	h, err := NewRelayGatewayHandler(relays, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil)
	require.NoError(t, err)
	return h
}

// A relayed SSE stream carries the comment heartbeat a passthrough SSE stream carries while the
// upstream is quiet; any other stream is forwarded byte for byte, with nothing added.
func TestRelayStreamHeartbeatFollowsPassthrough(t *testing.T) {
	previous := relayHeartbeatInterval
	relayHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { relayHeartbeatInterval = previous })
	for _, tc := range []struct {
		contentType string
		heartbeat   bool
	}{{"text/event-stream; charset=utf-8", true}, {"application/octet-stream", false}} {
		t.Run(tc.contentType, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, "data: one\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(200 * time.Millisecond)
				_, _ = io.WriteString(w, "data: two\n\n")
			}))
			defer upstream.Close()
			base := serveRelayGatewayHTTP(t, streamingRelay(t, "sse", upstream.URL))
			resp, err := http.Post(base+"/relay/sse/s", "application/json", strings.NewReader(`{}`))
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			text := strings.ReplaceAll(string(body), ": heartbeat\n", "")
			assert.Equal(t, "data: one\n\ndata: two\n\n", text, "the upstream's bytes arrive unchanged")
			assert.Equal(t, tc.heartbeat, strings.Contains(string(body), ": heartbeat\n"))
		})
	}
}

// A caller that hangs up during a quiet stream is noticed by the heartbeat and the upstream request
// is cancelled, as a passthrough stream's is, rather than held open until the idle timeout.
func TestRelayStreamCancelsUpstreamWhenCallerLeaves(t *testing.T) {
	previous := relayHeartbeatInterval
	relayHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { relayHeartbeatInterval = previous })
	cancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(10 * time.Second):
		}
	}))
	defer upstream.Close()
	base := serveRelayGatewayHTTP(t, streamingRelay(t, "quiet", upstream.URL))
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	require.NoError(t, err)
	_, err = io.WriteString(conn, "POST /relay/quiet/s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
	require.NoError(t, err)
	buf := make([]byte, 512)
	_, err = conn.Read(buf)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream request was not cancelled after the caller left")
	}
}

// panickingRelayPlugin is a relay plugin that panics in its post-hook, as a faulty plugin would.
type panickingRelayPlugin struct{}

// GetName names the plugin.
func (panickingRelayPlugin) GetName() string { return "panicking-relay" }

// Cleanup releases nothing.
func (panickingRelayPlugin) Cleanup() error { return nil }

// PreRelayHook lets the call through.
func (panickingRelayPlugin) PreRelayHook(_ *schemas.BifrostContext, req *schemas.BifrostRelayRequest) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, error) {
	return req, nil, nil
}

// PostRelayHook panics.
func (panickingRelayPlugin) PostRelayHook(*schemas.BifrostContext, *schemas.BifrostRelayResponse, *schemas.BifrostError) (*schemas.BifrostRelayResponse, *schemas.BifrostError, error) {
	panic("post-hook failed")
}

// A relay plugin whose post-hook panics (the post-hooks run on the stream's goroutines when the
// upstream ends) ends neither the stream nor the process: the caller still gets the bytes and the
// end of the body.
func TestRelayStreamSurvivesAPanickingPostHook(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
	}))
	defer upstream.Close()
	h := streamingRelay(t, "boom", upstream.URL, panickingRelayPlugin{})
	base := serveRelayGatewayHTTP(t, h)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(base+"/relay/boom/s", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "data: one\n\n", string(body))
}

// BenchmarkRelayStreamForward measures one relayed SSE stream end to end on a real socket: the
// producer copies each 4 KB read into a chunk and the writer hands it to the caller, as a
// passthrough stream does, holding at most schemas.DefaultStreamBufferSize chunks ahead of a slow
// caller.
func BenchmarkRelayStreamForward(b *testing.B) {
	payload := []byte(strings.Repeat("data: {\"delta\":\"abcdefghijklmnopqrstuvwxyz\"}\n\n", 64))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()
	relays := servingRelays(b, nil, &schemas.RelayConfig{
		Name: "bench", BaseURL: upstream.URL,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
		Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/s", Stream: schemas.Ptr(true)}},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	gateway, err := NewRelayGatewayHandler(relays, libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil)
	require.NoError(b, err)
	// Publishes the transport post-hook completer after the handler returns, as
	// TransportInterceptorMiddleware does, so the stream does not wait out the bounded poll.
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		gateway.handle(ctx)
		if slot, ok := ctx.UserValue(schemas.BifrostContextKeyTransportPostHookCompleter).(*atomic.Value); ok {
			slot.Store(func() ([]schemas.PluginLogEntry, error) { return nil, nil })
		}
	}}
	go server.Serve(ln)     //nolint:errcheck
	defer server.Shutdown() //nolint:errcheck
	url := "http://" + ln.Addr().String() + "/relay/bench/s"
	client := &http.Client{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := client.Post(url, "application/json", strings.NewReader(`{}`))
		if err != nil {
			b.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if len(body) != len(payload) {
			b.Fatalf("got %d bytes, want %d", len(body), len(payload))
		}
	}
}

// BenchmarkRelayGatewayHeaderFilter measures a relay call with 15 caller headers, with no header
// filter configured and with an allowlist, to pin what the filter adds per request.
func BenchmarkRelayGatewayHeaderFilter(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	manager := servingRelays(b, nil, &schemas.RelayConfig{
		Name: "tavily", BaseURL: upstream.URL, SkipRouteCheck: true,
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	})
	headers := map[string]string{
		"Content-Type": "application/json", "Accept": "application/json", "User-Agent": "bench/1.0",
		"Accept-Language": "en", "Cache-Control": "no-cache", "X-Request-Id": "req-1", "X-Tenant": "acme",
		"X-Trace": "t", "X-Region": "us", "X-Client": "sdk", "X-Feature": "f", "X-Version": "2",
		"X-Allowed": "yes", "X-Other": "no", "Anthropic-Beta": "tools",
	}
	for _, bc := range []struct {
		name   string
		filter *configstoreTables.GlobalHeaderFilterConfig
	}{
		{"no-filter", nil},
		{"allowlist", &configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"x-allowed", "x-request-id", "anthropic-*"}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			h, err := NewRelayGatewayHandler(manager, testWSHandlerStore{matcher: lib.NewHeaderMatcher(bc.filter)}, nil)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				var ctx fasthttp.RequestCtx
				ctx.Request.SetRequestURI("/relay/tavily/search")
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				for k, v := range headers {
					ctx.Request.Header.Set(k, v)
				}
				ctx.Request.SetBodyString(`{}`)
				h.handle(&ctx)
				if ctx.Response.StatusCode() != 200 {
					b.Fatalf("status %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
				}
			}
		})
	}
}

// TestRelayHeaderAllowed pins the nil-matcher fast path and the baseline exemption under a filter.
func TestRelayHeaderAllowed(t *testing.T) {
	allow := lib.NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"x-allowed"}})
	deny := lib.NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-denied", "content-type"}})
	for _, tc := range []struct {
		name    string
		matcher *lib.HeaderMatcher
		header  string
		want    bool
	}{
		{"nil matcher allows a custom header", nil, "x-custom", true},
		{"nil matcher allows a baseline header", nil, "content-type", true},
		{"allowlist keeps a listed header", allow, "x-allowed", true},
		{"allowlist drops an unlisted header", allow, "x-custom", false},
		{"allowlist keeps an unlisted baseline header", allow, "accept", true},
		{"denylist drops a listed header", deny, "x-denied", false},
		{"denylist never drops a baseline header", deny, "content-type", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, relayHeaderAllowed(tc.matcher, tc.header))
		})
	}
}
