package bifrost

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestPassthroughRouteAllowed(t *testing.T) {
	post := func(path string) *schemas.BifrostPassthroughRequest {
		return &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: path}
	}
	chatPlusFiles := &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodPost}, Path: "/v1/chat/completions"},
		{Methods: []string{http.MethodGet}, Path: "/v1/files/*"},
	}}
	genAIVersioned := &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{{Path: "/v1beta/models/*:generateContent"}}}
	// The transport skipped key selection: the request is sent on the caller's own credential.
	callerCredential := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	callerCredential.SetValue(schemas.BifrostContextKeySkipKeySelection, true)

	// codex is a ChatGPT Codex call as the transport builds it, with the caller's ChatGPT token.
	codex := func(method, path string, extra ...string) *schemas.BifrostPassthroughRequest {
		headers := map[string]string{"authorization": "Bearer chatgpt-token"}
		for i := 0; i+1 < len(extra); i += 2 {
			headers[extra[i]] = extra[i+1]
		}
		return &schemas.BifrostPassthroughRequest{Method: method, Path: path, UpstreamURL: schemas.ChatGPTUpstreamURL, SafeHeaders: headers}
	}
	noCredential := codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath)
	delete(noCredential.SafeHeaders, "authorization")

	for _, tc := range []struct {
		name   string
		policy *schemas.PassthroughPolicy
		req    *schemas.BifrostPassthroughRequest
		want   bool
	}{
		{"nil policy forwards every route", nil, &schemas.BifrostPassthroughRequest{Method: http.MethodDelete, Path: "/v1/files/f1"}, true},
		{"empty policy forwards nothing", &schemas.PassthroughPolicy{}, post("/v1/chat/completions"), false},
		{"first rule allows its route", chatPlusFiles, post("/v1/chat/completions"), true},
		{"later rule allows its route", chatPlusFiles, &schemas.BifrostPassthroughRequest{Method: http.MethodGet, Path: "/v1/files/f1"}, true},
		{"unlisted route refused", chatPlusFiles, post("/v1/files"), false},
		{"rule keeps its method limit", chatPlusFiles, &schemas.BifrostPassthroughRequest{Method: http.MethodDelete, Path: "/v1/files/f1"}, false},
		{"genai rule includes the version segment", genAIVersioned, &schemas.BifrostPassthroughRequest{Method: http.MethodPost, APIVersion: "v1beta", Path: "/models/m:generateContent"}, true},
		{"genai rule refuses another version", genAIVersioned, &schemas.BifrostPassthroughRequest{Method: http.MethodPost, APIVersion: "v1", Path: "/models/m:generateContent"}, false},
		{"codex surface on the caller's credential is not governed", &schemas.PassthroughPolicy{}, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath), true},
		{"codex models on the caller's credential is not governed", &schemas.PassthroughPolicy{}, codex(http.MethodGet, schemas.ChatGPTCodexModelsPath), true},
		{"another chatgpt route is governed", &schemas.PassthroughPolicy{}, codex(http.MethodGet, "/backend-api/conversations"), false},
		{"another host is governed", &schemas.PassthroughPolicy{}, &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: schemas.ChatGPTCodexResponsesPath, UpstreamURL: "https://example.com", SafeHeaders: map[string]string{"authorization": "Bearer chatgpt-token"}}, false},
		// The exemption is the same trust check the default uses: the whole path and exact method of
		// a Codex operation, no method override and the caller's ChatGPT token actually sent.
		{"unrooted look-alike of a codex path is governed", &schemas.PassthroughPolicy{}, codex(http.MethodPost, "x"+schemas.ChatGPTCodexResponsesPath[1:]), false},
		{"codex path with a suffix is governed", &schemas.PassthroughPolicy{}, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath+"/compact"), false},
		{"codex route with a method override is governed", &schemas.PassthroughPolicy{}, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath, "X-HTTP-Method-Override", "DELETE"), false},
		{"codex route without the caller's credential is governed", &schemas.PassthroughPolicy{}, noCredential, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := passthroughRouteAllowed(callerCredential, schemas.OpenAI, tc.policy, tc.req); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// A refused route is answered by the worker before key acquisition, so the upstream never sees it,
// while an allowed route and a provider without a policy are forwarded unchanged.
func TestPassthroughPolicyRefusesBeforeUpstream(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	takeHits := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := hits
		hits = nil
		return got
	}

	const restricted schemas.ModelProvider = "sidecar-restricted"
	const open schemas.ModelProvider = "sidecar-open"
	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{restricted, open} {
		account.AddProviderWithBaseURL(provider, 2, 16, upstream.URL)
		account.SetCustomProviderConfig(provider, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
		account.SetKeysForProvider(provider, []schemas.Key{scenarioKey(string(provider), 1)})
	}
	account.mu.Lock()
	account.configs[restricted].NetworkConfig.MaxRetries = 0
	account.configs[open].NetworkConfig.MaxRetries = 0
	account.configs[restricted].Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodPost}, Path: "/v1/models/*/predict"},
	}}
	account.mu.Unlock()
	client := scenarioClient(t, account, nil, nil)

	send := func(provider schemas.ModelProvider, method, path string) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		return client.Passthrough(ctx, provider, &schemas.BifrostPassthroughRequest{Method: method, Path: path, Body: []byte(`{}`), SafeHeaders: map[string]string{}})
	}

	resp, err := send(restricted, http.MethodPost, "/v1/models/m1/predict")
	if err != nil {
		t.Fatalf("allowed route refused: %s", err.GetErrorString())
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed route status %d, want 200", resp.StatusCode)
	}
	if got := takeHits(); len(got) != 1 || got[0] != "POST /v1/models/m1/predict" {
		t.Fatalf("upstream hits %v, want the allowed route once", got)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/models/m1/predict"},
		{http.MethodPost, "/v1/files"},
		{http.MethodPost, "/v1/models/m1/predict/extra"},
	} {
		_, err := send(restricted, tc.method, tc.path)
		if err == nil {
			t.Fatalf("%s %s: want refused", tc.method, tc.path)
		}
		if err.StatusCode == nil || *err.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s: status %v, want 403", tc.method, tc.path, err.StatusCode)
		}
		if err.Error == nil || err.Error.Code == nil || *err.Error.Code != "passthrough_route_not_allowed" {
			t.Fatalf("%s %s: error %+v, want code passthrough_route_not_allowed", tc.method, tc.path, err.Error)
		}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, err := client.PassthroughStream(ctx, restricted, &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: "/v1/files", Body: []byte(`{}`), SafeHeaders: map[string]string{}}); err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusForbidden {
		t.Fatalf("stream to a refused route: got %+v, want 403", err)
	}
	if got := takeHits(); len(got) != 0 {
		t.Fatalf("refused routes reached the upstream: %v", got)
	}

	if _, err := send(open, http.MethodDelete, "/v1/files/f1"); err != nil {
		t.Fatalf("provider without a policy refused a route: %s", err.GetErrorString())
	}
	if got := takeHits(); len(got) != 1 || got[0] != "DELETE /v1/files/f1" {
		t.Fatalf("upstream hits %v, want the unrestricted route once", got)
	}
}

// The policy runs once per passthrough attempt. Only the provider's few rules are walked;
// it must not allocate.
func BenchmarkPassthroughRouteAllowed(b *testing.B) {
	policy := &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodPost}, Path: "/v1/chat/completions"},
		{Methods: []string{http.MethodGet, http.MethodDelete}, Path: "/v1/files/*"},
		{Path: "/v1/batches/**"},
	}}
	cases := map[string]*schemas.BifrostPassthroughRequest{
		"exact":    {Method: http.MethodPost, Path: "/v1/chat/completions"},
		"path":     {Method: http.MethodPost, Path: "/v1/batches/b1/cancel"},
		"refused":  {Method: http.MethodPost, Path: "/v1/fine_tuning/jobs"},
		"genai":    {Method: http.MethodPost, APIVersion: "v1beta", Path: "/models/gemini-2.5-flash:generateContent"},
		"nil-rule": {Method: http.MethodPost, Path: "/v1/chat/completions"},
	}
	for name, req := range cases {
		p := policy
		if name == "nil-rule" {
			p = nil
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				passthroughRouteAllowed(nil, schemas.OpenAI, p, req)
			}
		})
	}
}

// passthroughDefaultUpstream records the method and path of every request that reaches it (and a
// method override header it received), so a test can tell a route the worker refused from one the
// provider forwarded, and see the operation the upstream would run.
type passthroughDefaultUpstream struct {
	mu   sync.Mutex
	hits []string
	srv  *httptest.Server
}

// newPassthroughDefaultUpstream starts the recording upstream and stops it when the test ends.
func newPassthroughDefaultUpstream(t *testing.T) *passthroughDefaultUpstream {
	t.Helper()
	u := &passthroughDefaultUpstream{}
	u.srv = httptest.NewServer(u.handler())
	t.Cleanup(u.srv.Close)
	return u
}

// newPassthroughDefaultTLSUpstream starts the recording upstream over TLS, for a provider that
// always dials https (Bedrock), and stops it when the test ends. caPEM trusts its certificate.
func newPassthroughDefaultTLSUpstream(t *testing.T) (u *passthroughDefaultUpstream, caPEM string) {
	t.Helper()
	u = &passthroughDefaultUpstream{}
	u.srv = httptest.NewTLSServer(u.handler())
	t.Cleanup(u.srv.Close)
	return u, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: u.srv.Certificate().Raw}))
}

// handler records each request's method and path and answers {"ok":true}.
func (u *passthroughDefaultUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		hit := r.Method + " " + r.URL.Path
		if override := r.Header.Get("X-HTTP-Method-Override"); override != "" {
			hit += " override=" + override
		}
		u.hits = append(u.hits, hit)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

// take returns the hits recorded since the last call and clears them.
func (u *passthroughDefaultUpstream) take() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	got := u.hits
	u.hits = nil
	return got
}

// passthroughDefaultSidecar is a custom provider wrapping OpenAI whose operator opted in with an
// explicit policy that lists a management route.
const passthroughDefaultSidecar schemas.ModelProvider = "vk-default-sidecar"

// passthroughDefaultOpenSidecar is a custom provider with no passthrough policy, which the SDK
// reaches on every route at its configured destination.
const passthroughDefaultOpenSidecar schemas.ModelProvider = "vk-default-open-sidecar"

// passthroughDefaultClient starts core with built-in OpenAI, Anthropic and Gemini providers that
// have no passthrough policy, plus the opted-in custom sidecar, all pointed at the upstream.
// policies overrides the policy of a built-in provider.
func passthroughDefaultClient(t *testing.T, u *passthroughDefaultUpstream, policies map[schemas.ModelProvider]*schemas.PassthroughPolicy) *Bifrost {
	t.Helper()
	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini, passthroughDefaultSidecar, passthroughDefaultOpenSidecar} {
		account.AddProviderWithBaseURL(provider, 2, 16, u.srv.URL)
		account.SetKeysForProvider(provider, []schemas.Key{scenarioKey(string(provider), 1)})
	}
	account.SetCustomProviderConfig(passthroughDefaultSidecar, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.SetCustomProviderConfig(passthroughDefaultOpenSidecar, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.mu.Lock()
	for provider, config := range account.configs {
		config.NetworkConfig.MaxRetries = 0
		config.Passthrough = policies[provider]
	}
	account.configs[passthroughDefaultSidecar].Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodGet}, Path: "/v1/files"},
	}}
	account.mu.Unlock()
	return scenarioClient(t, account, nil, nil)
}

// virtualKeyCaller is the context of a request made with a virtual key: the settled grant names
// the key and the transport recorded the presented value.
func virtualKeyCaller() *schemas.BifrostContext {
	ctx := attributed(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "vk-passthrough", "")
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-vk-passthrough")
	return ctx
}

// passthroughDefaultCase is one passthrough call and whether it must reach the upstream.
type passthroughDefaultCase struct {
	provider   schemas.ModelProvider
	method     string
	apiVersion string
	path       string
	upstream   string            // URL the fake host is reached at; empty uses the provider's base URL
	body       string            // request body; empty sends {}
	headers    map[string]string // caller headers forwarded upstream (SafeHeaders)
	wantHit    string            // method and path the upstream must see; empty means refused with 403
	// wantProviderError is for a provider whose host cannot be faked (Vertex) or that refuses the
	// call itself (Bedrock, SageMaker): the call must pass the gate, reach the provider and fail
	// there with an error containing this text, with nothing sent to the recording upstream.
	wantProviderError string
}

// sendPassthroughDefault sends c on ctx, streaming when stream is set, and checks the outcome:
// either exactly wantHit reached the upstream, or the worker refused it with 403
// passthrough_route_not_allowed and nothing reached the upstream.
func sendPassthroughDefault(t *testing.T, client *Bifrost, u *passthroughDefaultUpstream, ctx *schemas.BifrostContext, c passthroughDefaultCase, stream bool) {
	t.Helper()
	req := &schemas.BifrostPassthroughRequest{
		Method:      c.method,
		APIVersion:  c.apiVersion,
		Path:        c.path,
		UpstreamURL: c.upstream,
		Body:        []byte(`{}`),
		SafeHeaders: map[string]string{},
	}
	for name, value := range c.headers {
		req.SafeHeaders[name] = value
	}
	if c.body != "" {
		req.Body = []byte(c.body)
	}
	var bifrostErr *schemas.BifrostError
	var streamBody strings.Builder
	var streamStatus int
	var streamChunkErr *schemas.BifrostError
	if stream {
		var ch chan *schemas.BifrostStreamChunk
		ch, bifrostErr = client.PassthroughStream(ctx, c.provider, req)
		if ch != nil {
			for chunk := range ch {
				if chunk == nil {
					continue
				}
				if chunk.BifrostError != nil && streamChunkErr == nil {
					streamChunkErr = chunk.BifrostError
				}
				if chunk.BifrostPassthroughResponse != nil {
					if chunk.BifrostPassthroughResponse.StatusCode != 0 && streamStatus == 0 {
						streamStatus = chunk.BifrostPassthroughResponse.StatusCode
					}
					streamBody.Write(chunk.BifrostPassthroughResponse.Body)
				}
			}
		}
	} else {
		_, bifrostErr = client.Passthrough(ctx, c.provider, req)
	}
	got := u.take()
	if c.wantProviderError != "" {
		if bifrostErr == nil {
			t.Fatalf("%s %s %s: succeeded (upstream saw %v), want the provider error %q", c.provider, c.method, c.path, got, c.wantProviderError)
		}
		if bifrostErr.Error != nil && bifrostErr.Error.Code != nil && *bifrostErr.Error.Code == "passthrough_route_not_allowed" {
			t.Fatalf("%s %s %s: refused by the passthrough default (%s), want it to reach the provider", c.provider, c.method, c.path, bifrostErr.GetErrorString())
		}
		msg := bifrostErr.GetErrorString()
		if bifrostErr.Error != nil && bifrostErr.Error.Error != nil {
			msg += ": " + bifrostErr.Error.Error.Error()
		}
		if !strings.Contains(msg, c.wantProviderError) {
			t.Fatalf("%s %s %s: error %q, want the provider error %q", c.provider, c.method, c.path, msg, c.wantProviderError)
		}
		if len(got) != 0 {
			t.Fatalf("%s %s %s: the recording upstream saw %v, want nothing", c.provider, c.method, c.path, got)
		}
		return
	}
	if c.wantHit == "" {
		if bifrostErr == nil {
			t.Fatalf("%s %s %s: forwarded (upstream saw %v), want refused with 403", c.provider, c.method, c.path, got)
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s %s: status %v (%s), want 403", c.provider, c.method, c.path, bifrostErr.StatusCode, bifrostErr.GetErrorString())
		}
		if bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "passthrough_route_not_allowed" {
			t.Fatalf("%s %s %s: error %+v, want code passthrough_route_not_allowed", c.provider, c.method, c.path, bifrostErr.Error)
		}
		if len(got) != 0 {
			t.Fatalf("%s %s %s: refused route reached the upstream: %v", c.provider, c.method, c.path, got)
		}
		return
	}
	if bifrostErr != nil {
		t.Fatalf("%s %s %s: refused (%s), want forwarded", c.provider, c.method, c.path, bifrostErr.GetErrorString())
	}
	if len(got) != 1 || got[0] != c.wantHit {
		t.Fatalf("%s %s %s: upstream saw %v, want exactly [%s]", c.provider, c.method, c.path, got, c.wantHit)
	}
	if stream {
		// An allowed stream must also deliver the upstream's answer: a read failure after the
		// headers arrives as an error chunk, not as the synchronous error checked above.
		if streamChunkErr != nil {
			t.Fatalf("%s %s %s: stream carried an error chunk (%s), want the upstream response", c.provider, c.method, c.path, streamChunkErr.GetErrorString())
		}
		if streamStatus != http.StatusOK || !strings.Contains(streamBody.String(), `{"ok":true}`) {
			t.Fatalf("%s %s %s: stream status %d body %q, want 200 with the upstream body", c.provider, c.method, c.path, streamStatus, streamBody.String())
		}
	}
}

// passthroughKeepsOpenSidecar is a custom provider with no passthrough policy, used only by
// TestPassthroughVirtualKeyDefaultKeepsAnswersOutsideItsScope.
const passthroughKeepsOpenSidecar schemas.ModelProvider = "vk-keeps-open-sidecar"

// passthroughKeepsClient starts core with built-in OpenAI (no policy), Anthropic (an empty
// policy) and Gemini (a GET /v1beta/files policy), the opted-in custom sidecar and a custom
// provider with no policy, all pointed at the upstream.
func passthroughKeepsClient(t *testing.T, u *passthroughDefaultUpstream) *Bifrost {
	t.Helper()
	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini, passthroughDefaultSidecar, passthroughKeepsOpenSidecar} {
		account.AddProviderWithBaseURL(provider, 2, 16, u.srv.URL)
		account.SetKeysForProvider(provider, []schemas.Key{scenarioKey(string(provider), 1)})
	}
	account.SetCustomProviderConfig(passthroughDefaultSidecar, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.SetCustomProviderConfig(passthroughKeepsOpenSidecar, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.mu.Lock()
	for _, config := range account.configs {
		config.NetworkConfig.MaxRetries = 0
	}
	account.configs[schemas.Anthropic].Passthrough = &schemas.PassthroughPolicy{}
	account.configs[schemas.Gemini].Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodGet}, Path: "/v1beta/files"},
	}}
	account.configs[passthroughDefaultSidecar].Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{http.MethodGet}, Path: "/v1/files"},
	}}
	account.mu.Unlock()
	return scenarioClient(t, account, nil, nil)
}

// The default changes only what a virtual key reaches on a built-in provider with no policy. Every
// other answer stays as it was, buffered and streaming: callers that are not virtual keys keep
// every route (also on their own upstream, with a method override, or with key selection
// skipped), a custom provider with no policy keeps a virtual key's management calls, and explicit
// policies answer each caller as before.
func TestPassthroughVirtualKeyDefaultKeepsAnswersOutsideItsScope(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughKeepsClient(t, u)
	anonymous := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	userSession := func() *schemas.BifrostContext {
		return attributed(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "", "user-1")
	}
	anonymousOwnCredential := func() *schemas.BifrostContext {
		ctx := anonymous()
		ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
		return ctx
	}
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			ctx  func() *schemas.BifrostContext
			c    passthroughDefaultCase
		}{
			{"anonymous caller keeps batches", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/batches", wantHit: "POST /v1/batches"}},
			{"anonymous caller keeps its own upstream without a policy", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files", upstream: u.srv.URL, wantHit: "GET /v1/files"}},
			{"anonymous caller keeps a method override without a policy", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/files", headers: map[string]string{"x-http-method-override": "DELETE"}, wantHit: "POST /v1/files override=DELETE"}},
			{"anonymous caller on its own credential keeps chat", anonymousOwnCredential, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", headers: map[string]string{"authorization": "Bearer caller"}, wantHit: "POST /v1/chat/completions"}},
			{"user session keeps fine-tuning", userSession, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/fine_tuning/jobs", wantHit: "POST /v1/fine_tuning/jobs"}},
			{"anonymous caller keeps a custom provider's management route", anonymous, passthroughDefaultCase{provider: passthroughKeepsOpenSidecar, method: http.MethodDelete, path: "/v1/files/file-1", wantHit: "DELETE /v1/files/file-1"}},
			{"virtual key keeps a custom provider's management route", virtualKeyCaller, passthroughDefaultCase{provider: passthroughKeepsOpenSidecar, method: http.MethodDelete, path: "/v1/files/file-1", wantHit: "DELETE /v1/files/file-1"}},
			{"virtual key keeps a custom provider's batches", virtualKeyCaller, passthroughDefaultCase{provider: passthroughKeepsOpenSidecar, method: http.MethodPost, path: "/v1/batches", wantHit: "POST /v1/batches"}},
			{"explicit policy forwards its listed route to anonymous", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", wantHit: "GET /files"}},
			{"explicit policy forwards anonymous on its own upstream", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", upstream: u.srv.URL, wantHit: "GET /files"}},
			{"explicit policy refuses an unlisted route to anonymous", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodDelete, apiVersion: "v1beta", path: "/files/f-1"}},
			{"empty policy refuses inference to a user session", userSession, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages"}},
			{"opted-in custom provider refuses an unlisted route to anonymous", anonymous, passthroughDefaultCase{provider: passthroughDefaultSidecar, method: http.MethodPost, path: "/v1/chat/completions"}},
		} {
			name := tc.name
			if stream {
				name += " (stream)"
			}
			t.Run(name, func(t *testing.T) {
				sendPassthroughDefault(t, client, u, tc.ctx(), tc.c, stream)
			})
		}
	}
}

// A virtual-key caller on a built-in provider with no passthrough policy reaches inference routes
// only. Management, stored-object, ambiguous and unknown routes are refused by the worker before
// any key is chosen, on both the buffered and the streaming entry points.
func TestPassthroughVirtualKeyDefaultRefusesManagementRoutes(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughDefaultClient(t, u, nil)

	for _, c := range []passthroughDefaultCase{
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/files"},
		{provider: schemas.OpenAI, method: http.MethodDelete, path: "/v1/files/file-1"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/fine_tuning/jobs"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/batches"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/vector_stores/vs_1/files"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/uploads"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/assistants"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/chat/completions"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/videos"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/evals"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/organization/users"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/threads"},
		{provider: schemas.OpenAI, method: http.MethodDelete, path: "/v1/models/ft:gpt-4o:acme"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/files/file-1/chat/completions"},
		// Videos carry no ownership binding, so deleting one by id is not a provable continuation.
		{provider: schemas.OpenAI, method: http.MethodDelete, path: "/v1/videos/video_1"},
		// A wildcard segment never matches a dot segment, so an allowed shape cannot climb out.
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/responses/../files"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/videos/./content"},
		{provider: schemas.Anthropic, method: http.MethodGet, path: "/v1/files"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/files"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages/batches"},
		{provider: schemas.Anthropic, method: http.MethodGet, path: "/v1/messages"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/skills"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/cachedContents"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/tunedModels"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/batches"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/corpora"},
		// A host override on the public request claims no trust: the normal table applies, so a
		// management route or a Codex route on any host other than the trusted one is refused.
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files", upstream: u.srv.URL},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/backend-api/codex/responses", upstream: u.srv.URL},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/backend-api/codex/models", upstream: u.srv.URL},
		// A method override would run an authorized POST as another operation upstream.
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", headers: map[string]string{"x-http-method-override": "GET"}},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/responses", headers: map[string]string{"X-HTTP-Method": "DELETE"}},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions", headers: map[string]string{"x-method-override": "GET"}},
		// Interactions: only create, get, delete and the documented slash-form cancel.
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions/int_1"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions/int_1:cancel"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions/int_1:resume"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions/int_1/steps"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/interactions"},
		{provider: schemas.Gemini, method: http.MethodPatch, apiVersion: "v1beta", path: "/interactions/int_1"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/interactions/int_1/cancel"},
		// Prediction and Veo operations are documented on v1beta only.
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/imagen-4.0-generate-001:predict"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/veo-3.0-generate-001:predictLongRunning"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1", path: "/models/veo-3.0-generate-001/operations/op_1"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v2", path: "/models/gemini-2.5-flash:generateContent"},
		// The core boundary requires a rooted path, so the first byte cannot hide a segment.
		{provider: schemas.OpenAI, method: http.MethodPost, path: "xchat/completions"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "chat/completions"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "xv1/messages"},
	} {
		t.Run(string(c.provider)+" "+c.method+" "+c.apiVersion+c.path, func(t *testing.T) {
			sendPassthroughDefault(t, client, u, virtualKeyCaller(), c, false)
		})
	}

	t.Run("streaming entry point", func(t *testing.T) {
		sendPassthroughDefault(t, client, u, virtualKeyCaller(), passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/files"}, true)
	})
}

// Regression: the inference routes a virtual-key caller uses today keep reaching the provider on
// a built-in provider with no policy, with the method and path unchanged.
func TestPassthroughVirtualKeyDefaultForwardsInferenceRoutes(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughDefaultClient(t, u, nil)

	for _, c := range []passthroughDefaultCase{
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", wantHit: "POST /v1/chat/completions"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/responses", wantHit: "POST /v1/responses"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/embeddings", wantHit: "POST /v1/embeddings"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/completions", wantHit: "POST /v1/completions"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/audio/speech", wantHit: "POST /v1/audio/speech"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/images/generations", wantHit: "POST /v1/images/generations"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/chat/completions", wantHit: "POST /v1/chat/completions"},
		// Continuations of the caller's own inference: reading, cancelling or deleting a Responses run,
		// creating a video and reading it back, and the read-only model catalog.
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/responses/resp_1", wantHit: "GET /v1/responses/resp_1"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/responses/resp_1/input_items", wantHit: "GET /v1/responses/resp_1/input_items"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/responses/resp_1/cancel", wantHit: "POST /v1/responses/resp_1/cancel"},
		{provider: schemas.OpenAI, method: http.MethodDelete, path: "/v1/responses/resp_1", wantHit: "DELETE /v1/responses/resp_1"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/videos", wantHit: "POST /v1/videos"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/videos/video_1", wantHit: "GET /v1/videos/video_1"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/videos/video_1/content", wantHit: "GET /v1/videos/video_1/content"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/videos/video_1/remix", wantHit: "POST /v1/videos/video_1/remix"},
		// Editing or extending a video starts a new generation from it.
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/videos/edits", wantHit: "POST /v1/videos/edits"},
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/videos/extensions", wantHit: "POST /v1/videos/extensions"},
		// Token counting for an inference request touches no account object.
		{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/responses/input_tokens", wantHit: "POST /v1/responses/input_tokens"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/models", wantHit: "GET /v1/models"},
		{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/models/gpt-4o-mini", wantHit: "GET /v1/models/gpt-4o-mini"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages", wantHit: "POST /v1/messages"},
		{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages/count_tokens", wantHit: "POST /v1/messages/count_tokens"},
		{provider: schemas.Anthropic, method: http.MethodGet, path: "/v1/models", wantHit: "GET /v1/models"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/models", wantHit: "GET /models"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions", wantHit: "POST /interactions"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/interactions/int_1", wantHit: "GET /interactions/int_1"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/interactions/int_1/cancel", wantHit: "POST /interactions/int_1/cancel"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/interactions", wantHit: "POST /interactions"},
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1", path: "/interactions/int_1", wantHit: "GET /interactions/int_1"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/interactions/int_1/cancel", wantHit: "POST /interactions/int_1/cancel"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/gemini-2.5-flash:generateContent", wantHit: "POST /models/gemini-2.5-flash:generateContent"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/imagen-4.0-generate-001:predict", wantHit: "POST /models/imagen-4.0-generate-001:predict"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/veo-3.0-generate-001:predictLongRunning", wantHit: "POST /models/veo-3.0-generate-001:predictLongRunning"},
		// An omitted version is the provider's default, v1beta.
		{provider: schemas.Gemini, method: http.MethodPost, path: "/models/imagen-4.0-generate-001:predict", wantHit: "POST /models/imagen-4.0-generate-001:predict"},
		{provider: schemas.Gemini, method: http.MethodDelete, apiVersion: "v1beta", path: "/interactions/int_1", wantHit: "DELETE /interactions/int_1"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-2.5-flash:generateContent", wantHit: "POST /models/gemini-2.5-flash:generateContent"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-2.5-flash:streamGenerateContent", wantHit: "POST /models/gemini-2.5-flash:streamGenerateContent"},
		{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-embedding-001:embedContent", wantHit: "POST /models/gemini-embedding-001:embedContent"},
		// Polling the long-running operation of a Veo generation the caller started continues it.
		{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/models/veo-3.0-generate-001/operations/op_1", wantHit: "GET /models/veo-3.0-generate-001/operations/op_1"},
	} {
		t.Run(string(c.provider)+" "+c.method+" "+c.apiVersion+c.path, func(t *testing.T) {
			sendPassthroughDefault(t, client, u, virtualKeyCaller(), c, false)
		})
	}

	t.Run("streaming entry point", func(t *testing.T) {
		sendPassthroughDefault(t, client, u, virtualKeyCaller(), passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages", wantHit: "POST /v1/messages"}, true)
	})
}

// geminiVersionClient starts core with a built-in Gemini provider, with no passthrough policy,
// whose configured base URL is the upstream plus basePath.
func geminiVersionClient(t *testing.T, u *passthroughDefaultUpstream, basePath string) *Bifrost {
	t.Helper()
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Gemini, 2, 16, u.srv.URL+basePath)
	account.SetKeysForProvider(schemas.Gemini, []schemas.Key{scenarioKey(string(schemas.Gemini), 1)})
	account.mu.Lock()
	account.configs[schemas.Gemini].NetworkConfig.MaxRetries = 0
	account.mu.Unlock()
	return scenarioClient(t, account, nil, nil)
}

// The Gemini provider sends a passthrough request to its configured base URL joined with the path,
// whatever version the caller named, so the default classifies the route under the base URL's
// version: a v1beta base takes the v1beta-only Imagen and Veo routes even when the caller names
// v1, and a v1 base refuses them even when the caller names v1beta.
func TestPassthroughVirtualKeyDefaultClassifiesGeminiUnderTheSentVersion(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	for _, tc := range []struct {
		basePath string
		cases    []passthroughDefaultCase
	}{
		{"/v1beta", []passthroughDefaultCase{
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/imagen-4.0-generate-001:predict", wantHit: "POST /v1beta/models/imagen-4.0-generate-001:predict"},
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/veo-3.0-generate-001:predictLongRunning", wantHit: "POST /v1beta/models/veo-3.0-generate-001:predictLongRunning"},
			{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1", path: "/models/veo-3.0-generate-001/operations/op_1", wantHit: "GET /v1beta/models/veo-3.0-generate-001/operations/op_1"},
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1", path: "/models/gemini-2.5-flash:generateContent", wantHit: "POST /v1beta/models/gemini-2.5-flash:generateContent"},
			{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1", path: "/files"},
		}},
		{"/v1/", []passthroughDefaultCase{
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/imagen-4.0-generate-001:predict"},
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/veo-3.0-generate-001:predictLongRunning"},
			{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/models/veo-3.0-generate-001/operations/op_1"},
			{provider: schemas.Gemini, method: http.MethodPost, path: "/models/imagen-4.0-generate-001:predict"},
			{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-2.5-flash:generateContent", wantHit: "POST /v1/models/gemini-2.5-flash:generateContent"},
		}},
	} {
		client := geminiVersionClient(t, u, tc.basePath)
		for _, c := range tc.cases {
			t.Run(tc.basePath+" "+c.method+" "+c.apiVersion+c.path, func(t *testing.T) {
				sendPassthroughDefault(t, client, u, virtualKeyCaller(), c, false)
			})
		}
	}
}

// geminiPassthroughVersion reads the version from the base URL's last path segment, defaults an
// unset base URL to the provider's v1beta, and falls back to the caller's version only when the
// base URL names none.
func TestGeminiPassthroughVersion(t *testing.T) {
	for _, tc := range []struct {
		baseURL, callerVersion, want string
	}{
		{"", "v1", "v1beta"},
		{"", "", "v1beta"},
		{"https://generativelanguage.googleapis.com/v1beta", "v1", "v1beta"},
		{"https://generativelanguage.googleapis.com/v1", "v1beta", "v1"},
		{"https://generativelanguage.googleapis.com/v1/", "v1beta", "v1"},
		{"https://proxy.example.com/gemini/v1beta", "v1", "v1beta"},
		{"https://v1.example.com", "v1beta", "v1beta"},
		{"https://proxy.example.com", "v1", "v1"},
		{"http://127.0.0.1:8080/", "v1beta", "v1beta"},
		{"https://proxy.example.com/gemini", "", ""},
		{"https://proxy.example.com/vertex", "v1", "v1"},
	} {
		if got := geminiPassthroughVersion(tc.baseURL, tc.callerVersion); got != tc.want {
			t.Errorf("geminiPassthroughVersion(%q, %q) = %q, want %q", tc.baseURL, tc.callerVersion, got, tc.want)
		}
	}
}

// Regression: the default only narrows virtual-key callers on built-in providers without a
// policy. A caller without a virtual key (an unauthenticated deployment, a dashboard session) is
// forwarded every route as before; an operator's explicit policy, empty or not, governs a
// virtual-key caller exactly as written; and a custom provider that opted in with a policy keeps
// forwarding the routes that policy lists.
func TestPassthroughVirtualKeyDefaultLeavesOtherCallersAndPolicies(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughDefaultClient(t, u, map[schemas.ModelProvider]*schemas.PassthroughPolicy{
		schemas.Anthropic: {},
		schemas.Gemini: {AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{http.MethodGet}, Path: "/v1beta/files"},
		}},
	})

	anonymous := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	userSession := func() *schemas.BifrostContext {
		return attributed(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "", "user-1")
	}

	for _, tc := range []struct {
		name string
		ctx  func() *schemas.BifrostContext
		c    passthroughDefaultCase
	}{
		{"anonymous caller keeps every route", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files", wantHit: "GET /v1/files"}},
		{"anonymous caller keeps fine-tuning", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/fine_tuning/jobs", wantHit: "POST /v1/fine_tuning/jobs"}},
		{"user session keeps every route", userSession, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodDelete, path: "/v1/files/file-1", wantHit: "DELETE /v1/files/file-1"}},
		{"empty policy still refuses inference to a virtual key", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages"}},
		{"empty policy still refuses inference to anyone", anonymous, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages"}},
		{"explicit policy forwards its listed management route to a virtual key", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", wantHit: "GET /files"}},
		{"explicit policy refuses an unlisted inference route to a virtual key", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-2.5-flash:generateContent"}},
		{"opted-in custom provider forwards its listed route to a virtual key", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultSidecar, method: http.MethodGet, path: "/v1/files", wantHit: "GET /v1/files"}},
		{"opted-in custom provider refuses an unlisted route to a virtual key", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultSidecar, method: http.MethodPost, path: "/v1/chat/completions"}},
		// The rule matcher reads a path from its second byte, so an unrooted path could pass for a
		// listed one; an explicit policy refuses it to a virtual key as the default does.
		{"explicit policy refuses a virtual key's unrooted path", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultSidecar, method: http.MethodGet, path: "Xv1/files"}},
		// Only the settled grant names a virtual key: a presented key value with no virtual-key
		// identity behind it (a dashboard session that also sent x-bf-vk) changes nothing.
		{"user session with a presented virtual key value keeps every route", func() *schemas.BifrostContext {
			ctx := userSession()
			ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-vk-passthrough")
			return ctx
		}, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files", wantHit: "GET /v1/files"}},
		// A host override on the public request trusts nothing under an explicit policy either.
		{"explicit policy governs a host-backed request", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/models/gemini-2.5-flash:generateContent", upstream: u.srv.URL}},
		{"empty policy governs a host-backed request", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages", upstream: u.srv.URL}},
		{"anonymous caller's method override is forwarded as before", anonymous, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", headers: map[string]string{"x-http-method-override": "GET"}, wantHit: "POST /v1/chat/completions override=GET"}},
		// A method override would widen a method-limited rule, so a virtual key cannot send one
		// under an explicit policy either; other callers keep today's forwarding.
		{"virtual key's method override is refused under an explicit policy", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", headers: map[string]string{"X-HTTP-Method-Override": "DELETE"}}},
		{"anonymous caller's method override is forwarded under an explicit policy", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", headers: map[string]string{"x-http-method-override": "DELETE"}, wantHit: "GET /files override=DELETE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sendPassthroughDefault(t, client, u, tc.ctx(), tc.c, false)
		})
	}

	// A virtual key never sends the operator's credential to a host it names itself: an otherwise
	// allowed route with an untrusted upstream is refused before key selection under the default
	// and under an explicit policy, streaming or not. Other callers keep the policy's answer.
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			ctx  func() *schemas.BifrostContext
			c    passthroughDefaultCase
		}{
			{"default refuses a virtual key's own upstream", virtualKeyCaller, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", upstream: u.srv.URL}},
			{"explicit policy refuses a virtual key's own upstream", virtualKeyCaller, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", upstream: u.srv.URL}},
			{"explicit policy forwards another caller's listed route to its upstream", anonymous, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", upstream: u.srv.URL, wantHit: "GET /files"}},
			// A custom provider is no exception: its destination is checked before its opt-out.
			{"custom provider without a policy refuses a virtual key's own upstream", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultOpenSidecar, method: http.MethodGet, path: "/v1/files", upstream: u.srv.URL}},
			{"custom provider with a policy refuses a virtual key's own upstream", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultSidecar, method: http.MethodGet, path: "/v1/files", upstream: u.srv.URL}},
			{"custom provider without a policy keeps a virtual key's call at its destination", virtualKeyCaller, passthroughDefaultCase{provider: passthroughDefaultOpenSidecar, method: http.MethodGet, path: "/v1/files", wantHit: "GET /v1/files"}},
		} {
			t.Run(fmt.Sprintf("%s stream=%v", tc.name, stream), func(t *testing.T) {
				sendPassthroughDefault(t, client, u, tc.ctx(), tc.c, stream)
			})
		}
	}
}

// The default protects the operator's keys. A request the transport sends on the caller's own
// credential (key selection skipped, so no operator key is chosen) is left alone, and so is the
// ChatGPT Codex surface, but only on the trusted host, for the two Codex operations, and with the
// caller's credential: a host override on the public request trusts nothing by itself. A method
// override the caller forwards through request-context headers is refused like one in the headers.
func TestPassthroughVirtualKeyDefaultTrustsOnlyTransportDecidedCredentials(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughDefaultClient(t, u, nil)
	callerCredential := func() *schemas.BifrostContext {
		ctx := virtualKeyCaller()
		ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
		return ctx
	}
	extraHeaderOverride := func() *schemas.BifrostContext {
		ctx := virtualKeyCaller()
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-http-method-override": {"DELETE"}})
		return ctx
	}

	for _, tc := range []struct {
		name string
		ctx  func() *schemas.BifrostContext
		c    passthroughDefaultCase
	}{
		// Only the ChatGPT Codex surface is trusted: a caller's own Anthropic token gets the default
		// like any other virtual-key request, so management routes stay closed and inference passes.
		{"anthropic caller token does not open management routes", callerCredential, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodGet, path: "/v1/files", headers: map[string]string{"authorization": "Bearer sk-ant-oat01-caller"}}},
		{"anthropic caller token keeps messages", callerCredential, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages", headers: map[string]string{"authorization": "Bearer sk-ant-oat01-caller"}, wantHit: "POST /v1/messages"}},
		{"anthropic caller token keeps token counting", callerCredential, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages/count_tokens", headers: map[string]string{"authorization": "Bearer sk-ant-oat01-caller"}, wantHit: "POST /v1/messages/count_tokens"}},
		// The skip alone is not a credential: with no caller token sent, the default applies.
		{"anthropic skip without a caller credential gets the default", callerCredential, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodGet, path: "/v1/files"}},
		{"openai api host with the skip set still gets the default (only the ChatGPT Codex surface is trusted)", callerCredential, passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files"}},
		{"gemini api host with the skip set still gets the default (only the Cloud Code surface is trusted)", callerCredential, passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files"}},
		{"method override in request-context headers is refused", extraHeaderOverride, passthroughDefaultCase{provider: schemas.Anthropic, method: http.MethodPost, path: "/v1/messages"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sendPassthroughDefault(t, client, u, tc.ctx(), tc.c, false)
		})
	}

	// The trusted Codex case is decided before any request is sent, so it is checked on the gate
	// itself: chatgpt.com cannot be faked here.
	codex := func(method, path string) *schemas.BifrostPassthroughRequest {
		return &schemas.BifrostPassthroughRequest{Method: method, Path: path, UpstreamURL: schemas.ChatGPTUpstreamURL, SafeHeaders: map[string]string{"authorization": "Bearer chatgpt-token"}}
	}
	cloudCode := func(upstream, path string) *schemas.BifrostPassthroughRequest {
		return &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: path, UpstreamURL: upstream, SafeHeaders: map[string]string{"authorization": "Bearer ya29.synthetic"}}
	}
	openCode := func(path, header string) *schemas.BifrostPassthroughRequest {
		return &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: path, UpstreamURL: schemas.OpenCodeUpstreamURL, SafeHeaders: map[string]string{header: "synthetic"}}
	}
	noToken := codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath)
	delete(noToken.SafeHeaders, "authorization")
	anthropicFiles := &schemas.BifrostPassthroughRequest{Method: http.MethodGet, Path: "/v1/files", SafeHeaders: map[string]string{"authorization": "Bearer sk-ant-oat01-caller"}}
	withOverride := codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath)
	withOverride.SafeHeaders["x-http-method-override"] = "GET"
	evilHost := codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath)
	evilHost.UpstreamURL = schemas.ChatGPTUpstreamURL + ".evil.example"
	for _, gc := range []struct {
		name     string
		ctx      *schemas.BifrostContext
		provider schemas.ModelProvider
		req      *schemas.BifrostPassthroughRequest
		refused  bool
	}{
		{"codex responses on the caller's credential", callerCredential(), schemas.OpenAI, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath), false},
		{"codex models on the caller's credential", callerCredential(), schemas.OpenAI, codex(http.MethodGet, schemas.ChatGPTCodexModelsPath), false},
		{"another chatgpt route", callerCredential(), schemas.OpenAI, codex(http.MethodGet, "/backend-api/conversations"), true},
		{"codex route with the wrong method", callerCredential(), schemas.OpenAI, codex(http.MethodGet, schemas.ChatGPTCodexResponsesPath), true},
		{"codex route without the caller's credential", virtualKeyCaller(), schemas.OpenAI, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath), true},
		{"codex route on another provider", callerCredential(), schemas.Gemini, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath), true},
		{"codex route on a look-alike host", callerCredential(), schemas.OpenAI, evilHost, true},
		{"codex route with a method override", callerCredential(), schemas.OpenAI, withOverride, true},
		{"codex route with the skip but no caller token", callerCredential(), schemas.OpenAI, noToken, true},
		{"codex route with a suffix", callerCredential(), schemas.OpenAI, codex(http.MethodPost, schemas.ChatGPTCodexResponsesPath+"/compact"), true},
		{"cloud code on the caller's credential", callerCredential(), schemas.Gemini, cloudCode(schemas.CloudCodeUpstreamURL, schemas.CloudCodeGeneratePath), false},
		{"daily cloud code stream on the caller's credential", callerCredential(), schemas.Gemini, cloudCode(schemas.CloudCodeDailyUpstreamURL, schemas.CloudCodeStreamGeneratePath), false},
		{"another cloud code operation", callerCredential(), schemas.Gemini, cloudCode(schemas.CloudCodeUpstreamURL, "/v1internal:loadCodeAssist"), true},
		{"cloud code without the caller's credential", virtualKeyCaller(), schemas.Gemini, cloudCode(schemas.CloudCodeUpstreamURL, schemas.CloudCodeGeneratePath), true},
		{"cloud code on another provider", callerCredential(), schemas.OpenAI, cloudCode(schemas.CloudCodeUpstreamURL, schemas.CloudCodeGeneratePath), true},
		{"cloud code on a look-alike host", callerCredential(), schemas.Gemini, cloudCode(schemas.CloudCodeUpstreamURL+".evil.example", schemas.CloudCodeGeneratePath), true},
		{"opencode go call on the caller's bearer key", callerCredential(), schemas.OpencodeGo, openCode("/inference/go/openai/v1/chat/completions", "authorization"), false},
		{"opencode go call on the caller's x-api-key", callerCredential(), schemas.OpencodeGo, openCode("/inference/go/anthropic/v1/messages", "x-api-key"), false},
		{"opencode zen call on the caller's x-goog-api-key", callerCredential(), schemas.OpencodeZen, openCode("/inference/google/v1beta/models/m:generateContent", "x-goog-api-key"), false},
		{"opencode zen call on the go provider", callerCredential(), schemas.OpencodeGo, openCode("/inference/openai/v1/chat/completions", "authorization"), true},
		{"opencode route that runs no model", callerCredential(), schemas.OpencodeGo, openCode("/zen/go/v1/models", "authorization"), true},
		{"opencode call without the caller's credential", virtualKeyCaller(), schemas.OpencodeGo, openCode("/inference/go/openai/v1/chat/completions", "authorization"), true},
		{"codex route with only an api key header", callerCredential(), schemas.OpenAI, &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: schemas.ChatGPTCodexResponsesPath, UpstreamURL: schemas.ChatGPTUpstreamURL, SafeHeaders: map[string]string{"x-api-key": "synthetic"}}, true},
		// Only these surfaces are trusted: a caller's own Anthropic token gets the default.
		{"anthropic management route on the caller's token", callerCredential(), schemas.Anthropic, anthropicFiles, true},
	} {
		t.Run(gc.name, func(t *testing.T) {
			if got := passthroughDefaultRefuses(gc.ctx, nil, gc.provider, "", gc.req); got != gc.refused {
				t.Fatalf("refused = %v, want %v", got, gc.refused)
			}
		})
	}
}

// passthroughFamilyClient starts core with built-in Azure, ElevenLabs, Runware and Vertex
// providers that have no passthrough policy. Azure, ElevenLabs and Runware reach the recording
// upstream; the Vertex key names no project, so a route past the gate fails in the provider with a
// configuration error before anything is sent, which is how its allowed rows are told apart.
func passthroughFamilyClient(t *testing.T, u, bedrockUpstream *passthroughDefaultUpstream, bedrockCAPEM string) *Bifrost {
	t.Helper()
	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{schemas.Azure, schemas.Elevenlabs, schemas.Runware, schemas.Vertex, schemas.Bedrock, schemas.SageMaker} {
		account.AddProviderWithBaseURL(provider, 2, 16, u.srv.URL)
	}
	azureKey := scenarioKey("azure", 1)
	azureKey.AzureKeyConfig = &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(u.srv.URL)}
	vertexKey := scenarioKey("vertex", 1)
	vertexKey.VertexKeyConfig = &schemas.VertexKeyConfig{Region: *schemas.NewSecretVar("us-central1")}
	account.SetKeysForProvider(schemas.Azure, []schemas.Key{azureKey})
	account.SetKeysForProvider(schemas.Elevenlabs, []schemas.Key{scenarioKey("elevenlabs", 1)})
	account.SetKeysForProvider(schemas.Runware, []schemas.Key{scenarioKey("runware", 1)})
	account.SetKeysForProvider(schemas.Vertex, []schemas.Key{vertexKey})
	// Bedrock and SageMaker forward only their runtime operations and check the route themselves
	// before building any request: an unlisted Bedrock path and a SageMaker key without AWS
	// credentials are refused by the provider, so nothing is sent.
	// The Bedrock key's endpoints point at the local TLS recorder (Bedrock always dials https), so a
	// route the provider builds reaches it and goes nowhere off this machine.
	bedrockKey := scenarioKey("bedrock", 1)
	localHost := schemas.NewSecretVar(strings.TrimPrefix(bedrockUpstream.srv.URL, "https://"))
	bedrockKey.BedrockKeyConfig = &schemas.BedrockKeyConfig{
		Region:    schemas.NewSecretVar("us-east-1"),
		Endpoints: &schemas.BedrockEndpoints{Runtime: localHost, AgentRuntime: localHost},
	}
	account.SetKeysForProvider(schemas.Bedrock, []schemas.Key{bedrockKey})
	account.SetKeysForProvider(schemas.SageMaker, []schemas.Key{scenarioKey("sagemaker", 1)})
	account.mu.Lock()
	for _, config := range account.configs {
		config.NetworkConfig.MaxRetries = 0
	}
	account.configs[schemas.Bedrock].NetworkConfig.CACertPEM = schemas.NewSecretVar(bedrockCAPEM)
	account.mu.Unlock()
	return scenarioClient(t, account, nil, nil)
}

// The inference-only default covers every built-in passthrough family, not only OpenAI,
// Anthropic and Gemini: Azure's OpenAI and Foundry Anthropic paths, Vertex publisher, OpenAPI and
// Interactions paths, ElevenLabs, and Runware's task endpoint, where the task types in the body
// name the operation. Inference and continuations of the caller's own runs pass; management,
// unknown and unclassifiable operations are refused before any key is chosen.
func TestPassthroughVirtualKeyDefaultCoversEveryProviderFamily(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	bedrockUpstream, bedrockCAPEM := newPassthroughDefaultTLSUpstream(t)
	client := passthroughFamilyClient(t, u, bedrockUpstream, bedrockCAPEM)
	// recorder is the upstream c's provider reaches: Bedrock's own TLS recorder, else u.
	recorder := func(c passthroughDefaultCase) *passthroughDefaultUpstream {
		if c.provider == schemas.Bedrock {
			return bedrockUpstream
		}
		return u
	}
	const vertexModels = "/projects/p1/locations/us-central1/publishers/google/models/gemini-2.5-flash"
	const vertexBase = "/projects/p1/locations/us-central1"
	const imageTask = `{"taskType":"imageInference","taskUUID":"5f0e4c1e-0000-4000-8000-000000000001","model":"runware:100@1","positivePrompt":"teapot","width":512,"height":512}`

	t.Run("inference and continuations pass", func(t *testing.T) {
		for _, c := range []passthroughDefaultCase{
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-4o-mini/chat/completions", wantHit: "POST /openai/deployments/gpt-4o-mini/chat/completions"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/text-embedding-3-small/embeddings", wantHit: "POST /openai/deployments/text-embedding-3-small/embeddings"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/v1/responses", wantHit: "POST /openai/v1/responses"},
			{provider: schemas.Azure, method: http.MethodGet, path: "/openai/v1/responses/resp_1", wantHit: "GET /openai/v1/responses/resp_1"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/anthropic/v1/messages", wantHit: "POST /anthropic/v1/messages"},
			// Every operation Azure serves per deployment.
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-35-turbo-instruct/completions", wantHit: "POST /openai/deployments/gpt-35-turbo-instruct/completions"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/tts/audio/speech", wantHit: "POST /openai/deployments/tts/audio/speech"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/whisper/audio/transcriptions", wantHit: "POST /openai/deployments/whisper/audio/transcriptions"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/whisper/audio/translations", wantHit: "POST /openai/deployments/whisper/audio/translations"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-image-1/images/generations", wantHit: "POST /openai/deployments/gpt-image-1/images/generations"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-image-1/images/edits", wantHit: "POST /openai/deployments/gpt-image-1/images/edits"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/text-to-speech/voice_1", wantHit: "POST /v1/text-to-speech/voice_1"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/text-to-speech/voice_1/with-timestamps", wantHit: "POST /v1/text-to-speech/voice_1/with-timestamps"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/speech-to-text", wantHit: "POST /v1/speech-to-text"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/sound-generation", wantHit: "POST /v1/sound-generation"},
			{provider: schemas.Elevenlabs, method: http.MethodGet, path: "/v1/models", wantHit: "GET /v1/models"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: "[" + imageTask + "]", wantHit: "POST /"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"videoInference","taskUUID":"5f0e4c1e-0000-4000-8000-000000000002","model":"klingai:5@3","positivePrompt":"waves"}]`, wantHit: "POST /"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"getResponse","taskUUID":"5f0e4c1e-0000-4000-8000-000000000002"}]`, wantHit: "POST /"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"modelSearch","taskUUID":"5f0e4c1e-0000-4000-8000-000000000007","search":"flux"}]`, wantHit: "POST /"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"caption","taskUUID":"5f0e4c1e-0000-4000-8000-000000000010","inputImage":"5f0e4c1e-0000-4000-8000-000000000011"}]`, wantHit: "POST /"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"3dInference","taskUUID":"5f0e4c1e-0000-4000-8000-000000000012"},{"taskType":"upscale","taskUUID":"5f0e4c1e-0000-4000-8000-000000000013"}]`, wantHit: "POST /"},
			// Runware's documented OpenAI- and Anthropic-compatible inference routes.
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1/chat/completions", wantHit: "POST /chat/completions"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1/responses", wantHit: "POST /responses"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/responses", wantHit: "POST /responses"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1/messages", wantHit: "POST /messages"},
			// Runware's decision models answer typed questions about a state.
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1/decisions", wantHit: "POST /decisions"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/decisions", wantHit: "POST /decisions"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexModels + ":generateContent", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexModels + ":countTokens", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/publishers/anthropic/models/claude-sonnet-4-5:rawPredict", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/openapi/chat/completions", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/publishers/google/models/veo-3.0-generate-001:predictLongRunning", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/publishers/google/models/veo-3.0-generate-001:fetchPredictOperation", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/interactions", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodGet, apiVersion: "v1beta1", path: vertexBase + "/interactions/int_1", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodDelete, apiVersion: "v1beta1", path: vertexBase + "/interactions/int_1", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/interactions/int_1/cancel", wantProviderError: "project ID is not set"},
			// Multi-input embeddings and the inference operations of a deployed endpoint (a tuned model).
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/publishers/google/models/gemini-embedding-001:batchEmbedContents", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/endpoints/456:generateContent", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/endpoints/456:streamGenerateContent", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:countTokens", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:predict", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:rawPredict", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:streamRawPredict", wantProviderError: "project ID is not set"},
			// Model calls go to v1 whatever the caller names, so v1beta1 and no version are accepted.
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexModels + ":generateContent", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, path: vertexModels + ":generateContent", wantProviderError: "project ID is not set"},
			{provider: schemas.Vertex, method: http.MethodPost, path: "/v1" + vertexModels + ":generateContent", wantProviderError: "project ID is not set"},
			// Bedrock and SageMaker are inference-only by nature, so the default leaves the route to
			// the provider's own allowlist, which a virtual-key caller reached before this default too.
			{provider: schemas.Bedrock, method: http.MethodPost, path: "/agents/AGENT1/agentAliases/ALIAS1/sessions/s1/text", wantProviderError: "bedrock InvokeAgent cannot be called with a Bedrock API key"},
			{provider: schemas.Bedrock, method: http.MethodPost, path: "/knowledgebases/KB1/retrieve", wantProviderError: "bedrock Retrieve cannot be called with a Bedrock API key"},
			{provider: schemas.Bedrock, method: http.MethodPost, path: "/guardrail/GR1/version/1/apply", wantHit: "POST /guardrail/GR1/version/1/apply"},
			{provider: schemas.Bedrock, method: http.MethodGet, path: "/agents", wantProviderError: "bedrock passthrough only forwards POST InvokeAgent, Retrieve and ApplyGuardrail requests"},
			{provider: schemas.SageMaker, method: http.MethodPost, path: "/endpoints/ep1/invocations", wantProviderError: "sagemaker passthrough needs AWS credentials"},
			{provider: schemas.SageMaker, method: http.MethodPost, path: "/endpoints/ep1/invocations-response-stream", wantProviderError: "sagemaker passthrough needs AWS credentials"},
		} {
			t.Run(string(c.provider)+" "+c.method+" "+c.apiVersion+c.path+" "+c.body, func(t *testing.T) {
				sendPassthroughDefault(t, client, recorder(c), virtualKeyCaller(), c, false)
			})
		}
	})

	t.Run("management and unknown operations are refused", func(t *testing.T) {
		for _, c := range []passthroughDefaultCase{
			{provider: schemas.Azure, method: http.MethodGet, path: "/openai/files"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/v1/files"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/fine_tuning/jobs"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/batches"},
			{provider: schemas.Azure, method: http.MethodGet, path: "/openai/deployments"},
			{provider: schemas.Elevenlabs, method: http.MethodDelete, path: "/v1/voices/voice_1"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/voices/add"},
			{provider: schemas.Elevenlabs, method: http.MethodGet, path: "/v1/history"},
			{provider: schemas.Elevenlabs, method: http.MethodGet, path: "/v1/user"},
			{provider: schemas.Elevenlabs, method: http.MethodPost, path: "/v1/dubbing"},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"modelUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000003","category":"checkpoint","air":"acme:1@1","downloadURL":"https://example.com/m.safetensors"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: "[" + imageTask + `,{"taskType":"modelUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000004","air":"acme:1@1"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskUUID":"5f0e4c1e-0000-4000-8000-000000000005","positivePrompt":"teapot"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"accountManagement","taskUUID":"5f0e4c1e-0000-4000-8000-000000000006","operation":"getDetails"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `not json`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"imageUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000008","image":"data:image/png;base64,AA=="}]`},
			// A repeated taskType could show the gate one task type and the upstream another.
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"imageInference","taskType":"modelUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000009"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[]`},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/cachedContents"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/batchPredictionJobs"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/tuningJobs"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/datasets"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/ragCorpora"},
			// Endpoint management stays out: creating, deploying to, changing or deleting an endpoint.
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:deployModel"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:undeployModel"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/endpoints/456:mutateDeployedModel"},
			{provider: schemas.Vertex, method: http.MethodDelete, apiVersion: "v1", path: vertexBase + "/endpoints/456"},
			{provider: schemas.Vertex, method: http.MethodGet, apiVersion: "v1", path: vertexBase + "/endpoints"},
			// Interactions: only create, get, delete and the slash-form cancel, on v1beta1 only
			// (v1, which an omitted version resolves to, answers 404).
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/interactions/int_1"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta1", path: vertexBase + "/interactions/int_1:cancel"},
			{provider: schemas.Vertex, method: http.MethodGet, apiVersion: "v1beta1", path: vertexBase + "/interactions"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1", path: vertexBase + "/interactions"},
			{provider: schemas.Vertex, method: http.MethodPost, path: vertexBase + "/interactions"},
			// Vertex documents v1 and v1beta1; v1beta is the Gemini API's version.
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta", path: vertexModels + ":generateContent"},
			{provider: schemas.Vertex, method: http.MethodPost, apiVersion: "v1beta", path: vertexBase + "/endpoints/openapi/chat/completions"},
			// Runware: an array of tasks is the only documented envelope, task types match their
			// documented casing exactly, and a key repeated in any letter case is refused.
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: imageTask},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"ImageInference","taskUUID":"5f0e4c1e-0000-4000-8000-000000000014"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"imageInference","TaskType":"modelUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000015"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"photoMaker","taskUUID":"5f0e4c1e-0000-4000-8000-000000000016"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"imageCaption","taskUUID":"5f0e4c1e-0000-4000-8000-000000000017"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"getTaskDetails","taskUUID":"5f0e4c1e-0000-4000-8000-000000000018"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"mediaStorage","taskUUID":"5f0e4c1e-0000-4000-8000-000000000019"}]`},
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", body: `[{"taskType":"authentication","apiKey":"caller-key"}]`},
			// A host override on the public request does not exempt a Runware task.
			{provider: schemas.Runware, method: http.MethodPost, path: "/v1", upstream: u.srv.URL, body: `[{"taskType":"modelUpload","taskUUID":"5f0e4c1e-0000-4000-8000-000000000020","air":"acme:1@1"}]`},
			// Azure serves neither moderations nor image variations, on any path.
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-4o-mini/images/variations"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/deployments/gpt-4o-mini/moderations"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/v1/moderations"},
			{provider: schemas.Azure, method: http.MethodPost, path: "/openai/v1/images/variations"},
		} {
			t.Run(string(c.provider)+" "+c.method+" "+c.apiVersion+c.path+" "+c.body, func(t *testing.T) {
				sendPassthroughDefault(t, client, u, virtualKeyCaller(), c, false)
			})
		}
	})
}

// The default's refusal is a 403 passthrough_route_not_allowed that names the route as the client
// called it, says why a virtual key cannot reach it and how the operator allows it.
func TestPassthroughVirtualKeyDefaultRefusalMessage(t *testing.T) {
	err := newPassthroughDefaultRouteNotAllowedError(nil, schemas.Gemini, schemas.PassthroughRequest, &schemas.BifrostPassthroughRequest{Method: http.MethodGet, APIVersion: "v1beta", Path: "/files", Model: "m"})
	if err.StatusCode == nil || *err.StatusCode != http.StatusForbidden {
		t.Fatalf("status %v, want 403", err.StatusCode)
	}
	if err.Error == nil || err.Error.Code == nil || *err.Error.Code != "passthrough_route_not_allowed" {
		t.Fatalf("error %+v, want code passthrough_route_not_allowed", err.Error)
	}
	const want = "passthrough route GET /v1beta/files is not allowed for virtual keys on provider gemini: a provider without a passthrough policy forwards only inference routes to virtual keys; to allow this route, add it to the provider's passthrough allowed routes"
	if err.Error.Message != want {
		t.Fatalf("message %q, want %q", err.Error.Message, want)
	}
	if err.ExtraFields.Provider != schemas.Gemini || err.ExtraFields.RequestType != schemas.PassthroughRequest || err.ExtraFields.OriginalModelRequested != "m" {
		t.Fatalf("extra fields %+v", err.ExtraFields)
	}
}

// BenchmarkPassthroughVirtualKeyDefault measures the inference-only default on the request path:
// a virtual-key caller reaching an inference route (the allow path, which must not allocate), a
// virtual-key caller refused a management route, and a caller without a virtual key, which skips
// the table.
func BenchmarkPassthroughVirtualKeyDefault(b *testing.B) {
	vk := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	vk.SetGrant(&stubGrant{identity: &settledVirtualKeyIdentity{key: &schemas.EntityRef{ID: "vk-passthrough"}}})
	anonymous := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	inference := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: "/v1/chat/completions"}
	gemini := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, APIVersion: "v1beta", Path: "/models/gemini-2.5-flash:streamGenerateContent"}
	management := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: "/v1/fine_tuning/jobs"}
	for _, bc := range []struct {
		name     string
		ctx      *schemas.BifrostContext
		provider schemas.ModelProvider
		req      *schemas.BifrostPassthroughRequest
		refused  bool
	}{
		{"virtual key inference allowed", vk, schemas.OpenAI, inference, false},
		{"virtual key gemini inference allowed", vk, schemas.Gemini, gemini, false},
		{"virtual key management refused", vk, schemas.OpenAI, management, true},
		{"no virtual key skipped", anonymous, schemas.OpenAI, management, false},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if passthroughDefaultRefuses(bc.ctx, nil, bc.provider, "", bc.req) != bc.refused {
					b.Fatalf("refused = %v, want %v", !bc.refused, bc.refused)
				}
			}
		})
	}
}

// settledVirtualKeyIdentity answers VirtualKey with the reference it was settled with, as the
// production identity does, so the benchmark measures the gate rather than the stub.
type settledVirtualKeyIdentity struct {
	stubIdentity
	key *schemas.EntityRef
}

// VirtualKey returns the settled reference without allocating.
func (i *settledVirtualKeyIdentity) VirtualKey() *schemas.EntityRef { return i.key }

// A refusal says what the caller can change: a method override, a host the caller named or an
// unrooted path is removed, not added to the allowed routes, which would not help. Only a route
// that no rule or table covers gets the allowed-routes advice. Status and code stay the same.
func TestPassthroughRefusalNamesWhatToChange(t *testing.T) {
	u := newPassthroughDefaultUpstream(t)
	client := passthroughDefaultClient(t, u, map[schemas.ModelProvider]*schemas.PassthroughPolicy{
		schemas.Gemini: {AllowedRoutes: []schemas.PassthroughRouteRule{{Methods: []string{http.MethodGet}, Path: "/v1beta/files"}}},
	})
	for _, tc := range []struct {
		name     string
		c        passthroughDefaultCase
		want     string
		mustMiss string
	}{
		{"default: method override", passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", headers: map[string]string{"X-HTTP-Method-Override": "GET"}}, "remove the method override header", "add it to"},
		{"default: own upstream", passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", upstream: u.srv.URL}, "remove the upstream host override", "add it to"},
		{"default: unrooted path", passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodPost, path: "v1/chat/completions"}, "the path must start with /", "add it to"},
		{"default: management route", passthroughDefaultCase{provider: schemas.OpenAI, method: http.MethodGet, path: "/v1/files"}, "add it to the provider's passthrough allowed routes", "remove"},
		{"policy: method override on a listed route", passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", headers: map[string]string{"x-http-method-override": "DELETE"}}, "remove the method override header", "add it to"},
		{"policy: own upstream on a listed route", passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodGet, apiVersion: "v1beta", path: "/files", upstream: u.srv.URL}, "remove the upstream host override", "add it to"},
		{"policy: unlisted route", passthroughDefaultCase{provider: schemas.Gemini, method: http.MethodPost, apiVersion: "v1beta", path: "/files"}, "add it to the provider's passthrough allowed routes", "remove"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostPassthroughRequest{Method: tc.c.method, APIVersion: tc.c.apiVersion, Path: tc.c.path, UpstreamURL: tc.c.upstream, Body: []byte(`{}`), SafeHeaders: map[string]string{}}
			for name, value := range tc.c.headers {
				req.SafeHeaders[name] = value
			}
			_, bifrostErr := client.Passthrough(virtualKeyCaller(), tc.c.provider, req)
			if got := u.take(); len(got) != 0 {
				t.Fatalf("upstream saw %v, want nothing", got)
			}
			if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden || bifrostErr.Error == nil ||
				bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "passthrough_route_not_allowed" {
				t.Fatalf("error %+v, want 403 passthrough_route_not_allowed", bifrostErr)
			}
			if msg := bifrostErr.Error.Message; !strings.Contains(msg, tc.want) || strings.Contains(msg, tc.mustMiss) {
				t.Fatalf("message %q, want it to contain %q and not %q", msg, tc.want, tc.mustMiss)
			}
		})
	}
}

// passthroughWireRecorder stands in for every provider host: an HTTP CONNECT proxy tunnels each
// provider connection to one TLS server, which records the method, host and path the provider
// actually built (version segment included) and answers a Google OAuth refresh with a token.
type passthroughWireRecorder struct {
	proxy *httptest.Server
	mu    sync.Mutex
	hits  []string
	last  http.Header // headers of the latest hit
}

// newPassthroughWireRecorder starts the TLS recorder and the CONNECT proxy in front of it.
func newPassthroughWireRecorder(t *testing.T) *passthroughWireRecorder {
	t.Helper()
	r := &passthroughWireRecorder{}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Host == "oauth2.googleapis.com" {
			_, _ = w.Write([]byte(`{"access_token":"fixture-token","token_type":"Bearer","expires_in":3600}`))
			return
		}
		r.mu.Lock()
		r.hits = append(r.hits, req.Method+" "+req.Host+req.URL.Path)
		r.last = req.Header.Clone()
		r.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(upstream.Close)
	r.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		target, err := net.Dial("tcp", upstream.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			target.Close()
			return
		}
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(target, client); target.Close() }()
		go func() { _, _ = io.Copy(client, target); client.Close() }()
	}))
	t.Cleanup(r.proxy.Close)
	return r
}

// take returns the recorded hits and clears them.
func (r *passthroughWireRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.hits
	r.hits = nil
	return got
}

// An allowed route must reach the provider's real host as the provider builds it, not only pass the
// gate: one call per path-building family goes from a virtual key through core to the recorder,
// which shows the effective method, host, version and path. Providers keep their default hosts;
// only the network path is redirected, and fixture credentials stand in for real ones.
func TestPassthroughVirtualKeyDefaultSendsAllowedRoutesUpstream(t *testing.T) {
	rec := newPassthroughWireRecorder(t)
	account := NewMockAccount()
	keys := map[schemas.ModelProvider]schemas.Key{
		schemas.OpenAI:     scenarioKey("openai", 1),
		schemas.Anthropic:  scenarioKey("anthropic", 1),
		schemas.Gemini:     scenarioKey("gemini", 1),
		schemas.Elevenlabs: scenarioKey("elevenlabs", 1),
		schemas.Runware:    scenarioKey("runware", 1),
	}
	azure := scenarioKey("azure", 1)
	azure.AzureKeyConfig = &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar("https://fixture.openai.azure.com")}
	keys[schemas.Azure] = azure
	vertex := scenarioKey("vertex", 1)
	vertex.VertexKeyConfig = &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("us-central1"),
		AuthCredentials: *schemas.NewSecretVar(`{"type":"authorized_user","client_id":"fixture","client_secret":"fixture","refresh_token":"fixture"}`),
	}
	keys[schemas.Vertex] = vertex
	bedrock := schemas.Key{ID: "bedrock", Name: "bedrock", Models: schemas.WhiteList{"*"}, Weight: 1, BedrockKeyConfig: &schemas.BedrockKeyConfig{
		AccessKey: *schemas.NewSecretVar("AKIAFIXTURE"), SecretKey: *schemas.NewSecretVar("fixture-secret"), Region: schemas.NewSecretVar("us-east-1"),
	}}
	keys[schemas.Bedrock] = bedrock
	sagemaker := schemas.Key{ID: "sagemaker", Name: "sagemaker", Models: schemas.WhiteList{"*"}, Weight: 1, SageMakerKeyConfig: &schemas.SageMakerKeyConfig{
		AccessKey: *schemas.NewSecretVar("AKIAFIXTURE"), SecretKey: *schemas.NewSecretVar("fixture-secret"), Region: schemas.NewSecretVar("us-east-1"),
	}}
	keys[schemas.SageMaker] = sagemaker
	for provider, key := range keys {
		account.AddProvider(provider, 2, 16)
		account.SetKeysForProvider(provider, []schemas.Key{key})
	}
	account.mu.Lock()
	for _, config := range account.configs {
		config.NetworkConfig.MaxRetries = 0
		config.NetworkConfig.InsecureSkipVerify = true
		config.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(rec.proxy.URL)}
	}
	account.mu.Unlock()
	client := scenarioClient(t, account, nil, nil)

	const vertexProject = "/projects/proj/locations/us-central1"
	for _, tc := range []struct {
		provider   schemas.ModelProvider
		method     string
		apiVersion string
		path       string
		body       string
		want       string
	}{
		{schemas.OpenAI, http.MethodPost, "", "/v1/chat/completions", "", "POST api.openai.com/v1/chat/completions"},
		{schemas.Azure, http.MethodPost, "", "/openai/deployments/gpt-4o-mini/chat/completions", "", "POST fixture.openai.azure.com/openai/deployments/gpt-4o-mini/chat/completions"},
		{schemas.Anthropic, http.MethodPost, "", "/v1/messages", "", "POST api.anthropic.com/v1/messages"},
		{schemas.Gemini, http.MethodPost, "v1beta", "/models/gemini-2.5-flash:generateContent", "", "POST generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent"},
		{schemas.Vertex, http.MethodPost, "v1", vertexProject + "/publishers/google/models/gemini-2.5-flash:generateContent", "", "POST us-central1-aiplatform.googleapis.com/v1" + vertexProject + "/publishers/google/models/gemini-2.5-flash:generateContent"},
		{schemas.Vertex, http.MethodGet, "v1beta1", vertexProject + "/interactions/int_1", "", "GET us-central1-aiplatform.googleapis.com/v1beta1" + vertexProject + "/interactions/int_1"},
		{schemas.Bedrock, http.MethodPost, "", "/knowledgebases/KB1/retrieve", "", "POST bedrock-agent-runtime.us-east-1.amazonaws.com/knowledgebases/KB1/retrieve"},
		{schemas.SageMaker, http.MethodPost, "", "/endpoints/ep1/invocations", "", "POST runtime.sagemaker.us-east-1.amazonaws.com/endpoints/ep1/invocations"},
		{schemas.Elevenlabs, http.MethodPost, "", "/v1/text-to-speech/voice_1", "", "POST api.elevenlabs.io/v1/text-to-speech/voice_1"},
		{schemas.Runware, http.MethodPost, "", "/v1/decisions", `{"model":"typesafe:jev@1"}`, "POST api.runware.ai/v1/decisions"},
		{schemas.Runware, http.MethodPost, "", "/v1", `[{"taskType":"imageInference","taskUUID":"5f0e4c1e-0000-4000-8000-000000000001","model":"runware:100@1","positivePrompt":"teapot"}]`, "POST api.runware.ai/v1"},
	} {
		t.Run(fmt.Sprintf("%s %s %s", tc.provider, tc.method, tc.path), func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = `{}`
			}
			req := &schemas.BifrostPassthroughRequest{Method: tc.method, APIVersion: tc.apiVersion, Path: tc.path, Body: []byte(body),
				SafeHeaders: map[string]string{"content-type": "application/json"}}
			if _, bifrostErr := client.Passthrough(virtualKeyCaller(), tc.provider, req); bifrostErr != nil {
				t.Fatalf("passthrough failed: %s (upstream saw %v)", bifrostErr.GetErrorString(), rec.take())
			}
			if got := rec.take(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("upstream saw %v, want [%s]", got, tc.want)
			}
		})
	}
}

// The Cloud Code surface takes the caller's own Google token: the call goes to the Google host the
// route fixed, with that token and no operator credential, whatever key or header the provider has
// configured. Any other operation on those hosts is refused before anything is sent.
func TestPassthroughCloudCodeSendsOnlyTheCallersToken(t *testing.T) {
	rec := newPassthroughWireRecorder(t)
	account := NewMockAccount()
	account.AddProvider(schemas.Gemini, 2, 16)
	account.SetKeysForProvider(schemas.Gemini, []schemas.Key{scenarioKey("gemini", 1)})
	account.mu.Lock()
	config := account.configs[schemas.Gemini]
	config.NetworkConfig.MaxRetries = 0
	config.NetworkConfig.InsecureSkipVerify = true
	config.NetworkConfig.ExtraHeaders = map[string]schemas.SecretVar{"X-Goog-Api-Key": *schemas.NewSecretVar("operator-key")}
	config.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(rec.proxy.URL)}
	account.mu.Unlock()
	client := scenarioClient(t, account, nil, nil)

	for _, tc := range []struct {
		name, upstream, path, want string
		stream                     bool
	}{
		{"unary", schemas.CloudCodeUpstreamURL, schemas.CloudCodeGeneratePath, "POST cloudcode-pa.googleapis.com/v1internal:generateContent", false},
		{"stream on the daily host", schemas.CloudCodeDailyUpstreamURL, schemas.CloudCodeStreamGeneratePath, "POST daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent", true},
		{"account setup", schemas.CloudCodeUpstreamURL, "/v1internal:loadCodeAssist", "", false},
		{"look-alike host", schemas.CloudCodeUpstreamURL + ".example.com", schemas.CloudCodeGeneratePath, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := virtualKeyCaller()
			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: tc.path, UpstreamURL: tc.upstream, Body: []byte(`{"model":"m","request":{}}`), Model: "m",
				SafeHeaders: map[string]string{"authorization": "Bearer ya29.synthetic", "content-type": "application/json"}}
			var bifrostErr *schemas.BifrostError
			if tc.stream {
				var stream chan *schemas.BifrostStreamChunk
				if stream, bifrostErr = client.PassthroughStream(ctx, schemas.Gemini, req); bifrostErr == nil {
					for chunk := range stream {
						if chunk.BifrostError != nil {
							t.Fatalf("stream carried an error chunk: %s", chunk.BifrostError.GetErrorString())
						}
					}
				}
			} else {
				_, bifrostErr = client.Passthrough(ctx, schemas.Gemini, req)
			}
			got := rec.take()
			if tc.want == "" {
				if bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "passthrough_route_not_allowed" {
					t.Fatalf("error %+v, want passthrough_route_not_allowed", bifrostErr)
				}
				if len(got) != 0 {
					t.Fatalf("upstream saw %v, want nothing", got)
				}
				return
			}
			if bifrostErr != nil {
				t.Fatalf("passthrough failed: %s (upstream saw %v)", bifrostErr.GetErrorString(), got)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("upstream saw %v, want [%s]", got, tc.want)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if rec.last.Get("Authorization") != "Bearer ya29.synthetic" || rec.last.Get("X-Goog-Api-Key") != "" {
				t.Fatalf("authorization=%q x-goog-api-key=%q, want only the caller's token", rec.last.Get("Authorization"), rec.last.Get("X-Goog-Api-Key"))
			}
		})
	}
}

// The ChatGPT Codex surface is the one request a virtual key sends on its own credential, and the
// decision depends only on that request: an operator header configured on the provider does not
// change it. The call reaches chatgpt.com as the provider builds it; another ChatGPT route is
// refused before anything is sent.
func TestPassthroughCodexTrustIgnoresOperatorHeaders(t *testing.T) {
	rec := newPassthroughWireRecorder(t)
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 2, 16)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{scenarioKey("openai", 1)})
	account.mu.Lock()
	config := account.configs[schemas.OpenAI]
	config.NetworkConfig.MaxRetries = 0
	config.NetworkConfig.InsecureSkipVerify = true
	config.NetworkConfig.ExtraHeaders = map[string]schemas.SecretVar{"X-Api-Key": *schemas.NewSecretVar("sk-operator")}
	config.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(rec.proxy.URL)}
	account.mu.Unlock()
	client := scenarioClient(t, account, nil, nil)

	for _, tc := range []struct {
		name, method, path, want string
	}{
		{"codex responses", http.MethodPost, schemas.ChatGPTCodexResponsesPath, "POST chatgpt.com" + schemas.ChatGPTCodexResponsesPath},
		{"codex models", http.MethodGet, schemas.ChatGPTCodexModelsPath, "GET chatgpt.com" + schemas.ChatGPTCodexModelsPath},
		{"another chatgpt route", http.MethodGet, "/backend-api/conversations", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := virtualKeyCaller()
			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			req := &schemas.BifrostPassthroughRequest{Method: tc.method, Path: tc.path, UpstreamURL: schemas.ChatGPTUpstreamURL, Body: []byte(`{}`),
				SafeHeaders: map[string]string{"authorization": "Bearer chatgpt-token", "content-type": "application/json"}}
			_, bifrostErr := client.Passthrough(ctx, schemas.OpenAI, req)
			got := rec.take()
			if tc.want == "" {
				if bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "passthrough_route_not_allowed" {
					t.Fatalf("error %+v, want passthrough_route_not_allowed", bifrostErr)
				}
				if len(got) != 0 {
					t.Fatalf("upstream saw %v, want nothing", got)
				}
				return
			}
			if bifrostErr != nil {
				t.Fatalf("passthrough failed: %s (upstream saw %v)", bifrostErr.GetErrorString(), got)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("upstream saw %v, want [%s]", got, tc.want)
			}
		})
	}
}

// The OpenCode surface takes the caller's own OpenCode key: the call goes to opencode.ai on the path
// the client used, with that key in the header its SDK sends and no stored key or configured header.
func TestPassthroughOpenCodeSendsOnlyTheCallersKey(t *testing.T) {
	rec := newPassthroughWireRecorder(t)
	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{schemas.OpencodeGo, schemas.OpencodeZen} {
		account.AddProvider(provider, 2, 16)
		account.SetKeysForProvider(provider, []schemas.Key{scenarioKey(string(provider), 1)})
		account.mu.Lock()
		config := account.configs[provider]
		config.NetworkConfig.MaxRetries = 0
		config.NetworkConfig.InsecureSkipVerify = true
		config.NetworkConfig.ExtraHeaders = map[string]schemas.SecretVar{"X-Api-Key": *schemas.NewSecretVar("operator-key")}
		config.ProxyConfig = &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(rec.proxy.URL)}
		account.mu.Unlock()
	}
	client := scenarioClient(t, account, nil, nil)

	for _, tc := range []struct {
		name, path, header, value string
		provider                  schemas.ModelProvider
		stream, refused           bool
	}{
		{"go chat", "/inference/go/openai/v1/chat/completions", "Authorization", "Bearer synthetic", schemas.OpencodeGo, false, false},
		{"go messages stream", "/inference/go/anthropic/v1/messages", "X-Api-Key", "synthetic", schemas.OpencodeGo, true, false},
		{"zen gemini stream", "/inference/google/v1beta/models/m:streamGenerateContent", "X-Goog-Api-Key", "synthetic", schemas.OpencodeZen, true, false},
		{"zen responses on the older path", "/zen/v1/responses", "Authorization", "Bearer public", schemas.OpencodeZen, false, false},
		{"model list", "/zen/go/v1/models", "Authorization", "Bearer synthetic", schemas.OpencodeGo, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := virtualKeyCaller()
			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: tc.path, UpstreamURL: schemas.OpenCodeUpstreamURL, Body: []byte(`{"model":"m"}`), Model: "m",
				SafeHeaders: map[string]string{strings.ToLower(tc.header): tc.value, "content-type": "application/json"}}
			var bifrostErr *schemas.BifrostError
			if tc.stream {
				var stream chan *schemas.BifrostStreamChunk
				if stream, bifrostErr = client.PassthroughStream(ctx, tc.provider, req); bifrostErr == nil {
					for chunk := range stream {
						if chunk.BifrostError != nil {
							t.Fatalf("stream carried an error chunk: %s", chunk.BifrostError.GetErrorString())
						}
					}
				}
			} else {
				_, bifrostErr = client.Passthrough(ctx, tc.provider, req)
			}
			got := rec.take()
			if tc.refused {
				if bifrostErr == nil || len(got) != 0 {
					t.Fatalf("error %+v, upstream saw %v, want a refusal before anything is sent", bifrostErr, got)
				}
				return
			}
			if bifrostErr != nil {
				t.Fatalf("passthrough failed: %s (upstream saw %v)", bifrostErr.GetErrorString(), got)
			}
			if want := "POST opencode.ai" + tc.path; len(got) != 1 || got[0] != want {
				t.Fatalf("upstream saw %v, want [%s]", got, want)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			for _, header := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
				want := ""
				if header == tc.header {
					want = tc.value
				}
				if rec.last.Get(header) != want {
					t.Fatalf("%s = %q, want %q", header, rec.last.Get(header), want)
				}
			}
		})
	}
}
