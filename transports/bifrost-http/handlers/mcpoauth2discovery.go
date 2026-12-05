package handlers

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// OAuth2DiscoveryHandler serves the three well-known discovery endpoints that
// make Bifrost's /mcp endpoint a spec-compliant OAuth 2.1 protected resource:
//
//   - GET /.well-known/oauth-protected-resource[/{path}]   (RFC 9728 PRM)
//   - GET /.well-known/oauth-authorization-server[/{path}] (RFC 8414 AS metadata)
//   - GET /.well-known/jwks.json                           (RFC 7517 JWKS)
//
// All three return 404 when MCPServerAuthMode == "headers" (the default), so
// discovery is only available when the operator explicitly enables OAuth mode.
// Discoverability is the feature toggle.
type OAuth2DiscoveryHandler struct {
	store *lib.Config
	// extensions may add to the authorization server metadata; nil when none.
	extensions OAuth2Extensions
}

// NewOAuth2DiscoveryHandler creates a new discovery handler. store (with its client config) is
// required.
func NewOAuth2DiscoveryHandler(store *lib.Config) (*OAuth2DiscoveryHandler, error) {
	if store == nil {
		return nil, MissingDependency("oauth2 discovery", "store")
	}
	if store.ClientConfig == nil {
		return nil, MissingDependency("oauth2 discovery", "store.ClientConfig")
	}
	return &OAuth2DiscoveryHandler{store: store}, nil
}

// RegisterRoutes wires all well-known discovery routes. Routes are always
// registered; individual handlers 404 when discovery is disabled.
func (h *OAuth2DiscoveryHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// RFC 9728: both root and path-aware well-known forms are required.
	r.GET("/.well-known/oauth-protected-resource", lib.ChainMiddlewares(h.handlePRM, middlewares...))
	r.GET("/.well-known/oauth-protected-resource/{path:*}", lib.ChainMiddlewares(h.handlePRM, middlewares...))

	// RFC 8414: same two forms.
	r.GET("/.well-known/oauth-authorization-server", lib.ChainMiddlewares(h.handleASMetadata, middlewares...))
	r.GET("/.well-known/oauth-authorization-server/{path:*}", lib.ChainMiddlewares(h.handleASMetadata, middlewares...))

	// RFC 7517 JWKS.
	r.GET("/.well-known/jwks.json", lib.ChainMiddlewares(h.handleJWKS, middlewares...))
}

// discoveryEnabled reports whether OAuth discovery is active, reading the mode
// from the in-memory ClientConfig under the read lock.
func (h *OAuth2DiscoveryHandler) discoveryEnabled() bool {
	h.store.Mu.RLock()
	enabled := h.store.ClientConfig.IsMCPOAuthDiscoveryEnabled()
	h.store.Mu.RUnlock()
	return enabled
}

// handlePRM serves GET /.well-known/oauth-protected-resource[/{path}].
// RFC 9728 §3 Protected Resource Metadata.
func (h *OAuth2DiscoveryHandler) handlePRM(ctx *fasthttp.RequestCtx) {
	if !h.discoveryEnabled() {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	// Defense in depth: a shared cache (CDN/reverse proxy) must never store
	// this document. issuer_url is now mandatory whenever discovery is
	// enabled (validateClientConfig), so the response no longer varies by
	// Host, but this still guards against any future regression that
	// reintroduces per-request derivation.
	ctx.Response.Header.Set("Cache-Control", "no-store")

	base := oauth2IssuerURL(ctx, h.store)
	doc := map[string]any{
		"resource":                 oauth2MCPResourceURL(ctx, h.store),
		"authorization_servers":    []string{base},
		"scopes_supported":         []string{"mcp"},
		"bearer_methods_supported": []string{"header"},
	}
	data, err := sonic.Marshal(doc)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("marshal protected resource metadata: %v", err))
		return
	}
	ctx.SetContentType("application/json")
	ctx.SetBody(data)
}

// handleASMetadata serves GET /.well-known/oauth-authorization-server[/{path}].
// RFC 8414 Authorization Server Metadata. It advertises only what is on: the
// MCP OAuth login endpoints and grants with MCP OAuth, an extension's grants
// with the extension.
func (h *OAuth2DiscoveryHandler) handleASMetadata(ctx *fasthttp.RequestCtx) {
	mcpOAuth, extension := h.discoveryEnabled(), extensionServing(h.extensions, h.store)
	if !mcpOAuth && !extension {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	// Defense in depth: see the matching comment in handlePRM.
	ctx.Response.Header.Set("Cache-Control", "no-store")

	base := oauth2IssuerURL(ctx, h.store)
	doc := map[string]any{
		"issuer":                                base,
		"token_endpoint":                        base + "/oauth2/token",
		"jwks_uri":                              base + "/.well-known/jwks.json",
		"response_types_supported":              []string{},
		"grant_types_supported":                 []string{},
		"token_endpoint_auth_methods_supported": []string{},
		"scopes_supported":                      []string{},
	}
	if mcpOAuth {
		doc["authorization_endpoint"] = oauth2BrowserBaseURL(ctx, h.store) + "/oauth2/authorize"
		doc["registration_endpoint"] = base + "/oauth2/register"
		doc["response_types_supported"] = []string{"code"}
		doc["grant_types_supported"] = []string{"authorization_code", "refresh_token"}
		doc["code_challenge_methods_supported"] = []string{"S256"}
		doc["token_endpoint_auth_methods_supported"] = []string{"none"}
		doc["scopes_supported"] = []string{"mcp"}
		// RFC 9207: we include iss in authorization responses.
		doc["authorization_response_iss_parameter_supported"] = true
		// MCP 2025-11-25+: CIMD URLs are accepted as client_id, unless /mcp is capped below that.
		if clientMetadataDocumentsAllowed(h.store) {
			doc["client_id_metadata_document_supported"] = true
		}
	}
	if extension {
		h.extensions.ExtendASMetadata(ctx, doc)
	}
	data, err := sonic.Marshal(doc)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("marshal authorization server metadata: %v", err))
		return
	}
	ctx.SetContentType("application/json")
	ctx.SetBody(data)
}

// handleJWKS serves GET /.well-known/jwks.json (RFC 7517) while MCP OAuth or
// an extension issues tokens.
func (h *OAuth2DiscoveryHandler) handleJWKS(ctx *fasthttp.RequestCtx) {
	if !h.discoveryEnabled() && !extensionServing(h.extensions, h.store) {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	// Defense in depth: see the matching comment in handlePRM.
	ctx.Response.Header.Set("Cache-Control", "no-store")

	if h.store.ConfigStore == nil {
		ctx.SetContentType("application/json")
		ctx.SetBodyString(`{"keys":[]}`)
		return
	}

	key, err := h.store.GetOAuth2SigningKey(ctx)
	if err != nil {
		logger.Error("oauth2 discovery: failed to load signing key: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load signing key")
		return
	}

	var jwks []map[string]any
	if key != nil {
		pub, parseErr := parseRSAPublicKeyPEM(key.PublicKeyPEM)
		if parseErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to parse signing key: %v", parseErr))
			return
		}
		jwks = []map[string]any{rsaPublicKeyToJWK(key.KID, "RS256", pub)}
	}

	data, err := sonic.Marshal(map[string]any{"keys": jwks})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("marshal jwks: %v", err))
		return
	}
	ctx.SetContentType("application/json")
	ctx.SetBody(data)
}

// parseRSAPublicKeyPEM decodes a PEM-encoded RSA public key.
func parseRSAPublicKeyPEM(pemStr string) (*rsa.PublicKey, error) {
	block, rest := pem.Decode([]byte(pemStr))
	if block == nil || len(rest) > 0 {
		return nil, fmt.Errorf("malformed public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("expected RSA public key, got %T", pub)
	}
	return rsaPub, nil
}

// rsaPublicKeyToJWK encodes an RSA public key as a JWK (RFC 7517 §6.3).
func rsaPublicKeyToJWK(kid, alg string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"kid": kid,
		"alg": alg,
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}
