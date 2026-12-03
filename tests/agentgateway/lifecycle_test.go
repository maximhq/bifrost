// Package agentgateway holds end-to-end tests for the Agent Gateway. They run
// against a deployed Bifrost whose config sets
// server.a2a_allow_private_push_callbacks to true, and skip when
// AGENTGATEWAY_URL is unset.
package agentgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/maximhq/bifrost/tests/agentgateway/driver"
	"github.com/maximhq/bifrost/tests/agentgateway/fixture"
)

// envOr returns an environment value or the fallback.
func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// TestLifecycle runs the complete Agent Gateway lifecycle and verifies the
// resulting Agent logs.
//
// Environment:
//
//	AGENTGATEWAY_URL         gateway base URL (required)
//	AGENTGATEWAY_ADMIN_TOKEN session token, or AGENTGATEWAY_ADMIN_USER/_PASS to log in
//	AGENTGATEWAY_VK          optional virtual key
//	AGENTGATEWAY_HOST        host the gateway uses to reach this process (default 127.0.0.1)
//	AGENTGATEWAY_BIND        local bind address for fixture and callback (default 127.0.0.1)
func TestLifecycle(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	bind, host := envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1")

	fx, err := fixture.Start(bind, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })
	sink, err := driver.StartSink(bind, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })

	agent := fmt.Sprintf("lifecycle-fixture-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	vk := os.Getenv("AGENTGATEWAY_VK")
	res, err := (&driver.Lifecycle{Gateway: gw, AgentName: agent, VirtualKey: vk, Sink: sink, Release: fx.ReleaseCheckpoint}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.AssertLogs(ctx, gw, agent, res, true, driver.Tags{}); err != nil {
		t.Fatal(err)
	}
}

// TestAuthenticationRefusalIsLogged checks that a JSON-RPC request refused for
// an invalid virtual key is answered 401 and leaves one Agent Logs error row
// with the refusal's status and reason, and with no caller identity.
func TestAuthenticationRefusalIsLogged(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	fx, err := fixture.Start(envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })

	agent := fmt.Sprintf("refusal-fixture-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	requestID := fmt.Sprintf("refusal-%d", time.Now().UnixNano())
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "SendMessage", "params": map[string]any{
		"message": map[string]any{"messageId": requestID, "role": "ROLE_USER", "parts": []any{map[string]any{"text": "hello"}}},
	}}
	header := http.Header{"X-Bf-Vk": {"sk-bf-refusal-no-such-key"}, "A2a-Version": {"1.0"}, "X-Request-Id": {requestID}}
	status, respBody, err := gw.WithoutCredentials().Do(ctx, http.MethodPost, "/agents/a2a/"+agent+"/json-rpc", body, header)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("SendMessage with an invalid key: HTTP %d, want 401: %s", status, respBody)
	}

	rows, err := gw.WaitForRequest(ctx, agent, requestID, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows for request %s: %d, want 1", requestID, len(rows))
	}
	row := rows[0]
	if row.Operation != "SendMessage" || row.Status != "error" {
		t.Fatalf("row: operation %q status %q, want SendMessage error", row.Operation, row.Status)
	}
	if row.ErrorDetails == nil || row.ErrorDetails.StatusCode != http.StatusUnauthorized || row.ErrorDetails.Type != "credential_invalid" {
		t.Fatalf("row error details: %+v, want 401 credential_invalid", row.ErrorDetails)
	}
	if row.UserID != "" || row.VirtualKeyID != "" {
		t.Fatalf("row carries caller identity: user %q virtual key %q", row.UserID, row.VirtualKeyID)
	}
}

// TestCallerHeaderListsAreApplied checks, through the management API, that an
// agent forwards every caller header the global denylist allows by default,
// applies its allowlist and denylist once set, keeps them when an update omits
// them, and forwards no caller header with an empty allowlist.
func TestCallerHeaderListsAreApplied(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	fx, err := fixture.Start(envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })

	agent := fmt.Sprintf("caller-headers-fixture-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	send := func() http.Header {
		t.Helper()
		body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "SendMessage", "params": map[string]any{
			"message": map[string]any{"messageId": fmt.Sprintf("headers-%d", time.Now().UnixNano()), "role": "ROLE_USER", "parts": []any{map[string]any{"text": "hello"}}},
		}}
		header := http.Header{"A2a-Version": {"1.0"}, "X-Tenant": {"acme"}, "X-Trace-Id": {"trace"}, "X-Trace-Secret": {"secret"}, "X-Other": {"other"}, "Cookie": {"session=1"}}
		if vk := os.Getenv("AGENTGATEWAY_VK"); vk != "" {
			header.Set("X-Bf-Vk", vk)
		}
		status, respBody, err := gw.WithoutCredentials().Do(ctx, http.MethodPost, "/agents/a2a/"+agent+"/json-rpc", body, header)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK {
			t.Fatalf("SendMessage: HTTP %d: %s", status, respBody)
		}
		return fx.LastHeaders()
	}
	update := func(lists map[string]any) {
		t.Helper()
		body := map[string]any{"agent_card_url": fx.CardURL, "enabled": true, "allow_by_default": true}
		for key, value := range lists {
			body[key] = value
		}
		status, respBody, err := gw.Do(ctx, http.MethodPut, "/api/agents/"+agent, body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK {
			t.Fatalf("update agent: HTTP %d: %s", status, respBody)
		}
	}
	forwarded := func(got http.Header, want ...string) {
		t.Helper()
		for _, name := range []string{"X-Tenant", "X-Trace-Id", "X-Trace-Secret", "X-Other", "Cookie"} {
			if has := got.Get(name) != ""; has != slices.Contains(want, name) {
				t.Errorf("%s forwarded=%v, want forwarded=%v (upstream headers: %v)", name, has, !has, got)
			}
		}
	}

	forwarded(send(), "X-Tenant", "X-Trace-Id", "X-Trace-Secret", "X-Other")

	update(map[string]any{"allowed_caller_headers": []string{"x-tenant", "regex:^x-trace-.*$"}, "denied_caller_headers": []string{"x-trace-secret"}})
	forwarded(send(), "X-Tenant", "X-Trace-Id")

	update(nil)
	forwarded(send(), "X-Tenant", "X-Trace-Id")

	update(map[string]any{"allowed_caller_headers": []string{}})
	forwarded(send())
}

// TestTokenExchangeIsRefusedOutsideEnterprise checks that an OSS gateway
// refuses token-exchange runtime auth on create and on update, and keeps the
// agent it already had.
func TestTokenExchangeIsRefusedOutsideEnterprise(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	fx, err := fixture.Start(envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })

	runtimeAuth := map[string]any{
		"type":     "token_exchange",
		"advanced": true,
		"token_exchange": map[string]any{
			"audience":  "api://agent",
			"client_id": map[string]any{"value": "exchange-app"},
		},
	}
	const refusal = "auth_type 'token_exchange' is not supported"
	refused := func(method, path string, body map[string]any) {
		t.Helper()
		status, respBody, err := gw.Do(ctx, method, path, body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusBadRequest || !strings.Contains(string(respBody), refusal) {
			t.Fatalf("%s %s: HTTP %d: %s, want 400 %q", method, path, status, respBody, refusal)
		}
	}

	created := fmt.Sprintf("token-exchange-create-%d", time.Now().UnixNano())
	refused(http.MethodPost, "/api/agents", map[string]any{"name": created, "agent_card_url": fx.CardURL, "runtime_auth": runtimeAuth})
	if status, respBody, err := gw.Do(ctx, http.MethodGet, "/api/agents/"+created, nil, nil); err != nil || status != http.StatusNotFound {
		t.Fatalf("refused create left an agent: HTTP %d: %s (%v)", status, respBody, err)
	}

	agent := fmt.Sprintf("token-exchange-update-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	refused(http.MethodPut, "/api/agents/"+agent, map[string]any{"agent_card_url": fx.CardURL, "enabled": true, "runtime_auth": runtimeAuth})
	status, respBody, err := gw.Do(ctx, http.MethodGet, "/api/agents/"+agent, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || strings.Contains(string(respBody), "token_exchange") {
		t.Fatalf("refused update changed the agent: HTTP %d: %s", status, respBody)
	}
}

// TestPerUserOAuthForwardsEachCallersToken registers an agent whose card asks
// callers to sign in at a chaosmock authorization server, and checks that a
// caller without a connection is sent to sign in, that the sign-in completes
// through Bifrost's callback, and that the agent then receives the token the
// authorization server issued to that caller.
//
// Environment, besides TestLifecycle's: AGENTGATEWAY_VK (required; the
// caller), AGENTGATEWAY_CHAOS_URL (required; a chaosmock fleet the gateway can
// reach). The gateway's a2a_external_client_url must be AGENTGATEWAY_URL.
func TestPerUserOAuthForwardsEachCallersToken(t *testing.T) {
	gwURL, chaosURL, vk := os.Getenv("AGENTGATEWAY_URL"), os.Getenv("AGENTGATEWAY_CHAOS_URL"), os.Getenv("AGENTGATEWAY_VK")
	if gwURL == "" || chaosURL == "" || vk == "" {
		t.Skip("AGENTGATEWAY_URL, AGENTGATEWAY_CHAOS_URL and AGENTGATEWAY_VK must be set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	// The sign-in start binds the flow to a browser cookie that the callback
	// must carry, so both requests share one cookie jar.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.HTTP.Jar = jar
	noRedirect := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	chaos := func(method, path string, body string) []byte {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, chaosURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, _ := io.ReadAll(response.Body)
		if response.StatusCode >= 300 {
			t.Fatalf("%s %s: HTTP %d: %s", method, path, response.StatusCode, answer)
		}
		return answer
	}

	server := fmt.Sprintf("agent-as-%d", time.Now().UnixNano())
	chaos(http.MethodPost, "/control", `{"add":"`+server+`"}`)
	t.Cleanup(func() {
		request, _ := http.NewRequest(http.MethodPost, chaosURL+"/control", strings.NewReader(`{"remove":"`+server+`"}`))
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
		}
	})
	chaos(http.MethodPost, "/control/"+server+"/auth", `{"auth":{"oauth":{"approve_as":"caller-a"}}}`)
	metadataURL := chaosURL + "/.well-known/oauth-authorization-server/s/" + server + "/as"

	fx, err := fixture.Start(envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1"), fixture.WithAuthorizationLog(), fixture.WithOAuthScheme(metadataURL, "tasks.read"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })
	agent := fmt.Sprintf("per-user-oauth-%d", time.Now().UnixNano())
	status, body, err := gw.Do(ctx, http.MethodPost, "/api/agents", map[string]any{
		"name": agent, "agent_card_url": fx.CardURL, "enabled": true, "allow_by_default": true,
		"credential_origins": []string{strings.TrimSuffix(fx.CardURL, "/.well-known/agent-card.json")},
		"runtime_auth":       map[string]any{"type": "per_user_oauth", "per_user_oauth": map[string]any{"authorization_server_metadata_url": metadataURL, "scopes": []string{"tasks.read"}}},
	}, nil)
	if err != nil || status != http.StatusCreated {
		t.Fatalf("register: HTTP %d: %s (%v)", status, body, err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	// Without a connection the call is refused with a sign-in link and never reaches the agent.
	err = gw.Probe(ctx, agent, vk, "")
	var refusal *a2a.Error
	if !errors.As(err, &refusal) || !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("first call = %v, want Unauthenticated", err)
	}
	if want := "sign in to agent " + agent + " to continue: open the sign-in link in this error's details"; refusal.Message != want {
		t.Fatalf("refusal message = %q, want %q", refusal.Message, want)
	}
	metadata, _ := refusal.ErrorInfo().Value["metadata"].(map[string]any)
	link, _ := metadata["authorizationUrl"].(string)
	parsed, err := url.Parse(link)
	if err != nil || parsed.Query().Get("flow") == "" {
		t.Fatalf("sign-in link %q names no flow (metadata %v)", link, metadata)
	}
	if calls := fx.Calls(); len(calls) != 0 {
		t.Fatalf("the agent was called before the caller signed in: %+v", calls)
	}

	// The sign-in: Bifrost's start answers the authorization server's URL,
	// chaosmock approves as caller-a, and Bifrost's callback stores the token.
	status, body, err = gw.Do(ctx, http.MethodGet, "/api/oauth/per-user/flows/"+parsed.Query().Get("flow")+"/start", nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("flow start: HTTP %d: %s (%v)", status, body, err)
	}
	var start struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatal(err)
	}
	follow := func(target string) string {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := noRedirect.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode < 300 || response.StatusCode >= 400 {
			answer, _ := io.ReadAll(response.Body)
			t.Fatalf("GET %s: HTTP %d, want a redirect: %s", target, response.StatusCode, answer)
		}
		return response.Header.Get("Location")
	}
	callback := follow(start.AuthorizeURL)
	if !strings.HasPrefix(callback, strings.TrimSuffix(gwURL, "/")+"/api/oauth/callback?") {
		t.Fatalf("the authorization server sent the caller to %q, want Bifrost's callback", callback)
	}
	if landing := follow(callback); !strings.Contains(landing, "/auth-success") && !strings.Contains(landing, "completed=1") {
		t.Fatalf("the callback sent the caller to %q, want the sign-in success page", landing)
	}

	// The agent now receives the token the authorization server issued to caller-a.
	if err := gw.Probe(ctx, agent, vk, ""); err != nil {
		t.Fatalf("call after signing in: %v", err)
	}
	var state struct {
		OAuth struct {
			Grants []struct {
				Identity    string `json:"identity"`
				AccessToken string `json:"access_token"`
			} `json:"grants"`
		} `json:"oauth"`
	}
	if err := json.Unmarshal(chaos(http.MethodGet, "/control/"+server, ""), &state); err != nil {
		t.Fatal(err)
	}
	issued := ""
	for _, grant := range state.OAuth.Grants {
		if grant.Identity == "caller-a" {
			issued = grant.AccessToken
		}
	}
	calls := fx.Calls()
	if issued == "" || len(calls) == 0 || calls[len(calls)-1].Authorization != "Bearer "+issued {
		t.Fatalf("agent calls %+v, want the last to carry caller-a's token %q", calls, issued)
	}
}
