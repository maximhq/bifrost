package chaosmock_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/maximhq/bifrost/tests/cmd/mcpconsole/chaosmock"
)

// The OAuth server is proven the same way the protocol is: a real mcp-go OAuth
// client completes a flow against it. The rest pins the edges a client under
// test is expected to handle, through the same raw requests such a client
// sends.

const testRedirect = "http://127.0.0.1:1/callback"

// oauthFleet starts a fleet whose alpha server has OAuth configured through
// the control API, the way a scenario would do it.
func oauthFleet(t *testing.T, oauth map[string]any) (*chaosmock.Fleet, *chaosmock.Server) {
	t.Helper()
	fleet, srv := newFleetWithTools(t, chaosmock.Tool{Name: "echo_tool"})
	resp, _ := post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": oauth}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enabling oauth returned %d", resp.StatusCode)
	}
	return fleet, srv
}

// noRedirect is a client that hands back redirects instead of following them,
// which is how a test stands in for the browser.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

// authorize follows an authorization URL once and returns the query the
// authorization server redirected back with.
func authorize(t *testing.T, authURL string) url.Values {
	t.Helper()
	resp, err := noRedirect.Get(authURL)
	if err != nil {
		t.Fatalf("authorize request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected a redirect from authorize, got %d: %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("bad Location: %v", err)
	}
	return loc.Query()
}

// token posts a form to the token endpoint and decodes the JSON answer.
func token(t *testing.T, fleet *chaosmock.Fleet, form url.Values) (int, map[string]any) {
	t.Helper()
	resp, err := http.PostForm(fleet.URL()+"/s/alpha/as/token", form)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("token response is not JSON: %v", err)
	}
	return resp.StatusCode, out
}

// mcpStatus sends an initialize to alpha with the given bearer token and
// returns the status and the challenge header.
func mcpStatus(t *testing.T, fleet *chaosmock.Fleet, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, fleet.ServerURL("alpha"),
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("mcp request failed: %v", err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
}

// codeFor runs one authorization for the pre-registered client c1 as identity
// and returns the code and the verifier that redeems it.
func codeFor(t *testing.T, fleet *chaosmock.Fleet, identity string) (string, string) {
	t.Helper()
	verifier, err := client.GenerateCodeVerifier()
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"c1"},
		"redirect_uri":          {testRedirect},
		"state":                 {"st"},
		"code_challenge":        {client.GenerateCodeChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"login_hint":            {identity},
	}
	back := authorize(t, fleet.URL()+"/s/alpha/as/authorize?"+q.Encode())
	if back.Get("code") == "" || back.Get("state") != "st" {
		t.Fatalf("expected a code and the state back, got %v", back)
	}
	return back.Get("code"), verifier
}

// exchange redeems a code for c1 and returns the token response.
func exchange(t *testing.T, fleet *chaosmock.Fleet, code, verifier string) map[string]any {
	t.Helper()
	status, out := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"client_id": {"c1"}, "client_secret": {"s1"}, "redirect_uri": {testRedirect},
	})
	if status != http.StatusOK {
		t.Fatalf("code exchange returned %d: %v", status, out)
	}
	return out
}

func TestRealOAuthClientCompletesTheFlow(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := client.NewOAuthStreamableHttpClient(fleet.ServerURL("alpha"), client.OAuthConfig{
		RedirectURI:           testRedirect,
		AuthServerMetadataURL: fleet.URL() + "/.well-known/oauth-authorization-server/s/alpha/as",
		PKCEEnabled:           true,
		TokenStore:            client.NewMemoryTokenStore(),
	})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer c.Close()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("failed to start client: %v", err)
	}

	var initReq mcp.InitializeRequest
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "chaosmock-oauth", Version: "1.0.0"}
	_, err = c.Initialize(ctx, initReq)
	if !client.IsOAuthAuthorizationRequiredError(err) {
		t.Fatalf("expected the server to require authorization, got %v", err)
	}
	handler := client.GetOAuthHandler(err)

	if err := handler.RegisterClient(ctx, "chaosmock-test"); err != nil {
		t.Fatalf("dynamic registration failed: %v", err)
	}
	verifier, _ := client.GenerateCodeVerifier()
	state, _ := client.GenerateState()
	authURL, err := handler.GetAuthorizationURL(ctx, state, client.GenerateCodeChallenge(verifier))
	if err != nil {
		t.Fatalf("authorization URL failed: %v", err)
	}
	back := authorize(t, authURL+"&login_hint=alice")
	if err := handler.ProcessAuthorizationResponse(ctx, back.Get("code"), back.Get("state"), verifier); err != nil {
		t.Fatalf("code exchange failed: %v", err)
	}

	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatalf("initialize with the issued token failed: %v", err)
	}
	var call mcp.CallToolRequest
	call.Params.Name = "echo_tool"
	if _, err := c.CallTool(ctx, call); err != nil {
		t.Fatalf("tools/call with the issued token failed: %v", err)
	}

	// The identity that approved is the one calls are attributed to.
	if got := srv.Counters().Snapshot().CallsByIdentity["alice"]; got != 1 {
		t.Errorf("expected one call attributed to alice, got %v", srv.Counters().Snapshot().CallsByIdentity)
	}
	st := srv.State().OAuth
	if st.Counters.Register != 1 || st.Counters.TokenCode != 1 || len(st.Clients) != 1 || st.Clients[0].AuthMethod != "none" {
		t.Errorf("expected one public client registered and one code exchanged, got %+v / %+v", st.Counters, st.Clients)
	}
	if st.Clients[0].ClientName != "chaosmock-test" {
		t.Errorf("expected the registered client_name to be recorded, got %+v", st.Clients[0])
	}

	// client_uri and logo_uri are recorded when a registration sends them.
	resp, err := http.Post(fleet.URL()+"/s/alpha/as/register", "application/json",
		strings.NewReader(`{"client_name":"Acme","client_uri":"https://acme.example.test","logo_uri":"https://acme.example.test/logo.png","redirect_uris":["`+testRedirect+`"]}`))
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	resp.Body.Close()
	branded := srv.State().OAuth.Clients[1]
	if branded.ClientName != "Acme" || branded.ClientURI != "https://acme.example.test" || branded.LogoURI != "https://acme.example.test/logo.png" {
		t.Errorf("expected the registration's name, client_uri and logo_uri to be recorded, got %+v", branded)
	}
}

func TestProtectedResourceChallengesAndPublishesMetadata(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{"challenge_scope": "mcp.read"})

	status, challenge := mcpStatus(t, fleet, "")
	want := `Bearer resource_metadata="` + fleet.URL() + `/.well-known/oauth-protected-resource/s/alpha/mcp", scope="mcp.read"`
	if status != http.StatusUnauthorized || challenge != want {
		t.Fatalf("expected 401 with %s, got %d %q", want, status, challenge)
	}
	if status, challenge := mcpStatus(t, fleet, "not-a-token"); status != http.StatusUnauthorized ||
		!strings.HasSuffix(challenge, `, error="invalid_token"`) {
		t.Errorf("a presented bad token must be named invalid_token, got %d %q", status, challenge)
	}

	// The listening stream is where discovery starts, so with OAuth on it
	// challenges too instead of opening.
	resp, err := http.Get(fleet.ServerURL("alpha"))
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected the GET stream to require a token, got %d", resp.StatusCode)
	}

	getJSON := func(path string) (int, map[string]any) {
		resp, err := http.Get(fleet.URL() + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, prm := getJSON("/.well-known/oauth-protected-resource/s/alpha/mcp")
	if status != http.StatusOK || prm["resource"] != fleet.ServerURL("alpha") {
		t.Errorf("unexpected resource metadata %d %v", status, prm)
	}
	status, meta := getJSON("/.well-known/oauth-authorization-server/s/alpha/as")
	if status != http.StatusOK || meta["issuer"] != fleet.URL()+"/s/alpha/as" || meta["registration_endpoint"] == nil {
		t.Errorf("unexpected server metadata %d %v", status, meta)
	}
	if _, has := meta["resource"]; has {
		t.Errorf("server metadata must not carry a resource, got %v", meta)
	}
	// One fleet hosts many servers, so the root documents name none of them.
	for _, root := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server"} {
		if status, _ := getJSON(root); status != http.StatusNotFound {
			t.Errorf("expected %s to be 404, got %d", root, status)
		}
	}
	if got := srv.State().OAuth.Counters.Rejected; got != 3 {
		t.Errorf("expected three rejected requests, got %d", got)
	}

	// A bare challenge names no metadata, and turning registration off
	// removes it from the metadata and the server.
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{
		"oauth": map[string]any{"challenge": "bare", "registration": false},
	}})
	if _, challenge := mcpStatus(t, fleet, ""); challenge != `Bearer realm="chaosmock"` {
		t.Errorf("expected a bare challenge, got %q", challenge)
	}
	if _, meta := getJSON("/.well-known/oauth-authorization-server/s/alpha/as"); meta["registration_endpoint"] != nil {
		t.Errorf("expected no registration_endpoint, got %v", meta["registration_endpoint"])
	}
	resp, err = http.Post(fleet.URL()+"/s/alpha/as/register", "application/json", strings.NewReader(`{"redirect_uris":["x"]}`))
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected register to be 404 with registration off, got %d", resp.StatusCode)
	}
}

func TestAuthorizationServerEnforcesClientsCodesAndPKCE(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{
		"clients": []any{map[string]any{"client_id": "c1", "client_secret": "s1", "redirect_uris": []string{testRedirect}}},
	})
	base := fleet.URL() + "/s/alpha/as/authorize?"

	// An unknown client is answered on the spot, never redirected.
	resp, err := noRedirect.Get(base + url.Values{"client_id": {"nobody"}, "redirect_uri": {testRedirect}}.Encode())
	if err != nil {
		t.Fatalf("authorize failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for an unknown client, got %d", resp.StatusCode)
	}
	// PKCE is required.
	back := authorize(t, base+url.Values{"response_type": {"code"}, "client_id": {"c1"}, "redirect_uri": {testRedirect}, "state": {"st"}}.Encode())
	if back.Get("error") != "invalid_request" || back.Get("state") != "st" {
		t.Errorf("expected invalid_request with the state, got %v", back)
	}

	code, verifier := codeFor(t, fleet, "bob")
	if status, out := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"client_id": {"c1"}, "client_secret": {"wrong"}, "redirect_uri": {testRedirect},
	}); status != http.StatusUnauthorized || out["error"] != "invalid_client" {
		t.Errorf("expected invalid_client for a wrong secret, got %d %v", status, out)
	}
	if status, out := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier + "x"},
		"client_id": {"c1"}, "client_secret": {"s1"}, "redirect_uri": {testRedirect},
	}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("expected invalid_grant for a wrong verifier, got %d %v", status, out)
	}
	issued := exchange(t, fleet, code, verifier)
	if issued["token_type"] != "Bearer" || issued["refresh_token"] == nil || issued["expires_in"] != float64(3600) {
		t.Errorf("unexpected token response %v", issued)
	}
	if status, out := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"client_id": {"c1"}, "client_secret": {"s1"}, "redirect_uri": {testRedirect},
	}); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("expected a used code to be refused, got %d %v", status, out)
	}

	if status, _ := mcpStatus(t, fleet, issued["access_token"].(string)); status != http.StatusOK {
		t.Errorf("expected the issued token to be accepted, got %d", status)
	}

	// The log keeps the raw values a client sent, which is what lets a test
	// check it sent the right secret and verifier.
	var pkce []string
	for _, e := range srv.State().OAuth.Log {
		if e.Endpoint == "token" {
			pkce = append(pkce, e.PKCE+"/"+e.ClientSecret)
		}
	}
	if got := strings.Join(pkce, ","); got != "/wrong,mismatch/s1,ok/s1,/s1" {
		t.Errorf("unexpected token log %s", got)
	}

	// Deny turns every approval into access_denied.
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{"deny": true}}})
	back = authorize(t, base+url.Values{"response_type": {"code"}, "client_id": {"c1"}, "redirect_uri": {testRedirect},
		"state": {"st"}, "code_challenge": {"abc"}, "code_challenge_method": {"S256"}}.Encode())
	if back.Get("error") != "access_denied" || back.Get("code") != "" {
		t.Errorf("expected access_denied, got %v", back)
	}
}

func TestRefreshRotationExpiryAndRevocation(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{
		"rotate_refresh": true,
		"clients":        []any{map[string]any{"client_id": "c1", "client_secret": "s1"}},
	})
	code, verifier := codeFor(t, fleet, "carol")
	first := exchange(t, fleet, code, verifier)

	refresh := func(rt string) (int, map[string]any) {
		return token(t, fleet, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt},
			"client_id": {"c1"}, "client_secret": {"s1"}})
	}
	status, second := refresh(first["refresh_token"].(string))
	if status != http.StatusOK || second["refresh_token"] == first["refresh_token"] {
		t.Fatalf("expected a rotated refresh token, got %d %v", status, second)
	}
	if status, out := refresh(first["refresh_token"].(string)); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("a rotated-away refresh token must be refused, got %d %v", status, out)
	}

	// Expiring makes the access token fail at the resource while the client
	// still believes it is good, and leaves the refresh token working.
	at := second["access_token"].(string)
	post(t, fleet.URL()+"/control/alpha/oauth/expire", map[string]any{"identity": "carol"})
	if status, _ := mcpStatus(t, fleet, at); status != http.StatusUnauthorized {
		t.Errorf("expected the expired token to be refused, got %d", status)
	}
	status, third := refresh(second["refresh_token"].(string))
	if status != http.StatusOK {
		t.Fatalf("refresh after expiry should work, got %d %v", status, third)
	}

	// Revoking ends the grant: its tokens fail and its refresh is refused.
	post(t, fleet.URL()+"/control/alpha/oauth/revoke", map[string]any{"identity": "carol"})
	if status, _ := mcpStatus(t, fleet, third["access_token"].(string)); status != http.StatusUnauthorized {
		t.Errorf("expected a revoked grant's token to be refused, got %d", status)
	}
	if status, out := refresh(third["refresh_token"].(string)); status != http.StatusBadRequest ||
		out["error_description"] != "refresh token revoked" {
		t.Errorf("expected invalid_grant for a revoked refresh token, got %d %v", status, out)
	}
	if g := srv.State().OAuth.Grants; len(g) != 1 || !g[0].Revoked || g[0].Identity != "carol" {
		t.Errorf("expected one revoked grant for carol, got %+v", g)
	}

	// A verb that would change nothing is refused rather than silently ignored.
	resp, _ := post(t, fleet.URL()+"/control/alpha/oauth/expire", map[string]any{"identity": "nobody"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 when no token matches, got %d", resp.StatusCode)
	}
}

// TestRevokeOnReuseEndsTheGrant: with revoke_on_reuse, presenting a rotated-away
// refresh token revokes the whole grant, so the current refresh token and access
// token stop working too.
func TestRevokeOnReuseEndsTheGrant(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{
		"rotate_refresh":  true,
		"revoke_on_reuse": true,
		"clients": []any{
			map[string]any{"client_id": "c1", "client_secret": "s1"},
			map[string]any{"client_id": "c2", "client_secret": "s2"},
		},
	})
	code, verifier := codeFor(t, fleet, "dana")
	first := exchange(t, fleet, code, verifier)
	refresh := func(rt string) (int, map[string]any) {
		return token(t, fleet, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt},
			"client_id": {"c1"}, "client_secret": {"s1"}})
	}
	status, second := refresh(first["refresh_token"].(string))
	if status != http.StatusOK {
		t.Fatalf("expected the first refresh to rotate, got %d %v", status, second)
	}

	// Another client presenting the retired token is refused without touching the grant.
	status, out := token(t, fleet, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first["refresh_token"].(string)},
		"client_id": {"c2"}, "client_secret": {"s2"}})
	if status != http.StatusBadRequest || out["error_description"] != "refresh token was issued to another client" {
		t.Fatalf("expected another client's retired token to be refused, got %d %v", status, out)
	}
	if status, _ := mcpStatus(t, fleet, second["access_token"].(string)); status != http.StatusOK {
		t.Fatalf("another client's reuse must leave the grant working, got %d", status)
	}

	status, out = refresh(first["refresh_token"].(string))
	if status != http.StatusBadRequest || out["error_description"] != "retired refresh token reused; grant revoked" {
		t.Fatalf("expected the reused refresh token to revoke the grant, got %d %v", status, out)
	}
	// Presenting it again is refused the same way but revokes no further grant.
	if status, out := refresh(first["refresh_token"].(string)); status != http.StatusBadRequest || out["error_description"] != "retired refresh token reused; grant revoked" {
		t.Errorf("expected a repeated reuse to be refused, got %d %v", status, out)
	}
	if status, out := refresh(second["refresh_token"].(string)); status != http.StatusBadRequest || out["error_description"] != "refresh token revoked" {
		t.Errorf("the current refresh token must die with the grant, got %d %v", status, out)
	}
	if status, _ := mcpStatus(t, fleet, second["access_token"].(string)); status != http.StatusUnauthorized {
		t.Errorf("the current access token must die with the grant, got %d", status)
	}

	// A retired token of a grant revoked by other means is refused without counting a reuse revocation.
	code, verifier = codeFor(t, fleet, "erin")
	erinFirst := exchange(t, fleet, code, verifier)
	if status, out := refresh(erinFirst["refresh_token"].(string)); status != http.StatusOK {
		t.Fatalf("expected erin's refresh to rotate, got %d %v", status, out)
	}
	post(t, fleet.URL()+"/control/alpha/oauth/revoke", map[string]any{"identity": "erin"})
	if status, out := refresh(erinFirst["refresh_token"].(string)); status != http.StatusBadRequest || out["error_description"] != "retired refresh token reused; grant revoked" {
		t.Errorf("expected a reuse on a revoked grant to be refused, got %d %v", status, out)
	}

	state := srv.State().OAuth
	if state.Counters.ReuseRevocations != 1 || len(state.Grants) != 2 || !state.Grants[0].Revoked || !state.Grants[1].Revoked {
		t.Errorf("expected one grant revoked by reuse and erin's revoked by hand, got counters %+v grants %+v", state.Counters, state.Grants)
	}

	// Without rotation there is nothing to reuse, so the setting is refused.
	resp, _ := post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{"revoke_on_reuse": true}}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected revoke_on_reuse without rotate_refresh to be refused, got %d", resp.StatusCode)
	}
}

// TestRevokeOnReuseConcurrentRedemption: two refreshes that present the same live
// token at once are answered one after the other, so exactly one rotates it and
// the other is a reuse that revokes the grant. Cross-replica refresh tests rely on
// this.
func TestRevokeOnReuseConcurrentRedemption(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{
		"rotate_refresh":  true,
		"revoke_on_reuse": true,
		"clients":         []any{map[string]any{"client_id": "c1", "client_secret": "s1"}},
	})
	code, verifier := codeFor(t, fleet, "dana")
	live := exchange(t, fleet, code, verifier)["refresh_token"].(string)

	post(t, fleet.URL()+"/control/alpha/gates/set", map[string]any{"gate": map[string]any{"name": "token", "endpoint": chaosmock.GateEndpointToken}})
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {live}, "client_id": {"c1"}, "client_secret": {"s1"}}
	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			resp, err := http.PostForm(fleet.URL()+"/s/alpha/as/token", form)
			if err != nil {
				answers <- answer{err: err}
				return
			}
			defer resp.Body.Close()
			var body map[string]any
			err = json.NewDecoder(resp.Body).Decode(&body)
			answers <- answer{status: resp.StatusCode, body: body, err: err}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		gates := srv.State().Gates
		if len(gates) == 1 && gates[0].Waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected both refreshes held at the gate, got %+v", gates)
		}
		time.Sleep(10 * time.Millisecond)
	}
	post(t, fleet.URL()+"/control/alpha/gates/open", map[string]any{"name": "token"})

	var rotated, reused int
	for range 2 {
		a := <-answers
		switch {
		case a.err != nil:
			t.Fatalf("refresh failed: %v", a.err)
		case a.status == http.StatusOK:
			rotated++
		case a.status == http.StatusBadRequest && a.body["error_description"] == "retired refresh token reused; grant revoked":
			reused++
		default:
			t.Errorf("unexpected answer %d %v", a.status, a.body)
		}
	}
	if rotated != 1 || reused != 1 {
		t.Errorf("expected one rotation and one reuse, got %d and %d", rotated, reused)
	}
	state := srv.State().OAuth
	if state.Counters.ReuseRevocations != 1 || len(state.Grants) != 1 || !state.Grants[0].Revoked {
		t.Errorf("expected the grant revoked once by reuse, got counters %+v grants %+v", state.Counters, state.Grants)
	}
}

// TestForgetDropsDynamicClientsAndTheirGrants: oauth/forget stands in for an
// authorization server that stops recognising the clients it registered. The
// forgotten client is unknown at authorize and its grants end; a client
// registered up front, and its grant, are untouched.
func TestForgetDropsDynamicClientsAndTheirGrants(t *testing.T) {
	// c2 is declared up front with the dynamic flag a registration would show; declared, it is kept all the same.
	fleet, srv := oauthFleet(t, map[string]any{
		"clients": []any{
			map[string]any{"client_id": "c1", "client_secret": "s1", "redirect_uris": []string{testRedirect}},
			map[string]any{"client_id": "c2", "dynamic": true},
		},
	})
	keptCode, keptVerifier := codeFor(t, fleet, "bob")
	kept := exchange(t, fleet, keptCode, keptVerifier)

	resp, err := http.Post(fleet.URL()+"/s/alpha/as/register", "application/json",
		strings.NewReader(`{"redirect_uris":["`+testRedirect+`"],"token_endpoint_auth_method":"none"}`))
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	var registered map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&registered)
	resp.Body.Close()
	dynamicID, _ := registered["client_id"].(string)
	if dynamicID == "" {
		t.Fatalf("expected a registered client_id, got %v", registered)
	}
	verifier, _ := client.GenerateCodeVerifier()
	authorizeAs := func(clientID string) *http.Response {
		q := url.Values{
			"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {testRedirect}, "state": {"st"},
			"code_challenge": {client.GenerateCodeChallenge(verifier)}, "code_challenge_method": {"S256"}, "login_hint": {"carol"},
		}
		resp, err := noRedirect.Get(fleet.URL() + "/s/alpha/as/authorize?" + q.Encode())
		if err != nil {
			t.Fatalf("authorize failed: %v", err)
		}
		resp.Body.Close()
		return resp
	}
	loc, _ := url.Parse(authorizeAs(dynamicID).Header.Get("Location"))
	status, issued := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "code_verifier": {verifier},
		"client_id": {dynamicID}, "redirect_uri": {testRedirect},
	})
	if status != http.StatusOK {
		t.Fatalf("the dynamic client's code exchange failed: %d %v", status, issued)
	}

	if resp, _ := post(t, fleet.URL()+"/control/alpha/oauth/forget", map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("forget returned %d", resp.StatusCode)
	}
	if resp := authorizeAs(dynamicID); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected the forgotten client to be unknown at authorize, got %d", resp.StatusCode)
	}
	if status, _ := mcpStatus(t, fleet, issued["access_token"].(string)); status != http.StatusUnauthorized {
		t.Errorf("expected the forgotten client's token to be refused, got %d", status)
	}
	if status, _ := mcpStatus(t, fleet, kept["access_token"].(string)); status != http.StatusOK {
		t.Errorf("expected the up-front client's token to keep working, got %d", status)
	}
	clients := srv.State().OAuth.Clients
	if len(clients) != 2 || clients[0].ClientID != "c1" || clients[1].ClientID != "c2" {
		t.Errorf("expected the declared c1 and c2 to stay registered, got %+v", clients)
	}

	// Nothing left to forget is refused rather than silently ignored.
	if resp, _ := post(t, fleet.URL()+"/control/alpha/oauth/forget", map[string]any{}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 with no dynamic client left, got %d", resp.StatusCode)
	}
}

func TestQueuedOAuthFailuresFireThenClear(t *testing.T) {
	fleet, srv := oauthFleet(t, map[string]any{
		"clients": []any{map[string]any{"client_id": "c1", "client_secret": "s1"}},
	})
	code, verifier := codeFor(t, fleet, "dave")
	issued := exchange(t, fleet, code, verifier)
	rt := issued["refresh_token"].(string)

	post(t, fleet.URL()+"/control/alpha/oauth/fail", map[string]any{"fail": map[string]any{
		"endpoint": "token", "grant_type": "refresh_token", "status": 503, "error": "temporarily_unavailable", "count": 2,
	}})
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"c1"}, "client_secret": {"s1"}}
	for i := 0; i < 2; i++ {
		if status, out := token(t, fleet, form); status != http.StatusServiceUnavailable || out["error"] != "temporarily_unavailable" {
			t.Fatalf("refresh %d: expected the queued 503, got %d %v", i+1, status, out)
		}
	}
	if status, _ := token(t, fleet, form); status != http.StatusOK {
		t.Errorf("expected the third refresh to succeed once the queue is spent, got %d", status)
	}
	if c := srv.State().OAuth.Counters; c.TokenRefresh != 3 || c.TokenErrors != 2 {
		t.Errorf("expected 3 refresh requests and 2 errors, got %+v", c)
	}

	post(t, fleet.URL()+"/control/alpha/oauth/fail", map[string]any{"fail": map[string]any{"endpoint": "register", "status": 400}})
	_, state := post(t, fleet.URL()+"/control/alpha/faults/clear", nil)
	if len(state.OAuth.PendingFails) != 0 {
		t.Errorf("expected faults/clear to drop queued failures, got %+v", state.OAuth.PendingFails)
	}

	for name, body := range map[string]map[string]any{
		"unknown endpoint": {"fail": map[string]any{"endpoint": "authorize", "status": 500}},
		"success status":   {"fail": map[string]any{"endpoint": "token", "status": 200}},
	} {
		if resp, _ := post(t, fleet.URL()+"/control/alpha/oauth/fail", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, resp.StatusCode)
		}
	}
}

func TestOAuthVerbsNeedOAuthAndAValidConfig(t *testing.T) {
	fleet, _ := newFleetWithTools(t, chaosmock.Tool{Name: "echo_tool"})
	if resp, _ := post(t, fleet.URL()+"/control/alpha/oauth/expire", map[string]any{}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for an oauth verb on a server without oauth, got %d", resp.StatusCode)
	}
	resp, _ := post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{"challenge": "loud"}}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for an unknown challenge style, got %d", resp.StatusCode)
	}
	// Without OAuth the metadata does not exist.
	res, err := http.Get(fleet.URL() + "/.well-known/oauth-authorization-server/s/alpha/as")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for metadata with oauth off, got %d", res.StatusCode)
	}
}

// TestAuthorizationServerPublishesConfiguredAuthorizationEndpoint: authorization_endpoint
// replaces the published authorization endpoint verbatim, even a value that is not a web
// address, so a client's check of a discovered endpoint can be exercised. Empty keeps the
// server's own /authorize.
func TestAuthorizationServerPublishesConfiguredAuthorizationEndpoint(t *testing.T) {
	published := func(fleet *chaosmock.Fleet) any {
		t.Helper()
		resp, err := http.Get(fleet.URL() + "/.well-known/oauth-authorization-server/s/alpha/as")
		if err != nil {
			t.Fatalf("metadata request failed: %v", err)
		}
		defer resp.Body.Close()
		var meta map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
			t.Fatalf("metadata is not JSON: %v", err)
		}
		if meta["token_endpoint"] != fleet.URL()+"/s/alpha/as/token" {
			t.Errorf("the token endpoint must stay the server's own, got %v", meta["token_endpoint"])
		}
		return meta["authorization_endpoint"]
	}

	fleet, _ := oauthFleet(t, map[string]any{"authorization_endpoint": "javascript:alert(1)"})
	if got := published(fleet); got != "javascript:alert(1)" {
		t.Errorf("expected the configured authorization_endpoint, got %v", got)
	}
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{}}})
	if got := published(fleet); got != fleet.URL()+"/s/alpha/as/authorize" {
		t.Errorf("expected the server's own authorize endpoint once the override is cleared, got %v", got)
	}
}

// TestAuthorizationServerPublishesConfiguredRegistrationEndpoint: registration_endpoint
// replaces the published registration endpoint verbatim, so a client's handling of a
// discovered endpoint on another host can be exercised. Empty keeps the server's own
// /register, and registration false still publishes none.
func TestAuthorizationServerPublishesConfiguredRegistrationEndpoint(t *testing.T) {
	published := func(fleet *chaosmock.Fleet) (any, bool) {
		t.Helper()
		resp, err := http.Get(fleet.URL() + "/.well-known/oauth-authorization-server/s/alpha/as")
		if err != nil {
			t.Fatalf("metadata request failed: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("metadata read failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("metadata answered %d, want 200: %s", resp.StatusCode, body)
		}
		var meta map[string]any
		if err := json.Unmarshal(body, &meta); err != nil {
			t.Fatalf("metadata is not JSON: %v: %s", err, body)
		}
		got, ok := meta["registration_endpoint"]
		return got, ok
	}

	fleet, _ := oauthFleet(t, map[string]any{"registration_endpoint": "http://private.proxy.test:9/s/alpha/as/register"})
	if got, _ := published(fleet); got != "http://private.proxy.test:9/s/alpha/as/register" {
		t.Errorf("expected the configured registration_endpoint, got %v", got)
	}
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{}}})
	if got, _ := published(fleet); got != fleet.URL()+"/s/alpha/as/register" {
		t.Errorf("expected the server's own registration endpoint once the override is cleared, got %v", got)
	}
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{"registration": false, "registration_endpoint": "http://localhost:9/register"}}})
	if got, ok := published(fleet); ok {
		t.Errorf("expected no registration endpoint with registration off, got %v", got)
	}
}

// TestAuthorizationServerTakesClientMetadataDocuments: an https client_id is fetched as a Client
// ID Metadata Document through metadata_documents_via, with the document's own host and scheme in
// Host and X-Forwarded-Proto, once per client, and the client then redeems its code with no
// secret. A document naming another URL is refused, and its redirect URIs bind the client like a
// registered one's. "accepted" takes documents without announcing them; with the field off such a
// client_id is unknown and nothing is fetched.
func TestAuthorizationServerTakesClientMetadataDocuments(t *testing.T) {
	const docURL = "https://docs.example.test/client.json"
	var mu sync.Mutex
	var seen []string
	docs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+" "+r.Header.Get("X-Forwarded-Proto")+" "+r.URL.Path)
		mu.Unlock()
		clientID := "https://" + r.Host + r.URL.Path
		if r.URL.Path == "/wrong.json" {
			clientID = "https://docs.example.test/other.json"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": clientID, "client_name": "docs", "redirect_uris": []string{testRedirect}, "token_endpoint_auth_method": "none"})
	}))
	t.Cleanup(docs.Close)

	fleet, srv := oauthFleet(t, map[string]any{"metadata_documents": "advertised", "metadata_documents_via": docs.URL})
	advertised := func() any {
		resp, err := http.Get(fleet.URL() + "/.well-known/oauth-authorization-server/s/alpha/as")
		if err != nil {
			t.Fatalf("metadata request failed: %v", err)
		}
		defer resp.Body.Close()
		var meta map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
			t.Fatalf("metadata is not JSON: %v", err)
		}
		return meta["client_id_metadata_document_supported"]
	}
	verifier, err := client.GenerateCodeVerifier()
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	authURL := func(clientID, redirect string) string {
		return fleet.URL() + "/s/alpha/as/authorize?" + url.Values{
			"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "state": {"st"},
			"code_challenge": {client.GenerateCodeChallenge(verifier)}, "code_challenge_method": {"S256"},
		}.Encode()
	}
	refused := func(what, clientID, redirect string) {
		t.Helper()
		resp, err := noRedirect.Get(authURL(clientID, redirect))
		if err != nil {
			t.Fatalf("%s: authorize request failed: %v", what, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: authorize returned %d, want 400", what, resp.StatusCode)
		}
	}
	fetches := func() int64 { return srv.State().OAuth.Counters.MetadataDocumentFetches }

	if advertised() != true {
		t.Errorf("advertised: metadata must carry client_id_metadata_document_supported true")
	}
	back := authorize(t, authURL(docURL, testRedirect))
	status, out := token(t, fleet, url.Values{
		"grant_type": {"authorization_code"}, "code": {back.Get("code")}, "code_verifier": {verifier},
		"client_id": {docURL}, "redirect_uri": {testRedirect},
	})
	if status != http.StatusOK {
		t.Fatalf("code exchange with no secret returned %d: %v", status, out)
	}
	authorize(t, authURL(docURL, testRedirect))
	if got := fetches(); got != 1 {
		t.Errorf("a known document client must not be fetched again: %d fetches", got)
	}
	mu.Lock()
	if len(seen) != 1 || seen[0] != "docs.example.test https /client.json" {
		t.Errorf("the fetch must reach the via base with the document's host and scheme, saw %q", seen)
	}
	mu.Unlock()

	refused("a document naming another URL", "https://docs.example.test/wrong.json", testRedirect)
	refused("a redirect_uri the document does not list", "https://docs.example.test/second.json", "http://127.0.0.1:2/elsewhere")
	if got := fetches(); got != 3 {
		t.Errorf("each new document is fetched once: %d fetches, want 3", got)
	}
	found := false
	for _, e := range srv.State().OAuth.Log {
		if e.Endpoint == "metadata_document" && e.ClientID == "https://docs.example.test/wrong.json" {
			found = e.Status == http.StatusBadRequest && strings.Contains(e.Error, "does not match its URL")
		}
	}
	if !found {
		t.Errorf("the refused document must be logged with its reason, log %+v", srv.State().OAuth.Log)
	}

	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{"metadata_documents": "accepted", "metadata_documents_via": docs.URL}}})
	if advertised() != nil {
		t.Errorf("accepted: metadata must not announce documents")
	}
	authorize(t, authURL("https://docs.example.test/third.json", testRedirect))

	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{}}})
	refused("documents off", "https://docs.example.test/fourth.json", testRedirect)
	if got := fetches(); got != 4 {
		t.Errorf("with documents off nothing is fetched: %d fetches, want 4", got)
	}

	// A per-host override: docs.example.test is served, every other host goes through a closed port.
	post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": map[string]any{
		"metadata_documents": "advertised", "metadata_documents_via": "http://127.0.0.1:9",
		"metadata_documents_via_hosts": map[string]string{"docs.example.test": docs.URL},
	}}})
	refused("a document behind a closed port", "https://private.example.test/client.json", testRedirect)
	authorize(t, authURL("https://docs.example.test/fifth.json", testRedirect))

	for _, bad := range []map[string]any{{"metadata_documents": "sometimes"}, {"metadata_documents": "advertised", "metadata_documents_via": "ftp://docs"}, {"metadata_documents_via_hosts": map[string]string{"x": "ftp://docs"}}} {
		if resp, _ := post(t, fleet.URL()+"/control/alpha/auth", map[string]any{"auth": map[string]any{"oauth": bad}}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", bad, resp.StatusCode)
		}
	}
}

// signES256 signs claims as an ES256 JWT with key.
func signES256(t *testing.T, key *ecdsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	signingInput := enc(map[string]string{"alg": "ES256", "typ": "JWT"}) + "." + enc(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// TestAuthorizationServerIssuesClientCredentialsTokens: with client_credentials
// on, a pre-registered client gets a token that the MCP endpoint accepts, with a
// secret or with a private_key_jwt assertion; a wrong audience, a keyed client
// with no assertion or a disabled grant is refused.
func TestAuthorizationServerIssuesClientCredentialsTokens(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	publicPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	fleet, _ := oauthFleet(t, map[string]any{"client_credentials": true, "clients": []map[string]any{
		{"client_id": "svc", "client_secret": "S1"},
		{"client_id": "keyed", "public_key_pem": publicPEM},
	}})
	tokenURL := fleet.URL() + "/s/alpha/as/token"

	status, out := token(t, fleet, url.Values{"grant_type": {"client_credentials"}, "client_id": {"svc"}, "client_secret": {"S1"}, "scope": {"read"}})
	if status != http.StatusOK || out["refresh_token"] != nil {
		t.Fatalf("secret: expected a token without a refresh token, got %d %v", status, out)
	}
	if code, body := mcpStatus(t, fleet, out["access_token"].(string)); code != http.StatusOK {
		t.Fatalf("the issued token must open the MCP endpoint, got %d: %s", code, body)
	}

	assertion := func(aud string) string {
		return signES256(t, key, map[string]any{"iss": "keyed", "sub": "keyed", "aud": aud, "exp": time.Now().Add(time.Minute).Unix(), "jti": "j1"})
	}
	form := func(a string) url.Values {
		return url.Values{"grant_type": {"client_credentials"}, "client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {a}}
	}
	if status, out := token(t, fleet, form(assertion(tokenURL))); status != http.StatusOK {
		t.Fatalf("private_key_jwt: expected a token, got %d %v", status, out)
	}
	if status, out := token(t, fleet, form(assertion("https://elsewhere.example/token"))); status != http.StatusUnauthorized || out["error"] != "invalid_client" {
		t.Fatalf("wrong aud: expected invalid_client, got %d %v", status, out)
	}
	if status, out := token(t, fleet, url.Values{"grant_type": {"client_credentials"}, "client_id": {"keyed"}}); status != http.StatusUnauthorized || out["error"] != "invalid_client" {
		t.Fatalf("keyed client without an assertion: expected invalid_client, got %d %v", status, out)
	}

	plain, _ := oauthFleet(t, map[string]any{"clients": []map[string]any{{"client_id": "svc", "client_secret": "S1"}}})
	if status, out := token(t, plain, url.Values{"grant_type": {"client_credentials"}, "client_id": {"svc"}, "client_secret": {"S1"}}); status != http.StatusBadRequest || out["error"] != "unsupported_grant_type" {
		t.Fatalf("grant off: expected unsupported_grant_type, got %d %v", status, out)
	}
}
