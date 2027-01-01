package relay

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/maximhq/bifrost/core/callercreds"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// authQuery returns the query parameter the credential is sent in, or "" for other auth types.
func (e *endpoint) authQuery() string {
	if e.cfg.Auth.Type == schemas.RelayAuthQuery {
		return e.cfg.Auth.QueryParam
	}
	return ""
}

// authHeader returns the header the credential is sent in, or "" for other auth types.
func (e *endpoint) authHeader() string {
	switch e.cfg.Auth.Type {
	case schemas.RelayAuthHeader:
		return e.cfg.Auth.HeaderName
	case schemas.RelayAuthBearer, schemas.RelayAuthBasic, schemas.RelayAuthAWSSigV4, schemas.RelayAuthPerUserOAuth:
		return "Authorization"
	}
	return ""
}

// stripCallerQueryCredential removes the auth query parameter a caller may have sent, so the
// configured credential is the only one upstream. Every other segment is forwarded byte for byte,
// in its original order and encoding: APIs that sign or compare the query string must see exactly
// what the caller sent. Only a segment's name is decoded, to recognise the parameter however it is
// spelled (api%5Fkey); a name that cannot be decoded, or a ";" separator whose meaning differs
// between servers, is refused rather than forwarded with the caller's credential possibly inside.
func (e *endpoint) stripCallerQueryCredential(rawQuery string) (string, error) {
	param := e.authQuery()
	// Cheap gate: the parameter name appears literally, or something is percent-encoded and may
	// spell it. Everything else is left untouched without a scan.
	if param == "" || rawQuery == "" || (!containsFold(rawQuery, param) && !strings.Contains(rawQuery, "%")) {
		return rawQuery, nil
	}
	if strings.Contains(rawQuery, ";") {
		return "", fmt.Errorf("query string cannot be parsed: a ; separator is ambiguous under query auth")
	}
	var kept []string
	dropped := false
	for _, segment := range strings.Split(rawQuery, "&") {
		name, _, _ := strings.Cut(segment, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			return "", fmt.Errorf("query string cannot be parsed: %w", err)
		}
		// Any ASCII letter case: a caller's KEY= next to the relay's key= would forward its own
		// credential. ASCII only, as the gate above folds, so a raw and an encoded name always agree
		// (strings.EqualFold would also fold a Kelvin sign into k, which no API reads as one).
		if asciiEqualFold(decoded, param) {
			dropped = true
			continue
		}
		kept = append(kept, segment)
	}
	if !dropped {
		return rawQuery, nil
	}
	return strings.Join(kept, "&"), nil
}

// appendAuthQuery adds the credential as a query parameter for the query auth type.
func (e *endpoint) appendAuthQuery(rawQuery string) string {
	param := e.authQuery()
	value := e.secret()
	if param == "" || value == "" {
		return rawQuery
	}
	encoded := url.QueryEscape(param) + "=" + url.QueryEscape(value)
	if rawQuery == "" {
		return encoded
	}
	return rawQuery + "&" + encoded
}

// secret is the credential's value for the token auth types, "" when none is set.
func (e *endpoint) secret() string {
	if e.cfg.Credential == nil || e.cfg.Credential.Value == nil {
		return ""
	}
	return e.cfg.Credential.Value.GetValue()
}

// applyAuth injects the credential into the upstream request per the configured auth type.
func (e *endpoint) applyAuth(ctx *schemas.BifrostContext, httpReq *http.Request) *schemas.BifrostError {
	value := e.secret()
	switch e.cfg.Auth.Type {
	case schemas.RelayAuthBearer:
		if value != "" {
			httpReq.Header.Set("Authorization", "Bearer "+value)
		}
	case schemas.RelayAuthHeader:
		if value != "" {
			httpReq.Header.Set(e.cfg.Auth.HeaderName, e.cfg.Auth.ValuePrefix+value)
		}
	case schemas.RelayAuthBasic:
		if value != "" {
			httpReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(value)))
		}
	case schemas.RelayAuthAWSSigV4:
		return e.signAWSRequest(ctx, httpReq)
	case schemas.RelayAuthQuery, schemas.RelayAuthNone, schemas.RelayAuthPerUserOAuth, schemas.RelayAuthPerUserHeaders:
		// query auth rides on the URL (appendAuthQuery); none injects nothing; a per-user type sends
		// the identity's own credential, which buildRequest applies last
	}
	return nil
}

// sigv4CallerHeaders are the signature-bearing headers a caller may send that must never be
// signed or forwarded: the signer owns them. Other x-amz-* headers (X-Amz-Target names the
// Textract or Translate operation) are the request itself and are kept.
var sigv4CallerHeaders = []string{"X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256", "X-Amz-Credential", "X-Amz-Signature", "X-Amz-Algorithm", "X-Amz-Signedheaders", "X-Amz-Expires"}

// signAWSRequest SigV4-signs the request with the endpoint's AWS credential for the configured
// service and the credential's region, through the Bedrock signer so credential handling (static,
// assumed role, default chain) lives in one place.
func (e *endpoint) signAWSRequest(ctx *schemas.BifrostContext, httpReq *http.Request) *schemas.BifrostError {
	if e.awsKey == nil || e.awsRegion == "" {
		return providerUtils.NewBifrostBadRequestError("aws_sigv4 auth needs credential.aws.region")
	}
	for _, name := range sigv4CallerHeaders {
		httpReq.Header.Del(name)
	}
	return bedrock.SignAWSRequest(ctx, httpReq, e.awsKey, e.awsRegion, e.cfg.Auth.AWS.Service)
}

// bedrockKeyConfig maps an endpoint AWS credential onto the Bedrock key config the signer reads.
// Built once per endpoint (re)build.
func bedrockKeyConfig(c *schemas.RelayAWSCredential) *schemas.BedrockKeyConfig {
	if c == nil {
		return nil
	}
	cfg := &schemas.BedrockKeyConfig{
		SessionToken:    c.SessionToken,
		Region:          c.Region,
		RoleARN:         c.RoleARN,
		ExternalID:      c.ExternalID,
		RoleSessionName: c.SessionName,
	}
	if c.AccessKey != nil {
		cfg.AccessKey = *c.AccessKey
	}
	if c.SecretKey != nil {
		cfg.SecretKey = *c.SecretKey
	}
	return cfg
}

// containsFold reports whether substr is in s ignoring ASCII letter case, without allocating. The
// first byte is compared before the whole name, so a query without it costs one pass of byte checks.
func containsFold(s, substr string) bool {
	if substr == "" {
		return true
	}
	first := lowerASCII(substr[0])
	for i := 0; i+len(substr) <= len(s); i++ {
		if lowerASCII(s[i]) == first && strings.EqualFold(s[i:i+len(substr)], substr) {
			return true
		}
	}
	return false
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// asciiEqualFold reports whether a and b are equal ignoring ASCII letter case only.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

// perUserCredentials resolves the credential a user or virtual key holds of its own for a
// per-user relay.
type perUserCredentials struct {
	oauth   *callercreds.OAuthResolver
	headers *callercreds.HeadersResolver
}

// SetPerUserCredentials wires the providers per-user relays read each user's or virtual key's own
// credential from. Until it is called, a call to such a relay is refused.
func (m *Manager) SetPerUserCredentials(oauth schemas.OAuth2Provider, headers schemas.MCPHeadersProvider) {
	m.perUserCreds.Store(&perUserCredentials{oauth: callercreds.NewOAuthResolver(oauth), headers: callercreds.NewHeadersResolver(headers)})
}

// perUserCredential returns the headers carrying the credential the identity on ctx holds for a
// per-user relay. With startFlow an identity with none gets the relay_auth_required refusal naming
// a flow to connect one; without it (a job poll nobody waits on) no flow is started and the error
// wraps callercreds.ErrNotConnected.
func (m *Manager) perUserCredential(ctx *schemas.BifrostContext, e *endpoint, startFlow bool) (http.Header, *schemas.BifrostError) {
	creds := m.perUserCreds.Load()
	if creds == nil {
		return nil, perUserCredentialError(fmt.Errorf("relay %q sends each user's own credential, but per-user credentials are not available on this gateway", e.cfg.Name))
	}
	if e.cfg.Auth.Type == schemas.RelayAuthPerUserOAuth && e.target.OauthConfigID == "" {
		return nil, perUserCredentialError(fmt.Errorf("relay %q has no registered OAuth client; an administrator must save its auth.oauth_config", e.cfg.Name))
	}
	resolve := func() (http.Header, error) {
		switch {
		case e.cfg.Auth.Type == schemas.RelayAuthPerUserOAuth && startFlow:
			return creds.oauth.ConnectionHeaders(ctx, e.target)
		case e.cfg.Auth.Type == schemas.RelayAuthPerUserOAuth:
			return creds.oauth.StoredHeaders(ctx, e.target)
		case startFlow:
			return creds.headers.ConnectionHeaders(ctx, e.target)
		default:
			return creds.headers.StoredHeaders(ctx, e.target)
		}
	}
	headers, err := resolve()
	if err != nil && !isAuthRequired(err) && !errors.Is(err, callercreds.ErrNotConnected) && !errors.Is(err, callercreds.ErrNoIdentity) {
		headers, err = resolve()
	}
	if err != nil {
		return nil, perUserCredentialError(err)
	}
	return headers, nil
}

// isAuthRequired reports whether err points the user or virtual key at a flow to connect a credential.
func isAuthRequired(err error) bool {
	var authErr *schemas.CallerAuthRequiredError
	return errors.As(err, &authErr)
}

// perUserCredentialError is the refusal for a call whose per-user credential could not be used.
// One with a flow to finish answers 401 relay_auth_required, with the URL in the message for
// clients that read only that; no identity the relay accepts, or none connected, answers 401 too;
// a credential that could not be read or renewed answers 502. Messages never carry a credential.
func perUserCredentialError(err error) *schemas.BifrostError {
	var authErr *schemas.CallerAuthRequiredError
	if errors.As(err, &authErr) {
		bErr := statusError(http.StatusUnauthorized, authErr.Message)
		bErr.Type = schemas.Ptr(schemas.RelayAuthRequiredErrorType)
		bErr.Error.Type = schemas.Ptr(schemas.RelayAuthRequiredErrorType)
		bErr.ExtraFields.RelayAuthRequired = authErr.ToRelay()
		bErr.ExtraFields.ErrorType = schemas.ErrorTypeCallerInvalidRequest
		return bErr
	}
	status := http.StatusBadGateway
	errorType := schemas.ErrorTypeProviderAuthFailed
	if errors.Is(err, callercreds.ErrNotConnected) || errors.Is(err, callercreds.ErrNoIdentity) {
		status, errorType = http.StatusUnauthorized, schemas.ErrorTypeCallerInvalidRequest
	}
	bErr := statusError(status, err.Error())
	bErr.Error.Error = err
	bErr.ExtraFields.ErrorType = errorType
	return bErr
}

// retriesWithRefreshedToken reports whether an upstream reply rejected the per-user OAuth token, so
// the token is refreshed and the call sent once more. A relay call holds its whole body in memory
// (the transport reads it before the relay runs), so the retry always replays the same bytes.
func retriesWithRefreshedToken(e *endpoint, status int) bool {
	return status == http.StatusUnauthorized && e.cfg.Auth.Type == schemas.RelayAuthPerUserOAuth
}

// refreshedPerUserCredential refreshes the token the upstream just rejected. retry is true with the
// new token's headers when the refresh worked. A refresh the authorization server rejected marks
// the token for sign-in again, so the refusal is relay_auth_required naming a new flow (with
// startFlow; without it, a job poll, the error says the owner is not connected). A refresh that
// failed for another reason leaves retry false and no error, so the upstream's own 401 is answered.
func (m *Manager) refreshedPerUserCredential(ctx *schemas.BifrostContext, e *endpoint, startFlow bool) (http.Header, bool, *schemas.BifrostError) {
	creds := m.perUserCreds.Load()
	if creds == nil {
		return nil, false, nil
	}
	refreshErr := creds.oauth.ForceRefresh(ctx, e.target)
	headers, bErr := m.perUserCredential(ctx, e, startFlow)
	if refreshErr != nil {
		if bErr != nil && (bErr.ExtraFields.RelayAuthRequired != nil || PerUserNotConnected(bErr)) {
			return nil, false, bErr
		}
		if m.logger != nil {
			m.logger.Warn("relay %s: refreshing a per-user token after an upstream 401 failed: %v", e.cfg.Name, refreshErr)
		}
		return nil, false, nil
	}
	if bErr != nil {
		return nil, false, bErr
	}
	return headers, true, nil
}
