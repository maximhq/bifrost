package handlers

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// mcpJWTPublicKeys caches the parsed RSA public key so verification can skip
// re-parsing the PEM on every request. Keyed by the public-key PEM (its content)
// rather than the kid: the content uniquely identifies the keypair, so a rotated
// key materializes a fresh entry while a reused kid across distinct keys can
// never alias the wrong key. The signing key is immutable for the process
// lifetime, so an entry never goes stale.
var mcpJWTPublicKeys sync.Map // publicKeyPEM (string) -> *rsa.PublicKey

// mcpJWTPublicKey returns the verification public key for the given signing key,
// parsing and caching it on first use.
func mcpJWTPublicKey(signingKey *configtables.OAuth2SigningKey) (*rsa.PublicKey, error) {
	if cached, ok := mcpJWTPublicKeys.Load(signingKey.PublicKeyPEM); ok {
		return cached.(*rsa.PublicKey), nil
	}
	pubKey, err := parseRSAPublicKeyPEM(signingKey.PublicKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid signing key: %w", err)
	}
	mcpJWTPublicKeys.Store(signingKey.PublicKeyPEM, pubKey)
	return pubKey, nil
}

// jwtMCPClaims are the custom claims embedded in Bifrost-issued /mcp JWTs.
type jwtMCPClaims struct {
	jwt.RegisteredClaims
	BfMode   string `json:"bf_mode"` // user | vk | session
	Scope    string `json:"scope"`
	FamilyID string `json:"bf_fid,omitempty"` // refresh-token family of a grant's access token; empty for extension grants and older tokens
}

// public returns the claims an MCPTokenValidator or VerifyBifrostToken caller
// sees, reading the extra ones from rawToken, which must already be verified.
// Only those callers pay for them; parsing a token decodes the known claims.
func (c *jwtMCPClaims) public(rawToken string) MCPTokenClaims {
	return MCPTokenClaims{Mode: c.BfMode, Subject: c.Subject, Scope: c.Scope, Extra: extraClaims(rawToken)}
}

// extraClaims returns the claims of a verified token beyond the registered
// ones and bf_mode/scope, such as an extension grant's own; nil when it has
// none. Numbers are kept as json.Number, so an integer past 2^53 is exact.
func extraClaims(rawToken string) map[string]any {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var all map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if dec.Decode(&all) != nil {
		return nil
	}
	for _, name := range []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "bf_mode", "scope", "bf_fid"} {
		delete(all, name)
	}
	if len(all) == 0 {
		return nil
	}
	return all
}

// extractBearerJWT returns the raw JWT string from an Authorization: Bearer
// header when the token looks like a JWT (starts with "eyJ"). Returns empty
// string when the header is absent or the token is a VK (starts with "sk-bf-").
func extractBearerJWT(ctx *fasthttp.RequestCtx) string {
	auth := strings.TrimSpace(string(ctx.Request.Header.Peek("Authorization")))
	if auth == "" {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return ""
	}
	token := strings.TrimSpace(auth[7:])
	// JWTs are base64url-encoded JSON starting with '{', which encodes to "eyJ".
	// VKs start with the "sk-bf-" prefix. Anything not starting with "eyJ" is
	// treated as a non-JWT credential and left to the VK path.
	if !strings.HasPrefix(token, "eyJ") {
		return ""
	}
	return token
}

// verifyMCPJWT parses and verifies a Bifrost-issued JWT for the /mcp endpoint:
// its audience must be the canonical /mcp resource URL (RFC 8707).
func verifyMCPJWT(ctx *fasthttp.RequestCtx, rawToken string, store *lib.Config, signingKey *configtables.OAuth2SigningKey) (*jwtMCPClaims, error) {
	return verifyBifrostJWT(ctx, rawToken, store, signingKey, oauth2MCPResourceURL(ctx, store))
}

// errOAuth2TokenRejected marks a verifyBifrostJWT error caused by the token
// itself (bad signature, expired, wrong issuer or audience, ...), as opposed to
// a server-side fault such as a missing signing key. Callers map it to 401.
var errOAuth2TokenRejected = errors.New("oauth2 token rejected")

// oauth2TokenRejection wraps a token failure so it matches
// errOAuth2TokenRejected while keeping the original message.
type oauth2TokenRejection struct{ err error }

func (e oauth2TokenRejection) Error() string   { return e.err.Error() }
func (e oauth2TokenRejection) Unwrap() []error { return []error{e.err, errOAuth2TokenRejected} }

// verifyBifrostJWT parses and verifies a Bifrost-issued JWT. It validates the
// RS256 signature using the supplied signing key, checks the audience includes
// resource (RFC 8707), and returns the verified claims. The caller provides the
// signing key (typically from a process-lifetime cache) so verification need
// not read it per request.
func verifyBifrostJWT(ctx *fasthttp.RequestCtx, rawToken string, store *lib.Config, signingKey *configtables.OAuth2SigningKey, resource string) (*jwtMCPClaims, error) {
	return verifyBifrostJWTFor(ctx, rawToken, store, signingKey, resource, false)
}

// verifyBifrostJWTIgnoringExpiry is verifyBifrostJWT with the time claims (exp,
// iat, nbf) not checked: signature, algorithm, key id, issuer and audience still
// are. Only sign-out uses it, so an access token that has expired still names the
// sign-in to end; it must never authorize a request.
func verifyBifrostJWTIgnoringExpiry(ctx *fasthttp.RequestCtx, rawToken string, store *lib.Config, signingKey *configtables.OAuth2SigningKey, resource string) (*jwtMCPClaims, error) {
	return verifyBifrostJWTFor(ctx, rawToken, store, signingKey, resource, true)
}

// verifyBifrostJWTFor is the shared body of verifyBifrostJWT and
// verifyBifrostJWTIgnoringExpiry; ignoreExpiry permits a past exp and checks every
// other time claim as usual.
func verifyBifrostJWTFor(ctx *fasthttp.RequestCtx, rawToken string, store *lib.Config, signingKey *configtables.OAuth2SigningKey, resource string, ignoreExpiry bool) (*jwtMCPClaims, error) {
	if signingKey == nil {
		return nil, fmt.Errorf("signing key unavailable")
	}

	pubKey, err := mcpJWTPublicKey(signingKey)
	if err != nil {
		return nil, err
	}

	// Pin the issuer to this instance: the kid + signature checks only prove the
	// token was signed by our key, so a different authorization server sharing
	// the same keypair would otherwise pass. With several configured issuers, a
	// token from any of them is honoured on every hostname.
	selected := oauth2IssuerURL(ctx, store)

	// Accept exactly the algorithm we issue. The SigningMethodRSA type assertion
	// below admits the whole RS family (RS256/384/512); pin to RS256 so
	// verification matches issuance.
	options := []jwt.ParserOption{jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()})}
	if ignoreExpiry {
		// The parser cannot skip exp alone, so its time checks are off here and
		// checkTimeClaimsExceptExpiry runs them below, past exp permitted.
		options = append(options, jwt.WithoutClaimsValidation())
	} else {
		options = append(options, jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	}
	claims := &jwtMCPClaims{}
	tok, err := jwt.ParseWithClaims(rawToken, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		if kid, _ := t.Header["kid"].(string); kid != signingKey.KID {
			return nil, fmt.Errorf("unknown key id %q", kid)
		}
		return pubKey, nil
	}, options...)
	if err != nil {
		return nil, oauth2TokenRejection{fmt.Errorf("invalid token: %w", err)}
	}
	if !tok.Valid {
		return nil, oauth2TokenRejection{fmt.Errorf("token is not valid")}
	}
	// WithIssuedAt only validates iat when present; require it, since every
	// token we issue stamps one.
	if claims.IssuedAt == nil {
		return nil, oauth2TokenRejection{fmt.Errorf("token missing iat claim")}
	}
	if ignoreExpiry {
		if err := checkTimeClaimsExceptExpiry(claims, time.Now()); err != nil {
			return nil, oauth2TokenRejection{fmt.Errorf("invalid token: %w", err)}
		}
	}

	if !oauth2IssuerAccepted(store, selected, claims.Issuer) {
		return nil, oauth2TokenRejection{fmt.Errorf("invalid token: token has invalid issuer")}
	}

	// RFC 8707: the token must have been issued for this resource, under the
	// issuer that issued it, so one hostname's iss cannot pair with another's aud.
	if claims.Issuer != selected {
		if suffix, ok := strings.CutPrefix(resource, selected); ok {
			resource = claims.Issuer + suffix
		}
	}
	aud, err := claims.GetAudience()
	if err != nil || !slices.Contains(aud, resource) {
		return nil, oauth2TokenRejection{fmt.Errorf("token audience does not match this resource")}
	}

	return claims, nil
}

// checkTimeClaimsExceptExpiry runs the time checks the parser runs on a normal
// verification, except that a past exp is permitted: exp must be present, and the
// token must not be used before nbf or carry an iat later than now. iat presence
// is checked by the caller.
func checkTimeClaimsExceptExpiry(claims *jwtMCPClaims, now time.Time) error {
	if claims.ExpiresAt == nil {
		return fmt.Errorf("token missing exp claim")
	}
	if claims.NotBefore != nil && now.Before(claims.NotBefore.Time) {
		return fmt.Errorf("token is not valid yet")
	}
	if claims.IssuedAt != nil && now.Before(claims.IssuedAt.Time) {
		return fmt.Errorf("token used before issued")
	}
	return nil
}

// injectJWTContext sets the identity context keys from verified JWT claims,
// mirroring what header auth sets today so everything downstream (governance,
// per-user upstream OAuth, tool-group filtering) works unchanged.
//
// bf_mode=user    → BifrostContextKeyUserID; the user is recorded on the grant
// bf_mode=vk      → BifrostContextKeyVirtualKey; the key is recorded on the grant as the credential
// bf_mode=session → BifrostContextKeyMCPSessionID; nothing is recorded on the grant
//
// vkValue is the value of the key a vk-mode token names, "" for the other modes.
func injectJWTContext(bifrostCtx *schemas.BifrostContext, claims *jwtMCPClaims, vkValue string) error {
	sub := claims.Subject
	if sub == "" {
		return fmt.Errorf("JWT missing sub claim")
	}
	switch schemas.MCPAuthMode(claims.BfMode) {
	case schemas.MCPAuthModeUser:
		// The token names the user directly: the request is attributed to the user and goes by
		// the token that authenticated it.
		bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, sub)
		lib.RecordCredential(bifrostCtx, grant.NewCredential(grant.CredentialMCPToken, sub))
		lib.RecordUser(bifrostCtx, &schemas.UserRef{ID: sub})
	case schemas.MCPAuthModeVK:
		if vkValue == "" {
			return fmt.Errorf("VK not provided for vk-mode JWT injection")
		}
		// Set the VK value only. Governance's PreMCPConnectionHook resolves it to
		// the VK row ID (BifrostContextKeyGovernanceVirtualKeyID) on the connect
		// path before the per-user credential resolver needs it — the same way the
		// x-bf-vk header path does, which never stamps the row ID at ingress either.
		bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, vkValue)
		// The token stands for the key it names: the request goes by that key, settled as a key
		// presented in a header is, which is what governance resolves a key's permit from.
		lib.RecordCredential(bifrostCtx, grant.NewCredential(grant.CredentialVirtualKey, vkValue))
	case schemas.MCPAuthModeSession:
		// A session token carries no verified identity. Nothing is recorded on the grant, so the
		// request is admitted as one that presented nothing: anonymous, and refused by
		// authenticate whenever authentication is enforced.
		bifrostCtx.SetValue(schemas.BifrostContextKeyMCPSessionID, sub)
	default:
		return fmt.Errorf("unknown bf_mode %q in JWT", claims.BfMode)
	}
	return nil
}

// wwwAuthenticateValue returns the WWW-Authenticate header value pointing at
// the /mcp resource metadata endpoint, per RFC 9728 §5.
func wwwAuthenticateValue(ctx *fasthttp.RequestCtx, store *lib.Config) string {
	return fmt.Sprintf(`Bearer resource_metadata="%s"`, oauth2ResourceMetadataURL(oauth2IssuerURL(ctx, store)))
}
