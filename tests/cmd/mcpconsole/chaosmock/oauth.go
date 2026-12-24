package chaosmock

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A virtual server can be made an OAuth 2.1 protected resource with its own
// authorization server, so a client's whole upstream OAuth path runs for real:
// discovery (RFC 9728, RFC 8414), dynamic registration (RFC 7591) or Client
// ID Metadata Documents, authorization with PKCE (RFC 7636), and token
// exchange and refresh (RFC 6749, with RFC 8707 resource indicators).
//
// Consent is approved automatically. A test follows the authorization URL
// with a client that does not follow redirects and reads the code off the
// Location header, and picks who approves with login_hint, as OpenID Connect
// does. No browser is involved, and the identity that approved is the one the
// server then attributes calls to, so per-user isolation is checkable from the
// counters.
//
// Paths derive from the server name, like every other mock path:
//
//	/.well-known/oauth-protected-resource/s/<name>/mcp   protected resource metadata (also /sse)
//	/.well-known/oauth-authorization-server/s/<name>/as  authorization server metadata
//	/s/<name>/as/register, /authorize, /token            the authorization server
//
// The root well-known paths stay 404: one fleet hosts many servers, so only the
// path-inserted forms can name one.

// OAuthConfig turns OAuth on for a server. It is set through Auth.OAuth.
type OAuthConfig struct {
	// Resource is the resource identifier the metadata publishes. Empty
	// means the URL of the endpoint the metadata describes.
	Resource string `json:"resource,omitempty"`
	// Challenge "bare" answers an unauthenticated request with a challenge
	// that names no metadata, so a client has to find it by convention.
	// Empty sends resource_metadata.
	Challenge string `json:"challenge,omitempty"`
	// ChallengeScope adds scope="..." to the challenge.
	ChallengeScope string `json:"challenge_scope,omitempty"`
	// Registration false removes dynamic registration: no
	// registration_endpoint in the metadata, and register answers 404.
	Registration *bool `json:"registration,omitempty"`
	// Clients are registered up front, for a client configured with a
	// client_id rather than registering itself.
	Clients []OAuthClient `json:"clients,omitempty"`
	// ApproveAs is the identity that approves an authorization request
	// that carries no login_hint. Empty means "user".
	ApproveAs string `json:"approve_as,omitempty"`
	// Deny ends every authorization request in access_denied.
	Deny bool `json:"deny,omitempty"`
	// AccessTTL is how long an access token lives. Zero means an hour.
	AccessTTL Duration `json:"access_ttl,omitempty"`
	// RotateRefresh issues a new refresh token on every refresh and retires
	// the one presented.
	RotateRefresh bool `json:"rotate_refresh,omitempty"`
	// RevokeOnReuse, with RotateRefresh, revokes the whole grant when a
	// refresh token it rotated away is presented again, as Notion's MCP
	// server does.
	RevokeOnReuse bool `json:"revoke_on_reuse,omitempty"`
	// MetadataDocuments takes a client_id that is an https URL as a Client ID
	// Metadata Document: the server fetches it at authorization, checks it and
	// knows the client as a public one from then on. "advertised" also
	// announces support in the metadata; "accepted" takes documents without
	// announcing it. Empty treats such a client_id as any unknown one.
	MetadataDocuments string `json:"metadata_documents,omitempty"`
	// MetadataDocumentsVia is the base URL documents are fetched through: the
	// document URL's scheme and host are replaced by this base's, and its own
	// host and scheme are sent as Host and X-Forwarded-Proto. A document named
	// under an address nothing resolves can then be served by a local process.
	// Empty fetches the document URL itself.
	MetadataDocumentsVia string `json:"metadata_documents_via,omitempty"`
	// MetadataDocumentsViaHosts overrides MetadataDocumentsVia per document host, so one host can be
	// unreachable (a closed port) while another, a hosted copy, is served.
	MetadataDocumentsViaHosts map[string]string `json:"metadata_documents_via_hosts,omitempty"`
	// ClientCredentials accepts the client_credentials grant and advertises it,
	// with private_key_jwt client authentication and the ES256 and RS256
	// algorithms it verifies.
	ClientCredentials bool `json:"client_credentials,omitempty"`
	// AuthorizationEndpoint replaces the authorization_endpoint the metadata
	// publishes, verbatim and unchecked, so a client's handling of a bad
	// discovered endpoint (a javascript: URL, say) can be tested. Empty
	// publishes the server's own /authorize.
	AuthorizationEndpoint string `json:"authorization_endpoint,omitempty"`
	// RegistrationEndpoint replaces the registration_endpoint the metadata
	// publishes when registration is on, verbatim and unchecked, so a client's
	// handling of a discovered endpoint on another host can be tested. Empty
	// publishes the server's own /register.
	RegistrationEndpoint string `json:"registration_endpoint,omitempty"`
}

// validate rejects a configuration the server would otherwise misread.
func (c *OAuthConfig) validate() error {
	if c.Challenge != "" && c.Challenge != "bare" {
		return fmt.Errorf(`oauth challenge must be "bare" or empty, got %q`, c.Challenge)
	}
	if c.RevokeOnReuse && !c.RotateRefresh {
		return fmt.Errorf("oauth revoke_on_reuse needs rotate_refresh")
	}
	if c.MetadataDocuments != "" && c.MetadataDocuments != "advertised" && c.MetadataDocuments != "accepted" {
		return fmt.Errorf(`oauth metadata_documents must be "advertised", "accepted" or empty, got %q`, c.MetadataDocuments)
	}
	if c.MetadataDocumentsVia != "" {
		via, err := url.Parse(c.MetadataDocumentsVia)
		if err != nil || (via.Scheme != "http" && via.Scheme != "https") || via.Host == "" {
			return fmt.Errorf("oauth metadata_documents_via must be an http or https URL, got %q", c.MetadataDocumentsVia)
		}
	}
	for host, base := range c.MetadataDocumentsViaHosts {
		via, err := url.Parse(base)
		if err != nil || (via.Scheme != "http" && via.Scheme != "https") || via.Host == "" {
			return fmt.Errorf("oauth metadata_documents_via_hosts[%q] must be an http or https URL, got %q", host, base)
		}
	}
	for _, client := range c.Clients {
		if client.ClientID == "" {
			return fmt.Errorf("every oauth client needs a client_id")
		}
	}
	return nil
}

// OAuthClient is a client the authorization server knows.
type OAuthClient struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"` // empty: a public client
	RedirectURIs []string `json:"redirect_uris,omitempty"` // empty: any redirect_uri is accepted
	// Registration fills in the rest; they are shown, not configured.
	AuthMethod string `json:"token_endpoint_auth_method,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Dynamic    bool   `json:"dynamic,omitempty"`
	ClientName string `json:"client_name,omitempty"`
	ClientURI  string `json:"client_uri,omitempty"`
	LogoURI    string `json:"logo_uri,omitempty"`
	// PublicKeyPEM verifies the client's private_key_jwt assertions (PKIX "PUBLIC KEY", EC P-256 or RSA).
	PublicKeyPEM string `json:"public_key_pem,omitempty"`
}

// allows reports whether redirectURI may be used with this client.
func (c *OAuthClient) allows(redirectURI string) bool {
	if len(c.RedirectURIs) == 0 {
		return true
	}
	for _, u := range c.RedirectURIs {
		if u == redirectURI {
			return true
		}
	}
	return false
}

// OAuthFail queues failures on the authorization server: the next Count
// requests to Endpoint (prm, metadata, register or token), only token requests
// of GrantType when it is set, answer Status with an OAuth error body.
type OAuthFail struct {
	Endpoint  string `json:"endpoint"`
	GrantType string `json:"grant_type,omitempty"`
	Status    int    `json:"status"`
	Error     string `json:"error,omitempty"` // default "server_error"
	Count     int    `json:"count,omitempty"` // default 1
}

// OAuthCounters tallies what the authorization server was asked. Token
// requests count by grant type whether they succeed or not; TokenErrors counts
// the ones that failed, and Rejected counts requests the protected resource
// turned away.
type OAuthCounters struct {
	PRM          int64 `json:"prm"`
	Metadata     int64 `json:"metadata"`
	Register     int64 `json:"register"`
	Authorize    int64 `json:"authorize"`
	TokenCode    int64 `json:"token_code"`
	TokenRefresh int64 `json:"token_refresh"`
	// TokenClientCredentials counts client_credentials token requests.
	TokenClientCredentials int64 `json:"token_client_credentials"`
	TokenErrors            int64 `json:"token_errors"`
	Rejected               int64 `json:"rejected"`
	// ReuseRevocations counts grants revoked by RevokeOnReuse.
	ReuseRevocations int64 `json:"reuse_revocations"`
	// MetadataDocumentFetches counts Client ID Metadata Documents fetched,
	// whether or not they were accepted.
	MetadataDocumentFetches int64 `json:"metadata_document_fetches"`
}

// OAuthLogEntry records one authorization server request with the raw values
// it carried and issued. This is a test server, so secrets are shown: checking
// that a client sent the right secret, verifier or refresh token is the point.
type OAuthLogEntry struct {
	Seq                int    `json:"seq"`
	Endpoint           string `json:"endpoint"`
	Status             int    `json:"status"`
	GrantType          string `json:"grant_type,omitempty"`
	ClientID           string `json:"client_id,omitempty"`
	ClientSecret       string `json:"client_secret,omitempty"`
	RedirectURI        string `json:"redirect_uri,omitempty"`
	Scope              string `json:"scope,omitempty"`
	Resource           string `json:"resource,omitempty"`
	State              string `json:"state,omitempty"`
	LoginHint          string `json:"login_hint,omitempty"`
	Identity           string `json:"identity,omitempty"`
	PKCE               string `json:"pkce,omitempty"`        // ok, missing or mismatch
	ClientAuth         string `json:"client_auth,omitempty"` // client_secret_basic, client_secret_post or private_key_jwt
	RefreshToken       string `json:"refresh_token,omitempty"`
	IssuedAccessToken  string `json:"issued_access_token,omitempty"`
	IssuedRefreshToken string `json:"issued_refresh_token,omitempty"`
	Error              string `json:"error,omitempty"`
}

// OAuthGrant is one approval: an identity, the client it approved, and the
// tokens currently standing for it.
type OAuthGrant struct {
	Identity        string    `json:"identity"`
	ClientID        string    `json:"client_id"`
	Scope           string    `json:"scope,omitempty"`
	Resource        string    `json:"resource,omitempty"`
	AccessToken     string    `json:"access_token"`
	AccessExpiresAt time.Time `json:"access_expires_at"`
	AccessValid     bool      `json:"access_valid"`
	RefreshToken    string    `json:"refresh_token"`
	Revoked         bool      `json:"revoked"`
}

// OAuthState is the authorization server's readable state.
type OAuthState struct {
	Clients      []OAuthClient   `json:"clients"`
	Grants       []OAuthGrant    `json:"grants"`
	Counters     OAuthCounters   `json:"counters"`
	PendingFails []OAuthFail     `json:"pending_fails"`
	Log          []OAuthLogEntry `json:"log"`
}

// oauthLogCap bounds the log; a long run keeps the most recent entries.
const oauthLogCap = 500

// oauthCodeTTL is how long an authorization code stays redeemable.
const oauthCodeTTL = 10 * time.Minute

// oauthState is one server's authorization server: its client registry,
// outstanding codes, grants and tokens. It lives as long as the server, so
// re-adding a server starts it empty, and changing the OAuth configuration
// keeps it, so a scenario can switch on Deny without losing its clients.
type oauthState struct {
	mu       sync.Mutex
	clients  map[string]*OAuthClient
	order    []string // client ids in registration order
	codes    map[string]*oauthCode
	grants   []*oauthGrant
	access   map[string]*oauthAccess
	refresh  map[string]*oauthGrant // live refresh tokens
	retired  map[string]*oauthGrant // refresh tokens rotated away
	fails    []OAuthFail
	counters OAuthCounters
	log      []OAuthLogEntry
	seq      int
	dcr      int
}

// oauthCode is an issued authorization code and what it is bound to.
type oauthCode struct {
	clientID, redirectURI, challenge, scope, resource, identity string
	expires                                                     time.Time
	used                                                        bool
}

// oauthGrant is the live form of OAuthGrant.
type oauthGrant struct {
	identity, clientID, scope, resource string
	accessToken, refreshToken           string
	revoked                             bool
}

// oauthAccess is one access token. Earlier access tokens of a grant stay valid
// until they expire, as with a real server, so a refresh does not by itself
// break a connection still holding the previous one.
type oauthAccess struct {
	grant   *oauthGrant
	expires time.Time
}

// newOAuthState returns an empty authorization server.
func newOAuthState() *oauthState {
	return &oauthState{
		clients: map[string]*OAuthClient{},
		codes:   map[string]*oauthCode{},
		access:  map[string]*oauthAccess{},
		refresh: map[string]*oauthGrant{},
		retired: map[string]*oauthGrant{},
	}
}

// addClient registers c, a client declared up front, replacing a client with the
// same id. A declared client is never a dynamic one, whatever its dynamic field
// says, so forget keeps it.
func (o *oauthState) addClient(c OAuthClient) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c.Dynamic = false
	o.putClient(c)
}

// putClient registers c. Callers hold o.mu.
func (o *oauthState) putClient(c OAuthClient) {
	if _, exists := o.clients[c.ClientID]; !exists {
		o.order = append(o.order, c.ClientID)
	}
	o.clients[c.ClientID] = &c
}

// record appends a log entry under the next sequence number. Callers hold
// o.mu.
func (o *oauthState) record(e OAuthLogEntry) {
	o.seq++
	e.Seq = o.seq
	o.log = append(o.log, e)
	if len(o.log) > oauthLogCap {
		o.log = o.log[len(o.log)-oauthLogCap:]
	}
}

// takeFail consumes one queued failure matching the request, if any.
// Callers hold o.mu.
func (o *oauthState) takeFail(endpoint, grantType string) (OAuthFail, bool) {
	for i, f := range o.fails {
		if f.Endpoint != endpoint || (f.GrantType != "" && f.GrantType != grantType) {
			continue
		}
		o.fails[i].Count--
		if o.fails[i].Count <= 0 {
			o.fails = append(o.fails[:i], o.fails[i+1:]...)
		}
		return f, true
	}
	return OAuthFail{}, false
}

// queueFail adds a failure to the queue after filling its defaults.
func (o *oauthState) queueFail(f OAuthFail) error {
	switch f.Endpoint {
	case "prm", "metadata", "register", "token":
	default:
		return fmt.Errorf("oauth fail endpoint must be prm, metadata, register or token, got %q", f.Endpoint)
	}
	if f.Status < 400 {
		return fmt.Errorf("oauth fail status must be an error status, got %d", f.Status)
	}
	if f.Error == "" {
		f.Error = "server_error"
	}
	if f.Count <= 0 {
		f.Count = 1
	}
	o.mu.Lock()
	o.fails = append(o.fails, f)
	o.mu.Unlock()
	return nil
}

// clearFails drops every queued failure.
func (o *oauthState) clearFails() {
	o.mu.Lock()
	o.fails = nil
	o.mu.Unlock()
}

// resetCounters zeroes the tallies and the log. Clients, grants and tokens
// are live facts and stay.
func (o *oauthState) resetCounters() {
	o.mu.Lock()
	o.counters = OAuthCounters{}
	o.log = nil
	o.mu.Unlock()
}

// identityFor resolves an access token to the identity that approved it, or
// gives the reason it is not accepted.
func (o *oauthState) identityFor(token string) (string, string) {
	if token == "" {
		return "", "no bearer token"
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	a, ok := o.access[token]
	switch {
	case !ok:
		return "", "unknown token"
	case a.grant.revoked:
		return "", "token revoked"
	case !time.Now().Before(a.expires):
		return "", "token expired"
	}
	return a.grant.identity, ""
}

// expire makes every live access token of identity, or of everyone when
// identity is empty, fail at the protected resource from now on. Refresh
// tokens are untouched, and a client's own idea of the expiry is not, which is
// exactly an upstream rejecting a token the client still believes is good.
func (o *oauthState) expire(identity string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	n := 0
	for _, a := range o.access {
		if (identity == "" || a.grant.identity == identity) && !a.grant.revoked && now.Before(a.expires) {
			a.expires = now
			n++
		}
	}
	return n
}

// revoke ends whole grants: their access tokens fail at the protected
// resource and their refresh tokens get invalid_grant. It matches grants by
// identity, by one of their tokens, or every grant when both are empty.
func (o *oauthState) revoke(identity, token string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, g := range o.grants {
		if g.revoked {
			continue
		}
		matches := identity == "" && token == ""
		if identity != "" && g.identity == identity {
			matches = true
		}
		if token != "" {
			if a, ok := o.access[token]; ok && a.grant == g {
				matches = true
			}
			if o.refresh[token] == g {
				matches = true
			}
		}
		if matches {
			g.revoked = true
			n++
		}
	}
	return n
}

// forget drops every dynamically registered client and ends its grants, the
// way an authorization server that does not keep its registrations (one that
// loses them on restart, or once their tokens expire) stops recognising them:
// authorize answers an unknown client_id, refresh gets invalid_client, and
// their access tokens fail at the protected resource. A client registered up
// front is kept. Returns how many clients it dropped.
func (o *oauthState) forget() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	kept := make([]string, 0, len(o.order))
	for _, id := range o.order {
		if c := o.clients[id]; c != nil && c.Dynamic {
			delete(o.clients, id)
			n++
			continue
		}
		kept = append(kept, id)
	}
	o.order = kept
	for _, g := range o.grants {
		if _, known := o.clients[g.clientID]; !known {
			g.revoked = true
		}
	}
	return n
}

// issueAccess mints an access token for g. Callers hold o.mu.
func (o *oauthState) issueAccess(g *oauthGrant, ttl time.Duration) string {
	token := "at_" + randomID()
	o.access[token] = &oauthAccess{grant: g, expires: time.Now().Add(ttl)}
	g.accessToken = token
	return token
}

// issueRefresh mints a refresh token for g, retiring the one it replaces.
// Callers hold o.mu.
func (o *oauthState) issueRefresh(g *oauthGrant) string {
	if g.refreshToken != "" {
		delete(o.refresh, g.refreshToken)
		o.retired[g.refreshToken] = g
	}
	token := "rt_" + randomID()
	o.refresh[token] = g
	g.refreshToken = token
	return token
}

// snapshot returns the readable state.
func (o *oauthState) snapshot() *OAuthState {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := &OAuthState{
		Clients:      make([]OAuthClient, 0, len(o.order)),
		Grants:       make([]OAuthGrant, 0, len(o.grants)),
		Counters:     o.counters,
		PendingFails: append([]OAuthFail{}, o.fails...),
		Log:          append([]OAuthLogEntry{}, o.log...),
	}
	for _, id := range o.order {
		out.Clients = append(out.Clients, *o.clients[id])
	}
	now := time.Now()
	for _, g := range o.grants {
		a := o.access[g.accessToken]
		out.Grants = append(out.Grants, OAuthGrant{
			Identity:        g.identity,
			ClientID:        g.clientID,
			Scope:           g.scope,
			Resource:        g.resource,
			AccessToken:     g.accessToken,
			AccessExpiresAt: a.expires,
			AccessValid:     !g.revoked && now.Before(a.expires),
			RefreshToken:    g.refreshToken,
			Revoked:         g.revoked,
		})
	}
	return out
}

// baseURL is the scheme and host the request reached the fleet on. Every URL
// the server publishes is built from it, so a client that dialled 127.0.0.1 is
// sent back to 127.0.0.1 rather than to a name its network policy may refuse.
func baseURL(r *http.Request) string {
	// X-Forwarded-Proto comes from the mock's own TLS-inspecting proxy, which relays decrypted https as http.
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// issuer is this server's authorization server identifier.
func (s *Server) issuer(r *http.Request) string {
	return baseURL(r) + "/s/" + s.name + "/as"
}

// authenticate resolves the caller of r and answers 401 itself when the
// caller may not proceed. With OAuth on, the bearer token must be a live
// access token this server's authorization server issued, or one of the static
// bearer tokens, and a refusal carries the challenge discovery starts from.
// The 401 body is plain text: a client that receives a JSON object with an
// error status may read it as a JSON-RPC response and never see the status.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	a := s.auth.get()
	if a.SigV4 != nil {
		// routeServer verified the signature before dispatching here, unless SigV4
		// was turned on after it routed the request.
		identity, verified := r.Context().Value(sigv4IdentityKey{}).(string)
		if !verified {
			http.Error(w, "unverified SigV4 request", http.StatusUnauthorized)
			return "", false
		}
		return identity, true
	}
	if a.OAuth == nil {
		res := s.auth.check(r.Header)
		if !res.OK {
			// A genuine credential rejection, distinct from an injected
			// 401. Both produce 401 on the wire, but only this one reflects
			// what the caller actually presented, and only this one changes
			// when a token is revoked.
			w.Header().Set("WWW-Authenticate", `Bearer realm="chaosmock"`)
			http.Error(w, res.Reason, http.StatusUnauthorized)
			return "", false
		}
		return res.Identity, true
	}

	token := bearerToken(r.Header)
	if identity, ok := a.Bearer[token]; ok && token != "" {
		return identity, true
	}
	identity, reason := s.oauth.identityFor(token)
	if reason == "" {
		return identity, true
	}

	s.oauth.mu.Lock()
	s.oauth.counters.Rejected++
	s.oauth.mu.Unlock()

	challenge := `Bearer realm="chaosmock"`
	if a.OAuth.Challenge != "bare" {
		challenge = fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource%s"`, baseURL(r), r.URL.Path)
		if a.OAuth.ChallengeScope != "" {
			challenge += fmt.Sprintf(`, scope="%s"`, a.OAuth.ChallengeScope)
		}
		if token != "" {
			challenge += `, error="invalid_token"`
		}
	}
	w.Header().Set("WWW-Authenticate", challenge)
	http.Error(w, "invalid_token: "+reason, http.StatusUnauthorized)
	return "", false
}

// failOAuth answers with a queued failure for endpoint, if one is due, and
// reports whether it did.
func (s *Server) failOAuth(w http.ResponseWriter, endpoint, grantType string, entry OAuthLogEntry) bool {
	s.oauth.mu.Lock()
	f, ok := s.oauth.takeFail(endpoint, grantType)
	if ok {
		if endpoint == "token" {
			s.oauth.counters.TokenErrors++
		}
		entry.Status, entry.Error = f.Status, f.Error
		s.oauth.record(entry)
	}
	s.oauth.mu.Unlock()
	if ok {
		writeOAuthError(w, f.Status, f.Error, "injected failure")
	}
	return ok
}

// writeOAuthError writes an RFC 6749 error response.
func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

// ServeProtectedResourceMetadata answers RFC 9728 metadata for the resource at
// resourcePath, one of this server's transport endpoints.
func (s *Server) ServeProtectedResourceMetadata(w http.ResponseWriter, r *http.Request, resourcePath string) {
	cfg := s.auth.get().OAuth
	if cfg == nil {
		http.NotFound(w, r)
		return
	}
	if s.failOAuth(w, "prm", "", OAuthLogEntry{Endpoint: "prm"}) {
		return
	}
	resource := cfg.Resource
	if resource == "" {
		resource = baseURL(r) + resourcePath
	}
	s.oauth.mu.Lock()
	s.oauth.counters.PRM++
	s.oauth.record(OAuthLogEntry{Endpoint: "prm", Status: http.StatusOK, Resource: resource})
	s.oauth.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 resource,
		"authorization_servers":    []string{s.issuer(r)},
		"bearer_methods_supported": []string{"header"},
	})
}

// ServeAuthorizationServerMetadata answers RFC 8414 metadata. It never carries
// a resource field, so a client takes the resource from the protected
// resource metadata, which is where the specification puts it.
func (s *Server) ServeAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	cfg := s.auth.get().OAuth
	if cfg == nil {
		http.NotFound(w, r)
		return
	}
	if s.failOAuth(w, "metadata", "", OAuthLogEntry{Endpoint: "metadata"}) {
		return
	}
	s.oauth.mu.Lock()
	s.oauth.counters.Metadata++
	s.oauth.record(OAuthLogEntry{Endpoint: "metadata", Status: http.StatusOK})
	s.oauth.mu.Unlock()

	issuer := s.issuer(r)
	meta := map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/authorize",
		"token_endpoint":                        issuer + "/token",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
	}
	if cfg.AuthorizationEndpoint != "" {
		meta["authorization_endpoint"] = cfg.AuthorizationEndpoint
	}
	if cfg.Registration == nil || *cfg.Registration {
		meta["registration_endpoint"] = issuer + "/register"
		if cfg.RegistrationEndpoint != "" {
			meta["registration_endpoint"] = cfg.RegistrationEndpoint
		}
	}
	if cfg.MetadataDocuments == "advertised" {
		meta["client_id_metadata_document_supported"] = true
	}
	if cfg.ClientCredentials {
		meta["grant_types_supported"] = []string{"authorization_code", "refresh_token", "client_credentials"}
		meta["token_endpoint_auth_methods_supported"] = []string{"none", "client_secret_post", "client_secret_basic", "private_key_jwt"}
		meta["token_endpoint_auth_signing_alg_values_supported"] = []string{"ES256", "RS256"}
	}
	writeJSON(w, http.StatusOK, meta)
}

// ServeOAuth handles the authorization server's own endpoints under
// /s/<name>/as/.
func (s *Server) ServeOAuth(w http.ResponseWriter, r *http.Request, endpoint string) {
	cfg := s.auth.get().OAuth
	if cfg == nil {
		http.NotFound(w, r)
		return
	}
	switch endpoint {
	case "register":
		if cfg.Registration != nil && !*cfg.Registration {
			http.NotFound(w, r)
			return
		}
		s.serveRegister(w, r)
	case "authorize":
		s.serveAuthorize(w, r, cfg)
	case "token":
		s.serveToken(w, r, cfg)
	default:
		http.NotFound(w, r)
	}
}

// serveRegister handles RFC 7591 dynamic client registration. Every call mints
// a new client, so re-registering is observable as a new client_id.
func (s *Server) serveRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.failOAuth(w, "register", "", OAuthLogEntry{Endpoint: "register"}) {
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		Scope                   string   `json:"scope"`
		ClientURI               string   `json:"client_uri"`
		LogoURI                 string   `json:"logo_uri"`
	}
	// Unknown metadata is accepted, as RFC 7591 asks of a server.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "body is not a JSON object")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	method := req.TokenEndpointAuthMethod
	if method == "" {
		method = "client_secret_basic" // the RFC 7591 default
	}

	s.oauth.mu.Lock()
	s.oauth.dcr++
	client := OAuthClient{
		ClientID:     fmt.Sprintf("dcr-%d-%s", s.oauth.dcr, randomID()[:8]),
		RedirectURIs: req.RedirectURIs,
		AuthMethod:   method,
		Scope:        req.Scope,
		Dynamic:      true,
		ClientName:   req.ClientName,
		ClientURI:    req.ClientURI,
		LogoURI:      req.LogoURI,
	}
	if method != "none" {
		client.ClientSecret = "cs_" + randomID()
	}
	s.oauth.putClient(client)
	s.oauth.counters.Register++
	s.oauth.record(OAuthLogEntry{Endpoint: "register", Status: http.StatusCreated, ClientID: client.ClientID,
		RedirectURI: req.RedirectURIs[0], Scope: req.Scope})
	s.oauth.mu.Unlock()

	resp := map[string]any{
		"client_id":                  client.ClientID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                req.GrantTypes,
		"response_types":             req.ResponseTypes,
		"token_endpoint_auth_method": method,
	}
	if client.ClientSecret != "" {
		resp["client_secret"] = client.ClientSecret
	}
	if req.Scope != "" {
		resp["scope"] = req.Scope
	}
	writeJSON(w, http.StatusCreated, resp)
}

// serveAuthorize approves an authorization request at once. An unknown client
// or redirect_uri is answered here rather than redirected, as RFC 6749 4.1.2.1
// requires, since redirecting would send the error somewhere unverified.
// Everything else returns to the redirect_uri, with a code or an error.
func (s *Server) serveAuthorize(w http.ResponseWriter, r *http.Request, cfg *OAuthConfig) {
	q := r.URL.Query()
	entry := OAuthLogEntry{
		Endpoint:    "authorize",
		ClientID:    q.Get("client_id"),
		RedirectURI: q.Get("redirect_uri"),
		Scope:       q.Get("scope"),
		Resource:    q.Get("resource"),
		State:       q.Get("state"),
		LoginHint:   q.Get("login_hint"),
	}
	s.resolveMetadataDocument(cfg, entry.ClientID)

	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	s.oauth.counters.Authorize++

	client, known := s.oauth.clients[entry.ClientID]
	if !known || !client.allows(entry.RedirectURI) || (entry.RedirectURI == "" && len(client.RedirectURIs) != 1) {
		entry.Status, entry.Error = http.StatusBadRequest, "invalid_request"
		s.oauth.record(entry)
		http.Error(w, "unknown client_id or unregistered redirect_uri", http.StatusBadRequest)
		return
	}
	if entry.RedirectURI == "" {
		entry.RedirectURI = client.RedirectURIs[0]
	}

	entry.Identity = entry.LoginHint
	if entry.Identity == "" {
		entry.Identity = cfg.ApproveAs
	}
	if entry.Identity == "" {
		entry.Identity = "user"
	}

	switch {
	case q.Get("response_type") != "code":
		entry.Error = "unsupported_response_type"
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		entry.Error = "invalid_request"
	case cfg.Deny:
		entry.Error = "access_denied"
	}

	params := url.Values{}
	if entry.State != "" {
		params.Set("state", entry.State)
	}
	if entry.Error != "" {
		params.Set("error", entry.Error)
	} else {
		code := "code_" + randomID()
		s.oauth.codes[code] = &oauthCode{
			clientID:    client.ClientID,
			redirectURI: entry.RedirectURI,
			challenge:   q.Get("code_challenge"),
			scope:       entry.Scope,
			resource:    entry.Resource,
			identity:    entry.Identity,
			expires:     time.Now().Add(oauthCodeTTL),
		}
		params.Set("code", code)
	}
	location, err := withQuery(entry.RedirectURI, params)
	if err != nil {
		entry.Status, entry.Error = http.StatusBadRequest, "invalid_request"
		s.oauth.record(entry)
		http.Error(w, "redirect_uri is not a URL", http.StatusBadRequest)
		return
	}
	entry.Status = http.StatusFound
	s.oauth.record(entry)
	http.Redirect(w, r, location, http.StatusFound)
}

// metadataDocumentFetchTimeout bounds one Client ID Metadata Document fetch.
const metadataDocumentFetchTimeout = 5 * time.Second

// isMetadataDocumentURL reports whether clientID names a Client ID Metadata
// Document: an https URL with a path.
func isMetadataDocumentURL(clientID string) bool {
	u, err := url.Parse(clientID)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.Path != "" && u.Path != "/"
}

// resolveMetadataDocument knows the public client a Client ID Metadata
// Document describes from the moment its first authorization request arrives,
// when the server takes documents. The fetch runs without the lock, since the
// document may be served by the very client waiting on this answer. A refused
// document is logged and leaves the client unknown, so the request is answered
// as for any unknown client.
func (s *Server) resolveMetadataDocument(cfg *OAuthConfig, clientID string) {
	if cfg.MetadataDocuments == "" || !isMetadataDocumentURL(clientID) {
		return
	}
	s.oauth.mu.Lock()
	_, known := s.oauth.clients[clientID]
	s.oauth.mu.Unlock()
	if known {
		return
	}
	client, err := fetchMetadataDocument(cfg.documentsVia(clientID), clientID)

	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	s.oauth.counters.MetadataDocumentFetches++
	entry := OAuthLogEntry{Endpoint: "metadata_document", Status: http.StatusOK, ClientID: clientID}
	if err != nil {
		entry.Status, entry.Error = http.StatusBadRequest, err.Error()
	} else {
		s.oauth.putClient(client)
	}
	s.oauth.record(entry)
}

// documentsVia is the base a document is fetched through: its host's override, else MetadataDocumentsVia.
func (c *OAuthConfig) documentsVia(clientID string) string {
	if u, err := url.Parse(clientID); err == nil {
		if via, ok := c.MetadataDocumentsViaHosts[u.Hostname()]; ok {
			return via
		}
	}
	return c.MetadataDocumentsVia
}

// fetchMetadataDocument fetches the document at clientID, through via when it
// is set, and returns the public client it describes. The document must name
// clientID as its client_id, list a redirect URI and authenticate with none.
func fetchMetadataDocument(via, clientID string) (OAuthClient, error) {
	target, err := url.Parse(clientID)
	if err != nil {
		return OAuthClient{}, fmt.Errorf("document URL is invalid")
	}
	fetch := *target
	if via != "" {
		base, err := url.Parse(via)
		if err != nil {
			return OAuthClient{}, fmt.Errorf("metadata_documents_via is invalid")
		}
		fetch.Scheme, fetch.Host = base.Scheme, base.Host
	}
	req, err := http.NewRequest(http.MethodGet, fetch.String(), nil)
	if err != nil {
		return OAuthClient{}, fmt.Errorf("document URL is invalid")
	}
	req.Host = target.Host
	req.Header.Set("X-Forwarded-Proto", target.Scheme)
	req.Header.Set("Accept", "application/json")
	httpClient := &http.Client{
		Timeout: metadataDocumentFetchTimeout,
		// The document must come from its own URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return OAuthClient{}, fmt.Errorf("document could not be fetched: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return OAuthClient{}, fmt.Errorf("document fetch returned HTTP %d", resp.StatusCode)
	}
	var doc struct {
		ClientID                string   `json:"client_id"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		Scope                   string   `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&doc); err != nil {
		return OAuthClient{}, fmt.Errorf("document is not a JSON object")
	}
	switch {
	case doc.ClientID != clientID:
		return OAuthClient{}, fmt.Errorf("document client_id %q does not match its URL", doc.ClientID)
	case len(doc.RedirectURIs) == 0:
		return OAuthClient{}, fmt.Errorf("document lists no redirect_uris")
	case doc.TokenEndpointAuthMethod != "" && doc.TokenEndpointAuthMethod != "none":
		return OAuthClient{}, fmt.Errorf("document token_endpoint_auth_method must be none, got %q", doc.TokenEndpointAuthMethod)
	}
	return OAuthClient{ClientID: clientID, RedirectURIs: doc.RedirectURIs, AuthMethod: "none", Scope: doc.Scope}, nil
}

// withQuery adds params to raw, keeping the query it already has.
func withQuery(raw string, params url.Values) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// serveToken exchanges a code or a refresh token. Client authentication takes
// the secret from the form or from HTTP Basic, since clients differ on which
// they send.
func (s *Server) serveToken(w http.ResponseWriter, r *http.Request, cfg *OAuthConfig) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "body is not a form")
		return
	}
	form := r.PostForm
	entry := OAuthLogEntry{
		Endpoint:     "token",
		GrantType:    form.Get("grant_type"),
		ClientID:     form.Get("client_id"),
		ClientSecret: form.Get("client_secret"),
		RedirectURI:  form.Get("redirect_uri"),
		Resource:     form.Get("resource"),
		RefreshToken: form.Get("refresh_token"),
	}
	switch id, secret, basic := r.BasicAuth(); {
	case form.Get("client_assertion_type") == clientAssertionTypeJWTBearer:
		entry.ClientAuth = "private_key_jwt"
		entry.ClientID = assertionSubject(form.Get("client_assertion"))
	case basic:
		entry.ClientAuth = "client_secret_basic"
		entry.ClientID, entry.ClientSecret = id, secret
	case entry.ClientSecret != "":
		entry.ClientAuth = "client_secret_post"
	}

	s.oauth.mu.Lock()
	switch entry.GrantType {
	case "authorization_code":
		s.oauth.counters.TokenCode++
	case "refresh_token":
		s.oauth.counters.TokenRefresh++
	case "client_credentials":
		s.oauth.counters.TokenClientCredentials++
	}
	s.oauth.mu.Unlock()

	// Held after it is counted and before anything answers it, so a queued
	// failure, a revocation or a rotation that lands while it is held decides
	// how it ends.
	if !s.gates.holdEndpoint(r.Context(), GateEndpointToken) {
		return
	}
	if s.failOAuth(w, "token", entry.GrantType, entry) {
		return
	}

	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()

	fail := func(status int, code, description string) {
		s.oauth.counters.TokenErrors++
		entry.Status, entry.Error = status, code
		s.oauth.record(entry)
		writeOAuthError(w, status, code, description)
	}

	client, known := s.oauth.clients[entry.ClientID]
	if entry.ClientAuth == "private_key_jwt" {
		if !known || client.PublicKeyPEM == "" {
			fail(http.StatusUnauthorized, "invalid_client", "unknown client or no key registered for it")
			return
		}
		if err := verifyClientAssertion(form.Get("client_assertion"), *client, s.issuer(r)+"/token"); err != nil {
			fail(http.StatusUnauthorized, "invalid_client", err.Error())
			return
		}
	} else if !known || (client.ClientSecret != "" && entry.ClientSecret != client.ClientSecret) {
		fail(http.StatusUnauthorized, "invalid_client", "unknown client or wrong client_secret")
		return
	}

	ttl := time.Duration(cfg.AccessTTL)
	if ttl <= 0 {
		ttl = time.Hour
	}

	var g *oauthGrant
	issueRefresh := true
	switch entry.GrantType {
	case "authorization_code":
		code, ok := s.oauth.codes[form.Get("code")]
		switch {
		case !ok:
			fail(http.StatusBadRequest, "invalid_grant", "unknown authorization code")
			return
		case code.used:
			fail(http.StatusBadRequest, "invalid_grant", "authorization code already used")
			return
		case !time.Now().Before(code.expires):
			fail(http.StatusBadRequest, "invalid_grant", "authorization code expired")
			return
		case code.clientID != client.ClientID:
			fail(http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
			return
		case code.redirectURI != entry.RedirectURI:
			fail(http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
			return
		}
		verifier := form.Get("code_verifier")
		if verifier == "" {
			entry.PKCE = "missing"
			fail(http.StatusBadRequest, "invalid_request", "code_verifier is required")
			return
		}
		sum := sha256.Sum256([]byte(verifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != code.challenge {
			entry.PKCE = "mismatch"
			fail(http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
			return
		}
		entry.PKCE = "ok"
		if entry.Resource != "" && code.resource != "" && entry.Resource != code.resource {
			fail(http.StatusBadRequest, "invalid_target", "resource does not match the authorization request")
			return
		}
		code.used = true
		resource := code.resource
		if resource == "" {
			resource = entry.Resource
		}
		g = &oauthGrant{identity: code.identity, clientID: client.ClientID, scope: code.scope, resource: resource}
		s.oauth.grants = append(s.oauth.grants, g)
	case "refresh_token":
		var ok bool
		g, ok = s.oauth.refresh[entry.RefreshToken]
		switch {
		case !ok:
			retired := s.oauth.retired[entry.RefreshToken]
			if retired != nil && retired.clientID != client.ClientID {
				fail(http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
				return
			}
			if retired != nil && cfg.RevokeOnReuse {
				if !retired.revoked {
					retired.revoked = true
					s.oauth.counters.ReuseRevocations++
				}
				fail(http.StatusBadRequest, "invalid_grant", "retired refresh token reused; grant revoked")
				return
			}
			fail(http.StatusBadRequest, "invalid_grant", "unknown or retired refresh token")
			return
		case g.revoked:
			fail(http.StatusBadRequest, "invalid_grant", "refresh token revoked")
			return
		case g.clientID != client.ClientID:
			fail(http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
			return
		}
		issueRefresh = cfg.RotateRefresh
	case "client_credentials":
		if !cfg.ClientCredentials {
			fail(http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
			return
		}
		// Confidential clients only (RFC 6749 §4.4): a secret or an assertion must have been checked above.
		if entry.ClientAuth != "private_key_jwt" && client.ClientSecret == "" {
			fail(http.StatusUnauthorized, "invalid_client", "client_credentials requires client authentication")
			return
		}
		// The client acts as itself: its identity is its client_id, and no refresh token is issued.
		g = &oauthGrant{identity: client.ClientID, clientID: client.ClientID, scope: form.Get("scope"), resource: entry.Resource}
		s.oauth.grants = append(s.oauth.grants, g)
		issueRefresh = false
	default:
		fail(http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
		return
	}

	entry.Identity, entry.Scope = g.identity, g.scope
	entry.IssuedAccessToken = s.oauth.issueAccess(g, ttl)
	resp := map[string]any{
		"access_token": entry.IssuedAccessToken,
		"token_type":   "Bearer",
		"expires_in":   int64(math.Ceil(ttl.Seconds())),
	}
	if issueRefresh {
		entry.IssuedRefreshToken = s.oauth.issueRefresh(g)
		resp["refresh_token"] = entry.IssuedRefreshToken
	}
	if g.scope != "" {
		resp["scope"] = g.scope
	}
	entry.Status = http.StatusOK
	s.oauth.record(entry)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}
