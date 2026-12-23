package handlers

import (
	"context"
	"errors"
	"fmt"
	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/kvstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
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

// GetProviderForwardMatcher returns nil: no provider has a forward_headers list.
func (s testWSHandlerStore) GetProviderForwardMatcher() *lib.ProviderForwardMatcher { return nil }

func (s testWSHandlerStore) GetStreamChunkInterceptor() lib.StreamChunkInterceptor {
	return nil
}

func (s testWSHandlerStore) GetAsyncJobExecutor() *logstore.AsyncJobExecutor {
	return nil
}

func (s testWSHandlerStore) GetAsyncJobResultTTL() int {
	return 0
}

func (s testWSHandlerStore) GetKVStore() *kvstore.Store {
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
	cfg := &lib.Config{
		Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.OpenAI: {
				NetworkConfig: &schemas.NetworkConfig{StreamIdleTimeoutInSeconds: 7},
			},
		},
	}

	timeout := resolveWSStreamIdleTimeout(cfg, schemas.OpenAI)
	assert.Equal(t, 7*time.Second, timeout)
}

func TestResolveWSStreamIdleTimeoutFallsBackToDefault(t *testing.T) {
	timeout := resolveWSStreamIdleTimeout(&lib.Config{}, schemas.OpenAI)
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
// forwardWSHandlerStore is a testWSHandlerStore that keeps a provider forward capture matcher.
type forwardWSHandlerStore struct {
	testWSHandlerStore
	forward *lib.ProviderForwardMatcher
}

// GetProviderForwardMatcher returns the store's capture matcher.
func (s forwardWSHandlerStore) GetProviderForwardMatcher() *lib.ProviderForwardMatcher {
	return s.forward
}

// TestSessionForwardHeadersReachTheHandshakeOnce pins that a session captures listed setup headers,
// that the selection is added to the upstream handshake once with its values in order, that it
// replaces an ordinary header the provider sets, and that it never sets auth, a WebSocket
// protocol header or Origin, which a broad prefix list covers but forwarding refuses.
func TestSessionForwardHeadersReachTheHandshakeOnce(t *testing.T) {
	store := forwardWSHandlerStore{forward: lib.NewProviderForwardMatcher([]string{"x-team-*", "authorization", "sec-websocket-protocol", "origin", "openai-beta"})}
	ctx, cancel := createBifrostContextFromHeaders(store, &sessionHeaders{headers: map[string][]string{
		"x-team-id":              {"t1", "t2"},
		"authorization":          {"Bearer client"},
		"sec-websocket-protocol": {"client"},
		"origin":                 {"https://client.example"},
		"openai-beta":            {"client"},
		"x-unlisted":             {"u"},
	}})
	defer cancel()
	matcher, err := schemas.NewForwardHeaderMatcher([]string{"x-team-id", "sec-*", "orig*", "openai-beta"}, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	ctx = ctx.ForDelivery()
	ctx.SelectForwardedHeaders(matcher)
	headers := mergeWebSocketHeaders(ctx, map[string]string{"Authorization": "Bearer provider", "OpenAI-Beta": "realtime=v1"})
	if got := headers.Values("X-Team-Id"); strings.Join(got, ",") != "t1,t2" {
		t.Fatalf("x-team-id = %v", got)
	}
	if headers.Get("Authorization") != "Bearer provider" || headers.Get("Sec-Websocket-Protocol") != "" || headers.Get("Origin") != "" {
		t.Fatal("auth, WebSocket protocol and Origin headers stay under provider control")
	}
	if got := headers.Values("Openai-Beta"); strings.Join(got, ",") != "client" {
		t.Fatalf("a listed header replaces the provider's static value, got %v", got)
	}
	if headers.Get("X-Unlisted") != "" {
		t.Fatal("an unlisted header is never forwarded")
	}

	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"X-Team-Id": {"from-eh"}})
	headers = http.Header{}
	addForwardedSessionHeaders(ctx, headers)
	if got := headers.Values("X-Team-Id"); strings.Join(got, ",") != "from-eh" {
		t.Fatalf("a caller's x-bf-eh value wins over the forwarded one and is written once, got %v", got)
	}

	plain, cancelPlain := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{headers: map[string][]string{"x-team-id": {"t1"}}})
	defer cancelPlain()
	if plain.ForwardCandidates() != nil {
		t.Fatal("no provider list: nothing captured")
	}
}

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
		schemas.BifrostContextKeyRequestQuery,
	} {
		want := httpCtx.Value(key)
		require.NotNil(t, want, "HTTP context should set %v for this request", key)
		assert.Equal(t, want, wsCtx.Value(key), "session context differs from HTTP for %v", key)
		assert.Equal(t, want, turnCtx.Value(key), "turn context differs from HTTP for %v", key)
	}
	assert.Equal(t, "realtime-client/1.0", turnCtx.Value(schemas.BifrostContextKeyUserAgent))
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

func TestCreateBifrostContextFromHeaders_EmptyBaggageSessionIDIgnored(t *testing.T) {
	ctx, cancel := createBifrostContextFromHeaders(testWSHandlerStore{}, &sessionHeaders{
		baggage: "session-id=   ",
	})
	defer cancel()

	if got := ctx.Value(schemas.BifrostContextKeyParentRequestID); got != nil {
		t.Fatalf("parent request id should be unset, got %#v", got)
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
		session.SetUpstreamReleaser(pool.Discard)
		upstream, err := pool.Get(key, nil, nil)
		require.NoError(t, err, "session %d could not borrow: the previous session's connection was never released", i)
		session.SetUpstream(upstream)
		h.endSession(clientConn, session)
		assert.True(t, upstream.IsClosed(), "the pinned connection is closed with its session")
	}

	// A handler shutdown closes every session through SessionManager.CloseAll, which empties the
	// manager before the connection's own teardown runs. The pinned connection's slot is freed
	// exactly once on that path too.
	shut := &WSResponsesHandler{pool: pool, sessions: bfws.NewSessionManager(10)}
	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
	require.NoError(t, err)
	session, err := shut.sessions.Create(clientConn)
	require.NoError(t, err)
	session.SetUpstreamReleaser(pool.Discard) // as handleUpgrade does
	upstream, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	session.SetUpstream(upstream)
	shut.Close()
	shut.endSession(clientConn, session)
	assert.True(t, upstream.IsClosed(), "the pinned connection is closed by the shutdown")
	again, err := pool.GetFresh(key, nil, nil)
	require.NoError(t, err, "a handler shutdown left the pinned connection's slot counted")
	pool.Discard(again)
}

// wsTwoKeyAccount exposes OpenAI with two equally weighted keys, both served from baseURL, so a
// turn that rotates keys is visible to the fake upstream by its Authorization header alone.
type wsTwoKeyAccount struct{ baseURL string }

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
	}, nil
}

// fakeOpenAIResponses serves both Responses surfaces from one base URL: the WS mode socket and
// the HTTP stream the bridge uses. With refuseEncrypted set, either surface refuses a turn that
// replays encrypted_content, the way OpenAI refuses ciphertext another organization minted.
type fakeOpenAIResponses struct {
	refuseEncrypted bool

	mu         sync.Mutex
	wsAuth     []string
	httpBodies []string
}

const fakeEncryptedRefusal = `{"type":"error","error":{"message":"The encrypted content for item rs_foreign could not be verified. Reason: Encrypted content could not be decrypted or parsed.","type":"invalid_request_error","param":"input","code":"invalid_encrypted_content"},"status":400}`

func (f *fakeOpenAIResponses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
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
			f.mu.Lock()
			f.wsAuth = append(f.wsAuth, auth)
			f.mu.Unlock()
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
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))

	upstreamSrv := httptest.NewServer(fake)
	t.Cleanup(upstreamSrv.Close)

	relayed := make(chan string, 256)
	clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsTwoKeyAccount{baseURL: upstreamSrv.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	pool := bfws.NewPool(&schemas.WSPoolConfig{})
	t.Cleanup(pool.Close)

	h := &WSResponsesHandler{
		client:       client,
		config:       &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}},
		handlerStore: testWSHandlerStore{},
		pool:         pool,
		sessions:     bfws.NewSessionManager(10),
	}

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
	require.NoError(t, err)
	session := bfws.NewSession(clientConn)
	t.Cleanup(session.Close)
	return h, session, relayed
}

// awaitTerminalWSMessage returns the first relayed message that ends a turn.
func awaitTerminalWSMessage(t *testing.T, relayed <-chan string) string {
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

// wsForwardTestAccount is wsSpanTestAccount with a forward_headers list and a static header on
// the OpenAI provider.
type wsForwardTestAccount struct {
	wsSpanTestAccount
	forward []string
}

// GetConfigForProvider returns the OpenAI config with the account's forward_headers list and a
// static x-team-id extra header the forwarded value must replace.
func (a wsForwardTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	config, err := a.wsSpanTestAccount.GetConfigForProvider(p)
	if err != nil {
		return nil, err
	}
	config.NetworkConfig.ForwardHeaders = a.forward
	config.NetworkConfig.ExtraHeaders = schemas.NewSecretVarMap(map[string]string{"x-team-id": "static", "x-static-only": "s"})
	return config, nil
}

// wsAdmissionPlugin refuses or answers a turn in PreLLMHook, the way governance or a cache does.
type wsAdmissionPlugin struct {
	refuse, answer bool
	reselect       *schemas.ForwardHeaderMatcher // a pre-hook that tries to rewrite the forward selection on the context
	extra          map[string][]string           // context extra headers the pre-hook sets
}

func (wsAdmissionPlugin) GetName() string { return "ws-admission" }
func (wsAdmissionPlugin) Cleanup() error  { return nil }
func (wsAdmissionPlugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (p wsAdmissionPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if p.reselect != nil {
		ctx.SelectForwardedHeaders(p.reselect)
	}
	if p.extra != nil {
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, p.extra)
	}
	switch {
	case p.refuse:
		return req, &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{StatusCode: schemas.Ptr(429), Error: &schemas.ErrorField{Message: "budget exceeded"}}}, nil
	case p.answer:
		return req, &schemas.LLMPluginShortCircuit{Response: &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_cached")}}}, nil
	}
	return req, nil, nil
}
func (wsAdmissionPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestSessionClientHeadersAreOneDeterministicSnapshot pins the rule for context extra headers whose
// names differ only in letter case: the spelling that sorts first in byte order wins, for the
// headers written and for the override of a forwarded value. The handshake a private upstream is
// dialed with and the pin it is remembered by come from that one snapshot, so 200 turns of one
// session dial once and every handshake carries the winning values.
func TestSessionClientHeadersAreOneDeterministicSnapshot(t *testing.T) {
	matcher, err := schemas.NewForwardHeaderMatcher([]string{"x-team-id"}, schemas.OpenAI)
	require.NoError(t, err)
	newCtx := func() (*schemas.BifrostContext, context.CancelFunc) {
		ctx, cancel := createBifrostContextFromHeaders(forwardWSHandlerStore{}, &sessionHeaders{headers: map[string][]string{"x-team-id": {"client"}}})
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{
			"x-team-id": {"lower"}, "X-Team-Id": {"upper"}, "x-trace": {"t"}, "X-Trace": {"T"}, "X-TRACE": {"TT"},
		})
		delivery := ctx.ForDelivery()
		delivery.SelectForwardedHeaders(matcher)
		return delivery, cancel
	}
	for range 200 {
		ctx, cancel := newCtx()
		merged := mergeWebSocketHeaders(ctx, nil)
		cancel()
		require.Equal(t, []string{"upper"}, merged.Values("X-Team-Id"), "the spelling that sorts first overrides the forwarded value")
		require.Equal(t, []string{"TT"}, merged.Values("X-Trace"), "the spelling that sorts first is written")
	}

	var mu sync.Mutex
	var handshakes []http.Header
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, r.Header.Clone())
		mu.Unlock()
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

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: upstreamSrv.URL}, forward: []string{"x-team-id"}},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 2})
	defer pool.Close()
	h := &WSResponsesHandler{client: client, pool: pool, sessions: bfws.NewSessionManager(10)}
	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
	require.NoError(t, err)
	session, err := h.sessions.Create(clientConn)
	require.NoError(t, err)
	defer h.endSession(clientConn, session)
	provider, _ := client.GetProviderForSession(schemas.OpenAI)
	wsProvider := provider.(schemas.WebSocketCapableProvider)
	key := schemas.Key{ID: "test-key-1", Value: *schemas.NewSecretVar("sk-test")}
	poolKey := bfws.PoolKey{Provider: schemas.OpenAI, KeyID: key.ID, Endpoint: wsProvider.WebSocketResponsesURL(key)}
	var first *bfws.UpstreamConn
	for turn := range 200 {
		ctx, cancel := newCtx()
		conn, err := h.privateSessionUpstream(session, ctx, wsProvider, provider, key, poolKey, nil)
		cancel()
		require.NoError(t, err)
		if turn == 0 {
			first = conn
		}
		require.Same(t, first, conn, "turn %d redialed although its client headers did not change", turn)
	}
	mu.Lock()
	got := slices.Clone(handshakes)
	mu.Unlock()
	require.Len(t, got, 1)
	require.Equal(t, []string{"upper"}, got[0].Values("X-Team-Id"))
	require.Equal(t, []string{"TT"}, got[0].Values("X-Trace"))
}

// TestNativeWSForwardingProviderAdmitsBeforeDialing drives the native Responses WebSocket turn of a
// provider with a forward_headers list through the real handler. A refused and a short-circuited
// turn reach no upstream handshake; an admitted turn dials once through the pool's fresh-only
// checkout with the listed client header replacing the static one, the unlisted header absent and
// auth intact; and pool capacity is held while the session holds the pin and restored when it ends.
func TestNativeWSForwardingProviderAdmitsBeforeDialing(t *testing.T) {
	var mu sync.Mutex
	var handshakes []http.Header
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, r.Header.Clone())
		mu.Unlock()
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","sequence_number":1,"response":{"id":"resp_1","model":"gpt-realtime","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
		time.Sleep(200 * time.Millisecond)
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

	config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}},
	}}
	config.RebuildProviderForwardMatcher()
	store := forwardWSHandlerStore{forward: config.GetProviderForwardMatcher()}

	runTurn := func(t *testing.T, plugin wsAdmissionPlugin, pool *bfws.Pool) {
		t.Helper()
		client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
			Account:    wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: upstreamSrv.URL}, forward: []string{"x-team-id"}},
			Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
			LLMPlugins: []schemas.LLMPlugin{plugin},
		})
		require.NoError(t, err)
		defer client.Shutdown()
		h := &WSResponsesHandler{client: client, config: config, handlerStore: store, pool: pool, sessions: bfws.NewSessionManager(10)}
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
		require.NoError(t, err)
		session, err := h.sessions.Create(clientConn)
		require.NoError(t, err)
		// The session's private upstream stays pinned after the turn; ending the session releases it.
		defer h.endSession(clientConn, session)
		ctx, cancel := createBifrostContextFromHeaders(store, &sessionHeaders{headers: map[string][]string{
			"x-team-id": {"client"}, "x-unlisted": {"u"},
		}})
		defer cancel()
		req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-realtime", Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}}}
		require.True(t, h.tryNativeWSUpstream(session, ctx, req, []byte(`{"type":"response.create","model":"gpt-realtime","input":"hi"}`)))
	}

	for _, tc := range []struct {
		name   string
		plugin wsAdmissionPlugin
	}{{"refused", wsAdmissionPlugin{refuse: true}}, {"short_circuited", wsAdmissionPlugin{answer: true}}} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			handshakes = nil
			mu.Unlock()
			pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 1})
			defer pool.Close()
			runTurn(t, tc.plugin, pool)
			mu.Lock()
			defer mu.Unlock()
			require.Empty(t, handshakes, "a turn the pre-hooks did not admit must not reach the provider")
		})
	}

	t.Run("admitted", func(t *testing.T) {
		mu.Lock()
		handshakes = nil
		mu.Unlock()
		pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 1})
		defer pool.Close()
		runTurn(t, wsAdmissionPlugin{}, pool)
		mu.Lock()
		seen := slices.Clone(handshakes)
		mu.Unlock() // released before any assertion, so a failure cannot leave the next subtest blocked
		require.Len(t, seen, 1)
		got := seen[0]
		require.Equal(t, []string{"client"}, got.Values("X-Team-Id"), "the forwarded value replaces the static header, once")
		require.Equal(t, "s", got.Get("X-Static-Only"))
		require.Empty(t, got.Get("X-Unlisted"))
		require.Equal(t, "Bearer sk-test", got.Get("Authorization"))
		// The ended session released its fresh-only slot: the single-slot pool can dial again.
		conn, err := pool.Get(bfws.PoolKey{Provider: schemas.OpenAI, KeyID: "test-key-1", Endpoint: "ws" + strings.TrimPrefix(upstreamSrv.URL, "http") + "/v1/responses"}, nil, nil)
		require.NoError(t, err, "capacity must be restored after teardown")
		pool.Discard(conn)
	})

	t.Run("an empty context extra header suppresses the forwarded value", func(t *testing.T) {
		mu.Lock()
		handshakes = nil
		mu.Unlock()
		pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 1})
		defer pool.Close()
		runTurn(t, wsAdmissionPlugin{extra: map[string][]string{"X-Team-Id": {}}}, pool)
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, handshakes, 1)
		require.Equal(t, []string{"static"}, handshakes[0].Values("X-Team-Id"), "membership in the context extra headers wins over the forwarded value, as on HTTP")
	})

	t.Run("a pre-hook that rewrites the selection does not change the pinned handshake", func(t *testing.T) {
		mu.Lock()
		handshakes = nil
		mu.Unlock()
		rewrite, err := schemas.NewForwardHeaderMatcher([]string{"x-unlisted"}, schemas.OpenAI)
		require.NoError(t, err)
		pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 1})
		defer pool.Close()
		runTurn(t, wsAdmissionPlugin{reselect: rewrite}, pool)
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, handshakes, 1)
		require.Equal(t, []string{"client"}, handshakes[0].Values("X-Team-Id"), "the pinned provider's list decides the handshake")
		require.Empty(t, handshakes[0].Get("X-Unlisted"), "a header the pinned list does not name never reaches the handshake")
	})
}

// wsAttemptCountPlugin counts the turns its pre-hook admitted and the attempts its post-hook
// closed: a post-hook with an error, or the final chunk of a stream. Every attempt the pre-hook saw
// must be closed exactly once.
type wsAttemptCountPlugin struct {
	pre, closed, errPost atomic.Int32
	mu                   sync.Mutex
	ids                  []string // per pre-hook, the id the attempt's log row is keyed by
}

func (*wsAttemptCountPlugin) GetName() string { return "ws-attempt-count" }
func (*wsAttemptCountPlugin) Cleanup() error  { return nil }
func (*wsAttemptCountPlugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (p *wsAttemptCountPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	p.pre.Add(1)
	id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if fallbackID, ok := ctx.Value(schemas.BifrostContextKeyFallbackRequestID).(string); ok && fallbackID != "" {
		id = fallbackID
	}
	p.mu.Lock()
	p.ids = append(p.ids, id)
	p.mu.Unlock()
	return req, nil, nil
}
func (p *wsAttemptCountPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if bifrostErr != nil {
		p.errPost.Add(1)
	}
	if bifrostErr != nil || bifrost.IsFinalChunk(ctx) {
		p.closed.Add(1)
	}
	return resp, bifrostErr, nil
}

// TestResponsesWSPublicRouteForwardsOnNativeAndBridge drives a Responses WebSocket turn through
// the public /v1/responses route (upgrade, session, event loop) for a provider whose
// forward_headers list names x-team-id. On the native path the listed client header reaches the
// upstream handshake; when the native attempt fails before anything reached the client (refused
// dial, upstream closing before a reply, an encrypted-reasoning refusal) the turn completes through
// the HTTP bridge with the header on the upstream HTTP request. Only the refused dial, the exit the
// fresh-only dial adds, closes the native attempt with an error post-hook and gives the bridge its
// own request id. The two older exits keep their existing behavior: two pre-hooks, one closing
// post-hook (the bridge's), no error post-hook, and one request id for both attempts.
func TestResponsesWSPublicRouteForwardsOnNativeAndBridge(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string // how the upstream WebSocket behaves
		wantNative  bool
		wantPre     int32 // pre-hooks run
		wantClosed  int32 // post-hooks that close an attempt (an error or the final chunk)
		wantErrPost int32 // post-hooks with an error
		sameID      bool  // both attempts log under one request id
	}{
		{"native", "accept", true, 1, 1, 0, true},
		{"bridge after a refused dial", "refuse_upgrade", false, 2, 2, 1, false},
		{"bridge after the upstream closes before replying", "close_after_read", false, 2, 1, 0, true},
		{"bridge after an encrypted reasoning refusal", "encrypted_refusal", false, 2, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var wsHandshakes, httpRequests []http.Header
			upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if websocket.IsWebSocketUpgrade(r) {
					mu.Lock()
					wsHandshakes = append(wsHandshakes, r.Header.Clone())
					mu.Unlock()
					if tc.mode == "refuse_upgrade" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					up := newWSTestUpgrader()
					c, err := up.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer c.Close()
					if _, _, err := c.ReadMessage(); err != nil {
						return
					}
					switch tc.mode {
					case "close_after_read":
						return
					case "encrypted_refusal":
						_ = c.WriteMessage(websocket.TextMessage, []byte(fakeEncryptedRefusal))
					default:
						_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","sequence_number":1,"response":{"id":"resp_ws","object":"response","model":"gpt-realtime","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
					}
					time.Sleep(200 * time.Millisecond)
					return
				}
				_, _ = io.ReadAll(r.Body)
				mu.Lock()
				httpRequests = append(httpRequests, r.Header.Clone())
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_http\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"gpt-realtime\",\"output\":[]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_http\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-realtime\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"))
			}))
			defer upstreamSrv.Close()

			counter := &wsAttemptCountPlugin{}
			client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
				Account:    wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: upstreamSrv.URL}, forward: []string{"x-team-id"}},
				Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
				LLMPlugins: []schemas.LLMPlugin{counter},
			})
			require.NoError(t, err)
			defer client.Shutdown()
			config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				schemas.OpenAI: {NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}},
			}}
			config.RebuildProviderForwardMatcher()
			pool := bfws.NewPool(&schemas.WSPoolConfig{})
			defer pool.Close()
			h := &WSResponsesHandler{
				client: client, config: config, pool: pool, sessions: bfws.NewSessionManager(10),
				handlerStore: forwardWSHandlerStore{forward: config.GetProviderForwardMatcher()},
				upgrader:     websocket.FastHTTPUpgrader{CheckOrigin: func(*fasthttp.RequestCtx) bool { return true }},
			}
			r := router.New()
			h.RegisterRoutes(r)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := &fasthttp.Server{Handler: r.Handler}
			go server.Serve(ln)     //nolint:errcheck
			defer server.Shutdown() //nolint:errcheck

			conn, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/v1/responses", http.Header{
				"X-Team-Id": {"client"}, "X-Unlisted": {"u"},
			})
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"openai/gpt-realtime","input":"hi"}`)))
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
			for {
				_, data, err := conn.ReadMessage()
				require.NoError(t, err)
				if strings.Contains(string(data), `"type":"error"`) {
					t.Fatalf("turn failed: %s", data)
				}
				if strings.Contains(string(data), `"response.completed"`) {
					break
				}
			}

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, wsHandshakes, 1, "the native attempt dials once")
			require.Equal(t, []string{"client"}, wsHandshakes[0].Values("X-Team-Id"), "the listed header reaches the upstream handshake")
			require.Empty(t, wsHandshakes[0].Get("X-Unlisted"))
			if tc.wantNative {
				require.Empty(t, httpRequests, "a native turn makes no HTTP request")
			} else {
				require.Len(t, httpRequests, 1, "the bridge sends the turn once")
				require.Equal(t, []string{"client"}, httpRequests[0].Values("X-Team-Id"), "the listed header reaches the bridge's upstream request")
				require.Empty(t, httpRequests[0].Get("X-Unlisted"))
			}
			require.Eventually(t, func() bool { return counter.closed.Load() == tc.wantClosed }, 2*time.Second, 10*time.Millisecond,
				"closing post-hooks: got %d, want %d", counter.closed.Load(), tc.wantClosed)
			time.Sleep(50 * time.Millisecond) // nothing more arrives late
			require.Equal(t, tc.wantPre, counter.pre.Load(), "pre-hooks")
			require.Equal(t, tc.wantClosed, counter.closed.Load(), "closing post-hooks")
			require.Equal(t, tc.wantErrPost, counter.errPost.Load(), "error post-hooks")
			counter.mu.Lock()
			ids := slices.Clone(counter.ids)
			counter.mu.Unlock()
			if len(ids) == 2 {
				if tc.sameID {
					require.Equal(t, ids[0], ids[1], "both attempts log under one request id, as before")
				} else {
					require.NotEqual(t, ids[0], ids[1], "the bridge attempt logs under its own request id")
				}
			}
		})
	}
}

// lockedGettersStore fails if a caller reaches the getters that take a config lock.
type lockedGettersStore struct{ testWSHandlerStore }

// GetMCPHeaderCombinedAllowlist panics: the feature-off path must not reach it.
func (lockedGettersStore) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	panic("GetMCPHeaderCombinedAllowlist takes muMCP and must not run with no forward list")
}

// GetHeaderMatcher panics: the feature-off path must not reach it.
func (lockedGettersStore) GetHeaderMatcher() *lib.HeaderMatcher {
	panic("GetHeaderMatcher must not run with no forward list")
}

// TestSessionForwardOffTakesNoLock pins that with no forward_headers list on any provider a
// session's capture and provider lookup return on one atomic load, before any locked getter.
func TestSessionForwardOffTakesNoLock(t *testing.T) {
	store := lockedGettersStore{}
	if c := lib.CaptureSessionForwardCandidates(store, map[string][]string{"x-team-id": {"t1"}}); c != nil {
		t.Fatal("nothing is captured with no list")
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: wsSpanTestAccount{baseURL: "http://upstream.invalid"}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	require.NoError(t, err)
	defer client.Shutdown()
	if p, m := sessionProviderGeneration(client, schemas.OpenAI); p == nil || m != nil {
		t.Fatalf("provider %v matcher %v", p, m)
	}
}

// BenchmarkSessionForwardSetup measures a session's whole forwarding setup, with and without a
// forward_headers list on the provider: capture from the handshake headers, the provider and
// matcher lookup, selection, and writing the selection into the upstream handshake headers.
func BenchmarkSessionForwardSetup(b *testing.B) {
	headers := map[string][]string{"x-team-id": {"t1", "t2"}, "x-unlisted": {"u"}, "user-agent": {"sdk"}}
	for _, tc := range []struct {
		name  string
		list  []string
		store lib.HandlerStore
	}{
		{"without_list", nil, testWSHandlerStore{}},
		{"with_list", []string{"x-team-id"}, forwardWSHandlerStore{forward: lib.NewProviderForwardMatcher([]string{"x-team-id"})}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
				Account: wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: "http://upstream.invalid"}, forward: tc.list},
				Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
			})
			if err != nil {
				b.Fatal(err)
			}
			defer client.Shutdown()
			upstream := make(http.Header, 4)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetForwardCandidates(lib.CaptureSessionForwardCandidates(tc.store, headers))
				_, matcher := sessionProviderGeneration(client, schemas.OpenAI)
				delivery := selectSessionForwardHeaders(ctx, matcher)
				clear(upstream)
				upstream.Set("Authorization", "Bearer sk-test")
				addForwardedSessionHeaders(delivery, upstream)
				ctx.Cancel()
			}
		})
	}
}

// BenchmarkSessionForwardOff measures a session turn's forwarding work with no list on any
// provider: capture, provider lookup and selection.
func BenchmarkSessionForwardOff(b *testing.B) {
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: wsSpanTestAccount{baseURL: "http://upstream.invalid"}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		b.Fatal(err)
	}
	defer client.Shutdown()
	store := lockedGettersStore{}
	headers := map[string][]string{"x-team-id": {"t1"}, "user-agent": {"sdk"}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx.SetForwardCandidates(lib.CaptureSessionForwardCandidates(store, headers))
		_, matcher := sessionProviderGeneration(client, schemas.OpenAI)
		_ = selectSessionForwardHeaders(ctx, matcher)
	}
}

// pinUpstream is a fake OpenAI Responses endpoint that numbers its WebSocket connections and,
// like OpenAI with unstored responses, continues previous_response_id only on the connection that
// served that response. HTTP requests (the bridge) answer one completed turn.
type pinUpstream struct {
	mu         sync.Mutex
	handshakes []http.Header
	messages   int
	http       []http.Header
	conns      atomic.Int32
	mode       atomic.Value // "" accepts; "close_after_read", "close_after_reply", "encrypted_refusal", "refuse_upgrade", "stall"
	srv        *httptest.Server
}

// newPinUpstream starts a pinUpstream.
func newPinUpstream(t testing.TB) *pinUpstream {
	t.Helper()
	u := &pinUpstream{}
	u.mode.Store("")
	u.srv = httptest.NewServer(u)
	t.Cleanup(u.srv.Close)
	return u
}

// ServeHTTP answers WebSocket turns per connection and HTTP bridge turns.
func (u *pinUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode, _ := u.mode.Load().(string)
	if !websocket.IsWebSocketUpgrade(r) {
		_, _ = io.ReadAll(r.Body)
		u.mu.Lock()
		u.http = append(u.http, r.Header.Clone())
		u.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_http\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-realtime\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"))
		return
	}
	u.mu.Lock()
	u.handshakes = append(u.handshakes, r.Header.Clone())
	u.mu.Unlock()
	if mode == "refuse_upgrade" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	up := newWSTestUpgrader()
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	conn := u.conns.Add(1)
	served := map[string]bool{}
	for n := 1; ; n++ {
		_, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		u.mu.Lock()
		u.messages++
		u.mu.Unlock()
		switch mode, _ := u.mode.Load().(string); mode {
		case "close_after_read":
			return
		case "encrypted_refusal":
			_ = c.WriteMessage(websocket.TextMessage, []byte(fakeEncryptedRefusal))
			continue
		case "stall":
			time.Sleep(3 * time.Second)
			return
		}
		var event struct {
			PreviousResponseID string `json:"previous_response_id"`
		}
		_ = sonic.Unmarshal(data, &event)
		if event.PreviousResponseID != "" && !served[event.PreviousResponseID] {
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"Previous response with id '`+event.PreviousResponseID+`' not found.","param":"previous_response_id"}}`))
			continue
		}
		id := fmt.Sprintf("resp_c%d_%d", conn, n)
		served[id] = true
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","sequence_number":1,"response":{"id":"`+id+`","object":"response","model":"gpt-realtime","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
		if mode == "close_after_reply" {
			return // the upstream closes first, so the TIME_WAIT lands on its side
		}
	}
}

// snapshot returns the handshakes and the count of messages the upstream WebSocket received.
func (u *pinUpstream) snapshot() ([]http.Header, int, []http.Header) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.handshakes), u.messages, slices.Clone(u.http)
}

// pinTestAccount is a mutable single-provider account: a test changes the forward list, the key
// or the base URL and then calls UpdateProvider, the way a config write reloads a provider.
type pinTestAccount struct {
	mu      sync.Mutex
	baseURL string
	keyID   string
	secret  string // "" serves "sk-"+keyID; otherwise the key's value, under the same key ID
	forward []string
}

// GetConfiguredProviders returns OpenAI only.
func (a *pinTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI}, nil
}

// GetKeysForProvider returns the one key, read at every key selection, so a secret change takes
// effect on the next turn with no provider reload (as a refreshed credential does).
func (a *pinTestAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	value := a.secret
	if value == "" {
		value = "sk-" + a.keyID
	}
	return []schemas.Key{{ID: a.keyID, Value: *schemas.NewSecretVar(value), Models: schemas.WhiteList{"*"}, Weight: 1.0}}, nil
}

// GetConfigForProvider returns the provider config built from baseURL and forward.
func (a *pinTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.BaseURL = a.baseURL
	networkConfig.ForwardHeaders = slices.Clone(a.forward)
	return &schemas.ProviderConfig{NetworkConfig: networkConfig, ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize}, nil
}

// set changes the account under its lock.
func (a *pinTestAccount) set(f func(a *pinTestAccount)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(a)
}

// pinTurnPlugin refuses a turn while refuse is set; when extra holds a value it writes it as a
// context extra header in its pre-hook, and when forward holds one it replaces the turn's forward
// candidates with x-team-id set to it, the ways a custom plugin may change what a turn sends. Its
// post-hook records the message of every error it is handed.
type pinTurnPlugin struct {
	refuse   atomic.Bool
	extra    atomic.Value // string; "" writes nothing
	forward  atomic.Value // string; "" leaves the candidates alone
	preCalls atomic.Int32 // PreLLMHook runs
	mu       sync.Mutex
	postErrs []string
}

// postErrors returns the error messages the post-hook has been handed so far.
func (p *pinTurnPlugin) postErrors() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.postErrs)
}

// GetName returns the plugin name.
func (*pinTurnPlugin) GetName() string { return "pin-turn" }

// Cleanup does nothing.
func (*pinTurnPlugin) Cleanup() error { return nil }

// PreRequestHook does nothing.
func (*pinTurnPlugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}

// PreLLMHook writes the configured extra header and forward candidate, then refuses the turn when
// refuse is set.
func (p *pinTurnPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	p.preCalls.Add(1)
	if v, _ := p.forward.Load().(string); v != "" {
		candidates := schemas.NewForwardCandidates(1)
		candidates.Add("x-team-id", v)
		ctx.SetForwardCandidates(candidates)
	}
	if v, _ := p.extra.Load().(string); v != "" {
		extra, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
		merged := map[string][]string{"x-plugin": {v}}
		for k, vs := range extra {
			merged[k] = vs
		}
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, merged)
	}
	if p.refuse.Load() {
		return req, &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{StatusCode: schemas.Ptr(429), Error: &schemas.ErrorField{Message: "budget exceeded"}}}, nil
	}
	return req, nil, nil
}

// PostLLMHook records the error it is handed, if any, and passes the result through.
func (p *pinTurnPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if bifrostErr != nil && bifrostErr.Error != nil {
		p.mu.Lock()
		p.postErrs = append(p.postErrs, bifrostErr.Error.Message)
		p.mu.Unlock()
	}
	return resp, bifrostErr, nil
}

// pinHandlerStore is the harness handler store: the capture union of forwardWSHandlerStore, plus
// a global denylist and an MCP header allowlist that a test may change between turns.
type pinHandlerStore struct {
	forwardWSHandlerStore
	deny atomic.Pointer[lib.HeaderMatcher]
	mcp  atomic.Pointer[schemas.WhiteList]
}

// GetHeaderMatcher returns the current global header filter, or nil.
func (s *pinHandlerStore) GetHeaderMatcher() *lib.HeaderMatcher { return s.deny.Load() }

// GetMCPHeaderCombinedAllowlist returns the current MCP header allowlist, or nil.
func (s *pinHandlerStore) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	if l := s.mcp.Load(); l != nil {
		return *l
	}
	return nil
}

// pinHarness serves /v1/responses through the real route, handler, pool and client.
type pinHarness struct {
	t       testing.TB
	account *pinTestAccount
	client  *bifrost.Bifrost
	pool    *bfws.Pool
	plugin  *pinTurnPlugin
	store   *pinHandlerStore
	addr    string
	handler *WSResponsesHandler
}

// newPinHarness starts a gateway whose OpenAI provider points at baseURL with the given list. The
// capture matcher always covers x-team-*, x-org-id and the x-bf-eh header, so capture never
// depends on the provider list under test. maxConns bounds the upstream pool.
func newPinHarness(t testing.TB, baseURL string, forward []string, maxConns int) *pinHarness {
	t.Helper()
	account := &pinTestAccount{baseURL: baseURL, keyID: "k1", forward: forward}
	plugin := &pinTurnPlugin{}
	plugin.extra.Store("")
	plugin.forward.Store("")
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError), LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-*", "x-org-id", "sec-*", "orig*"}, StreamIdleTimeoutInSeconds: 1}},
	}}
	config.RebuildProviderForwardMatcher()
	pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: maxConns})
	t.Cleanup(pool.Close)
	store := &pinHandlerStore{forwardWSHandlerStore: forwardWSHandlerStore{forward: config.GetProviderForwardMatcher()}}
	h := &WSResponsesHandler{
		client: client, config: config, pool: pool, sessions: bfws.NewSessionManager(10),
		handlerStore: store,
		upgrader:     websocket.FastHTTPUpgrader{CheckOrigin: func(*fasthttp.RequestCtx) bool { return true }},
	}
	r := router.New()
	h.RegisterRoutes(r)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: r.Handler}
	go server.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown() })
	return &pinHarness{t: t, account: account, client: client, pool: pool, plugin: plugin, store: store, addr: ln.Addr().String(), handler: h}
}

// dial opens a client session with the given upgrade headers.
func (p *pinHarness) dial(headers http.Header) *websocket.Conn {
	p.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+p.addr+"/v1/responses", headers)
	require.NoError(p.t, err)
	return conn
}

// turn sends one response.create and returns the terminal event (completed or error).
func (p *pinHarness) turn(conn *websocket.Conn, previous string) string {
	p.t.Helper()
	body := `{"type":"response.create","model":"openai/gpt-realtime","input":"hi"`
	if previous != "" {
		body += `,"previous_response_id":"` + previous + `"`
	}
	require.NoError(p.t, conn.WriteMessage(websocket.TextMessage, []byte(body+"}")))
	require.NoError(p.t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	for {
		_, data, err := conn.ReadMessage()
		require.NoError(p.t, err)
		if s := string(data); strings.Contains(s, `"type":"error"`) || strings.Contains(s, `"response.completed"`) {
			return s
		}
	}
}

// responseID extracts the response id of a completed event.
func responseID(t *testing.T, event string) string {
	t.Helper()
	var e struct {
		Response struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	require.NoError(t, sonic.Unmarshal([]byte(event), &e))
	require.NotEmpty(t, e.Response.ID, "not a completed turn: %s", event)
	return e.Response.ID
}

// reload applies an account change and reloads the provider, as a config write does.
func (p *pinHarness) reload(f func(a *pinTestAccount)) {
	p.t.Helper()
	p.account.set(f)
	require.NoError(p.t, p.client.UpdateProvider(schemas.OpenAI))
}

// requireOnePoolSlot closes conn, waits for the session to end and proves the pool holds exactly
// its one slot again: one borrow succeeds and a second is refused, so no release was lost (the
// first borrow would fail) and none ran twice (the second would succeed).
func (p *pinHarness) requireOnePoolSlot(conn *websocket.Conn, endpoint string) {
	p.t.Helper()
	require.NoError(p.t, conn.Close())
	require.Eventually(p.t, func() bool { return p.handler.sessions.Count() == 0 }, 5*time.Second, 10*time.Millisecond, "session did not end")
	key := bfws.PoolKey{Provider: schemas.OpenAI, KeyID: "probe", Endpoint: endpoint}
	first, err := p.pool.Get(key, nil, nil)
	require.NoError(p.t, err, "the session's slot must be released")
	defer p.pool.Discard(first)
	second, err := p.pool.Get(key, nil, nil)
	if err == nil {
		p.pool.Discard(second)
	}
	require.Error(p.t, err, "the session's slot must be released exactly once")
}

// wsURL returns the WebSocket endpoint of an upstream.
func (u *pinUpstream) wsURL() string {
	return "ws" + strings.TrimPrefix(u.srv.URL, "http") + "/v1/responses"
}

// unscannedHeaderReads lists every request-header read in the transport and plugin sources whose
// name the AST scan cannot resolve to a string, keyed "file:function:argument". Each entry names
// the headers the read can return, or is empty with the reason it reads no client credential the
// scan does not already see. A new opaque read fails TestEveryHeaderReadIsScannedOrListed until it
// is listed here, so the credential guard never misses a read because of how it is written.
var unscannedHeaderReads = map[string][]string{
	// Echoes the header lib.ResolveVirtualKeyFromHeaders already matched; HeaderName returns one
	// of the VirtualKeyHeaderSource names, each read by the resolver with a constant.
	"agentgateway.go:AgentGatewayAuthenticationMiddleware:header":                       {"x-bf-vk", "authorization", "x-api-key", "x-goog-api-key", "api-key", "xi-api-key"},
	"agentgateway.go:AgentGatewayAuthenticationMiddleware:fasthttp.HeaderAuthorization": {"authorization"},
	"agentgateway.go:setCardCachingHeaders:fasthttp.HeaderIfNoneMatch":                  {"if-none-match"},
	"bedrock.go:bedrockPreCallback:bedrock.GuardrailIdentifierHeader":                   {"x-amzn-bedrock-guardrailidentifier"},
	"bedrock.go:bedrockPreCallback:bedrock.GuardrailTraceHeader":                        {"x-amzn-bedrock-trace"},
	"bedrock.go:bedrockPreCallback:bedrock.GuardrailVersionHeader":                      {"x-amzn-bedrock-guardrailversion"},
	"mcpserver.go:fillProtocolVersionHeader:mcp.HeaderProtocolVersion":                  {"mcp-protocol-version"},
	"mcpserver.go:opensMCPStream:mcp.HeaderMethod":                                      {"mcp-method"},
	"middlewares.go:prefixLocation:fasthttp.HeaderLocation":                             {"location"},
}

// headerReadScan is the result of scanning Go sources for request-header reads.
type headerReadScan struct {
	names      map[string]bool // header names (lowercase) the sources read
	unresolved map[string]bool // reads whose name the scan could not resolve, "file:function:argument"
}

// scanHeaderReads parses every non-test Go file under readRoots and collects the header names read
// with Peek or PeekBytes on a header receiver (fasthttp request and response headers). An argument
// resolves when it is a string literal, a string constant declared under constRoots (bare in its
// own package or qualified by package name), a string or []byte conversion of one, the loop
// variable of a range over a literal list of those, or the parameter of a wrapper function (or a
// closure assigned to a name) that passes it to Peek, at each call that hands the wrapper a
// resolvable argument. Every other read, a wrapper call whose argument does not resolve
// included, is reported as unresolved.
func scanHeaderReads(t *testing.T, constRoots, readRoots []string) headerReadScan {
	t.Helper()
	fset := token.NewFileSet()
	parse := func(root string, visit func(path string, f *ast.File)) {
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			visit(path, f)
			return nil
		}))
	}
	consts := map[string]string{}
	for _, root := range constRoots {
		parse(root, func(path string, f *ast.File) {
			for _, decl := range f.Decls {
				g, ok := decl.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, spec := range g.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i >= len(vs.Values) {
							continue
						}
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							v, err := strconv.Unquote(lit.Value)
							require.NoError(t, err)
							consts[f.Name.Name+"."+name.Name] = v
						}
					}
				}
			}
		})
	}
	type file struct {
		path string
		ast  *ast.File
	}
	var files []file
	for _, root := range readRoots {
		parse(root, func(path string, f *ast.File) { files = append(files, file{path, f}) })
	}
	// isPeek reports whether call reads a header by name: Peek or PeekBytes on a receiver whose
	// expression names a header (Request.Header, Response.Header, a *fasthttp.RequestHeader).
	isPeek := func(call *ast.CallExpr, receiverIsHeader func(ast.Expr) bool) bool {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		return ok && len(call.Args) == 1 && (sel.Sel.Name == "Peek" || sel.Sel.Name == "PeekBytes") && receiverIsHeader(sel.X)
	}
	// receiverIsHeaderIn reports whether a Peek receiver names a header: a selector ending in
	// Header, or a parameter of a header pointer type recorded in headerVars.
	receiverIsHeaderIn := func(headerVars map[string]bool) func(ast.Expr) bool {
		return func(x ast.Expr) bool {
			switch r := x.(type) {
			case *ast.SelectorExpr:
				return strings.HasSuffix(r.Sel.Name, "Header")
			case *ast.Ident:
				return headerVars[r.Name]
			}
			return false
		}
	}
	// paramIndexesIn returns, for a function, the indexes of every parameter it passes to Peek,
	// recording header pointer parameters in headerVars.
	paramIndexesIn := func(headerVars map[string]bool) func(*ast.FuncType, *ast.BlockStmt) []int {
		receiverIsHeader := receiverIsHeaderIn(headerVars)
		return func(ft *ast.FuncType, body *ast.BlockStmt) []int {
			var indexes []int
			names := map[string]int{}
			i := 0
			for _, field := range ft.Params.List {
				for _, n := range field.Names {
					names[n.Name] = i
					i++
				}
				if sel, ok := field.Type.(*ast.StarExpr); ok {
					if s, ok := sel.X.(*ast.SelectorExpr); ok && strings.HasSuffix(s.Sel.Name, "Header") {
						for _, n := range field.Names {
							headerVars[n.Name] = true
						}
					}
				}
			}
			ast.Inspect(body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && isPeek(call, receiverIsHeader) {
					if id, ok := call.Args[0].(*ast.Ident); ok {
						if j, ok := names[id.Name]; ok && !slices.Contains(indexes, j) {
							indexes = append(indexes, j)
						}
					}
				}
				return true
			})
			return indexes
		}
	}
	// First pass: wrappers, functions and named closures that pass any of their parameters to
	// Peek. Functions are collected per package directory, so a call from another file of the
	// package resolves; a closure is local to its file.
	pkgWrappers := map[string]map[string][]int{}
	fileClosures := make([]map[string][]int, len(files))
	fileHeaderVars := make([]map[string]bool, len(files))
	for i, f := range files {
		fileHeaderVars[i] = map[string]bool{}
		fileClosures[i] = map[string][]int{}
		paramIndexes := paramIndexesIn(fileHeaderVars[i])
		dir := filepath.Dir(f.path)
		ast.Inspect(f.ast, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Body != nil && x.Recv == nil {
					if indexes := paramIndexes(x.Type, x.Body); len(indexes) > 0 {
						if pkgWrappers[dir] == nil {
							pkgWrappers[dir] = map[string][]int{}
						}
						pkgWrappers[dir][x.Name.Name] = indexes
					}
				}
			case *ast.AssignStmt:
				if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
					if id, ok := x.Lhs[0].(*ast.Ident); ok {
						if lit, ok := x.Rhs[0].(*ast.FuncLit); ok {
							if indexes := paramIndexes(lit.Type, lit.Body); len(indexes) > 0 {
								fileClosures[i][id.Name] = indexes
							}
						}
					}
				}
			}
			return true
		})
	}
	scan := headerReadScan{names: map[string]bool{}, unresolved: map[string]bool{}}
	for fi, f := range files {
		imports := map[string]string{}
		for _, imp := range f.ast.Imports {
			importPath, _ := strconv.Unquote(imp.Path.Value)
			name := path.Base(importPath)
			if imp.Name != nil {
				imports[imp.Name.Name] = name
			} else {
				imports[name] = name
			}
		}
		receiverIsHeader := receiverIsHeaderIn(fileHeaderVars[fi])
		paramIndexes := paramIndexesIn(fileHeaderVars[fi])
		wrappers := maps.Clone(pkgWrappers[filepath.Dir(f.path)])
		if wrappers == nil {
			wrappers = map[string][]int{}
		}
		maps.Copy(wrappers, fileClosures[fi])
		// Ranged locals are keyed by declaration, so a later variable with the same name never
		// takes an earlier loop's values; partial marks lists with an element that did not resolve.
		partial := map[*ast.Object]bool{}
		var resolve func(e ast.Expr, locals map[*ast.Object][]string) ([]string, bool)
		resolve = func(e ast.Expr, locals map[*ast.Object][]string) ([]string, bool) {
			switch x := e.(type) {
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					v, err := strconv.Unquote(x.Value)
					return []string{v}, err == nil
				}
			case *ast.Ident:
				if x.Obj != nil {
					if v, ok := locals[x.Obj]; ok {
						return v, len(v) > 0 && !partial[x.Obj]
					}
				}
				if v, ok := consts[f.ast.Name.Name+"."+x.Name]; ok {
					return []string{v}, true
				}
			case *ast.SelectorExpr:
				if pkg, ok := x.X.(*ast.Ident); ok {
					if v, ok := consts[imports[pkg.Name]+"."+x.Sel.Name]; ok {
						return []string{v}, true
					}
				}
			case *ast.CallExpr:
				if len(x.Args) != 1 {
					return nil, false
				}
				switch fn := x.Fun.(type) {
				case *ast.Ident:
					if fn.Name == "string" {
						return resolve(x.Args[0], locals)
					}
				case *ast.ArrayType:
					return resolve(x.Args[0], locals)
				}
			}
			return nil, false
		}
		for _, decl := range f.ast.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			locals := map[*ast.Object][]string{}
			wrapperParams := map[*ast.Object]bool{} // by declaration, so a same-named variable elsewhere is not one
			ast.Inspect(fd, func(n ast.Node) bool {
				var ft *ast.FuncType
				var body *ast.BlockStmt
				switch x := n.(type) {
				case *ast.FuncDecl:
					ft, body = x.Type, x.Body
				case *ast.FuncLit:
					ft, body = x.Type, x.Body
				}
				if ft != nil && len(paramIndexes(ft, body)) > 0 {
					for _, field := range ft.Params.List {
						for _, name := range field.Names {
							if name.Obj != nil {
								wrapperParams[name.Obj] = true
							}
						}
					}
				}
				return true
			})
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if rs, ok := n.(*ast.RangeStmt); ok {
					if v, ok := rs.Value.(*ast.Ident); ok {
						if lit, ok := rs.X.(*ast.CompositeLit); ok {
							var values []string
							complete := true
							for _, el := range lit.Elts {
								r, ok := resolve(el, locals)
								values = append(values, r...)
								complete = complete && ok
							}
							if v.Obj != nil {
								locals[v.Obj] = values
								partial[v.Obj] = !complete
							}
						}
					}
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var callee string
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					callee = fn.Name
				case *ast.SelectorExpr:
					callee = fn.Sel.Name
				}
				for _, i := range wrappers[callee] {
					if i >= len(call.Args) {
						continue
					}
					r, ok := resolve(call.Args[i], locals)
					for _, v := range r {
						scan.names[strings.ToLower(v)] = true
					}
					if id, isIdent := call.Args[i].(*ast.Ident); !ok && (!isIdent || id.Obj == nil || !wrapperParams[id.Obj]) {
						// The wrapper's own Peek is skipped as resolved at each call, so a call
						// whose argument does not fully resolve is the read to report.
						scan.unresolved[filepath.Base(f.path)+":"+fd.Name.Name+":"+callee+"("+types.ExprString(call.Args[i])+")"] = true
					}
				}
				if !isPeek(call, receiverIsHeader) {
					return true
				}
				r, ok := resolve(call.Args[0], locals)
				for _, v := range r {
					scan.names[strings.ToLower(v)] = true // known names count even when the rest does not resolve
				}
				if ok {
					return true
				}
				if id, ok := call.Args[0].(*ast.Ident); ok && id.Obj != nil && wrapperParams[id.Obj] {
					return true // resolved at each call of the wrapper
				}
				scan.unresolved[filepath.Base(f.path)+":"+fd.Name.Name+":"+types.ExprString(call.Args[0])] = true
				return true
			})
		}
	}
	return scan
}

// TestScanHeaderReadsRecordsWrapperCalls runs the scanner on a fixture with closures that pass their
// parameters to Peek: a call with a literal or a constant argument yields that header name, every
// header-name parameter of a two-parameter wrapper is resolved at its call, a call with a dynamic
// argument is reported as unresolved instead of being dropped with the wrapper's own Peek, a
// ranged list with one dynamic element keeps its literal names and is still reported, a range
// variable never takes the values of an earlier loop's same-named variable, and a wrapper
// declared in one file resolves at its calls from another file of the package.
func TestScanHeaderReadsRecordsWrapperCalls(t *testing.T) {
	dir := t.TempDir()
	src := `package fixture

import "github.com/valyala/fasthttp"

const listed = "X-Const"

func handler(ctx *fasthttp.RequestCtx, configuredHeader string) {
	read := func(name string) { ctx.Request.Header.Peek(name) }
	read("X-Literal")
	read(listed)
	read(configuredHeader)
	readTwo := func(first, second string) {
		ctx.Request.Header.Peek(first)
		ctx.Request.Header.Peek(second)
	}
	readTwo("X-Credential", "X-Trace")
	for _, name := range []string{"X-Ranged", configuredHeader} {
		ctx.Request.Header.Peek(name)
	}
}

func consecutive(ctx *fasthttp.RequestCtx, configuredHeaders []string) {
	for _, name := range []string{"X-Trace"} {
		ctx.Request.Header.Peek(name)
	}
	for _, name := range configuredHeaders {
		ctx.Request.Header.Peek(name)
	}
}

func readHeader(ctx *fasthttp.RequestCtx, name string) {
	ctx.Request.Header.Peek(name)
}
`
	caller := `package fixture

import "github.com/valyala/fasthttp"

func other(ctx *fasthttp.RequestCtx, configuredHeader string) {
	readHeader(ctx, "X-Other-File")
	readHeader(ctx, configuredHeader)
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.go"), []byte(src), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "caller.go"), []byte(caller), 0o600))
	scan := scanHeaderReads(t, []string{dir}, []string{dir})
	require.True(t, scan.names["x-literal"], "a literal argument resolves: %v", scan.names)
	require.True(t, scan.names["x-const"], "a constant argument resolves: %v", scan.names)
	require.True(t, scan.names["x-credential"] && scan.names["x-trace"], "every header-name parameter of a wrapper resolves at its call: %v", scan.names)
	require.True(t, scan.names["x-ranged"], "the resolved elements of a ranged list are kept: %v", scan.names)
	require.True(t, scan.names["x-other-file"], "a wrapper declared in another file of the package resolves at its call: %v", scan.names)
	require.Equal(t, map[string]bool{
		"fixture.go:handler:read(configuredHeader)":    true,
		"fixture.go:handler:name":                      true,
		"fixture.go:consecutive:name":                  true,
		"caller.go:other:readHeader(configuredHeader)": true,
	}, scan.unresolved, "a dynamic wrapper argument, a list with a dynamic element, a range over a non-literal list after a literal one, and a dynamic call of a wrapper from another file are reported, and nothing else is")
}

// gatewaySourceRoots returns the roots TestEveryGatewayCredentialHeaderIsRefusedForForwarding
// scans: constants from every module in the workspace, header reads from the HTTP transport and
// the plugins.
func gatewaySourceRoots() (constRoots, readRoots []string) {
	transport := ".."
	plugins := filepath.Join("..", "..", "..", "plugins")
	return []string{transport, plugins, filepath.Join("..", "..", "..", "core"), filepath.Join("..", "..", "..", "framework")}, []string{transport, plugins}
}

// TestEveryHeaderReadIsScannedOrListed fails when the transport or a plugin reads a request header
// whose name the scan cannot resolve and that unscannedHeaderReads does not list, and when an entry
// of that table no longer matches a read. The credential guard below therefore sees every read.
func TestEveryHeaderReadIsScannedOrListed(t *testing.T) {
	constRoots, readRoots := gatewaySourceRoots()
	scan := scanHeaderReads(t, constRoots, readRoots)
	for read := range scan.unresolved {
		if _, ok := unscannedHeaderReads[read]; !ok {
			t.Errorf("header read %s is not resolvable by the scan: name the headers it can return in unscannedHeaderReads", read)
		}
	}
	for read := range unscannedHeaderReads {
		if !scan.unresolved[read] {
			t.Errorf("unscannedHeaderReads lists %s, which the sources no longer read opaquely: remove it", read)
		}
	}
	require.True(t, scan.names["sec-websocket-protocol"] && scan.names["x-bf-vk"] && scan.names["authorization"], "the source scan found too little: %v", scan.names)
}

// TestEveryGatewayCredentialHeaderIsRefusedForForwarding takes every request header the gateway
// reads (the scan above plus the names unscannedHeaderReads lists) and fails when one that carries
// a client credential to the gateway (a sensitive header, or one the virtual-key, realtime
// subprotocol or Azure key parsers accept a credential from) is not refused by provider-level
// forwarding.
func TestEveryGatewayCredentialHeaderIsRefusedForForwarding(t *testing.T) {
	constRoots, readRoots := gatewaySourceRoots()
	names := scanHeaderReads(t, constRoots, readRoots).names
	for _, listed := range unscannedHeaderReads {
		for _, name := range listed {
			names[name] = true
		}
	}
	require.True(t, names["sec-websocket-protocol"] && names["x-bf-vk"] && names["authorization"], "the source scan found too little: %v", names)
	readsCredential := func(name string) bool {
		if schemas.IsSensitiveHeader(name) {
			return true
		}
		for _, value := range []string{"sk-bf-probe", "Bearer sk-bf-probe", "openai-insecure-api-key.sk-bf-probe"} {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.Set(name, value)
			if governance.ParseVirtualKeyFromFastHTTPRequest(ctx) != nil {
				return true
			}
			if key, _ := extractRealtimeSubprotocolAPIKey(ctx); key != "" {
				return true
			}
			if extractRealtimeAzureAPIKey(ctx, azureVoiceLiveRootPath) != "" {
				return true
			}
		}
		return false
	}
	var credentials []string
	for name := range names {
		if !readsCredential(name) {
			continue
		}
		credentials = append(credentials, name)
		if !schemas.IsForwardRefusedHeader(name) {
			t.Errorf("the gateway reads a client credential from %q, but provider-level forwarding does not refuse it", name)
		}
	}
	slices.Sort(credentials)
	t.Logf("credential-bearing headers the gateway reads: %v", credentials)
}

// TestResponsesWSBridgeNeverForwardsWebSocketOrOrigin drives a session whose provider lists sec-*
// and orig* through the public route. The client's upgrade carries a gateway key in
// Sec-WebSocket-Protocol, an Origin and an ordinary Sec-Ch-Ua header. The native dial is refused,
// so the turn completes through the HTTP bridge: neither the handshake nor the bridge request may
// carry the subprotocol or Origin, while Sec-Ch-Ua still forwards on both.
func TestResponsesWSBridgeNeverForwardsWebSocketOrOrigin(t *testing.T) {
	up := newPinUpstream(t)
	up.mode.Store("refuse_upgrade")
	h := newPinHarness(t, up.srv.URL, []string{"sec-*", "orig*"}, 10)
	conn := h.dial(http.Header{
		"Sec-WebSocket-Protocol": {"openai-insecure-api-key.sk-bf-secret"},
		"Origin":                 {"https://client.example"},
		"Sec-Ch-Ua":              {"browser"},
	})
	defer conn.Close()
	responseID(t, h.turn(conn, ""))
	handshakes, _, bridge := up.snapshot()
	require.Len(t, handshakes, 1)
	require.Len(t, bridge, 1, "the turn completed through the HTTP bridge")
	for name, got := range map[string]http.Header{"handshake": handshakes[0], "bridge": bridge[0]} {
		require.NotContains(t, strings.Join(got.Values("Sec-Websocket-Protocol"), ","), "sk-bf-secret", "%s carried the client's subprotocol", name)
		require.Empty(t, got.Get("Origin"), "%s carried the client's Origin", name)
		require.Equal(t, "browser", got.Get("Sec-Ch-Ua"), "%s: an ordinary sec- header still forwards", name)
	}
}

// TestDeliveryScopeIsNeverDropped is a second line behind the wire tests of each egress
// (TestForwardedHeadersReachTheUpstreamFromEveryCoreEnqueue in core,
// TestResponsesWSPublicRouteForwardsOnNativeAndBridge here, and the realtime ones). It walks the
// production code of core, framework, the plugins and the HTTP transport and fails on a call to
// ForDelivery or selectSessionForwardHeaders whose result is discarded outright: a bare call
// statement, an assignment to _, or a var _ declaration. It cannot see a scope that is kept and
// then not passed on; only the wire tests catch that.
func TestDeliveryScopeIsNeverDropped(t *testing.T) {
	scopeMakers := map[string]bool{"ForDelivery": true, "selectSessionForwardHeaders": true}
	calledName := func(e ast.Expr) string {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return ""
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			return fn.Name
		case *ast.SelectorExpr:
			return fn.Sel.Name
		}
		return ""
	}
	var dropped []string
	checked := 0
	for _, root := range []string{"../../../core", "../../../framework", "../../../plugins", ".."} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "internal" || name == "testdata" || name == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			file, parseErr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if parseErr != nil {
				return parseErr
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch stmt := n.(type) {
				case *ast.ExprStmt:
					if name := calledName(stmt.X); scopeMakers[name] {
						dropped = append(dropped, fmt.Sprintf("%s: %s result is not used", fset.Position(stmt.Pos()), name))
					}
				case *ast.AssignStmt:
					for i, rhs := range stmt.Rhs {
						name := calledName(rhs)
						if !scopeMakers[name] {
							continue
						}
						checked++
						if i < len(stmt.Lhs) {
							if id, ok := stmt.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
								dropped = append(dropped, fmt.Sprintf("%s: %s result is assigned to _", fset.Position(stmt.Pos()), name))
							}
						}
					}
				case *ast.ValueSpec:
					for i, value := range stmt.Values {
						name := calledName(value)
						if !scopeMakers[name] {
							continue
						}
						checked++
						if i < len(stmt.Names) && stmt.Names[i].Name == "_" {
							dropped = append(dropped, fmt.Sprintf("%s: %s result is declared as _", fset.Position(stmt.Pos()), name))
						}
					}
				}
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
	require.Empty(t, dropped, "an egress must use the delivery scope it made")
	require.Positive(t, checked, "the walk must reach the production call sites")
}

// TestNativeWSCheckoutPolicyFollowsTheServingGeneration interleaves a reload: the provider
// generation that serves the turn already has a forward_headers list, while the store's capture
// union has not been rebuilt yet (nil). The checkout policy must come from the serving
// generation's own matcher, so the turn takes a private fresh-only connection with the selected
// header and never the shared pool.
func TestNativeWSCheckoutPolicyFollowsTheServingGeneration(t *testing.T) {
	var mu sync.Mutex
	var handshakes []http.Header
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, r.Header.Clone())
		mu.Unlock()
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","sequence_number":1,"response":{"id":"resp_1","model":"gpt-realtime","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
		time.Sleep(200 * time.Millisecond)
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

	// The store the handler reads for the checkout has no list yet: its capture union is nil.
	config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {NetworkConfig: &schemas.NetworkConfig{}}}}
	config.RebuildProviderForwardMatcher()
	require.Nil(t, config.GetProviderForwardMatcher())
	captured := forwardWSHandlerStore{forward: lib.NewProviderForwardMatcher([]string{"x-team-id"})}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: upstreamSrv.URL}, forward: []string{"x-team-id"}},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()
	pool := bfws.NewPool(&schemas.WSPoolConfig{MaxTotalConnections: 10})
	defer pool.Close()
	h := &WSResponsesHandler{client: client, config: config, handlerStore: captured, pool: pool, sessions: bfws.NewSessionManager(10)}
	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
	require.NoError(t, err)
	session := bfws.NewSession(clientConn)
	defer session.Close()
	ctx, cancel := createBifrostContextFromHeaders(captured, &sessionHeaders{headers: map[string][]string{"x-team-id": {"client"}}})
	defer cancel()
	// After capture, the store the handler reads has no capture union, so only the serving
	// generation's own matcher can make the turn private.
	h.handlerStore = forwardWSHandlerStore{}
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-realtime", Input: []schemas.ResponsesMessage{{
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
	}}}
	require.True(t, h.tryNativeWSUpstream(session, ctx, req, []byte(`{"type":"response.create","model":"gpt-realtime","input":"hi"}`)))
	pinned := session.Upstream()
	require.NotNil(t, pinned, "the session pins its private connection")
	require.True(t, pinned.FreshOnly(), "a forwarding provider's turn never pins a pooled connection")
	h.endSession(clientConn, session)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, handshakes, 1)
	require.Equal(t, "client", handshakes[0].Get("X-Team-Id"), "the serving generation's list selects the header")
}

// TestResponsesWSSessionPinsPrivateUpstream pins one private upstream connection per Responses
// WebSocket session of a provider with a forward_headers list, and of a session that carries
// request-scoped x-bf-eh-* headers: later turns reuse it with no new handshake (so an unstored
// response chains on the next turn), the pin is dropped and redialed after admission when the
// provider's list, key or endpoint, or a header a pre-hook writes, changes, two sessions never
// share a socket, and a refused turn writes nothing upstream and keeps the pin.
func TestResponsesWSSessionPinsPrivateUpstream(t *testing.T) {
	t.Run("two turns reuse one socket with one handshake", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, ""))
		handshakes, messages, _ := up.snapshot()
		require.Len(t, handshakes, 1, "the second turn must reuse the session's socket")
		require.Equal(t, []string{"client"}, handshakes[0].Values("X-Team-Id"), "the handshake carried the forwarded header once")
		require.Equal(t, 2, messages)
	})

	t.Run("an unstored response chains on the next turn", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		first := responseID(t, h.turn(conn, ""))
		second := h.turn(conn, first)
		require.NotContains(t, second, "previous_response_not_found", "turn 2 must reach the socket that served turn 1")
		responseID(t, second)
	})

	transitions := []struct {
		name      string
		initial   []string
		before    int                     // turns before the change
		change    func(a *pinTestAccount) // nil: no reload
		upstream2 bool                    // the change points the provider at a second upstream
		check     func(t *testing.T, redial http.Header)
	}{
		{"list changed", []string{"x-team-id"}, 2, func(a *pinTestAccount) { a.forward = []string{"x-team-id", "x-org-id"} }, false,
			func(t *testing.T, redial http.Header) { require.Equal(t, "org", redial.Get("X-Org-Id")) }},
		{"list removed", []string{"x-team-id"}, 2, func(a *pinTestAccount) { a.forward = nil }, false,
			func(t *testing.T, redial http.Header) {
				require.Empty(t, redial.Get("X-Team-Id"), "a provider without a list forwards nothing")
			}},
		{"list added", nil, 2, func(a *pinTestAccount) { a.forward = []string{"x-team-id"} }, false,
			func(t *testing.T, redial http.Header) { require.Equal(t, "client", redial.Get("X-Team-Id")) }},
		{"key changed", []string{"x-team-id"}, 2, func(a *pinTestAccount) { a.keyID = "k2" }, false,
			func(t *testing.T, redial http.Header) { require.Equal(t, "Bearer sk-k2", redial.Get("Authorization")) }},
		{"endpoint changed", []string{"x-team-id"}, 2, nil, true,
			func(t *testing.T, redial http.Header) { require.Equal(t, "client", redial.Get("X-Team-Id")) }},
	}
	for _, tc := range transitions {
		t.Run(tc.name, func(t *testing.T) {
			up := newPinUpstream(t)
			up2 := newPinUpstream(t)
			h := newPinHarness(t, up.srv.URL, tc.initial, 10)
			conn := h.dial(http.Header{"X-Team-Id": {"client"}, "X-Org-Id": {"org"}})
			defer conn.Close()
			for i := 0; i < tc.before; i++ {
				responseID(t, h.turn(conn, ""))
			}
			if tc.upstream2 {
				h.reload(func(a *pinTestAccount) { a.baseURL = up2.srv.URL })
			} else {
				h.reload(tc.change)
			}
			responseID(t, h.turn(conn, ""))
			responseID(t, h.turn(conn, ""))
			first, _, _ := up.snapshot()
			second, _, _ := up2.snapshot()
			all := append(first, second...)
			require.Len(t, all, 2, "one socket before the change, one after it, each reused")
			tc.check(t, all[1])
		})
	}

	t.Run("a header a pre-hook writes is part of the pin", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		h.plugin.extra.Store("a")
		responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, ""))
		h.plugin.extra.Store("b")
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2, "the same pre-hook header reuses the socket, a changed one redials")
		require.Equal(t, "a", handshakes[0].Get("X-Plugin"))
		require.Equal(t, "b", handshakes[1].Get("X-Plugin"))
	})

	t.Run("a header only a pre-hook writes takes a private socket", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		conn := h.dial(http.Header{})
		defer conn.Close()
		h.plugin.extra.Store("a")
		responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, ""))
		h.plugin.extra.Store("b")
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ := up.snapshot()
		// The first turn checks a pooled socket out before the pre-hooks, as v2.10.0 does, and hands
		// it back unused once the pre-hook header makes the turn private.
		require.Len(t, handshakes, 3, "with no list and no x-bf-eh headers, a pre-hook header still decides private, and a changed one redials")
		require.Empty(t, handshakes[0].Get("X-Plugin"), "the optimistic pooled checkout carries no client header")
		require.Equal(t, "a", handshakes[1].Get("X-Plugin"))
		require.Equal(t, "b", handshakes[2].Get("X-Plugin"))
	})

	t.Run("a list removed while a pre-hook adds a header stays private", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		h.plugin.extra.Store("a")
		responseID(t, h.turn(conn, ""))
		h.reload(func(a *pinTestAccount) { a.forward = nil })
		responseID(t, h.turn(conn, ""))
		h.plugin.extra.Store("b")
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 3, "each change redials; a pooled pin would have kept the stale X-Plugin")
		require.Equal(t, "client", handshakes[0].Get("X-Team-Id"))
		require.Empty(t, handshakes[1].Get("X-Team-Id"), "the removed list forwards nothing")
		require.Equal(t, "a", handshakes[1].Get("X-Plugin"))
		require.Equal(t, "b", handshakes[2].Get("X-Plugin"))
	})

	t.Run("two sessions never share a private socket", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		a := h.dial(http.Header{"X-Team-Id": {"a"}})
		defer a.Close()
		b := h.dial(http.Header{"X-Team-Id": {"b"}})
		defer b.Close()
		a1, b1 := responseID(t, h.turn(a, "")), responseID(t, h.turn(b, ""))
		a2, b2 := responseID(t, h.turn(a, a1)), responseID(t, h.turn(b, b1))
		conn := func(id string) string { return strings.Split(id, "_")[1] }
		require.Equal(t, conn(a1), conn(a2), "session a stays on its socket")
		require.Equal(t, conn(b1), conn(b2), "session b stays on its socket")
		require.NotEqual(t, conn(a1), conn(b1), "the sessions never share a socket")
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2)
	})

	t.Run("a refused turn writes nothing upstream and keeps the pin", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		first := responseID(t, h.turn(conn, ""))
		h.plugin.refuse.Store(true)
		require.Contains(t, h.turn(conn, ""), "budget exceeded")
		_, messages, _ := up.snapshot()
		require.Equal(t, 1, messages, "the refused turn wrote nothing upstream")
		h.plugin.refuse.Store(false)
		responseID(t, h.turn(conn, first))
		handshakes, messages, _ := up.snapshot()
		require.Len(t, handshakes, 1, "the pin survived the refused turn")
		require.Equal(t, 2, messages)
	})

	t.Run("x-bf-eh session pins its socket and dials after admission", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		conn := h.dial(http.Header{"X-Bf-Eh-X-Trace": {"t1"}})
		defer conn.Close()
		h.plugin.refuse.Store(true)
		require.Contains(t, h.turn(conn, ""), "budget exceeded")
		handshakes, _, _ := up.snapshot()
		require.Empty(t, handshakes, "a refused turn must not dial with the client's headers")
		h.plugin.refuse.Store(false)
		first := responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, first))
		handshakes, _, _ = up.snapshot()
		require.Len(t, handshakes, 1)
		require.Equal(t, "t1", handshakes[0].Get("X-Trace"))
	})

	// requireRedial runs two turns, applies change, runs two more and returns the two handshakes:
	// one socket before the change and one after it, each reused.
	requireRedial := func(t *testing.T, h *pinHarness, up *pinUpstream, conn *websocket.Conn, change func()) (before, after http.Header) {
		t.Helper()
		responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, ""))
		change()
		responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2, "the change redials once and the new socket is reused")
		return handshakes[0], handshakes[1]
	}

	t.Run("a global denylist change between turns redials without the denied header", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id", "x-org-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}, "X-Org-Id": {"org"}})
		defer conn.Close()
		before, after := requireRedial(t, h, up, conn, func() {
			h.store.deny.Store(lib.NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-org-id"}}))
		})
		require.Equal(t, "org", before.Get("X-Org-Id"))
		require.Empty(t, after.Get("X-Org-Id"), "the denied header is gone from the redial")
		require.Equal(t, "client", after.Get("X-Team-Id"))
	})

	t.Run("an MCP allowlist change between turns redials", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-*"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		before, after := requireRedial(t, h, up, conn, func() { h.store.mcp.Store(&schemas.WhiteList{"x-team-id"}) })
		require.Equal(t, "client", before.Get("X-Team-Id"))
		require.Empty(t, after.Get("X-Team-Id"), "a header an MCP client names forwards only on an exact entry")
	})

	t.Run("a pre-hook that changes a forwarded value redials", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		before, after := requireRedial(t, h, up, conn, func() { h.plugin.forward.Store("plugin") })
		require.Equal(t, "client", before.Get("X-Team-Id"))
		require.Equal(t, "plugin", after.Get("X-Team-Id"))
	})

	t.Run("a refreshed credential under the same key ID keeps the socket", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		first := responseID(t, h.turn(conn, ""))
		h.account.set(func(a *pinTestAccount) { a.secret = "sk-refreshed" })
		second := h.turn(conn, first)
		require.NotContains(t, second, "previous_response_not_found", "a refreshed token must not break the unstored chain")
		responseID(t, second)
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 1, "the provider's own credential headers are not part of the pin")
		require.Equal(t, "Bearer sk-k1", handshakes[0].Get("Authorization"))
	})

	t.Run("removing the list does not dial before the pre-hooks admit the turn", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		responseID(t, h.turn(conn, ""))
		h.reload(func(a *pinTestAccount) { a.forward = nil })
		h.plugin.refuse.Store(true)
		require.Contains(t, h.turn(conn, ""), "budget exceeded")
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 1, "a refused turn dials nothing")
		h.plugin.refuse.Store(false)
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ = up.snapshot()
		require.Len(t, handshakes, 2, "the admitted turn redials")
		require.Empty(t, handshakes[1].Get("X-Team-Id"), "a provider without a list forwards nothing")
	})

	t.Run("a refused turn of a pooled session keeps its checkout pinned, as v2.10.0 does", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		conn := h.dial(nil)
		defer conn.Close()
		h.plugin.refuse.Store(true)
		require.Contains(t, h.turn(conn, ""), "budget exceeded")
		handshakes, messages, _ := up.snapshot()
		require.Len(t, handshakes, 1, "the pooled checkout runs before the pre-hooks")
		require.Zero(t, messages, "a refused turn writes nothing upstream")
		h.plugin.refuse.Store(false)
		first := responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, first))
		handshakes, _, _ = up.snapshot()
		require.Len(t, handshakes, 1, "the admitted turns reuse the pinned checkout")
	})

	t.Run("a pooled checkout that fails after admission closes the native attempt", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		conn := h.dial(nil)
		defer conn.Close()
		h.plugin.extra.Store("a")
		responseID(t, h.turn(conn, "")) // the session now holds a private pin
		h.plugin.extra.Store("")
		h.pool.Close() // so the post-admission pooled checkout that replaces it fails
		responseID(t, h.turn(conn, ""))
		require.Contains(t, h.plugin.postErrors(), "failed to get upstream websocket",
			"the admitted native attempt gets its post-hook with the checkout failure before the bridge")
		_, _, bridged := up.snapshot()
		require.Len(t, bridged, 1, "the turn is served by the HTTP bridge")
	})

	t.Run("the serving generation decides the checkout while the capture union lags", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 10)
		h.handler.config.Providers[schemas.OpenAI] = configstore.ProviderConfig{NetworkConfig: &schemas.NetworkConfig{}}
		h.handler.config.RebuildProviderForwardMatcher()
		require.Nil(t, h.handler.config.GetProviderForwardMatcher())
		conn := h.dial(http.Header{"X-Team-Id": {"client"}})
		defer conn.Close()
		responseID(t, h.turn(conn, ""))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 1)
		require.Equal(t, "client", handshakes[0].Get("X-Team-Id"))
	})

	t.Run("regression: a session without forwarded headers pools and pins as before", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		conn := h.dial(nil)
		defer conn.Close()
		first := responseID(t, h.turn(conn, ""))
		responseID(t, h.turn(conn, first))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 1)
		require.Empty(t, handshakes[0].Get("X-Team-Id"))
	})
}

// TestResponsesWSCloseReleasesPinnedSlotsOnce pins that shutting the handler down while sessions
// hold a pinned upstream (private or pooled) releases each slot through the pool exactly once:
// session shutdown owns the release, whether the handler or the client ends the session first.
func TestResponsesWSCloseReleasesPinnedSlotsOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		forward []string
	}{{"private pin", []string{"x-team-id"}}, {"pooled pin", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			up := newPinUpstream(t)
			h := newPinHarness(t, up.srv.URL, tc.forward, 1)
			conn := h.dial(http.Header{"X-Team-Id": {"client"}})
			responseID(t, h.turn(conn, ""))
			h.handler.Close()
			h.requireOnePoolSlot(conn, up.wsURL())
		})
	}
}

// TestResponsesWSPrivatePinReleasesItsSlotOnce drives each exit that ends a native turn on a
// session holding a private pin and proves, after the session ends, that the pool holds its one
// slot exactly once again: no exit leaks it and none releases it twice.
func TestResponsesWSPrivatePinReleasesItsSlotOnce(t *testing.T) {
	for _, mode := range []string{"", "close_after_read", "encrypted_refusal", "stall", "refuse_redial"} {
		name := mode
		if name == "" {
			name = "normal session end"
		}
		t.Run(name, func(t *testing.T) {
			up := newPinUpstream(t)
			up2 := newPinUpstream(t)
			h := newPinHarness(t, up.srv.URL, []string{"x-team-id"}, 1)
			conn := h.dial(http.Header{"X-Team-Id": {"client"}})
			responseID(t, h.turn(conn, ""))
			switch mode {
			case "":
			case "refuse_redial":
				up2.mode.Store("refuse_upgrade")
				h.reload(func(a *pinTestAccount) { a.baseURL = up2.srv.URL })
				h.turn(conn, "")
			default:
				up.mode.Store(mode)
				h.turn(conn, "")
			}
			h.requireOnePoolSlot(conn, up.wsURL())
		})
	}
}

// TestResponsesWSFeatureOffCheckoutMatchesV2100 pins the pooled checkout order of a session with no
// forward_headers list, no x-bf-eh headers and no private pin: the checkout runs before the
// pre-hooks, as in v2.10.0, so a failed checkout falls back to the HTTP bridge before any hook
// runs (one billable pre-hook pass, the bridge's). When a pre-hook then adds a header, the pooled
// checkout is discarded unused (never idled, so another caller cannot borrow a socket that
// authenticated with this caller's key, and its slot fits the private socket) and the turn dials
// privately. A session that holds a private pin checks nothing out before admission, so a refused
// turn keeps its pin.
func TestResponsesWSFeatureOffCheckoutMatchesV2100(t *testing.T) {
	turnDirect := func(t *testing.T, h *pinHarness, session *bfws.Session) bool {
		ctx, cancel := createBifrostContextFromHeaders(h.handler.handlerStore, &sessionHeaders{headers: map[string][]string{}})
		defer cancel()
		req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-realtime", Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}}}
		return h.handler.tryNativeWSUpstream(session, ctx, req, []byte(`{"type":"response.create","model":"gpt-realtime","input":"hi"}`))
	}
	newSession := func(t *testing.T) *bfws.Session {
		clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upgrader := newWSTestUpgrader()
			c, err := upgrader.Upgrade(w, r, nil)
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
		t.Cleanup(clientSrv.Close)
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
		require.NoError(t, err)
		session := bfws.NewSession(clientConn)
		t.Cleanup(session.Close)
		return session
	}

	t.Run("a failed pooled checkout falls back before any hook runs", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		h.pool.Close() // every checkout now fails
		require.False(t, turnDirect(t, h, newSession(t)), "the turn falls back to the HTTP bridge")
		require.Zero(t, h.plugin.preCalls.Load(), "no pre-hook runs before the bridge, so the bridge's pass is the only one")
		require.Empty(t, h.plugin.postErrors(), "no native attempt was opened, so no post-hook closes one")
	})

	turnAs := func(t *testing.T, h *pinHarness, session *bfws.Session, providerKey string) bool {
		ctx, cancel := createBifrostContextFromHeaders(h.handler.handlerStore, &sessionHeaders{
			authorization: "Bearer " + providerKey, headers: map[string][]string{"x-bf-direct-key": {"true"}},
		})
		defer cancel()
		req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-realtime", Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}}}
		return h.handler.tryNativeWSUpstream(session, ctx, req, []byte(`{"type":"response.create","model":"gpt-realtime","input":"hi"}`))
	}

	// Every direct key has the same key ID, so a socket left idle under one caller's key would be
	// borrowed by the next caller with another key. The unused checkout is discarded, never idled.
	t.Run("an unused checkout under one caller's direct key never reaches another caller", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 4)
		h.store.allowDirectKeys = true
		h.plugin.extra.Store("a")
		require.True(t, turnAs(t, h, newSession(t), "sk-caller-a"))
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2)
		require.Equal(t, "Bearer sk-caller-a", handshakes[0].Get("Authorization"), "the speculative checkout authenticated with caller A's key")
		h.plugin.extra.Store("")
		session := newSession(t)
		require.True(t, turnAs(t, h, session, "sk-caller-b"))
		handshakes, _, _ = up.snapshot()
		require.Len(t, handshakes, 3, "caller B dialed its own socket instead of borrowing caller A's")
		require.Equal(t, "Bearer sk-caller-b", handshakes[2].Get("Authorization"))
	})

	// The unused checkout gives its capacity slot back, so a pool with one slot still fits the
	// private socket the turn needs.
	t.Run("an unused checkout frees its slot for the private socket", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 1)
		session := newSession(t)
		h.plugin.extra.Store("a")
		require.True(t, turnDirect(t, h, session), "the turn stays native on a one-slot pool")
		pinned := session.Upstream()
		require.NotNil(t, pinned)
		require.True(t, pinned.FreshOnly(), "on the private socket")
		require.Empty(t, h.plugin.postErrors(), "no attempt was abandoned")
	})

	t.Run("a pre-hook header discards the pooled checkout unused", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 2)
		session := newSession(t)
		h.plugin.extra.Store("a")
		require.True(t, turnDirect(t, h, session), "the turn stays native")
		pinned := session.Upstream()
		require.NotNil(t, pinned)
		require.True(t, pinned.FreshOnly(), "the pre-hook header makes the turn private")
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2)
		require.Empty(t, handshakes[0].Get("X-Plugin"), "the pooled checkout carried no client header")
		require.Equal(t, "a", handshakes[1].Get("X-Plugin"))
		require.Empty(t, h.plugin.postErrors(), "no attempt was abandoned")
		again, err := h.pool.Get(bfws.PoolKey{Provider: schemas.OpenAI, KeyID: "k1", Endpoint: up.wsURL()}, nil, nil)
		require.NoError(t, err)
		defer h.pool.Discard(again)
		handshakes, _, _ = up.snapshot()
		require.Len(t, handshakes, 3, "the unused pooled socket was discarded, never left idle for another turn")
	})

	t.Run("a refused turn keeps the session's private pin", func(t *testing.T) {
		up := newPinUpstream(t)
		h := newPinHarness(t, up.srv.URL, nil, 10)
		session := newSession(t)
		h.plugin.extra.Store("a")
		require.True(t, turnDirect(t, h, session))
		pinned := session.Upstream()
		require.NotNil(t, pinned)
		require.True(t, pinned.FreshOnly())
		h.plugin.extra.Store("")
		h.plugin.refuse.Store(true)
		require.True(t, turnDirect(t, h, session), "a refused turn is answered on the session")
		require.Same(t, pinned, session.Upstream(), "a refused turn leaves the private pin in place")
		require.False(t, pinned.IsClosed(), "and open")
		handshakes, _, _ := up.snapshot()
		require.Len(t, handshakes, 2, "the refused turn checked nothing out")
	})
}

// BenchmarkResponsesTurnUpstreamSetup measures one native Responses WebSocket turn through
// tryNativeWSUpstream against a local upstream, for a provider with no forward_headers list (the
// pooled pin is reused), for the first turn of a session to a provider with a list (a fresh-only
// dial with the handshake headers built: the cost every such turn paid before the session pin),
// and for a later turn of that session (the private pin is reused: no dial; the handshake headers
// are built and compared). In the first-turn case the upstream closes each connection after its
// reply and the benchmark waits for that close, untimed, before releasing the connection: the
// gateway then closes passively and keeps no ephemeral port in TIME_WAIT, so -count 10 does not
// exhaust the local port range.
func BenchmarkResponsesTurnUpstreamSetup(b *testing.B) {
	for _, tc := range []struct {
		name     string
		forward  []string
		newEvery bool // a new session per turn, so every turn is a first turn
	}{
		{"no_list", nil, false},
		{"list_first_turn", []string{"x-team-id"}, true},
		{"list_reused_turn", []string{"x-team-id"}, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			up := newPinUpstream(b)
			if tc.newEvery {
				up.mode.Store("close_after_reply")
			}
			h := newPinHarness(b, up.srv.URL, tc.forward, 1000)
			clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrader := newWSTestUpgrader()
				c, err := upgrader.Upgrade(w, r, nil)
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
			clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
			require.NoError(b, err)
			defer clientConn.Close()
			setup := &sessionHeaders{headers: map[string][]string{"x-team-id": {"client"}}}
			event := []byte(`{"type":"response.create","model":"gpt-realtime","input":"hi"}`)
			req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-realtime", Input: []schemas.ResponsesMessage{{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}}}
			session := bfws.NewSession(clientConn)
			release := func(s *bfws.Session) {
				if pinned := s.TakeUpstream(); pinned != nil {
					if tc.newEvery {
						for !pinned.IsClosed() {
							if _, _, err := pinned.ReadMessage(); err != nil {
								break
							}
						}
					}
					h.pool.Discard(pinned)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if tc.newEvery {
					b.StopTimer()
					release(session)
					session = bfws.NewSession(clientConn)
					b.StartTimer()
				}
				ctx, cancel := createBifrostContextFromHeaders(h.handler.handlerStore, setup)
				if !h.handler.tryNativeWSUpstream(session, ctx, req, event) {
					b.Fatal("the turn fell back to the HTTP bridge")
				}
				cancel()
			}
			b.StopTimer()
			release(session)
		})
	}
}
