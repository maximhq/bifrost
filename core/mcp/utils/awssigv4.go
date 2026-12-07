package utils

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/maximhq/bifrost/core/providers/utils/awsauth"
	"github.com/maximhq/bifrost/core/schemas"
)

// ErrAWSSigV4Credentials marks a request an aws_sigv4 client could not sign because
// Bifrost's AWS credentials could not be resolved (no identity, a refused AssumeRole).
var ErrAWSSigV4Credentials = errors.New("aws_sigv4: could not get AWS credentials")

// ErrAWSSigV4OriginMismatch marks a request an aws_sigv4 MCP client refused to sign
// because its scheme, host or port is not the configured server's. It is returned
// alone: the refused URL is not repeated.
var ErrAWSSigV4OriginMismatch = errors.New("aws_sigv4: not signing a request to an origin other than the configured MCP server")

// ErrAWSSigV4Redirect marks a signed request the server answered with a redirect. A
// signature is bound to its host, so the redirect is not followed, and its target, whose
// query can carry credentials, is not repeated.
var ErrAWSSigV4Redirect = errors.New("aws_sigv4: the server answered the signed request with a redirect, which is not followed")

// AWSSigV4RejectionReason is the reason an AWSSigV4RejectedError reports: one of a fixed
// set of texts, never the server's own words, which can echo signed request material.
type AWSSigV4RejectionReason string

// The reasons a refusal of a signed request is reported with.
const (
	AWSSigV4ReasonAccessDenied      AWSSigV4RejectionReason = "AccessDenied: the signing identity is not authorized to call this server"
	AWSSigV4ReasonCredentialScope   AWSSigV4RejectionReason = "the credential scope (region or service) does not match what the server expects"
	AWSSigV4ReasonExpired           AWSSigV4RejectionReason = "the signature or security token is expired"
	AWSSigV4ReasonUnknownCredential AWSSigV4RejectionReason = "the access key or security token is not recognized"
	AWSSigV4ReasonSignature         AWSSigV4RejectionReason = "the signature does not match the request"
	AWSSigV4ReasonUnauthorized      AWSSigV4RejectionReason = "the server answered unauthorized"
	AWSSigV4ReasonForbidden         AWSSigV4RejectionReason = "the server answered forbidden"
)

// AWSSigV4RejectedError is a 401 or 403 an MCP server answered a signed request
// with: the signature, its scope or the identity's IAM permissions were refused.
type AWSSigV4RejectedError struct {
	StatusCode int
	Reason     AWSSigV4RejectionReason // a fixed text classifying the refusal
}

// Error reports the status and the fixed reason; the server's body is never included.
func (e *AWSSigV4RejectedError) Error() string {
	return fmt.Sprintf("aws_sigv4: the MCP server refused the signed request with HTTP %d: %s", e.StatusCode, e.Reason)
}

// awsSigV4RejectionBodyLimit bounds how much of a refusal's body is read to classify it.
const awsSigV4RejectionBodyLimit = 1024

// awsSigV4RejectionMarkers maps lower-case markers AWS and SigV4 verifiers put in a
// refusal body to the reason reported for it, checked in order.
var awsSigV4RejectionMarkers = []struct {
	marker string
	reason AWSSigV4RejectionReason
}{
	{"accessdenied", AWSSigV4ReasonAccessDenied},
	{"not authorized", AWSSigV4ReasonAccessDenied},
	{"credential scope", AWSSigV4ReasonCredentialScope},
	{"credential should be scoped", AWSSigV4ReasonCredentialScope},
	{"expired", AWSSigV4ReasonExpired},
	{"unrecognizedclient", AWSSigV4ReasonUnknownCredential},
	{"unknown access key", AWSSigV4ReasonUnknownCredential},
	{"invalid access key", AWSSigV4ReasonUnknownCredential},
	{"security token included in the request is invalid", AWSSigV4ReasonUnknownCredential},
	{"signature", AWSSigV4ReasonSignature},
}

// classifyAWSSigV4Rejection returns the fixed reason for a refusal with status and body.
// Only the reason leaves this function, so nothing from the body reaches errors or logs.
func classifyAWSSigV4Rejection(status int, body []byte) AWSSigV4RejectionReason {
	lower := bytes.ToLower(body)
	for _, m := range awsSigV4RejectionMarkers {
		if bytes.Contains(lower, []byte(m.marker)) {
			return m.reason
		}
	}
	if status == http.StatusUnauthorized {
		return AWSSigV4ReasonUnauthorized
	}
	return AWSSigV4ReasonForbidden
}

// AWSSigV4Credentials maps an aws_sigv4 block onto the credential source it signs with:
// the default chain, assuming the configured role on top when there is one.
func AWSSigV4Credentials(cfg *schemas.MCPAWSSigV4Config) awsauth.Config {
	if cfg == nil {
		return awsauth.Config{}
	}
	return awsauth.Config{
		RoleARN:     strings.TrimSpace(cfg.RoleARN.GetValue()),
		ExternalID:  strings.TrimSpace(cfg.ExternalID.GetValue()),
		SessionName: strings.TrimSpace(cfg.SessionName.GetValue()),
	}
}

// NewAWSSigV4MCPClient is NewAWSSigV4Client for an MCP server at serverURL: a 401 or
// 403 becomes an *AWSSigV4RejectedError, and a request whose scheme, host name or
// effective port differs from serverURL's is refused before it is signed or sent
// (ErrAWSSigV4OriginMismatch). An SSE server names the URL its messages are posted to,
// and each post is a new request, so the redirect refusal alone would not stop a
// signed request from leaving the configured origin, or TLS. serverURL must be an
// absolute http or https URL.
func NewAWSSigV4MCPClient(base *http.Client, cfg *schemas.MCPAWSSigV4Config, serverURL string) (*http.Client, error) {
	u, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("aws_sigv4: the MCP server URL must be an absolute http or https URL")
	}
	client := NewAWSSigV4Client(base, cfg, true)
	transport := client.Transport.(*awsSigV4Transport)
	transport.originScheme = u.Scheme
	transport.originHost = u.Hostname()
	transport.originPort = effectivePort(u)
	return client, nil
}

// effectivePort returns u's port, or the scheme's default when it names none.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// NewAWSSigV4Client returns a copy of base that SigV4-signs every request with cfg,
// after every other header is set and before base's TLS, proxy and dial policies run.
// It follows no redirect: a signature is bound to its host. With refuseAuthStatus, a
// 401 or 403 answer becomes an *AWSSigV4RejectedError with a fixed reason: an MCP
// server never sends either as a JSON-RPC answer, and mcp-go would otherwise report a
// 403 on initialize as a legacy SSE server and drop the body. An OpenAPI upstream's
// 403 is the API's own answer, so it is passed through. MCP connections use
// NewAWSSigV4MCPClient, which also pins the server's origin.
func NewAWSSigV4Client(base *http.Client, cfg *schemas.MCPAWSSigV4Config, refuseAuthStatus bool) *http.Client {
	next := base.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	client := *base
	client.Transport = &awsSigV4Transport{
		next:             next,
		creds:            AWSSigV4Credentials(cfg),
		region:           strings.TrimSpace(cfg.Region.GetValue()),
		service:          cfg.SigningService(),
		refuseAuthStatus: refuseAuthStatus,
	}
	// The transport answers a redirect with ErrAWSSigV4Redirect before net/http reads its
	// Location; this refusal is the backstop and names no URL either.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return ErrAWSSigV4Redirect
	}
	return &client
}

// awsSigV4Transport signs each request with SigV4 before handing it to next.
type awsSigV4Transport struct {
	next             http.RoundTripper
	creds            awsauth.Config
	region           string
	service          string
	refuseAuthStatus bool
	originScheme     string // with originHost and originPort, the only origin signed for; "" signs for any
	originHost       string
	originPort       string
	provider         atomic.Pointer[aws.CredentialsProvider] // resolved on first use
}

// RoundTrip refuses a request outside the pinned origin, then signs req and sends it.
func (t *awsSigV4Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.originScheme != "" && !t.sameOrigin(req.URL) {
		closeBody(req.Body)
		return nil, ErrAWSSigV4OriginMismatch
	}
	signed := req.Clone(req.Context())
	// The signer owns these: a configured or forwarded one would be sent unsigned or
	// replace the signature.
	for name := range signed.Header {
		if schemas.IsAWSSigV4ReservedHeader(name) {
			delete(signed.Header, name)
		}
	}
	payloadHash, err := awsauth.HashBody(signed)
	if req.Body != nil && signed.Body != req.Body {
		// HashBody handed the clone a fresh body; the caller's is spent.
		_ = req.Body.Close()
	}
	if err != nil {
		closeBody(signed.Body)
		return nil, fmt.Errorf("aws_sigv4: %w", err)
	}
	creds, err := t.credentials(req)
	if err != nil {
		closeBody(signed.Body)
		return nil, fmt.Errorf("%w for region %s: %w", ErrAWSSigV4Credentials, t.region, err)
	}
	// Sent and signed: Lambda function URLs refuse a POST or PUT without the body hash.
	signed.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := awsauth.Sign(req.Context(), signed, creds, payloadHash, t.service, t.region); err != nil {
		closeBody(signed.Body)
		return nil, fmt.Errorf("aws_sigv4: signing failed: %w", err)
	}
	resp, err := t.next.RoundTrip(signed)
	if err == nil && isRedirect(resp) {
		closeBody(resp.Body)
		return nil, ErrAWSSigV4Redirect
	}
	if err != nil || !t.refuseAuthStatus || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
		return resp, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, awsSigV4RejectionBodyLimit))
	closeBody(resp.Body)
	return nil, &AWSSigV4RejectedError{StatusCode: resp.StatusCode, Reason: classifyAWSSigV4Rejection(resp.StatusCode, body)}
}

// sameOrigin reports whether u has the pinned scheme, host name and effective port.
// It allocates nothing and costs O(len(host)).
func (t *awsSigV4Transport) sameOrigin(u *url.URL) bool {
	return u != nil && strings.EqualFold(u.Scheme, t.originScheme) && strings.EqualFold(u.Hostname(), t.originHost) &&
		effectivePort(u) == t.originPort
}

// CloseIdleConnections closes next's idle connections, so dropping or replacing a
// signed client frees its sockets.
func (t *awsSigV4Transport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// credentials returns the client's credentials, cached by awsauth until they near expiry.
func (t *awsSigV4Transport) credentials(req *http.Request) (aws.Credentials, error) {
	held := t.provider.Load()
	if held == nil {
		provider, err := awsauth.CredentialsProvider(req.Context(), t.creds, t.region)
		if err != nil {
			return aws.Credentials{}, err
		}
		held = &provider
		t.provider.Store(held)
	}
	creds, err := (*held).Retrieve(req.Context())
	if err != nil {
		// Look the provider up again next time, so a source that appeared since is used.
		t.provider.CompareAndSwap(held, nil)
	}
	return creds, err
}

// isRedirect reports whether resp is a redirect net/http would follow: a redirect status
// with a Location, valid or not. Without one net/http returns the response as it is.
func isRedirect(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return resp.Header.Get("Location") != ""
	}
	return false
}

func closeBody(body io.ReadCloser) {
	if body != nil {
		_ = body.Close()
	}
}
