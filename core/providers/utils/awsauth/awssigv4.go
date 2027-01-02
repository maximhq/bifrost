package awsauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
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
// signature is bound to its host, so the redirect is not followed, and its target is
// not repeated.
var ErrAWSSigV4Redirect = errors.New("aws_sigv4: the server answered the signed request with a redirect, which is not followed")

// awsSigV4CredentialErrorCodes are the AWS error codes a credential failure may report.
// Any other code, and the SDK's message, are left out, since a credential endpoint's
// answer can carry request parameters.
var awsSigV4CredentialErrorCodes = map[string]struct{}{
	"AccessDenied":                {},
	"AccessDeniedException":       {},
	"ExpiredToken":                {},
	"ExpiredTokenException":       {},
	"InvalidClientTokenId":        {},
	"InvalidIdentityToken":        {},
	"IDPCommunicationError":       {},
	"IDPRejectedClaim":            {},
	"MalformedPolicyDocument":     {},
	"PackedPolicyTooLarge":        {},
	"RegionDisabledException":     {},
	"SignatureDoesNotMatch":       {},
	"UnrecognizedClientException": {},
	"Throttling":                  {},
	"ThrottlingException":         {},
	"RequestLimitExceeded":        {},
	"ServiceUnavailable":          {},
	"InternalFailure":             {},
}

// awsSigV4PermanentCredentialCodes are the AWS error codes of a credential failure that
// repeats on every attempt with the same configuration: a refused, invalid or expired
// credential, a role the identity may not assume, a policy AWS rejects.
var awsSigV4PermanentCredentialCodes = map[string]struct{}{
	"AccessDenied":                {},
	"AccessDeniedException":       {},
	"ExpiredToken":                {},
	"ExpiredTokenException":       {},
	"InvalidClientTokenId":        {},
	"InvalidIdentityToken":        {},
	"IDPRejectedClaim":            {},
	"MalformedPolicyDocument":     {},
	"PackedPolicyTooLarge":        {},
	"RegionDisabledException":     {},
	"SignatureDoesNotMatch":       {},
	"UnrecognizedClientException": {},
}

// awsSigV4CredentialConfigError marks a failure to load the AWS credential configuration
// itself (the shared config and credential files, the environment), which the same
// configuration repeats.
type awsSigV4CredentialConfigError struct{ err error }

// Error returns the wrapped error's text.
func (e *awsSigV4CredentialConfigError) Error() string { return e.err.Error() }

// Unwrap returns the wrapped error.
func (e *awsSigV4CredentialConfigError) Unwrap() error { return e.err }

// AWSSigV4CredentialError is a credential failure of the aws_sigv4 signer. Its text is
// ErrAWSSigV4Credentials, the region and, when the SDK reported an allowlisted one, the
// AWS error code; nothing else from the SDK error, whose message can carry what a
// credential endpoint answered. The SDK error stays in the chain (Unwrap), so callers
// can still classify it with errors.Is and errors.As.
type AWSSigV4CredentialError struct {
	msg       string
	cause     error
	permanent bool // the same configuration fails the same way on the next attempt
	Retryable bool // a later attempt can succeed: a network failure, the fetch's own timeout, throttling or a server-side error
}

// Error returns the fixed text.
func (e *AWSSigV4CredentialError) Error() string { return e.msg }

// Unwrap returns ErrAWSSigV4Credentials and the SDK error.
func (e *AWSSigV4CredentialError) Unwrap() []error { return []error{ErrAWSSigV4Credentials, e.cause} }

// NewAWSSigV4CredentialError is the error the signer returns when it could not get
// credentials for region; see AWSSigV4CredentialError. ctx is the request's context: when it is done (the caller cancelled the request or ran
// out of time), or the SDK reports a cancellation, the failure is neither retryable nor
// permanent, so a caller that stopped is never retried and its configuration never
// blamed. Otherwise the cause decides (retryableCredentialCause).
func NewAWSSigV4CredentialError(ctx context.Context, region string, err error) error {
	msg := ErrAWSSigV4Credentials.Error() + " for region " + region
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		if _, allowed := awsSigV4CredentialErrorCodes[apiErr.ErrorCode()]; allowed {
			msg += " (" + apiErr.ErrorCode() + ")"
		}
	}
	credErr := &AWSSigV4CredentialError{msg: msg, cause: err}
	if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
		credErr.Retryable = retryableCredentialCause(err)
		credErr.permanent = !credErr.Retryable
	}
	return credErr
}

// retryableCredentialCause reports whether a later attempt can get past a credential
// failure: yes, within the caller's retry budget, unless the cause is known to repeat (a
// refused, invalid or expired credential code, an HTTP 4xx other than 408 or 429 with a
// code outside the SDK's throttling and retryable sets and not STS's often transient
// IDPCommunicationError, an AWS client fault without a status, a credential configuration
// that failed to load). The status is read from any
// error that carries one, an AWS API error or not (the instance metadata client returns a
// bare one). Unknown causes are retried, so a setup broken in a way no rule recognizes (no
// credential source, a credential_process that always fails) spends the whole connect
// budget before failing, about 31s on a create and 1.75s on a per-call tool call.
func retryableCredentialCause(err error) bool {
	if _, ok := errors.AsType[*awsSigV4CredentialConfigError](err); ok {
		return false
	}
	apiErr, isAPIErr := errors.AsType[smithy.APIError](err)
	if isAPIErr {
		if _, permanent := awsSigV4PermanentCredentialCodes[apiErr.ErrorCode()]; permanent {
			return false
		}
	}
	if _, ok := errors.AsType[*retry.MaxAttemptsError](err); ok {
		return true
	}
	if isAPIErr {
		code := apiErr.ErrorCode()
		_, throttled := retry.DefaultThrottleErrorCodes[code]
		_, retryable := retry.DefaultRetryableErrorCodes[code]
		if throttled || retryable || code == "IDPCommunicationError" {
			return true
		}
	}
	if status, ok := errors.AsType[interface {
		error
		HTTPStatusCode() int
	}](err); ok {
		switch s := status.HTTPStatusCode(); {
		case s == http.StatusRequestTimeout || s == http.StatusTooManyRequests || s >= http.StatusInternalServerError:
			return true
		case s >= http.StatusBadRequest:
			return false
		}
	}
	return !isAPIErr || apiErr.ErrorFault() != smithy.FaultClient
}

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
func AWSSigV4Credentials(cfg *schemas.AWSSigV4Config) Config {
	if cfg == nil {
		return Config{}
	}
	return Config{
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
	if !isASCII(u.Hostname()) {
		return nil, fmt.Errorf("aws_sigv4: the MCP server URL's host must be ASCII (use the punycode form of an internationalized name)")
	}
	client := NewAWSSigV4Client(base, cfg, true)
	transport := client.Transport.(*awsSigV4Transport)
	transport.originScheme = strings.ToLower(u.Scheme)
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
//
// Signing drops every x-bf-* header. unsignedHeaders names the ones to put back after
// signing, for a caller that has already decided they may reach the server.
func NewAWSSigV4Client(base *http.Client, cfg *schemas.AWSSigV4Config, refuseAuthStatus bool, unsignedHeaders ...string) *http.Client {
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
		unsignedHeaders:  unsignedHeaders,
	}
	// The transport answers a redirect with ErrAWSSigV4Redirect before net/http reads its
	// Location; this refusal is the backstop and names no URL either.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return ErrAWSSigV4Redirect
	}
	return &client
}

// NewAWSSigV4Transport returns a transport that SigV4-signs every request with cfg, as
// NewAWSSigV4Client's does, and hands a redirect answer back to its client instead of
// refusing it. It is for a client that keeps its own redirect rules: a redirect that
// client follows is a new request through this transport, signed again for its own host.
// unsignedHeaders is as in NewAWSSigV4Client. A nil next uses http.DefaultTransport.
func NewAWSSigV4Transport(next http.RoundTripper, cfg *schemas.AWSSigV4Config, unsignedHeaders ...string) http.RoundTripper {
	transport := NewAWSSigV4Client(&http.Client{Transport: next}, cfg, false, unsignedHeaders...).Transport.(*awsSigV4Transport)
	transport.passRedirects = true
	return transport
}

// awsSigV4Transport signs each request with SigV4 before handing it to next.
type awsSigV4Transport struct {
	next             http.RoundTripper
	creds            Config
	region           string
	service          string
	refuseAuthStatus bool
	passRedirects    bool   // a redirect answer goes back to the client, which decides whether to follow it
	originScheme     string // with originHost and originPort, the only origin signed for; "" signs for any
	originHost       string
	originPort       string
	unsignedHeaders  []string                                // put back after signing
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
	payloadHash, err := HashBody(signed)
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
		return nil, NewAWSSigV4CredentialError(req.Context(), t.region, err)
	}
	// Sent and signed: Lambda function URLs refuse a POST or PUT without the body hash.
	signed.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := Sign(req.Context(), signed, creds, payloadHash, t.service, t.region); err != nil {
		closeBody(signed.Body)
		return nil, fmt.Errorf("aws_sigv4: signing failed: %w", err)
	}
	for _, name := range t.unsignedHeaders {
		if values := req.Header.Values(name); len(values) > 0 {
			signed.Header[http.CanonicalHeaderKey(name)] = slices.Clone(values)
		}
	}
	resp, err := t.next.RoundTrip(signed)
	if err == nil && !t.passRedirects && isRedirect(resp) {
		closeBody(resp.Body)
		return nil, ErrAWSSigV4Redirect
	}
	if err == nil && t.originScheme != "" && req.Method == http.MethodGet && isEventStream(resp) {
		resp.Body = &sseEndpointGuard{body: resp.Body, base: req.URL, t: t}
	}
	if err != nil || !t.refuseAuthStatus || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
		return resp, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, awsSigV4RejectionBodyLimit))
	closeBody(resp.Body)
	return nil, &AWSSigV4RejectedError{StatusCode: resp.StatusCode, Reason: classifyAWSSigV4Rejection(resp.StatusCode, body)}
}

// sameOrigin reports whether u has the pinned scheme, host name and effective port. Host
// names compare in ASCII case only, and a non-ASCII one never matches: the dial path
// maps internationalized names through IDNA, under which names Unicode case folding
// equates can reach different hosts. An IPv6 zone compares exactly. It allocates
// nothing and costs O(len(host)).
func (t *awsSigV4Transport) sameOrigin(u *url.URL) bool {
	return u != nil && asciiEqualFold(u.Scheme, t.originScheme) && sameHost(u.Hostname(), t.originHost) &&
		effectivePort(u) == t.originPort
}

// sameHost reports whether two URL host names name the same host: ASCII only, letter
// case ignored, an IPv6 zone identifier (after '%') compared exactly.
func sameHost(a, b string) bool {
	ai, bi := strings.IndexByte(a, '%'), strings.IndexByte(b, '%')
	if (ai < 0) != (bi < 0) {
		return false
	}
	if ai >= 0 {
		return asciiEqualFold(a[:ai], b[:bi]) && a[ai:] == b[bi:]
	}
	return asciiEqualFold(a, b)
}

// asciiEqualFold reports whether a and b are equal ignoring ASCII letter case; any
// non-ASCII byte makes them unequal.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			return false
		}
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// isASCII reports whether s holds only ASCII bytes.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// credentialLoadError is err from loading the AWS credential configuration. It is marked
// a configuration error, which the same configuration repeats, only when the container
// credentials endpoint is one the AWS SDK rejects from the setting alone
// (containerEndpointRejected). Any other load failure, a name lookup that failed for a
// while included (the SDK formats its cause into text), is left to the cause
// classification, which retries it within the caller's budget.
func credentialLoadError(err error) error {
	if containerEndpointRejected(os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"), os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI")) {
		return &awsSigV4CredentialConfigError{err: err}
	}
	return err
}

// containerEndpointRejected reports whether the AWS SDK refuses the container credentials
// endpoint from its setting alone, as it does for a URL that does not parse, one with no
// host, or an http URL whose host is an IP address other than loopback and the ECS and EKS
// container addresses. An http host name is resolved by the SDK, so it is not judged here.
// The relative URI, when set, takes precedence and names the ECS address.
func containerEndpointRejected(relative, full string) bool {
	if relative != "" || full == "" {
		return false
	}
	u, err := url.Parse(full)
	if err != nil || u.Hostname() == "" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && !ip.IsLoopback() && !ip.Equal(net.IPv4(169, 254, 170, 2)) && !ip.Equal(net.IPv4(169, 254, 170, 23)) && !ip.Equal(net.ParseIP("fd00:ec2::23"))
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

// isEventStream reports whether resp is a successful Server-Sent Events stream.
func isEventStream(resp *http.Response) bool {
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

// sseEndpointGuardLimit bounds what sseEndpointGuard buffers of one line or one event's
// data before the stream's endpoint event; past it the guard stops reading the stream,
// and mcp-go's own origin check still refuses an endpoint on another origin.
const sseEndpointGuardLimit = 64 << 10

// sseEndpointGuard reads an aws_sigv4 MCP client's SSE stream until its endpoint event.
// An endpoint on another origin than the pinned one ends the stream with
// ErrAWSSigV4OriginMismatch before mcp-go sees the event, so the stream's connection-lost
// handler gets the signer's refusal at once; mcp-go alone would drop the event and wait
// for an endpoint until its start times out. Once the endpoint is accepted, or the
// limit is passed, reads pass through with one bool check.
type sseEndpointGuard struct {
	body    io.ReadCloser
	base    *url.URL
	t       *awsSigV4Transport
	done    bool
	line    []byte
	event   string
	data    []byte
	hasData bool
}

// Read reads from the stream, ending it with ErrAWSSigV4OriginMismatch at an endpoint
// event on another origin.
func (g *sseEndpointGuard) Read(p []byte) (int, error) {
	n, err := g.body.Read(p)
	if g.done {
		return n, err
	}
	for _, b := range p[:n] {
		if b != '\n' {
			g.line = append(g.line, b)
			if len(g.line) > sseEndpointGuardLimit {
				g.stop()
				return n, err
			}
			continue
		}
		if g.endLine() {
			closeBody(g.body)
			return 0, ErrAWSSigV4OriginMismatch
		}
		if g.done {
			return n, err
		}
	}
	return n, err
}

// endLine handles one complete line, reporting whether it dispatched an endpoint event
// on another origin.
func (g *sseEndpointGuard) endLine() bool {
	line := bytes.TrimSuffix(g.line, []byte{'\r'})
	g.line = g.line[:0]
	if len(line) == 0 {
		event, data, hasData := g.event, g.data, g.hasData
		g.event, g.data, g.hasData = "", g.data[:0], false
		if event != "endpoint" || !hasData || len(data) == 0 {
			return false
		}
		endpoint, err := g.base.Parse(string(data))
		if err != nil {
			// mcp-go refuses an endpoint it cannot parse, and nothing is posted to it.
			return false
		}
		if !g.t.sameOrigin(endpoint) {
			return true
		}
		g.stop()
		return false
	}
	field, value, _ := bytes.Cut(line, []byte{':'})
	value = bytes.TrimPrefix(value, []byte{' '})
	switch string(field) {
	case "event":
		g.event = string(value)
	case "data":
		if g.hasData {
			g.data = append(g.data, '\n')
		}
		g.data = append(g.data, value...)
		g.hasData = true
		if len(g.data) > sseEndpointGuardLimit {
			g.stop()
		}
	}
	return false
}

// stop ends the guard's reading and releases its buffers.
func (g *sseEndpointGuard) stop() {
	g.done, g.line, g.data, g.event = true, nil, nil, ""
}

// Close closes the stream.
func (g *sseEndpointGuard) Close() error { return g.body.Close() }

// StripSignerRequestURL returns err without the URL net/http puts around an error the
// aws_sigv4 signer raised (a refused origin or redirect, a credential failure, a
// refused signature): the url.Error naming the request's URL, which an SSE server
// chooses, is replaced by the signer's own error, and every message that quoted it is
// rewritten. Any other error is returned as it is.
func StripSignerRequestURL(err error) error {
	if err == nil {
		return nil
	}
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok || !isSignerError(urlErr.Err) {
		return err
	}
	return &signerError{msg: strings.ReplaceAll(err.Error(), urlErr.Error(), urlErr.Err.Error()), cause: urlErr.Err}
}

// isSignerError reports whether err is one the aws_sigv4 transport raised: a refused
// origin or redirect, a credential failure or a refused signature.
func isSignerError(err error) bool {
	if errors.Is(err, ErrAWSSigV4OriginMismatch) || errors.Is(err, ErrAWSSigV4Redirect) || errors.Is(err, ErrAWSSigV4Credentials) {
		return true
	}
	_, rejected := errors.AsType[*AWSSigV4RejectedError](err)
	return rejected
}

// IsPermanentAWSSigV4Error reports whether err, or an error it wraps, is an aws_sigv4
// signer failure that fails the same way on the next attempt: a refused origin or
// redirect, a refused signature, or a credential failure whose cause repeats (denied,
// invalid or expired credentials, a bad configuration). A retryable credential failure
// is left to the caller's retry budget, and one the caller stopped is neither.
func IsPermanentAWSSigV4Error(err error) bool {
	if credErr, ok := errors.AsType[*AWSSigV4CredentialError](err); ok {
		return credErr.permanent
	}
	if errors.Is(err, ErrAWSSigV4OriginMismatch) || errors.Is(err, ErrAWSSigV4Redirect) {
		return true
	}
	_, rejected := errors.AsType[*AWSSigV4RejectedError](err)
	return rejected
}

// IsRetryableAWSSigV4CredentialError reports whether err, or an error it wraps, is an
// aws_sigv4 credential failure a later attempt can get past (AWSSigV4CredentialError.Retryable).
func IsRetryableAWSSigV4CredentialError(err error) bool {
	credErr, ok := errors.AsType[*AWSSigV4CredentialError](err)
	return ok && credErr.Retryable
}

// signerError is an error whose message no longer names the request's URL; it unwraps
// to the signer's error.
type signerError struct {
	msg   string
	cause error
}

// Error returns the rewritten message.
func (e *signerError) Error() string { return e.msg }

// Unwrap returns the signer's error.
func (e *signerError) Unwrap() error { return e.cause }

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
		provider, err := CredentialsProvider(req.Context(), t.creds, t.region)
		if err != nil {
			return aws.Credentials{}, credentialLoadError(err)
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

func closeBody(body io.ReadCloser) {
	if body != nil {
		_ = body.Close()
	}
}
