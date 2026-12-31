package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/rules"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type testWSHandlerStore struct {
	matcher              *lib.HeaderMatcher
	allowDirectKeys      bool
	allowStorageOverride bool
	allowRawOverride     bool
	captureClientIP      bool
}

func (s testWSHandlerStore) GetHeaderMatcher() *lib.HeaderMatcher {
	return s.matcher
}

func (s testWSHandlerStore) GetStreamChunkInterceptor() lib.StreamChunkInterceptor {
	return nil
}

func (s testWSHandlerStore) GetAsyncJobExecutor() *logstore.AsyncJobExecutor {
	return nil
}

func (s testWSHandlerStore) GetAsyncJobResultTTL() int {
	return 0
}

func (s testWSHandlerStore) GetSharedTables() *lib.SharedTables {
	return nil
}

func (s testWSHandlerStore) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	return nil
}

func (s testWSHandlerStore) ShouldAllowPerRequestStorageOverride() bool {
	return s.allowStorageOverride
}
func (s testWSHandlerStore) ShouldAllowPerRequestRawOverride() bool          { return s.allowRawOverride }
func (s testWSHandlerStore) ShouldAllowDirectKeys() bool                     { return s.allowDirectKeys }
func (s testWSHandlerStore) ShouldSendExtraFieldsInHeaders() bool            { return false }
func (s testWSHandlerStore) ShouldCaptureClientIP() bool                     { return s.captureClientIP }
func (s testWSHandlerStore) IsProviderConfigured(schemas.ModelProvider) bool { return false }
func (s testWSHandlerStore) GetMCPExternalServerURL() string                 { return "" }
func (s testWSHandlerStore) GetMCPExternalClientURL() string                 { return "" }

func (s testWSHandlerStore) GetCustomProviderPassthrough(schemas.ModelProvider) (schemas.ModelProvider, bool, bool) {
	return "", false, false
}

func (s testWSHandlerStore) IsChatGPTPassthroughExcludedFromLimits() bool { return false }

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return false }

func TestResolveWSStreamIdleTimeoutUsesProviderOverride(t *testing.T) {
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {
			NetworkConfig: &schemas.NetworkConfig{StreamIdleTimeoutInSeconds: 7},
		},
	}, nil)

	timeout := resolveWSStreamIdleTimeout(cfg, schemas.OpenAI)
	assert.Equal(t, 7*time.Second, timeout)
}

func TestResolveWSStreamIdleTimeoutFallsBackToDefault(t *testing.T) {
	timeout := resolveWSStreamIdleTimeout(&lib.Config{LiveStore: liveStoreForTest(t)}, schemas.OpenAI)
	assert.Equal(t, time.Duration(schemas.DefaultStreamIdleTimeoutInSeconds)*time.Second, timeout)
}

func TestIsWSReadTimeout(t *testing.T) {
	assert.True(t, isWSReadTimeout(timeoutNetError{}))
	assert.False(t, isWSReadTimeout(net.UnknownNetworkError("unknown")))
	assert.False(t, isWSReadTimeout(errors.New("boom")))
	assert.False(t, isWSReadTimeout(nil))
}

func TestNewBifrostError(t *testing.T) {
	bifrostErr := newBifrostError(504, "upstream_timeout", "upstream websocket stream timed out")
	if bifrostErr == nil {
		t.Fatal("expected bifrost error, got nil")
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 504 {
		t.Fatalf("status code = %#v, want 504", bifrostErr.StatusCode)
	}
	if bifrostErr.Error == nil {
		t.Fatal("expected error field, got nil")
	}
	if bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "upstream_timeout" {
		t.Fatalf("error type = %#v, want upstream_timeout", bifrostErr.Error.Type)
	}
	if bifrostErr.Error.Message != "upstream websocket stream timed out" {
		t.Fatalf("error message = %q, want upstream websocket stream timed out", bifrostErr.Error.Message)
	}
}

func TestCreateBifrostContextFromHeaders_BaggageSessionIDSetsGrouping(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		baggage: "foo=bar, session-id=rt-ws-123, baz=qux",
	})
	defer cancel()

	if got, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); got != "rt-ws-123" {
		t.Fatalf("parent request id = %q, want %q", got, "rt-ws-123")
	}
}

// A connection settles its identity at upgrade the way an HTTP request does at conversion, so
// governance sees a settled request whether or not a key was presented.
func TestCreateBifrostContextFromHeaders_SettlesIdentity(t *testing.T) {
	cases := map[string]struct {
		setupHeaders *sessionHeaders
		wantKind     string
		wantKey      string
	}{
		"no credential":       {setupHeaders: &sessionHeaders{}},
		"virtual key header":  {setupHeaders: &sessionHeaders{virtualKey: "sk-bf-ws"}, wantKind: string(grant.CredentialVirtualKey), wantKey: "sk-bf-ws"},
		"bearer virtual key":  {setupHeaders: &sessionHeaders{authorization: "Bearer sk-bf-bearer"}, wantKind: string(grant.CredentialVirtualKey), wantKey: "sk-bf-bearer"},
		"provider key bearer": {setupHeaders: &sessionHeaders{authorization: "Bearer sk-openai"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, tc.setupHeaders)
			defer cancel()

			g := ctx.Grant()
			if g == nil {
				t.Fatal("expected a grant on the connection context")
			}
			identity := g.Identity()
			if identity == nil {
				t.Fatal("expected a settled identity on the grant")
			}
			if got := identity.Credential(); got.Kind != tc.wantKind || got.Value != tc.wantKey {
				t.Fatalf("credential = %+v, want kind %q value %q", got, tc.wantKind, tc.wantKey)
			}
		})
	}
}

// A connection whose bearer token the auth middleware resolved to a user, such as an
// identity-provider token, settles that user at upgrade exactly as the HTTP path does, so realtime
// admission sees the caller instead of refusing it as anonymous.
func TestCreateBifrostContextFromHeaders_SettlesMiddlewareResolvedUser(t *testing.T) {
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.Request.SetRequestURI("/v1/realtime?model=openai/gpt-realtime")
	requestCtx.Request.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.user-token")
	credential := grant.NewCredential(grant.CredentialIdentityToken, "user-42")
	requestCtx.SetUserValue(schemas.BifrostContextKeyUserID, "user-42")
	requestCtx.SetUserValue(schemas.BifrostContextKeyUserName, "Ada")
	requestCtx.SetUserValue(schemas.BifrostContextKeyUserEmail, "ada@example.com")
	requestCtx.SetUserValue(schemas.BifrostContextKeyAuthCredential, credential)

	httpCtx, httpCancel := lib.ConvertToBifrostContext(requestCtx, testWSHandlerStore{})
	defer httpCancel()
	setupHeaders := captureSessionHeaders(requestCtx)
	wsCtx, wsCancel := createBifrostContextFromHeaders(testWSHandlerStore{}, setupHeaders)
	defer wsCancel()

	require.NotNil(t, wsCtx.Grant())
	identity := wsCtx.Grant().Identity()
	require.NotNil(t, identity)
	assert.Equal(t, credential, identity.Credential())
	assert.Equal(t, &schemas.UserRef{ID: "user-42", Name: "Ada", Email: "ada@example.com"}, identity.User())
	assert.Equal(t, httpCtx.Grant().Identity().Credential(), identity.Credential())
	assert.Equal(t, httpCtx.Grant().Identity().User(), identity.User())

	assert.Nil(t, refuseUnauthenticatedRealtime(true, wsCtx, setupHeaders.authorization))
}

// An ElevenLabs client sends its key as xi-api-key: a virtual key there is the connection's identity, and a
// provider key is not.
func TestCreateBifrostContextFromHeaders_XiAPIKey(t *testing.T) {
	for value, wantKind := range map[string]string{"sk-bf-elevenlabs": string(grant.CredentialVirtualKey), "elevenlabs-key": ""} {
		ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{xiAPIKey: value})

		got := ctx.Grant().Identity().Credential()
		cancel()
		if got.Kind != wantKind {
			t.Errorf("xi-api-key %q: credential kind = %q, want %q", value, got.Kind, wantKind)
		}
	}
}

// The per-request content storage headers are honoured at upgrade the same way as on HTTP: the
// connection context carries the server's allow_per_request_content_storage_override decision and
// the caller's values, and every realtime turn inherits both from the session context.
func TestCreateBifrostContextFromHeaders_PerRequestStorageOverride(t *testing.T) {
	headers := map[string][]string{
		"x-bf-disable-content-logging":    {"true"},
		"x-bf-store-raw-request-response": {"false"},
	}
	cases := map[string]struct {
		store     testWSHandlerStore
		wantAllow bool
	}{
		"override allowed":     {store: testWSHandlerStore{allowStorageOverride: true}, wantAllow: true},
		"override not allowed": {store: testWSHandlerStore{}, wantAllow: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := createBifrostContextFromHeaders(tc.store, &sessionHeaders{headers: headers})
			defer cancel()
			turnCtx := newRealtimeTurnContext(ctx, "", "session-1", "", realtimeTurnSourceEI, "", nil)

			for label, c := range map[string]*schemas.BifrostContext{"session": ctx, "turn": turnCtx} {
				allow, ok := c.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool)
				require.True(t, ok, "%s context must carry the allow-override decision", label)
				assert.Equal(t, tc.wantAllow, allow, label)
				assert.Equal(t, true, c.Value(schemas.BifrostContextKeyDisableContentLogging), label)
				assert.Equal(t, false, c.Value(schemas.BifrostContextKeyStoreRawRequestResponse), label)
			}
		})
	}
}

// A WebSocket session must read the upgrade request's headers the way an HTTP request reads
// its own: the same headers sent to ConvertToBifrostContext and to the WebSocket path must leave
// the same values on the context, since every realtime turn inherits the session's values.
func TestCreateBifrostContextFromHeaders_MatchesHTTPContext(t *testing.T) {
	store := testWSHandlerStore{allowStorageOverride: true, allowRawOverride: true, captureClientIP: true}
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.Request.SetRequestURI("/v1/realtime?model=openai/gpt-realtime&Tenant=acme")
	for name, value := range map[string]string{
		"Authorization":                   "bearer SK-BF-mixed-case",
		"User-Agent":                      "realtime-client/1.0",
		"X-Forwarded-For":                 "203.0.113.7, 10.0.0.1",
		"baggage":                         "session-id=rt-parent",
		"x-bf-disable-content-logging":    "true",
		"x-bf-store-raw-request-response": "true",
		"x-bf-send-back-raw-request":      "true",
		"x-bf-send-back-raw-response":     "false",
		"x-bf-api-key":                    " primary ",
		"x-bf-api-key-id":                 " key-123 ",
		"x-bf-session-id":                 "sticky-1",
		"x-bf-session-ttl":                "90",
		"x-bf-session-affinity":           "off",
		"x-bf-dim-env":                    "prod",
		"x-bf-dim-path":                   "ignored",
		"x-bf-maxim-trace-id":             "trace-1",
		"x-bf-maxim-feature":              "voice",
	} {
		requestCtx.Request.Header.Set(name, value)
	}

	httpCtx, httpCancel := lib.ConvertToBifrostContext(requestCtx, store)
	defer httpCancel()
	wsCtx, wsCancel := createBifrostContextFromHeaders(store, captureSessionHeaders(requestCtx))
	defer wsCancel()
	turnCtx := newRealtimeTurnContext(wsCtx, "", "session-1", "", realtimeTurnSourceEI, "", nil)

	for _, key := range []any{
		schemas.BifrostContextKeyVirtualKey,
		schemas.BifrostContextKeyParentRequestID,
		schemas.BifrostContextKeyAllowPerRequestStorageOverride,
		schemas.BifrostContextKeyAllowPerRequestRawOverride,
		schemas.BifrostContextKeyDisableContentLogging,
		schemas.BifrostContextKeyStoreRawRequestResponse,
		schemas.BifrostContextKeySendBackRawRequest,
		schemas.BifrostContextKeySendBackRawResponse,
		schemas.BifrostContextKeyAPIKeyName,
		schemas.BifrostContextKeyAPIKeyID,
		schemas.BifrostContextKeySessionID,
		schemas.BifrostContextKeySessionTTL,
		schemas.BifrostContextKeySessionAffinity,
		schemas.BifrostContextKeyDimensions,
		schemas.BifrostContextKey(maxim.TraceIDKey),
		schemas.BifrostContextKey(maxim.TagsKey),
		schemas.BifrostContextKeyClientIP,
	} {
		want := httpCtx.Value(key)
		require.NotNil(t, want, "HTTP context should set %v for this request", key)
		assert.Equal(t, want, wsCtx.Value(key), "session context differs from HTTP for %v", key)
		assert.Equal(t, want, turnCtx.Value(key), "turn context differs from HTTP for %v", key)
	}
	assert.Equal(t, "realtime-client/1.0", turnCtx.Value(schemas.BifrostContextKeyUserAgent))
	// The upgrade query is set by the session handler before its pre-request hooks run, not here.
	assert.Equal(t, map[string]string{"model": "openai/gpt-realtime", "tenant": "acme"}, captureSessionHeaders(requestCtx).queryParams)
}

// A caller's own provider key is honoured at upgrade under the same gate as on HTTP: the server
// setting and the per-request header, with a virtual key never mistaken for one.
func TestCreateBifrostContextFromHeaders_DirectKey(t *testing.T) {
	direct := map[string][]string{"x-bf-direct-key": {"true"}}
	cases := map[string]struct {
		store        testWSHandlerStore
		setupHeaders *sessionHeaders
		wantKey      string
	}{
		"bearer provider key":       {store: testWSHandlerStore{allowDirectKeys: true}, setupHeaders: &sessionHeaders{authorization: "Bearer sk-openai", headers: direct}, wantKey: "sk-openai"},
		"x-api-key provider key":    {store: testWSHandlerStore{allowDirectKeys: true}, setupHeaders: &sessionHeaders{apiKey: "sk-openai", headers: direct}, wantKey: "sk-openai"},
		"x-goog-api-key":            {store: testWSHandlerStore{allowDirectKeys: true}, setupHeaders: &sessionHeaders{googAPIKey: "AIza", headers: direct}, wantKey: "AIza"},
		"virtual key is not direct": {store: testWSHandlerStore{allowDirectKeys: true}, setupHeaders: &sessionHeaders{authorization: "Bearer sk-bf-vk", headers: direct}},
		"server setting off":        {store: testWSHandlerStore{}, setupHeaders: &sessionHeaders{authorization: "Bearer sk-openai", headers: direct}},
		"header absent":             {store: testWSHandlerStore{allowDirectKeys: true}, setupHeaders: &sessionHeaders{authorization: "Bearer sk-openai"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := createBifrostContextFromHeaders(tc.store, tc.setupHeaders)
			defer cancel()

			key, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
			if tc.wantKey == "" {
				assert.False(t, ok, "no direct key expected, got %+v", key)
				return
			}
			require.True(t, ok, "expected a direct key on the connection context")
			assert.Equal(t, "header-provided", key.ID)
			assert.Equal(t, tc.wantKey, key.Value.GetValue())
			assert.True(t, governance.PresentedCredentialResolved(ctx), "a direct key is a resolved credential")
		})
	}
}

func TestCreateBifrostContextFromHeadersOwnsRequestHeaders(t *testing.T) {
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.Request.Header.Add("X-Bf-Lh-Tenant", "first")
	requestCtx.Request.Header.Add("X-Bf-Lh-Tenant", "acme")
	requestCtx.Request.Header.Set("X-Custom-Identity", "alice")
	setupHeaders := captureSessionHeaders(requestCtx)
	setupHeaders.headers["x-empty"] = nil
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, setupHeaders)
	defer cancel()
	requestCtx.Request.Reset()
	setupHeaders.headers["x-bf-lh-tenant"][1] = "changed"
	delete(setupHeaders.headers, "x-custom-identity")

	headers, ok := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	require.True(t, ok)
	assert.Equal(t, map[string]string{
		"x-bf-lh-tenant":    "acme",
		"x-custom-identity": "alice",
	}, headers)
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyExtraHeaders))

	for _, emptyAuth := range []*sessionHeaders{nil, {}, {headers: map[string][]string{}}} {
		emptyCtx, emptyCancel := createBifrostContextFromHeaders(testWSHandlerStore{}, emptyAuth)
		assert.Nil(t, emptyCtx.Value(schemas.BifrostContextKeyRequestHeaders))
		emptyCancel()
	}
}

func BenchmarkCreateBifrostContextFromHeaders(b *testing.B) {
	for name, setupHeaders := range map[string]*sessionHeaders{
		"empty": {},
		"headers": {headers: map[string][]string{
			"authorization":      {"Bearer sk-bf-test"},
			"x-bf-lh-tenant":     {"acme"},
			"x-custom-identity":  {"alice"},
			"x-bf-eh-originator": {"test-client"},
			"connection":         {"Upgrade"},
			"upgrade":            {"websocket"},
		}},
		"session": {headers: map[string][]string{
			"authorization":   {"Bearer sk-bf-test"},
			"x-bf-session-id": {"ws-session-1"},
		}},
		"session tuned": {headers: map[string][]string{
			"authorization":         {"Bearer sk-bf-test"},
			"x-bf-session-id":       {"ws-session-1"},
			"x-bf-session-affinity": {"off"},
			"x-bf-session-ttl":      {"30m"},
		}},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, setupHeaders)
				cancel()
			}
		})
	}
}

// BenchmarkCaptureSessionHeaders measures the copy of the upgrade request a WebSocket session
// keeps for its turns, once per connection, with a growing number of query parameters.
func BenchmarkCaptureSessionHeaders(b *testing.B) {
	for _, params := range []int{0, 3, 20} {
		b.Run(fmt.Sprintf("query=%d", params), func(b *testing.B) {
			uri := "/v1/responses"
			for i := range params {
				sep := "&"
				if i == 0 {
					sep = "?"
				}
				uri += fmt.Sprintf("%sParam%d=value%d", sep, i, i)
			}
			requestCtx := &fasthttp.RequestCtx{}
			requestCtx.Request.SetRequestURI(uri)
			requestCtx.Request.Header.Set("Authorization", "Bearer sk-bf-test")
			requestCtx.Request.Header.Set("X-Bf-Lh-Tenant", "acme")
			requestCtx.Request.Header.Set("Connection", "Upgrade")
			requestCtx.Request.Header.Set("Upgrade", "websocket")
			b.ReportAllocs()
			for b.Loop() {
				_ = captureSessionHeaders(requestCtx)
			}
		})
	}
}

func TestCreateBifrostContextFromHeaders_EmptyBaggageSessionIDIgnored(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		baggage: "session-id=   ",
	})
	defer cancel()

	if got := ctx.Value(schemas.BifrostContextKeyParentRequestID); got != nil {
		t.Fatalf("parent request id should be unset, got %#v", got)
	}
}

// A WebSocket session resolves its session id from the setup headers as an HTTP request does:
// x-bf-session-id first, so session stickiness keeps the session on one key.
func TestCreateBifrostContextFromHeaders_ResolvesSessionID(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		headers: map[string][]string{"x-bf-session-id": {"ws-session-1"}},
	})
	defer cancel()

	if got, _ := ctx.Value(schemas.BifrostContextKeySessionID).(string); got != "ws-session-1" {
		t.Fatalf("session id = %q, want %q", got, "ws-session-1")
	}
}

// The setup headers tune the session as they do on HTTP: a harness header alone gives the session
// id, x-bf-session-affinity: off keeps the id for logs without pinning, and x-bf-session-ttl sets
// the binding TTL. Without any of them the keys stay unset.
func TestCreateBifrostContextFromHeaders_SessionHeaders(t *testing.T) {
	for _, tc := range []struct {
		name         string
		headers      map[string][]string
		wantID       any
		wantAffinity any
		wantTTL      any
	}{
		{"no session headers", map[string][]string{"x-custom-identity": {"alice"}}, nil, nil, nil},
		{"harness header only", map[string][]string{"session-id": {"codex-1"}}, "codex-1", nil, nil},
		{"affinity off", map[string][]string{"x-bf-session-id": {"ws-session-1"}, "x-bf-session-affinity": {"off"}}, "ws-session-1", false, nil},
		{"ttl", map[string][]string{"x-bf-session-id": {"ws-session-1"}, "x-bf-session-ttl": {"30m"}}, "ws-session-1", nil, 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{headers: tc.headers})
			defer cancel()
			if got := ctx.Value(schemas.BifrostContextKeySessionID); got != tc.wantID {
				t.Fatalf("session id = %#v, want %#v", got, tc.wantID)
			}
			if got := ctx.Value(schemas.BifrostContextKeySessionAffinity); got != tc.wantAffinity {
				t.Fatalf("session affinity = %#v, want %#v", got, tc.wantAffinity)
			}
			if got := ctx.Value(schemas.BifrostContextKeySessionTTL); got != tc.wantTTL {
				t.Fatalf("session TTL = %#v, want %#v", got, tc.wantTTL)
			}
		})
	}
}

func TestCreateBifrostContextFromHeaders_ForwardsPrefixedHeaders(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		headers: map[string][]string{
			"x-bf-eh-originator": {"my-test-client"},
			"x-bf-eh-x-trace-id": {"abc-123"},
			"x-bf-eh-cookie":     {"blocked"},
		},
	})
	defer cancel()

	extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok {
		t.Fatal("expected websocket extra headers in context")
	}
	assert.Equal(t, []string{"my-test-client"}, extraHeaders["originator"])
	assert.Equal(t, []string{"abc-123"}, extraHeaders["x-trace-id"])
	assert.NotContains(t, extraHeaders, "cookie")
}

func TestCreateBifrostContextFromHeaders_AppliesHeaderFilterAndDirectAllowlist(t *testing.T) {
	matcher := lib.NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"originator", "anthropic-*", "x-bf-lh-*"},
		Denylist:  []string{"anthropic-secret"},
	})
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{matcher: matcher}, &sessionHeaders{
		headers: map[string][]string{
			"x-bf-eh-originator":       {"allowed-prefix"},
			"x-bf-eh-x-trace-id":       {"blocked-by-allowlist"},
			"anthropic-beta":           {"allowed-direct"},
			"anthropic-secret":         {"blocked-by-denylist"},
			"x-bf-eh-anthropic-secret": {"blocked-prefix-denylist"},
			"x-bf-lh-tenant":           {"acme"},
		},
	})
	defer cancel()

	extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok {
		t.Fatal("expected websocket extra headers in context")
	}
	assert.Equal(t, []string{"allowed-prefix"}, extraHeaders["originator"])
	assert.Equal(t, []string{"allowed-direct"}, extraHeaders["anthropic-beta"])
	assert.NotContains(t, extraHeaders, "x-trace-id")
	assert.NotContains(t, extraHeaders, "anthropic-secret")
	assert.NotContains(t, extraHeaders, "x-bf-lh-tenant")
	assert.Equal(t, "acme", ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)["x-bf-lh-tenant"])
}

func TestCaptureSessionHeaders_PreservesDuplicateHeaderValues(t *testing.T) {
	var req fasthttp.Request
	req.Header.Set("Host", "example.test")
	req.Header.Add("x-bf-eh-x-trace-id", "trace-a")
	req.Header.Add("x-bf-eh-x-trace-id", "trace-b")

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	setupHeaders := captureSessionHeaders(ctx)
	assert.Equal(t, []string{"trace-a", "trace-b"}, setupHeaders.headers["x-bf-eh-x-trace-id"])
}

func TestCreateBifrostContextFromHeaders_PreservesMultipleForwardedHeaderValues(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		headers: map[string][]string{
			"x-bf-eh-x-trace-id": {"trace-a", "trace-b"},
		},
	})
	defer cancel()

	extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok {
		t.Fatal("expected websocket extra headers in context")
	}
	assert.Equal(t, []string{"trace-a", "trace-b"}, extraHeaders["x-trace-id"])
}

func TestCreateBifrostContextFromHeaders_BlocksWebSocketHandshakeForwardedHeaders(t *testing.T) {
	matcher := lib.NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"*"},
	})
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{matcher: matcher}, &sessionHeaders{
		headers: map[string][]string{
			"x-bf-eh-upgrade":                {"websocket"},
			"x-bf-eh-sec-websocket-protocol": {"realtime"},
			"sec-websocket-extensions":       {"permessage-deflate"},
			"x-bf-eh-originator":             {"safe"},
		},
	})
	defer cancel()

	extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok {
		t.Fatal("expected websocket extra headers in context")
	}
	assert.Equal(t, []string{"safe"}, extraHeaders["originator"])
	assert.NotContains(t, extraHeaders, "upgrade")
	assert.NotContains(t, extraHeaders, "sec-websocket-protocol")
	assert.NotContains(t, extraHeaders, "sec-websocket-extensions")
}

func TestMergeWebSocketHeaders_ForwardedHeadersOverrideProviderHeadersAndPreserveValues(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
		"originator":    {"my-test-client"},
		"authorization": {"Bearer malicious"},
		"x-static":      {"client-value-1", "client-value-2"},
	})

	merged := mergeWebSocketHeaders(ctx, map[string]string{
		"Authorization": "Bearer provider-key",
		"x-static":      "provider-value",
	})

	assert.Equal(t, []string{"my-test-client"}, merged.Values("originator"))
	assert.Equal(t, []string{"Bearer provider-key"}, merged.Values("Authorization"))
	assert.Equal(t, []string{"client-value-1", "client-value-2"}, merged.Values("x-static"))
	assert.NotContains(t, merged.Values("Authorization"), "Bearer malicious")
}

func TestHasWebSocketForwardedHeaders(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	assert.False(t, hasWebSocketForwardedHeaders(ctx))

	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
		"authorization": {"Bearer malicious"},
	})
	assert.False(t, hasWebSocketForwardedHeaders(ctx))

	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
		"x-trace-id": {"abc-123"},
	})
	assert.True(t, hasWebSocketForwardedHeaders(ctx))
}

// A session pins the pooled upstream it borrowed so later turns reuse it. When the session ends,
// normally or after a recovered panic, that connection must go back through the pool exactly once:
// closing it on the session alone leaves it counted in flight, and a pool at its limit then refuses
// every later borrow and pushes requests onto the HTTP bridge.
func TestEndSessionReleasesThePinnedPoolConnection(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer upstreamSrv.Close()
	clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer clientSrv.Close()

	pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 1})
	defer pool.Close()
	h := &WSResponsesHandler{pool: pool, sessions: bfws.NewSessionManager(10)}
	key := bfws.PoolKey{Provider: schemas.OpenAI, KeyID: "key-1", Endpoint: "ws" + strings.TrimPrefix(upstreamSrv.URL, "http")}

	for i := 0; i < 3; i++ {
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
		require.NoError(t, err)
		session, err := h.sessions.Create(clientConn)
		require.NoError(t, err)
		upstream, err := pool.Get(key, nil, nil)
		require.NoError(t, err, "session %d could not borrow: the previous session's connection was never released", i)
		session.SetUpstream(upstream)
		h.endSession(clientConn)
		assert.True(t, upstream.IsClosed(), "the pinned connection is closed with its session")
	}
}

// wsTwoKeyAccount exposes OpenAI with two equally weighted keys, both served from baseURL, so a
// turn that rotates keys is visible to the fake upstream by its Authorization header alone.
// wsTwoKeyAccount serves one OpenAI provider at baseURL, with passthrough as its passthrough policy.
type wsTwoKeyAccount struct {
	baseURL     string
	passthrough *schemas.PassthroughPolicy
}

func (wsTwoKeyAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI}, nil
}

func (wsTwoKeyAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	if p != schemas.OpenAI {
		return nil, nil
	}
	return []schemas.Key{
		{ID: "key-a", Name: "key-a", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1.0},
		{ID: "key-b", Name: "key-b", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 1.0},
	}, nil
}

func (a wsTwoKeyAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if p != schemas.OpenAI {
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.BaseURL = a.baseURL
	return &schemas.ProviderConfig{
		NetworkConfig:            networkConfig,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
		Passthrough:              a.passthrough,
	}, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a wsTwoKeyAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a wsTwoKeyAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a wsTwoKeyAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a wsTwoKeyAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a wsTwoKeyAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a wsTwoKeyAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a wsTwoKeyAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// fakeOpenAIResponses serves both Responses surfaces from one base URL: the WS mode socket and
// the HTTP stream the bridge uses. With refuseEncrypted set, either surface refuses a turn that
// replays encrypted_content, the way OpenAI refuses ciphertext another organization minted. A WS
// turn whose input says "fail" ends in a server error, and one that says "hold" first reports on
// held and waits for release. With discard set, WS turns are not recorded; with refuseWS set, the
// WS surface refuses connections, so turns take the bridge.
type fakeOpenAIResponses struct {
	refuseEncrypted bool
	refuseWS        bool
	discard         bool
	held, release   chan struct{}

	mu         sync.Mutex
	wsAuth     []string
	wsEvents   []string
	httpBodies []string
}

const fakeEncryptedRefusal = `{"type":"error","error":{"message":"The encrypted content for item rs_foreign could not be verified. Reason: Encrypted content could not be decrypted or parsed.","type":"invalid_request_error","param":"input","code":"invalid_encrypted_content"},"status":400}`

func (f *fakeOpenAIResponses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		if f.refuseWS {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		auth := r.Header.Get("Authorization")
		for turn := 0; ; turn++ {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if !f.discard {
				f.mu.Lock()
				f.wsAuth = append(f.wsAuth, auth)
				f.wsEvents = append(f.wsEvents, string(data))
				f.mu.Unlock()
			}
			if f.held != nil && strings.Contains(string(data), "hold") {
				f.held <- struct{}{}
				<-f.release
			}
			if strings.Contains(string(data), "fail") {
				_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"message":"The server had an error","type":"server_error","code":"server_error"},"status":500}`))
				continue
			}
			if f.refuseEncrypted && strings.Contains(string(data), "encrypted_content") {
				_ = c.WriteMessage(websocket.TextMessage, []byte(fakeEncryptedRefusal))
				continue
			}
			completed := fmt.Sprintf(`{"type":"response.completed","sequence_number":1,"response":{"id":"resp_ws_%d","object":"response","model":"gpt-5.5","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`, turn)
			_ = c.WriteMessage(websocket.TextMessage, []byte(completed))
		}
	}

	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.httpBodies = append(f.httpBodies, string(body))
	f.mu.Unlock()
	if f.refuseEncrypted && strings.Contains(string(body), "encrypted_content") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"The encrypted content for item rs_foreign could not be verified. Reason: Encrypted content could not be decrypted or parsed.","type":"invalid_request_error","param":"input","code":"invalid_encrypted_content"}}`))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_http\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"gpt-5.5\",\"output\":[]}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_http\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}}\n\n"))
}

// newTwoKeyWSResponsesHarness wires a WSResponsesHandler to fake over a two-key OpenAI account and
// opens a client session whose relayed messages arrive on the returned channel.
func newTwoKeyWSResponsesHarness(t *testing.T, fake *fakeOpenAIResponses) (*WSResponsesHandler, *bfws.Session, <-chan string) {
	t.Helper()
	h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{})
	session, relayed := connect()
	return h, session, relayed
}

// newTwoKeyWSResponsesHandler wires a WSResponsesHandler to fake over a two-key OpenAI account,
// with base supplying the client's other settings, and returns it with a function that opens one
// more client connection, each with its own session and channel of relayed messages.
func newTwoKeyWSResponsesHandler(t testing.TB, fake *fakeOpenAIResponses, base schemas.BifrostConfig) (*WSResponsesHandler, func() (*bfws.Session, <-chan string)) {
	t.Helper()
	upstreamSrv := httptest.NewServer(fake)
	t.Cleanup(upstreamSrv.Close)
	base.Account = wsTwoKeyAccount{baseURL: upstreamSrv.URL}
	return newWSResponsesHandler(t, base,
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}})
}

// newWSResponsesHarness wires a WSResponsesHandler to a client over account and plugins, with
// providers as the handler's provider configs, and opens a client session whose relayed messages
// arrive on the returned channel.
func newWSResponsesHarness(t *testing.T, account schemas.Account, plugins []schemas.LLMPlugin, providers map[schemas.ModelProvider]configstore.ProviderConfig) (*WSResponsesHandler, *bfws.Session, <-chan string) {
	t.Helper()
	h, connect := newWSResponsesHandler(t, schemas.BifrostConfig{Account: account, LLMPlugins: plugins}, providers)
	session, relayed := connect()
	return h, session, relayed
}

func newWSResponsesHandler(t testing.TB, base schemas.BifrostConfig, providers map[schemas.ModelProvider]configstore.ProviderConfig) (*WSResponsesHandler, func() (*bfws.Session, <-chan string)) {
	t.Helper()
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))

	relays := make(chan chan string, 16)
	clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayed := <-relays
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			relayed <- string(data)
		}
	}))
	t.Cleanup(clientSrv.Close)

	base.Logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	client, err := bifrost.Init(context.Background(), base)
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	pool := bfws.NewPool(&schemas.WSPoolConfig{})
	t.Cleanup(pool.Close)

	h := &WSResponsesHandler{
		client:        client,
		config:        libtest.Config(t, providers, nil),
		handlerStore:  testWSHandlerStore{},
		pool:          pool,
		sessions:      bfws.NewSessionManager(10),
		resolveAccess: func(*schemas.BifrostContext) (schemas.Access, error) { return nil, nil },
	}

	connect := func() (*bfws.Session, <-chan string) {
		relayed := make(chan string, 256)
		relays <- relayed
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
		require.NoError(t, err)
		session := bfws.NewSession(clientConn)
		t.Cleanup(session.Close)
		return session, relayed
	}
	return h, connect
}

// alternatingKeySelector picks the pool's keys in turn, so two picks the session does not settle
// land on different keys every time.
func alternatingKeySelector() schemas.KeySelector {
	var next atomic.Uint64
	return func(_ *schemas.BifrostContext, keys []schemas.Key, _ schemas.ModelProvider, _ string) (schemas.Key, error) {
		return keys[int(next.Add(1)-1)%len(keys)], nil
	}
}

// sessionTurnKey sends one turn on session with setupHeaders and returns the Authorization header
// the fake upstream saw for it.
func sessionTurnKey(t testing.TB, h *WSResponsesHandler, fake *fakeOpenAIResponses, session *bfws.Session, relayed <-chan string, setupHeaders *sessionHeaders) string {
	t.Helper()
	fake.mu.Lock()
	before := len(fake.wsAuth)
	fake.mu.Unlock()
	h.handleResponseCreate(session, setupHeaders, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	msg := awaitTerminalWSMessage(t, relayed)
	require.Contains(t, msg, `"response.completed"`, "the turn did not complete: %s", msg)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Len(t, fake.wsAuth, before+1, "the turn should take the native WS path")
	return fake.wsAuth[len(fake.wsAuth)-1]
}

func TestResponsesWSSessionWithGovernance(t *testing.T) {
	virtualKey := func(name string, active bool) configstoreTables.TableVirtualKey {
		return configstoreTables.TableVirtualKey{
			ID: name, Name: name, Value: *schemas.NewSecretVar("sk-bf-" + name), IsActive: &active,
			ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, AllowAllKeys: true}},
		}
	}
	keys, err := (wsTwoKeyAccount{}).GetKeysForProvider(t.Context(), schemas.OpenAI)
	require.NoError(t, err)
	config := libtest.FileOnlyGovernance(t, &lib.Config{}, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {},
	}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: keys}, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{virtualKey("alice", true), virtualKey("bob", true), virtualKey("disabled", false)},
	})
	plugin, err := governance.Init(t.Context(), nil, bifrost.NewNoOpLogger(), nil, config.LiveStore, nil, nil)
	require.NoError(t, err)
	fake := &fakeOpenAIResponses{}
	sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
	h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
		LLMPlugins:      []schemas.LLMPlugin{plugin},
		KeySelector:     alternatingKeySelector(),
		SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewNoOpLogger()),
	})
	headers := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"shared-session"}}, virtualKey: "sk-bf-disabled"}
	denied, messages := connect()
	h.handleResponseCreate(denied, headers, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	require.Contains(t, awaitTerminalWSMessage(t, messages), `"type":"error"`)
	require.Zero(t, sessions.Len(), "a denied turn must not bind a key")

	turn := func(vk string) string {
		t.Helper()
		headers.virtualKey = vk
		session, relayed := connect()
		return sessionTurnKey(t, h, fake, session, relayed, headers)
	}
	alice := turn("sk-bf-alice")
	assert.Equal(t, alice, turn("sk-bf-alice"), "a reconnect must reuse the bound key")
	bob := turn("sk-bf-bob")
	assert.NotEqual(t, alice, bob, "another virtual key must make its own pick")
	assert.Equal(t, bob, turn("sk-bf-bob"))
	assert.Equal(t, 2, sessions.Len())
}

// TestResponsesWSSessionSticksAcrossConnections: Codex opens a new WebSocket for a new process or
// after a reconnect, and its replayed reasoning only decrypts on the key that minted it, so a
// second connection carrying the same x-bf-session-id must land on the key the first one served
// on. The native path records each served turn in the session affinity, as HTTP requests do; with
// x-bf-session-affinity off nothing is recorded and each connection picks a key of its own.
func TestResponsesWSSessionSticksAcrossConnections(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headers  map[string][]string
		wantSame bool
	}{
		{name: "affinity on", headers: map[string][]string{"x-bf-session-id": {"codex-session"}}, wantSame: true},
		{name: "affinity off", headers: map[string][]string{"x-bf-session-id": {"codex-session"}, "x-bf-session-affinity": {"off"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeOpenAIResponses{}
			sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
			h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
				KeySelector:     alternatingKeySelector(),
				SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewDefaultLogger(schemas.LogLevelError)),
			})
			setupHeaders := &sessionHeaders{headers: tc.headers}

			first, firstRelayed := connect()
			firstKey := sessionTurnKey(t, h, fake, first, firstRelayed, setupHeaders)
			second, secondRelayed := connect()
			secondKey := sessionTurnKey(t, h, fake, second, secondRelayed, setupHeaders)

			if tc.wantSame {
				assert.Equal(t, firstKey, secondKey, "the second connection of the session should land on the first one's key")
				assert.Equal(t, 1, sessions.Len(), "the session's key binding should be recorded")
			} else {
				assert.NotEqual(t, firstKey, secondKey, "with affinity off each connection should pick its own key")
				assert.Zero(t, sessions.Len(), "with affinity off nothing should be recorded")
			}
		})
	}
}

// sessionBinding returns the one binding sessions holds, with its store key and expiry.
func sessionBinding(t *testing.T, sessions *livestore.Table[string, string]) (key, value string, expiry time.Time) {
	t.Helper()
	require.Equal(t, 1, sessions.Len(), "the session should hold one key binding")
	sessions.Range(func(k, v string) bool {
		key, value = k, v
		return false
	})
	expiry, _ = sessions.Expiry(key)
	return key, value, expiry
}

// TestResponsesWSLaterTurnsKeepTheBindingCurrent: from its second turn on a connection runs on the
// key that served its last one. Such a turn still follows the session's binding, so serving renews
// it and failing drops it, while a binding that names another key by then is left as it is.
func TestResponsesWSLaterTurnsKeepTheBindingCurrent(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		bound       string // what the binding names before the second turn, "" for what the first turn bound
		wantDropped bool
		wantRenewed bool
	}{
		{name: "served", input: "hello", wantRenewed: true},
		{name: "failed", input: "fail", wantDropped: true},
		{name: "served after the binding moved", input: "hello", bound: "key-b"},
		{name: "failed after the binding moved", input: "fail", bound: "key-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeOpenAIResponses{}
			sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
			h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
				KeySelector:     alternatingKeySelector(),
				SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewNoOpLogger()),
			})
			headers := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"codex-session"}}}
			session, relayed := connect()
			require.Equal(t, "Bearer sk-a", sessionTurnKey(t, h, fake, session, relayed, headers))

			storeKey, bound, _ := sessionBinding(t, sessions)
			require.Equal(t, "key-a", bound)
			if tc.bound != "" {
				bound = tc.bound
			}
			sessions.PutWithTTL(storeKey, bound, time.Minute)
			_, _, before := sessionBinding(t, sessions)

			h.handleResponseCreate(session, headers, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"`+tc.input+`"}`))
			awaitTerminalWSMessage(t, relayed)
			fake.mu.Lock()
			auth := fake.wsAuth
			fake.mu.Unlock()
			require.Equal(t, []string{"Bearer sk-a", "Bearer sk-a"}, auth, "both turns should run on the connection's key")

			if tc.wantDropped {
				assert.Zero(t, sessions.Len(), "a failed turn must drop the binding it followed")
				return
			}
			_, value, after := sessionBinding(t, sessions)
			assert.Equal(t, bound, value)
			if tc.wantRenewed {
				assert.Greater(t, after.Sub(before), 30*time.Minute, "a served turn must renew the binding")
			} else {
				assert.Equal(t, before, after, "a binding to another key must keep its expiry")
			}
		})
	}
}

// TestResponsesWSBridgedLaterTurnRenewsTheBinding: a connection whose turns go over the HTTP bridge
// runs its later turns on its own key too, and they renew the session's binding all the same.
func TestResponsesWSBridgedLaterTurnRenewsTheBinding(t *testing.T) {
	fake := &fakeOpenAIResponses{refuseWS: true}
	sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
	h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
		KeySelector:     alternatingKeySelector(),
		SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewNoOpLogger()),
	})
	headers := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"codex-session"}}}
	message := []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`)
	session, relayed := connect()
	h.handleResponseCreate(session, headers, message)
	require.Contains(t, awaitTerminalWSMessage(t, relayed), `"response.completed"`)
	storeKey, bound, _ := sessionBinding(t, sessions)
	require.NotEmpty(t, session.ResponsesKey(schemas.OpenAI), "the connection should keep the key of its first turn")

	sessions.PutWithTTL(storeKey, bound, time.Minute)
	_, _, before := sessionBinding(t, sessions)
	h.handleResponseCreate(session, headers, message)
	require.Contains(t, awaitTerminalWSMessage(t, relayed), `"response.completed"`)
	_, value, after := sessionBinding(t, sessions)
	assert.Equal(t, bound, value)
	assert.Greater(t, after.Sub(before), 30*time.Minute, "a served turn must renew the binding")
}

// TestResponsesWSStaleTurnLeavesANewerBinding: a turn on one connection is still running on key A
// when another connection loses A and binds the session to B. However the first turn then ends, the
// binding to B stays as it was written.
func TestResponsesWSStaleTurnLeavesANewerBinding(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{name: "failed", input: "hold and fail"},
		{name: "served", input: "hold"},
	} {
		// The held turn is the connection's first, which followed the binding at key selection, or
		// a later one, which ran on the connection's own key.
		for _, laterTurn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/later turn %v", tc.name, laterTurn), func(t *testing.T) {
				fake := &fakeOpenAIResponses{held: make(chan struct{}, 1), release: make(chan struct{})}
				release := sync.OnceFunc(func() { close(fake.release) })
				sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
				h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
					KeySelector:     alternatingKeySelector(),
					SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewNoOpLogger()),
				})
				// Registered last, so it runs before the servers close.
				t.Cleanup(release)
				headers := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"codex-session"}}}
				first, firstRelayed := connect()
				require.Equal(t, "Bearer sk-a", sessionTurnKey(t, h, fake, first, firstRelayed, headers))
				if !laterTurn {
					first, firstRelayed = connect()
				}

				done := make(chan struct{})
				go func() {
					defer close(done)
					h.handleResponseCreate(first, headers, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"`+tc.input+`"}`))
				}()
				select {
				case <-fake.held:
				case <-done:
					t.Fatal("the held turn ended before it reached the upstream WebSocket")
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for the held turn to reach the upstream WebSocket")
				}

				second, secondRelayed := connect()
				h.handleResponseCreate(second, headers, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"fail"}`))
				require.Contains(t, awaitTerminalWSMessage(t, secondRelayed), `"type":"error"`)
				require.Zero(t, sessions.Len(), "the second connection should have dropped the binding to key-a")
				require.Equal(t, "Bearer sk-b", sessionTurnKey(t, h, fake, second, secondRelayed, headers))
				_, bound, before := sessionBinding(t, sessions)
				require.Equal(t, "key-b", bound)

				release()
				awaitTerminalWSMessage(t, firstRelayed)
				<-done

				_, value, after := sessionBinding(t, sessions)
				assert.Equal(t, "key-b", value, "the stale turn must not replace the newer binding")
				assert.Equal(t, before, after, "the stale turn must not renew the newer binding")
			})
		}
	}
}

// TestResponsesWSCallerPinOnlyCreatesABinding: turns on a key the caller pinned bind a session
// that has no binding, as on HTTP, and neither renew, replace nor drop one it has.
func TestResponsesWSCallerPinOnlyCreatesABinding(t *testing.T) {
	for _, pin := range []string{"x-bf-api-key-id", "x-bf-api-key"} {
		t.Run(pin, func(t *testing.T) {
			fake := &fakeOpenAIResponses{}
			sessions := libtest.Config(t, nil, nil).SharedTables.Sessions
			h, connect := newTwoKeyWSResponsesHandler(t, fake, schemas.BifrostConfig{
				KeySelector:     alternatingKeySelector(),
				SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewNoOpLogger()),
			})
			headers := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"codex-session"}, pin: {"key-b"}}}
			session, relayed := connect()
			require.Equal(t, "Bearer sk-b", sessionTurnKey(t, h, fake, session, relayed, headers))
			storeKey, bound, _ := sessionBinding(t, sessions)
			require.Equal(t, "key-b", bound, "a served turn should bind a session that had no binding")

			for _, existing := range []string{"key-a", "key-b"} {
				sessions.PutWithTTL(storeKey, existing, time.Minute)
				_, _, before := sessionBinding(t, sessions)
				for _, input := range []string{"hello", "fail"} {
					if input == "hello" {
						require.Equal(t, "Bearer sk-b", sessionTurnKey(t, h, fake, session, relayed, headers))
					} else {
						fake.mu.Lock()
						seen := len(fake.wsAuth)
						fake.mu.Unlock()
						h.handleResponseCreate(session, headers, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"fail"}`))
						require.Contains(t, awaitTerminalWSMessage(t, relayed), "The server had an error")
						fake.mu.Lock()
						keys := slices.Clone(fake.wsAuth[seen:])
						fake.mu.Unlock()
						require.Equal(t, []string{"Bearer sk-b"}, keys, "the failing turn should take the native WS path on the pinned key")
					}
					_, value, after := sessionBinding(t, sessions)
					assert.Equal(t, existing, value, "input %q", input)
					assert.Equal(t, before, after, "input %q must keep the expiry", input)
				}
			}
		})
	}
}

// awaitTerminalWSMessage returns the first relayed message that ends a turn.
func awaitTerminalWSMessage(t testing.TB, relayed <-chan string) string {
	t.Helper()
	for {
		select {
		case msg := <-relayed:
			if strings.Contains(msg, `"response.completed"`) || strings.Contains(msg, `"type":"error"`) {
				return msg
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the turn's terminal message")
			return ""
		}
	}
}

// BenchmarkResponsesWSNativeSessionTurn measures one native WS turn of a session that carries
// x-bf-session-id, with the session affinity installed, from response.create to the relayed
// response.completed.
func BenchmarkResponsesWSNativeSessionTurn(b *testing.B) {
	fake := &fakeOpenAIResponses{discard: true}
	sessions := libtest.Config(b, nil, nil).SharedTables.Sessions
	h, connect := newTwoKeyWSResponsesHandler(b, fake, schemas.BifrostConfig{
		SessionAffinity: bifrost.NewSessionAffinity(lib.SessionBindings{Table: sessions}, bifrost.NewDefaultLogger(schemas.LogLevelError)),
	})
	session, relayed := connect()
	setupHeaders := &sessionHeaders{headers: map[string][]string{"x-bf-session-id": {"codex-session"}}}
	message := []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`)
	b.ReportAllocs()
	for b.Loop() {
		h.handleResponseCreate(session, setupHeaders, message)
		awaitTerminalWSMessage(b, relayed)
	}
}

// TestResponsesWSKeepsEveryTurnOnTheSessionKey pins the key a WS session's turns go out on.
// OpenAI binds a reasoning item's encrypted_content to the organization of the key that minted
// it, and Codex replays those items on every turn, so a session whose turns rotate across a
// multi-key pool fails with invalid_encrypted_content as soon as a turn lands on another org.
func TestResponsesWSKeepsEveryTurnOnTheSessionKey(t *testing.T) {
	fake := &fakeOpenAIResponses{}
	h, session, relayed := newTwoKeyWSResponsesHarness(t, fake)

	const turns = 20
	for i := 0; i < turns; i++ {
		h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
		msg := awaitTerminalWSMessage(t, relayed)
		require.Contains(t, msg, `"response.completed"`, "turn %d did not complete: %s", i, msg)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Len(t, fake.wsAuth, turns, "every turn should take the native WS path")
	seen := map[string]bool{}
	for _, auth := range fake.wsAuth {
		seen[auth] = true
	}
	assert.Len(t, seen, 1, "a WS session's turns must stay on one key, saw %v", fake.wsAuth)
}

// TestResponsesWSDropsAPinnedConnectionToAnotherEndpoint pins that a session's pinned upstream
// serves a turn only while it still points at the endpoint the provider is configured for. A
// connection dialed before a base URL change keeps the old endpoint, so reusing it would send the
// turn to a host the provider no longer names, and price it for the new host's region.
func TestResponsesWSDropsAPinnedConnectionToAnotherEndpoint(t *testing.T) {
	fake := &fakeOpenAIResponses{}
	h, session, relayed := newTwoKeyWSResponsesHarness(t, fake)

	h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	require.Contains(t, awaitTerminalWSMessage(t, relayed), `"response.completed"`)
	pinned := session.Upstream()
	require.NotNil(t, pinned, "the first turn pins an upstream")

	var staleTurns atomic.Int32
	staleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
			staleTurns.Add(1)
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_stale","object":"response","status":"completed","output":[]}}`))
		}
	}))
	defer staleSrv.Close()
	stale, err := h.pool.Get(bfws.PoolKey{Provider: schemas.OpenAI, KeyID: pinned.KeyID(), Endpoint: "ws" + strings.TrimPrefix(staleSrv.URL, "http")}, nil, nil)
	require.NoError(t, err)
	h.pool.Discard(pinned)
	session.SetUpstream(stale)

	h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello again"}`))
	require.Contains(t, awaitTerminalWSMessage(t, relayed), `"response.completed"`)
	assert.Zero(t, staleTurns.Load(), "the turn went to the connection dialed for another endpoint")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	assert.Len(t, fake.wsAuth, 2, "both turns should reach the configured endpoint")
}

// TestResponsesWSHealsUnverifiableEncryptedReasoning covers a turn that replays reasoning another
// organization minted, e.g. the first turn of a reconnected Codex session landing on a different
// key. The HTTP path strips encrypted_content and retries once; the native WS path must reach the
// same heal instead of relaying OpenAI's refusal to the client.
func TestResponsesWSHealsUnverifiableEncryptedReasoning(t *testing.T) {
	fake := &fakeOpenAIResponses{refuseEncrypted: true}
	h, session, relayed := newTwoKeyWSResponsesHarness(t, fake)

	event := `{"type":"response.create","model":"openai/gpt-5.5","input":[` +
		`{"type":"message","role":"user","content":"first question"},` +
		`{"type":"reasoning","id":"rs_foreign","summary":[{"type":"summary_text","text":"earlier thought"}],"encrypted_content":"gAAAAforeignciphertext"},` +
		`{"type":"message","role":"assistant","content":"first answer"},` +
		`{"type":"message","role":"user","content":"follow up"}]}`
	h.handleResponseCreate(session, nil, []byte(event))

	msg := awaitTerminalWSMessage(t, relayed)
	require.NotContains(t, msg, "invalid_encrypted_content", "the refusal reached the client instead of being healed: %s", msg)
	require.Contains(t, msg, `"response.completed"`, "the healed turn should complete: %s", msg)

	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.NotEmpty(t, fake.httpBodies, "the refused turn should be retried through the HTTP bridge")
	last := fake.httpBodies[len(fake.httpBodies)-1]
	assert.NotContains(t, last, "encrypted_content", "the retry must not replay the unverifiable ciphertext")
	assert.Contains(t, last, "earlier thought", "the retry keeps the reasoning summary")
}

// wsRoutingAccount serves each provider in baseURLs from its own base URL with one key, so the
// provider a turn reaches is visible to the fake behind it. A provider listed in custom is a
// custom provider on that base provider type.
type wsRoutingAccount struct {
	baseURLs map[schemas.ModelProvider]string
	custom   map[schemas.ModelProvider]schemas.ModelProvider
}

func (a wsRoutingAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	providers := make([]schemas.ModelProvider, 0, len(a.baseURLs))
	for p := range a.baseURLs {
		providers = append(providers, p)
	}
	return providers, nil
}

func (a wsRoutingAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	if _, ok := a.baseURLs[p]; !ok {
		return nil, nil
	}
	id := string(p) + "-key"
	return []schemas.Key{{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}, Weight: 1.0}}, nil
}

func (a wsRoutingAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	baseURL, ok := a.baseURLs[p]
	if !ok {
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.BaseURL = baseURL
	config := &schemas.ProviderConfig{
		NetworkConfig:            networkConfig,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
	}
	if base, ok := a.custom[p]; ok {
		config.CustomProviderConfig = &schemas.CustomProviderConfig{BaseProviderType: base}
	}
	return config, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a wsRoutingAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a wsRoutingAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a wsRoutingAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a wsRoutingAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a wsRoutingAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a wsRoutingAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a wsRoutingAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// routingChainPlugin rewrites the provider like two routing rules, A -> B and B -> C, with
// A = OpenAI, B = OpenRouter and C = xAI, and counts how often its PreRequestHook runs.
type routingChainPlugin struct{ preRequestCalls atomic.Int32 }

func (p *routingChainPlugin) GetName() string { return "routing-chain" }
func (p *routingChainPlugin) Cleanup() error  { return nil }

func (p *routingChainPlugin) PreRequestHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	p.preRequestCalls.Add(1)
	provider, _, _ := req.GetRequestFields()
	switch provider {
	case schemas.OpenAI:
		req.SetProvider(schemas.OpenRouter)
	case schemas.OpenRouter:
		req.SetProvider(schemas.XAI)
	}
	return nil
}

func (p *routingChainPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

func (p *routingChainPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// countingServer counts every request it receives and answers each one with 500.
func countingServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestResponsesWSRoutesOnceThroughTheHTTPBridge covers a response.create whose routing rules send
// it from a native WebSocket provider (A) to one without native WebSocket (B), with a further rule
// B -> C. The handler runs the pre-request hooks to pick the upstream, then hands the turn to the
// HTTP bridge, whose inference path must not run them again: the turn reaches B, not C, and the
// hooks run once.
func TestResponsesWSRoutesOnceThroughTheHTTPBridge(t *testing.T) {
	var openAIHits, xAIHits atomic.Int32
	openAISrv := countingServer(t, &openAIHits)
	xAISrv := countingServer(t, &xAIHits)
	openRouter := &fakeOpenAIResponses{}
	openRouterSrv := httptest.NewServer(openRouter)
	t.Cleanup(openRouterSrv.Close)

	plugin := &routingChainPlugin{}
	h, session, relayed := newWSResponsesHarness(t,
		wsRoutingAccount{baseURLs: map[schemas.ModelProvider]string{
			schemas.OpenAI:     openAISrv.URL,
			schemas.OpenRouter: openRouterSrv.URL,
			schemas.XAI:        xAISrv.URL,
		}},
		[]schemas.LLMPlugin{plugin},
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}, schemas.OpenRouter: {}, schemas.XAI: {}},
	)

	h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	msg := awaitTerminalWSMessage(t, relayed)
	require.Contains(t, msg, `"response.completed"`, "the turn should complete on B: %s", msg)

	assert.Equal(t, int32(1), plugin.preRequestCalls.Load(), "the pre-request hooks must run once per response.create")
	openRouter.mu.Lock()
	assert.Len(t, openRouter.httpBodies, 1, "the turn should reach B through the HTTP bridge")
	assert.Empty(t, openRouter.wsAuth, "B has no native WebSocket")
	openRouter.mu.Unlock()
	assert.Zero(t, openAIHits.Load(), "A was routed away and must not be called")
	assert.Zero(t, xAIHits.Load(), "a second pass of the rules would have moved the turn on to C")
}

// requestReplacingPlugin routes the way a hook may: it replaces the Responses request with an
// edited copy instead of editing it in place.
type requestReplacingPlugin struct{}

func (requestReplacingPlugin) GetName() string { return "request-replacing" }
func (requestReplacingPlugin) Cleanup() error  { return nil }

func (requestReplacingPlugin) PreRequestHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	replacement := *req.ResponsesRequest
	replacement.Provider = schemas.OpenRouter
	replacement.Params = &schemas.ResponsesParameters{Instructions: schemas.Ptr("instructions set by the hook")}
	req.ResponsesRequest = &replacement
	return nil
}

func (requestReplacingPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

func (requestReplacingPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestResponsesWSBridgeDispatchesARequestAHookReplaced covers a pre-request hook that replaces the
// Responses request rather than editing it. The HTTP bridge skips the hooks, so it must dispatch
// the replacement: the turn reaches the replacement's provider with the replacement's params.
func TestResponsesWSBridgeDispatchesARequestAHookReplaced(t *testing.T) {
	var openAIHits atomic.Int32
	openAISrv := countingServer(t, &openAIHits)
	openRouter := &fakeOpenAIResponses{}
	openRouterSrv := httptest.NewServer(openRouter)
	t.Cleanup(openRouterSrv.Close)

	h, session, relayed := newWSResponsesHarness(t,
		wsRoutingAccount{baseURLs: map[schemas.ModelProvider]string{
			schemas.OpenAI:     openAISrv.URL,
			schemas.OpenRouter: openRouterSrv.URL,
		}},
		[]schemas.LLMPlugin{requestReplacingPlugin{}},
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}, schemas.OpenRouter: {}},
	)

	h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	msg := awaitTerminalWSMessage(t, relayed)
	require.Contains(t, msg, `"response.completed"`, "the turn should complete on the replacement's provider: %s", msg)

	openRouter.mu.Lock()
	defer openRouter.mu.Unlock()
	require.Len(t, openRouter.httpBodies, 1, "the turn should reach the replacement's provider through the HTTP bridge")
	assert.Contains(t, openRouter.httpBodies[0], "instructions set by the hook", "the bridge must send the replacement's params")
	assert.Zero(t, openAIHits.Load(), "the original provider must not be called")
}

// TestResponsesWSRoutesTheNativePath checks that a conditional router applies to a bare model name
// on the native WebSocket path: the name parses to OpenAI, and the router moves the turn to a
// custom provider on the OpenAI base type, which also speaks native WebSocket. Its condition
// matches on a query parameter of the upgrade request and on the websocket_responses request type,
// and the target provider disables store. The upstream response.create must reach the target over its native socket with
// the routed model and store=false. Without the query parameter the turn stays on OpenAI.
func TestResponsesWSRoutesTheNativePath(t *testing.T) {
	const gateway = schemas.ModelProvider("ws-team-gateway")
	t.Cleanup(func() { schemas.UnregisterKnownProvider(gateway) })

	newRoutedHarness := func(t *testing.T, upgradeURI string) (*WSResponsesHandler, *bfws.Session, <-chan string, *sessionHeaders, *fakeOpenAIResponses, *fakeOpenAIResponses) {
		t.Helper()
		openAI, team := &fakeOpenAIResponses{}, &fakeOpenAIResponses{}
		openAISrv, teamSrv := httptest.NewServer(openAI), httptest.NewServer(team)
		t.Cleanup(openAISrv.Close)
		t.Cleanup(teamSrv.Close)

		ctx := context.Background()
		stores, err := rules.NewTestStores(ctx, t.TempDir(), rules.NewMockLogger())
		require.NoError(t, err)
		t.Cleanup(stores.Close)
		router, err := routing.Init(ctx, nil, rules.NewMockLogger(), nil, stores.Live(), routing.NewMockGovernance())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, router.Cleanup()) })
		require.NoError(t, stores.SaveModelRouter(ctx, &configstore.ModelRouter{
			ID:   "ws-team",
			Name: "Team gateway",
			Mode: configstoreTables.ModelRouterModeConditional,
			Targets: []configstoreTables.TableModelRouterTarget{
				{Provider: schemas.Ptr(string(gateway)), Model: schemas.Ptr("gpt-5.5-team"), Weight: 1.0},
			},
			Routing: &configstore.ModelRouterRouting{
				Enabled:       true,
				Scope:         "global",
				CelExpression: `params["team"] == "gateway" && request_type == "websocket_responses"`,
			},
		}))
		record, ok := stores.Live().Collections.ModelRouters.Get("ws-team")
		require.True(t, ok)
		require.NoError(t, router.ReloadModelRouter(&record.Router))

		h, session, relayed := newWSResponsesHarness(t,
			wsRoutingAccount{
				baseURLs: map[schemas.ModelProvider]string{schemas.OpenAI: openAISrv.URL, gateway: teamSrv.URL},
				custom:   map[schemas.ModelProvider]schemas.ModelProvider{gateway: schemas.OpenAI},
			},
			[]schemas.LLMPlugin{router},
			map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {},
				gateway:        {OpenAIConfig: &schemas.OpenAIConfig{DisableStore: true}},
			},
		)

		var upgrade fasthttp.Request
		upgrade.SetRequestURI(upgradeURI)
		upgradeCtx := &fasthttp.RequestCtx{}
		upgradeCtx.Init(&upgrade, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
		return h, session, relayed, captureSessionHeaders(upgradeCtx), openAI, team
	}

	const event = `{"type":"response.create","model":"gpt-5.5","input":"hello"}`

	t.Run("condition matches the upgrade query", func(t *testing.T) {
		h, session, relayed, setup, openAI, team := newRoutedHarness(t, "http://bifrost.test/v1/responses?Team=gateway")
		h.handleResponseCreate(session, setup, []byte(event))
		msg := awaitTerminalWSMessage(t, relayed)
		require.Contains(t, msg, `"response.completed"`, "the routed turn should complete: %s", msg)

		team.mu.Lock()
		defer team.mu.Unlock()
		require.Len(t, team.wsEvents, 1, "the turn should reach the routed provider over its native socket")
		assert.Empty(t, team.httpBodies, "the routed provider speaks native WebSocket, the bridge must not run")
		assert.Equal(t, "Bearer sk-"+string(gateway)+"-key", team.wsAuth[0])
		var upstream struct {
			Type  string `json:"type"`
			Model string `json:"model"`
			Store *bool  `json:"store"`
		}
		require.NoError(t, sonic.UnmarshalString(team.wsEvents[0], &upstream))
		assert.Equal(t, "response.create", upstream.Type)
		assert.Equal(t, "gpt-5.5-team", upstream.Model, "the upstream event must carry the routed model")
		require.NotNil(t, upstream.Store)
		assert.False(t, *upstream.Store, "the routed provider disables store")

		openAI.mu.Lock()
		defer openAI.mu.Unlock()
		assert.Empty(t, openAI.wsEvents, "OpenAI was routed away")
		assert.Empty(t, openAI.httpBodies, "OpenAI was routed away")
	})

	t.Run("condition does not match without the query", func(t *testing.T) {
		h, session, relayed, setup, openAI, team := newRoutedHarness(t, "http://bifrost.test/v1/responses")
		h.handleResponseCreate(session, setup, []byte(event))
		msg := awaitTerminalWSMessage(t, relayed)
		require.Contains(t, msg, `"response.completed"`, "the turn should complete on OpenAI: %s", msg)

		openAI.mu.Lock()
		defer openAI.mu.Unlock()
		require.Len(t, openAI.wsEvents, 1, "the turn should stay on OpenAI's native socket")
		var upstream struct {
			Model string `json:"model"`
			Store *bool  `json:"store"`
		}
		require.NoError(t, sonic.UnmarshalString(openAI.wsEvents[0], &upstream))
		assert.Equal(t, "gpt-5.5", upstream.Model)
		require.NotNil(t, upstream.Store)
		assert.True(t, *upstream.Store, "OpenAI keeps the store default")

		team.mu.Lock()
		defer team.mu.Unlock()
		assert.Empty(t, team.wsEvents)
		assert.Empty(t, team.httpBodies)
	})
}

func TestEventLoopIgnoresResponseInterrupt(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	h := &WSResponsesHandler{sessions: bfws.NewSessionManager(10)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		session, err := h.sessions.Create(c)
		if err != nil {
			return
		}
		defer h.sessions.Remove(c)
		h.eventLoop(c, session, &sessionHeaders{})
	}))
	defer srv.Close()

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	defer clientConn.Close()

	// Codex sends response.interrupt when the user types mid-stream; it is dropped without a reply.
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.interrupt","response_id":"resp_1","mode":"discard_partial_items"}`)))
	require.NoError(t, clientConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.unknown"}`)))

	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, data, err := clientConn.ReadMessage()
	require.NoError(t, err)
	assert.Contains(t, string(data), "unsupported event type: response.unknown", "the interrupt must not produce an error frame ahead of the next event's reply")
}

// TestConvertEventToRequestKeepsAccessPrograms pins OpenAI's Daybreak selector on
// the Responses WebSocket HTTP bridge. The native upstream relays the raw event,
// but the bridge rebuilds typed params from the event, so a field the event does
// not model only survives as an extra param, which is not sent without the
// passthrough flag.
func TestConvertEventToRequestKeepsAccessPrograms(t *testing.T) {
	message := []byte(`{"type":"response.create","model":"openai/gpt-6-sol","input":"hi","access_programs":{"cyber":"daybreak_blue"}}`)
	var event schemas.WebSocketResponsesEvent
	if err := sonic.Unmarshal(message, &event); err != nil {
		t.Fatal(err)
	}
	req, err := (&WSResponsesHandler{}).convertEventToRequest(&event)
	if err != nil {
		t.Fatal(err)
	}
	params, err := sonic.Marshal(req.Params)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(params), `"access_programs":{"cyber":"daybreak_blue"}`) {
		t.Errorf("access_programs lost on the HTTP bridge: %s", params)
	}
	extras, err := extractExtraParams(message, wsResponsesKnownFields)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := extras["access_programs"]; ok {
		t.Errorf("access_programs must be typed, not an extra param")
	}
}
