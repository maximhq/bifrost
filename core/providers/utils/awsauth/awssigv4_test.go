package awsauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccessKey = "AKIDSIGV4TEST"
	testSecretKey = "sigv4-test-secret"
)

// withEnvCredentials points the default AWS chain at static environment keys and
// nothing else.
func withEnvCredentials(t testing.TB, sessionToken string) {
	t.Helper()
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":                  testAccessKey,
		"AWS_SECRET_ACCESS_KEY":              testSecretKey,
		"AWS_SESSION_TOKEN":                  sessionToken,
		"AWS_PROFILE":                        "",
		"AWS_ROLE_ARN":                       "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":        "",
		"AWS_CONFIG_FILE":                    dir + "/config",
		"AWS_SHARED_CREDENTIALS_FILE":        dir + "/credentials",
		"AWS_EC2_METADATA_DISABLED":          "true",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI": "",
		// The SDK checks the relative URI before the full one; the rest are older names it still reads.
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "",
		"AWS_ACCESS_KEY":                         "",
		"AWS_SECRET_KEY":                         "",
		"AWS_DEFAULT_PROFILE":                    "",
	} {
		t.Setenv(k, v)
	}
}

// signedRequest is what the SigV4-verifying server saw.
type signedRequest struct {
	method, accessKey, region, service, signedHeaders string
	body                                              []byte
	header                                            http.Header
}

// sigV4Server verifies every request's signature with the SDK signer and the known
// secret, answering 403 for one that does not verify, and records what it saw.
func sigV4Server(t *testing.T, secret string) (*httptest.Server, func() []signedRequest) {
	t.Helper()
	var seen atomic.Pointer[[]signedRequest]
	seen.Store(&[]signedRequest{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got, err := verifySigV4(r, body, secret)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		list := append(*seen.Load(), got)
		seen.Store(&list)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, func() []signedRequest { return *seen.Load() }
}

// verifySigV4 recomputes the request's signature from its signed headers, body and
// X-Amz-Date, and compares it with the one it carries.
func verifySigV4(r *http.Request, body []byte, secret string) (signedRequest, error) {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 Credential=")
	if !ok {
		return signedRequest{}, errors.New("no SigV4 Authorization header")
	}
	credential, rest, _ := strings.Cut(rest, ", SignedHeaders=")
	signedHeaders, _, _ := strings.Cut(rest, ", Signature=")
	scope := strings.Split(credential, "/")
	if len(scope) != 5 {
		return signedRequest{}, errors.New("malformed credential scope")
	}
	signedAt, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return signedRequest{}, err
	}
	clone, err := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return signedRequest{}, err
	}
	names := strings.Split(signedHeaders, ";")
	for _, name := range names {
		if name != "host" && name != "content-length" {
			clone.Header[http.CanonicalHeaderKey(name)] = r.Header.Values(name)
		}
	}
	// AWS checks only the headers SignedHeaders names; the signer adds content-length
	// from ContentLength, so it is left out when the client did not sign it.
	if !slices.Contains(names, "content-length") {
		clone.ContentLength = 0
	}
	clone.Header.Del("Authorization")
	sum := sha256.Sum256(body)
	creds := aws.Credentials{AccessKeyID: scope[0], SecretAccessKey: secret, SessionToken: r.Header.Get("X-Amz-Security-Token")}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, clone, hex.EncodeToString(sum[:]), scope[3], scope[2], signedAt); err != nil {
		return signedRequest{}, err
	}
	if clone.Header.Get("Authorization") != auth {
		return signedRequest{}, errors.New("signature does not match")
	}
	return signedRequest{method: r.Method, accessKey: scope[0], region: scope[2], service: scope[3], signedHeaders: signedHeaders, body: body, header: r.Header.Clone()}, nil
}

// testRegions numbers the regions testRegion hands out.
var testRegions atomic.Int32

// testRegion returns a region no earlier test or run has used. awsauth caches providers per
// region for the life of the process, so a reused region would answer from a fake endpoint
// that has since closed (go test -count=2).
func testRegion(name string) string {
	return "us-sigv4-" + name + "-" + strconv.Itoa(int(testRegions.Add(1)))
}

func sigV4Client(region, service string) *http.Client {
	return NewAWSSigV4Client(&http.Client{}, &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(region), Service: service}, true)
}

// TestAWSSigV4Client_SignsEveryRequest: the POSTs, the GET listen stream and the
// session DELETE the MCP transport sends are each signed for the configured region
// and service, over the exact body that arrives.
func TestAWSSigV4Client_SignsEveryRequest(t *testing.T) {
	withEnvCredentials(t, "session-token")
	server, seen := sigV4Server(t, testSecretKey)
	region := testRegion("signs")
	client := sigV4Client(region, "")

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, tc := range []struct {
		method string
		body   io.Reader
	}{
		{http.MethodPost, bytes.NewReader(body)},
		{http.MethodPost, io.NopCloser(bytes.NewReader(body))}, // no GetBody
		{http.MethodGet, nil},
		{http.MethodDelete, nil},
	} {
		req, err := http.NewRequest(tc.method, server.URL+"/mcp", tc.body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", "session-1")
		resp, err := client.Do(req)
		require.NoError(t, err)
		msg, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s was not signed correctly: %s", tc.method, msg)
	}

	got := seen()
	require.Len(t, got, 4)
	for i, r := range got {
		assert.Equal(t, testAccessKey, r.accessKey)
		assert.Equal(t, region, r.region)
		assert.Equal(t, schemas.DefaultAWSSigV4Service, r.service)
		assert.Contains(t, r.signedHeaders, "mcp-session-id")
		assert.Contains(t, r.signedHeaders, "x-amz-security-token")
		// Lambda function URLs refuse a POST or PUT without the body hash in this header.
		bodyHash := sha256.Sum256(r.body)
		assert.Equal(t, hex.EncodeToString(bodyHash[:]), r.header.Get("X-Amz-Content-Sha256"))
		assert.Contains(t, r.signedHeaders, "x-amz-content-sha256")
		if i < 2 {
			assert.Equal(t, body, r.body)
		} else {
			assert.Empty(t, r.body)
		}
	}
}

// TestAWSSigV4Client_RegionFromEnv: a region held in an env reference is the one the
// request is signed for.
func TestAWSSigV4Client_RegionFromEnv(t *testing.T) {
	withEnvCredentials(t, "")
	t.Setenv("SIGV4_CLIENT_REGION", "us-sigv4-env-1")
	server, seen := sigV4Server(t, testSecretKey)
	client := NewAWSSigV4Client(&http.Client{}, &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("env.SIGV4_CLIENT_REGION")}, true)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, seen(), 1)
	assert.Equal(t, "us-sigv4-env-1", seen()[0].region)
}

// TestAWSSigV4Client_ReplacesSignerHeaders: an Authorization or x-amz-* header already
// on the request never reaches the server; the signer's own replace them.
func TestAWSSigV4Client_ReplacesSignerHeaders(t *testing.T) {
	withEnvCredentials(t, "")
	server, seen := sigV4Server(t, testSecretKey)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer caller-token")
	req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
	req.Header.Set("X-Amz-Date", "20000101T000000Z")
	req.Header.Set("X-Amz-Security-Token", "caller-session")

	resp, err := sigV4Client(testRegion("headers"), "lambda").Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	got := seen()
	require.Len(t, got, 1)
	assert.Empty(t, got[0].header.Get("X-Amz-Target"))
	assert.Empty(t, got[0].header.Get("X-Amz-Security-Token"), "no session token in the credentials, so none is sent")
	assert.NotEqual(t, "20000101T000000Z", got[0].header.Get("X-Amz-Date"))
	assert.Equal(t, "lambda", got[0].service)

	// The caller's request is left as it was.
	assert.Equal(t, "Bearer caller-token", req.Header.Get("Authorization"))
	assert.Equal(t, "secretsmanager.GetSecretValue", req.Header.Get("X-Amz-Target"))
}

// TestAWSSigV4Client_InternalHeaders: x-bf-* headers never reach the server unless the
// client names them, and a named one is sent outside the signature.
func TestAWSSigV4Client_InternalHeaders(t *testing.T) {
	withEnvCredentials(t, "")
	server, seen := sigV4Server(t, testSecretKey)
	cfg := &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(testRegion("internal"))}
	for _, client := range []*http.Client{NewAWSSigV4Client(&http.Client{}, cfg, true), NewAWSSigV4Client(&http.Client{}, cfg, true, "x-bf-vk")} {
		req, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("x-bf-vk", "key")
		req.Header.Set("x-bf-team", "team")
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	got := seen()
	require.Len(t, got, 2)
	assert.Empty(t, got[0].header.Values("x-bf-vk"))
	assert.Equal(t, []string{"key"}, got[1].header.Values("x-bf-vk"))
	assert.NotContains(t, got[1].signedHeaders, "x-bf-vk")
	for _, r := range got {
		assert.Empty(t, r.header.Values("x-bf-team"))
	}
}

// TestAWSSigV4Client_RefusesRedirects: a signature is bound to its host, so a redirect
// is reported rather than followed.
func TestAWSSigV4Client_RefusesRedirects(t *testing.T) {
	withEnvCredentials(t, "")
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true) }))
	t.Cleanup(target.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	req, err := http.NewRequest(http.MethodPost, redirecting.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, err = sigV4Client(testRegion("redirect"), "").Do(req)
	require.ErrorIs(t, err, ErrAWSSigV4Redirect)
	assert.False(t, followed.Load())
}

// TestAWSSigV4Client_RedirectRefusalNamesNoTarget: a redirect whose target carries a query
// credential, on the same host as an OpenAPI call's query API key would, is refused by the
// signer before net/http reads its Location, with the signer's fixed text; the credential
// appears nowhere in the error, on an MCP or an OpenAPI client.
func TestAWSSigV4Client_RedirectRefusalNamesNoTarget(t *testing.T) {
	withEnvCredentials(t, "")
	const secret = "redirect-query-secret-0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pets" {
			http.Redirect(w, r, "/pets/?api_key="+secret, http.StatusMovedPermanently)
		}
	}))
	t.Cleanup(server.Close)
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("redirectquery"))}
	mcpClient, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, server.URL+"/pets")
	require.NoError(t, err)
	for name, client := range map[string]*http.Client{"mcp": mcpClient, "openapi": NewAWSSigV4Client(&http.Client{}, cfg, false)} {
		resp, err := client.Get(server.URL + "/pets")
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorIs(t, err, ErrAWSSigV4Redirect, name)
		var urlErr *url.Error
		require.ErrorAs(t, err, &urlErr, name)
		assert.Equal(t, ErrAWSSigV4Redirect.Error(), urlErr.Err.Error(), "%s: the signer's own text names nothing", name)
		assert.NotContains(t, err.Error(), secret, "%s: the redirect target is never read", name)
	}
}

// idleCloser records CloseIdleConnections, so a test can see the signer pass it on.
type idleCloser struct {
	http.RoundTripper
	closed atomic.Int32
}

func (c *idleCloser) CloseIdleConnections() { c.closed.Add(1) }

// TestAWSSigV4Client_ClosesIdleConnections: closing a signed client's idle connections
// reaches the transport it wraps, so a dropped or replaced client frees its sockets.
func TestAWSSigV4Client_ClosesIdleConnections(t *testing.T) {
	inner := &idleCloser{RoundTripper: http.DefaultTransport}
	cfg := &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("us-east-1")}
	NewAWSSigV4Client(&http.Client{Transport: inner}, cfg, true).CloseIdleConnections()
	assert.Equal(t, int32(1), inner.closed.Load())
}

// TestAWSSigV4Client_CredentialFailure: with no AWS identity the request is not sent,
// and the error says why.
func TestAWSSigV4Client_CredentialFailure(t *testing.T) {
	withEnvCredentials(t, "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", failing.URL)
	var reached atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	t.Cleanup(server.Close)

	req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	region := testRegion("failure")
	client := sigV4Client(region, "")
	_, err = client.Do(req)
	require.ErrorIs(t, err, ErrAWSSigV4Credentials)
	assert.ErrorContains(t, err, "region "+region)
	assert.False(t, reached.Load())

	// The same client picks up credentials that appear afterwards, without a restart.
	body := "[default]\naws_access_key_id = " + testAccessKey + "\naws_secret_access_key = " + testSecretKey + "\n"
	require.NoError(t, os.WriteFile(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), []byte(body), 0o600))
	req, err = http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.True(t, reached.Load())
}

// TestAWSSigV4Client_CachesAndInvalidates: the credentials are fetched once for many
// requests, and again after Invalidate (what the credential store's
// ForceRefresh calls when the server rejects a signature).
func TestAWSSigV4Client_CachesAndInvalidates(t *testing.T) {
	withEnvCredentials(t, "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	var fetches atomic.Int32
	container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		_, _ = w.Write([]byte(`{"AccessKeyId":"` + testAccessKey + `","SecretAccessKey":"` + testSecretKey + `","Token":"pod","Expiration":"` + expiry + `"}`))
	}))
	t.Cleanup(container.Close)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", container.URL)
	server, seen := sigV4Server(t, testSecretKey)
	cfg := &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(testRegion("cache"))}
	client := NewAWSSigV4Client(&http.Client{}, cfg, true)

	send := func() {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	for range 3 {
		send()
	}
	assert.Equal(t, int32(1), fetches.Load())

	Invalidate(AWSSigV4Credentials(cfg), cfg.Region.GetValue())
	send()
	assert.Equal(t, int32(2), fetches.Load())
	assert.Len(t, seen(), 4)
}

// TestAWSSigV4Client_AssumesRole: with role_arn the request is signed with the assumed
// role's credentials, and the external ID and session name reach STS.
func TestAWSSigV4Client_AssumesRole(t *testing.T) {
	withEnvCredentials(t, "")
	var form atomic.Value
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form.Store(r.PostForm.Encode())
		expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>ASIAASSUMED</AccessKeyId><SecretAccessKey>assumed-secret</SecretAccessKey><SessionToken>assumed-token</SessionToken><Expiration>` + expiry + `</Expiration></Credentials><AssumedRoleUser><Arn>arn:aws:sts::123456789012:assumed-role/gateway/mcp</Arn><AssumedRoleId>AROA:mcp</AssumedRoleId></AssumedRoleUser></AssumeRoleResult><ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></AssumeRoleResponse>`))
	}))
	t.Cleanup(sts.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
	server, seen := sigV4Server(t, "assumed-secret")

	client := NewAWSSigV4Client(&http.Client{}, &schemas.AWSSigV4Config{
		Region:      schemas.NewSecretVar(testRegion("role")),
		RoleARN:     schemas.NewSecretVar("arn:aws:iam::123456789012:role/gateway"),
		ExternalID:  schemas.NewSecretVar("ext-42"),
		SessionName: schemas.NewSecretVar("mcp"),
	}, true)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	got := seen()
	require.Len(t, got, 1)
	assert.Equal(t, "ASIAASSUMED", got[0].accessKey)
	assert.Equal(t, "assumed-token", got[0].header.Get("X-Amz-Security-Token"))
	sent, _ := form.Load().(string)
	assert.Contains(t, sent, "ExternalId=ext-42")
	assert.Contains(t, sent, "RoleSessionName=mcp")
}

// TestAWSSigV4Client_RefusalIsATypedError: on an MCP connection a 401 or 403 becomes
// an error carrying a fixed reason (with the status text isAuthFailure reads); on an
// OpenAPI upstream it is the API's answer and passes through.
func TestAWSSigV4Client_RefusalIsATypedError(t *testing.T) {
	withEnvCredentials(t, "")
	const reason = "User: arn:aws:sts::123456789012:assumed-role/pod/x is not authorized to perform: bedrock-agentcore:InvokeGateway"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, _ := strconv.Atoi(r.URL.Query().Get("status"))
		http.Error(w, reason, status)
	}))
	t.Cleanup(server.Close)
	cfg := &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(testRegion("refusal"))}

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp?status="+strconv.Itoa(status), strings.NewReader(`{}`))
		require.NoError(t, err)
		_, err = NewAWSSigV4Client(&http.Client{}, cfg, true).Do(req)
		var rejected *AWSSigV4RejectedError
		require.ErrorAs(t, err, &rejected)
		assert.Equal(t, status, rejected.StatusCode)
		assert.Equal(t, AWSSigV4ReasonAccessDenied, rejected.Reason)
		assert.NotContains(t, err.Error(), "arn:aws:sts", "the server's words are not repeated")
		assert.Contains(t, err.Error(), "HTTP "+strconv.Itoa(status))
	}

	req, err := http.NewRequest(http.MethodGet, server.URL+"/pets?status=403", nil)
	require.NoError(t, err)
	resp, err := NewAWSSigV4Client(&http.Client{}, cfg, false).Do(req)
	require.NoError(t, err, "an OpenAPI upstream's 403 is the API's answer")
	resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	req, err = http.NewRequest(http.MethodGet, server.URL+"/mcp?status=404", nil)
	require.NoError(t, err)
	resp, err = NewAWSSigV4Client(&http.Client{}, cfg, true).Do(req)
	require.NoError(t, err, "other statuses are left to the MCP transport")
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// syntheticRefusalSecret stands in for signed request material an upstream echoes in a refusal.
const syntheticRefusalSecret = "FwoGZXIvYXdzSYNTHETICSESSIONTOKEN0123456789"

// TestAWSSigV4Client_RefusalReasonIsAFixedText: a refusal is reported with one of a fixed
// set of reasons chosen from markers in its body, and nothing from the body itself, so a
// server that echoes the session token or signature does not put it in the error.
func TestAWSSigV4Client_RefusalReasonIsAFixedText(t *testing.T) {
	withEnvCredentials(t, "")
	cases := []struct {
		status int
		body   string
		want   AWSSigV4RejectionReason
	}{
		{403, "AccessDeniedException: User is not authorized to perform bedrock-agentcore:InvokeGateway", AWSSigV4ReasonAccessDenied},
		{403, "credential scope is for us-west-2/bedrock-agentcore, expected us-east-1/bedrock-agentcore", AWSSigV4ReasonCredentialScope},
		{403, "Credential should be scoped to a valid region.", AWSSigV4ReasonCredentialScope},
		{403, `{"message":"The security token included in the request is expired"}`, AWSSigV4ReasonExpired},
		{403, "Signature expired: 20260101T000000Z is now earlier than 20260101T000500Z", AWSSigV4ReasonExpired},
		{403, "UnrecognizedClientException: The security token included in the request is invalid.", AWSSigV4ReasonUnknownCredential},
		{403, "SignatureDoesNotMatch: The request signature we calculated does not match", AWSSigV4ReasonSignature},
		{401, "nope", AWSSigV4ReasonUnauthorized},
		{403, "", AWSSigV4ReasonForbidden},
	}
	for _, tc := range cases {
		body := tc.body + " X-Amz-Security-Token: " + syntheticRefusalSecret + " Authorization: AWS4-HMAC-SHA256 Credential=" + syntheticRefusalSecret
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, body, tc.status)
		}))
		client, err := NewAWSSigV4MCPClient(&http.Client{}, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("reason"))}, server.URL+"/mcp")
		require.NoError(t, err)
		resp, err := client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		server.Close()
		if resp != nil {
			resp.Body.Close()
		}
		var rejected *AWSSigV4RejectedError
		require.ErrorAs(t, err, &rejected, tc.body)
		assert.Equal(t, tc.status, rejected.StatusCode, tc.body)
		assert.Equal(t, tc.want, rejected.Reason, tc.body)
		assert.NotContains(t, err.Error(), syntheticRefusalSecret, tc.body)
		if tc.body != "" {
			assert.NotContains(t, err.Error(), tc.body, "the server's words are not repeated")
		}
	}
}

// recordingTransport records every request it is handed before passing it to next.
type recordingTransport struct {
	next http.RoundTripper
	mu   sync.Mutex
	seen []*http.Request
}

// RoundTrip records req and sends it with next.
func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.seen = append(r.seen, req)
	r.mu.Unlock()
	return r.next.RoundTrip(req)
}

// requests returns the method and URL of every request recorded so far.
func (r *recordingTransport) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.seen))
	for _, req := range r.seen {
		out = append(out, req.Method+" "+req.URL.String())
	}
	return out
}

// TestAWSSigV4MCPClient_PinsTheServerOrigin: an MCP client signs only for the configured
// server's scheme, host name and effective port; anything else is refused before it is
// signed or handed to the transport below.
func TestAWSSigV4MCPClient_PinsTheServerOrigin(t *testing.T) {
	withEnvCredentials(t, "")
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("origin"))}
	rec := &recordingTransport{next: nopTransport{}}
	client, err := NewAWSSigV4MCPClient(&http.Client{Transport: rec}, cfg, "https://GW.example.com/mcp")
	require.NoError(t, err)

	for _, target := range []string{"https://gw.example.com/mcp", "https://gw.example.com:443/sse/message?sessionId=1", "HTTPS://gw.EXAMPLE.com/other"} {
		resp, err := client.Post(target, "application/json", strings.NewReader(`{}`))
		require.NoError(t, err, target)
		resp.Body.Close()
	}
	require.Len(t, rec.requests(), 3)
	for _, req := range rec.seen {
		assert.True(t, strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "))
	}

	for _, target := range []string{"http://gw.example.com/mcp", "http://gw.example.com:443/mcp", "https://gw.example.com:8443/mcp", "https://other.example.com/mcp", "https://gw.example.com.evil.test/mcp"} {
		_, err := client.Post(target, "application/json", strings.NewReader(`{}`))
		require.ErrorIs(t, err, ErrAWSSigV4OriginMismatch, target)
	}
	assert.Len(t, rec.requests(), 3, "a refused request is neither signed nor sent")

	for _, bad := range []string{"", "gw.example.com/mcp", "ftp://gw.example.com/mcp", "https:///mcp"} {
		_, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, bad)
		require.Error(t, err, bad)
	}
}

// TestAWSSigV4MCPClient_HostIdentityIsASCII: host names compare in ASCII case only, so
// a name Unicode case folding equates with the server's (the Kelvin sign, the long s)
// is refused, as are a trailing dot, another IPv6 zone and a non-ASCII server name; an
// IPv6 literal matches with its zone exactly and its hex digits in either case.
func TestAWSSigV4MCPClient_HostIdentityIsASCII(t *testing.T) {
	withEnvCredentials(t, "")
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("ascii"))}
	send := func(t *testing.T, serverURL string, targets []string) []error {
		t.Helper()
		client, err := NewAWSSigV4MCPClient(&http.Client{Transport: nopTransport{}}, cfg, serverURL)
		require.NoError(t, err)
		errs := make([]error, 0, len(targets))
		for _, target := range targets {
			req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
			require.NoError(t, err, target)
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			errs = append(errs, err)
		}
		return errs
	}

	for i, err := range send(t, "https://key.example.com/mcp", []string{
		"https://\u212aey.example.com/mcp", // Kelvin sign, folds to k
		"https://key.example.com./mcp",     // trailing dot
		"https://xn--ey-pmg.example.com/mcp",
	}) {
		require.ErrorIs(t, err, ErrAWSSigV4OriginMismatch, "target %d", i)
	}
	// The long s folds to s, so this name equals the configured one under Unicode folding.
	for _, err := range send(t, "https://key.example.test/mcp", []string{"https://key.example.te\u017ft/mcp"}) {
		require.ErrorIs(t, err, ErrAWSSigV4OriginMismatch, "long s")
	}
	for _, err := range send(t, "https://KEY.Example.com/mcp", []string{"https://key.example.com/mcp", "https://key.EXAMPLE.com:443/x"}) {
		require.NoError(t, err)
	}

	ipv6 := send(t, "https://[fe80::1%25eth0]:8443/mcp", []string{
		"https://[fe80::1%25eth0]:8443/mcp",
		"https://[FE80::1%25eth0]:8443/mcp",
		"https://[fe80::1%25ETH0]:8443/mcp",
		"https://[fe80::1]:8443/mcp",
		"https://[fe80::1%25eth1]:8443/mcp",
	})
	assert.NoError(t, ipv6[0], "the same literal and zone")
	assert.NoError(t, ipv6[1], "hex digits in another case")
	for i, err := range ipv6[2:] {
		assert.ErrorIs(t, err, ErrAWSSigV4OriginMismatch, "zone case, no zone, another zone: %d", i)
	}

	for _, bad := range []string{"https://b\u00fccher.example/mcp", "https://\u212aey.example.com/mcp"} {
		_, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, bad)
		require.ErrorContains(t, err, "host must be ASCII", bad)
	}
}

// TestAWSSigV4Client_RedirectNamesNoURL: a redirect answer to a signed request is refused
// by the signer before net/http reads its Location, so the target, and anything its query
// carries, is not repeated; on an MCP or an OpenAPI client alike.
func TestAWSSigV4Client_RedirectNamesNoURL(t *testing.T) {
	withEnvCredentials(t, "")
	const secret = "redirect-secret-0123456789"
	var followed atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true) }))
	t.Cleanup(elsewhere.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/callback?token="+secret, http.StatusFound)
	}))
	t.Cleanup(server.Close)
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("redirect"))}
	mcpClient, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, server.URL+"/mcp")
	require.NoError(t, err)

	for name, client := range map[string]*http.Client{"mcp": mcpClient, "openapi": NewAWSSigV4Client(&http.Client{}, cfg, false)} {
		resp, err := client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorIs(t, err, ErrAWSSigV4Redirect, name)
		assert.NotContains(t, err.Error(), secret, name)
		assert.NotContains(t, err.Error(), elsewhere.URL, name)
		assert.Equal(t, ErrAWSSigV4Redirect.Error(), StripSignerRequestURL(err).Error(), name)
	}
	assert.False(t, followed.Load(), "the redirect is not followed")
}

// TestAWSSigV4Client_RedirectStatusWithoutLocationPassesThrough: a 3xx with no Location is
// no redirect net/http would follow, so the signer returns it as the server sent it, status
// and body, on an MCP or an OpenAPI client alike.
func TestAWSSigV4Client_RedirectStatusWithoutLocationPassesThrough(t *testing.T) {
	withEnvCredentials(t, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "moved, but nowhere in particular")
	}))
	t.Cleanup(server.Close)
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("nolocation"))}
	mcpClient, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, server.URL+"/mcp")
	require.NoError(t, err)
	for name, client := range map[string]*http.Client{"mcp": mcpClient, "openapi": NewAWSSigV4Client(&http.Client{}, cfg, false)} {
		resp, err := client.Get(server.URL + "/mcp")
		require.NoError(t, err, name)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusFound, resp.StatusCode, name)
		assert.Equal(t, "moved, but nowhere in particular", string(body), name)
	}
}

// TestStripSignerRequestURL: the URL net/http wraps a signer error with is removed from
// the whole message, the signer's error stays reachable, and any other error is untouched.
func TestStripSignerRequestURL(t *testing.T) {
	const secret = "endpoint-secret-0123456789"
	wrapped := fmt.Errorf("failed to send request: %w", &url.Error{Op: "Post", URL: "http://gw.example.com/sse/message?sessionId=" + secret, Err: ErrAWSSigV4OriginMismatch})
	stripped := StripSignerRequestURL(wrapped)
	assert.Equal(t, "failed to send request: "+ErrAWSSigV4OriginMismatch.Error(), stripped.Error())
	assert.ErrorIs(t, stripped, ErrAWSSigV4OriginMismatch)

	rejected := &url.Error{Op: "Post", URL: "https://gw.example.com/mcp?x=" + secret, Err: &AWSSigV4RejectedError{StatusCode: 403, Reason: AWSSigV4ReasonExpired}}
	var got *AWSSigV4RejectedError
	require.ErrorAs(t, StripSignerRequestURL(rejected), &got)
	assert.NotContains(t, StripSignerRequestURL(rejected).Error(), secret)

	other := fmt.Errorf("failed to send request: %w", &url.Error{Op: "Post", URL: "https://gw.example.com/mcp", Err: errors.New("connection refused")})
	assert.Same(t, other, StripSignerRequestURL(other))
	assert.NoError(t, StripSignerRequestURL(nil))
}

// TestAWSSigV4Client_CredentialFailureNamesAFixedReason: a credential failure reports
// ErrAWSSigV4Credentials, the region and an allowlisted AWS error code at most; the
// message a credential endpoint answered with, and a code outside the allowlist, are left
// out. The SDK error stays in the chain, and classifies the failure: denied or refused
// credentials and other 4xx answers are permanent; throttling, a 5xx, an unreachable
// endpoint and a missing credential source are retryable.
func TestAWSSigV4Client_CredentialFailureNamesAFixedReason(t *testing.T) {
	const secret = "credential-secret-0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(server.Close)
	send := func(t *testing.T, cfg *schemas.MCPAWSSigV4Config) error {
		t.Helper()
		client, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, server.URL+"/mcp")
		require.NoError(t, err)
		resp, err := client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorIs(t, err, ErrAWSSigV4Credentials)
		assert.NotContains(t, err.Error(), secret)
		return err
	}
	stsError := func(code string) *httptest.Server {
		sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>`+code+`</Code><Message>the trust policy needs ExternalId `+secret+`</Message></Error><RequestId>1</RequestId></ErrorResponse>`)
		}))
		t.Cleanup(sts.Close)
		return sts
	}
	containerAnswering := func(t *testing.T, status int) string {
		container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"code":"`+secret+`","message":"token `+secret+`"}`)
		}))
		t.Cleanup(container.Close)
		return container.URL
	}
	containerEnv := func(t *testing.T, endpoint string) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint)
	}
	permanent := func(t *testing.T, err error) {
		t.Helper()
		assert.True(t, IsPermanentAWSSigV4Error(err), "permanent: %v", err)
		assert.False(t, IsRetryableAWSSigV4CredentialError(err), "not retryable: %v", err)
	}
	retryable := func(t *testing.T, err error) {
		t.Helper()
		assert.True(t, IsRetryableAWSSigV4CredentialError(err), "retryable: %v", err)
		assert.False(t, IsPermanentAWSSigV4Error(err), "not permanent: %v", err)
	}
	role := func(name string) *schemas.MCPAWSSigV4Config {
		return &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion(name)), RoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/" + name)}
	}

	t.Run("allowlisted STS code", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ENDPOINT_URL_STS", stsError("AccessDenied").URL)
		cfg := role("credcode")
		err := send(t, cfg)
		assert.Equal(t, ErrAWSSigV4Credentials.Error()+" for region "+cfg.Region.GetValue()+" (AccessDenied)", err.(*url.Error).Err.Error())
		apiErr, ok := errors.AsType[smithy.APIError](err)
		require.True(t, ok, "the SDK error stays in the chain")
		assert.Equal(t, "AccessDenied", apiErr.ErrorCode())
		permanent(t, err)
	})
	t.Run("STS throttling", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ENDPOINT_URL_STS", stsError("Throttling").URL)
		cfg := role("credthrottle")
		err := send(t, cfg)
		assert.Equal(t, ErrAWSSigV4Credentials.Error()+" for region "+cfg.Region.GetValue()+" (Throttling)", err.(*url.Error).Err.Error())
		retryable(t, err)
	})
	t.Run("container endpoint 5xx", func(t *testing.T) {
		containerEnv(t, containerAnswering(t, http.StatusServiceUnavailable))
		retryable(t, send(t, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("cred5xx"))}))
	})
	t.Run("container endpoint unreachable", func(t *testing.T) {
		containerEnv(t, "http://127.0.0.1:1/credentials?token="+secret)
		retryable(t, send(t, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("credrefused"))}))
	})
	t.Run("container endpoint 403", func(t *testing.T) {
		containerEnv(t, containerAnswering(t, http.StatusForbidden))
		permanent(t, send(t, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("cred403"))}))
	})
	t.Run("no credential source", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		// Nothing in the SDK error marks it as repeating (off AWS it is the metadata endpoint
		// not answering), so it is retried within the caller's budget.
		retryable(t, send(t, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("crednone"))}))
	})
	t.Run("credential_process fails once, then succeeds", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		dir := t.TempDir()
		script := dir + "/creds.sh"
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nif [ ! -f "+dir+"/ran ]; then touch "+dir+"/ran; echo 'token "+secret+"' >&2; exit 1; fi\necho '{\"Version\":1,\"AccessKeyId\":\"AKIDPROCESS\",\"SecretAccessKey\":\"process-secret\"}'\n"), 0o700))
		require.NoError(t, os.WriteFile(os.Getenv("AWS_CONFIG_FILE"), []byte("[default]\ncredential_process = "+script+"\n"), 0o600))
		cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("credprocess"))}
		client, err := NewAWSSigV4MCPClient(&http.Client{}, cfg, server.URL+"/mcp")
		require.NoError(t, err)
		_, err = client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		require.ErrorIs(t, err, ErrAWSSigV4Credentials)
		assert.NotContains(t, err.Error(), secret)
		retryable(t, err)
		resp, err := client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		require.NoError(t, err, "the next attempt gets credentials")
		resp.Body.Close()
	})
	t.Run("code outside the allowlist", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ENDPOINT_URL_STS", stsError("Leaked"+secret).URL)
		cfg := role("credother")
		err := send(t, cfg)
		assert.Equal(t, ErrAWSSigV4Credentials.Error()+" for region "+cfg.Region.GetValue(), err.(*url.Error).Err.Error())
		permanent(t, err)
	})
	t.Run("container endpoint body", func(t *testing.T) {
		withEnvCredentials(t, "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"code":"`+secret+`","message":"token `+secret+`"}`)
		}))
		t.Cleanup(container.Close)
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", container.URL)
		cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("credcontainer"))}
		err := send(t, cfg)
		assert.Equal(t, ErrAWSSigV4Credentials.Error()+" for region "+cfg.Region.GetValue(), err.(*url.Error).Err.Error())
	})
}

// statusOnlyError is an error that carries an HTTP status and nothing else, as the instance
// metadata client returns for an unsuccessful GET.
type statusOnlyError int

// Error returns the status as text.
func (e statusOnlyError) Error() string { return "status " + strconv.Itoa(int(e)) }

// HTTPStatusCode returns the status.
func (e statusOnlyError) HTTPStatusCode() int { return int(e) }

// TestNewAWSSigV4CredentialError_Classification: the SDK error decides whether a credential
// failure is retried while the caller's context is live: throttling and retryable codes
// from the SDK's own sets (an HTTP 400 TooManyRequestsException included, with no
// max-attempts wrapper) and the fetch's own deadline are retryable, a client-fault code is
// permanent, as are a bare HTTP 403 or 404 with no AWS error, a listed permanent code, a
// status-less client fault and a configuration that failed to load; a bare 408 or 429 is
// retryable; a cancellation, in either wrapper the SDK uses, and any failure after the
// caller's context is done are neither, so the caller stops and its configuration is not
// blamed. The text stays the fixed reason.
func TestNewAWSSigV4CredentialError_Classification(t *testing.T) {
	const secret = "classification-secret-0123456789"
	apiErr := func(status int, code string, fault smithy.ErrorFault) error {
		return &smithy.OperationError{ServiceID: "STS", OperationName: "AssumeRole", Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "message " + secret, Fault: fault},
		}}
	}
	live := context.Background()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name                 string
		ctx                  context.Context
		cause                error
		retryable, permanent bool
	}{
		{"HTTP 400 TooManyRequestsException", live, apiErr(http.StatusBadRequest, "TooManyRequestsException", smithy.FaultClient), true, false},
		{"HTTP 400 RequestTimeoutException", live, apiErr(http.StatusBadRequest, "RequestTimeoutException", smithy.FaultClient), true, false},
		{"HTTP 400 SlowDown", live, apiErr(http.StatusBadRequest, "SlowDown", smithy.FaultClient), true, false},
		{"HTTP 403 AccessDenied", live, apiErr(http.StatusForbidden, "AccessDenied", smithy.FaultClient), false, true},
		{"a permanent code after the SDK ran out of attempts", live, &retry.MaxAttemptsError{Attempt: 3, Err: apiErr(http.StatusServiceUnavailable, "AccessDenied", smithy.FaultServer)}, false, true},
		{"an exhausted 503 with no permanent code", live, &retry.MaxAttemptsError{Attempt: 3, Err: apiErr(http.StatusServiceUnavailable, "ServiceUnavailable", smithy.FaultServer)}, true, false},
		{"HTTP 400 IDPCommunicationError", live, apiErr(http.StatusBadRequest, "IDPCommunicationError", smithy.FaultClient), true, false},
		{"HTTP 400 InvalidClientTokenId", live, apiErr(http.StatusBadRequest, "InvalidClientTokenId", smithy.FaultClient), false, true},
		{"the fetch's own deadline", live, &smithy.OperationError{ServiceID: "IMDS", OperationName: "GetToken", Err: fmt.Errorf("request canceled: %w", context.DeadlineExceeded)}, true, false},
		{"cancellation in a send error", live, &smithyhttp.RequestSendError{Err: &url.Error{Op: "Get", URL: "http://169.254.170.2/creds?" + secret, Err: context.Canceled}}, false, false},
		{"cancellation in a canceled error", live, &smithy.CanceledError{Err: context.Canceled}, false, false},
		{"a deadline after the caller stopped", stopped, &smithy.OperationError{Err: context.DeadlineExceeded}, false, false},
		{"a network error after the caller stopped", stopped, &smithyhttp.RequestSendError{Err: &url.Error{Op: "Get", URL: "http://169.254.170.2/", Err: errors.New("connection refused")}}, false, false},
		{"a bare HTTP 403", live, fmt.Errorf("get metadata: %w", statusOnlyError(http.StatusForbidden)), false, true},
		{"a bare HTTP 404", live, fmt.Errorf("get metadata: %w", statusOnlyError(http.StatusNotFound)), false, true},
		{"a bare HTTP 408", live, fmt.Errorf("get metadata: %w", statusOnlyError(http.StatusRequestTimeout)), true, false},
		{"a bare HTTP 429", live, fmt.Errorf("get metadata: %w", statusOnlyError(http.StatusTooManyRequests)), true, false},
		{"a permanent code with no status or fault", live, &smithy.GenericAPIError{Code: "ExpiredToken", Message: secret}, false, true},
		{"a client fault with no status", live, &smithy.GenericAPIError{Code: "SomethingInvalid", Message: secret, Fault: smithy.FaultClient}, false, true},
		{"an unknown fault with no status", live, &smithy.GenericAPIError{Code: "SomethingElse", Message: secret}, true, false},
		{"a credential configuration that failed to load", live, &awsSigV4CredentialConfigError{err: errors.New("failed to load shared config: " + secret)}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := NewAWSSigV4CredentialError(tc.ctx, "us-east-1", tc.cause)
			require.ErrorIs(t, err, ErrAWSSigV4Credentials)
			assert.ErrorIs(t, err, tc.cause, "the SDK error stays in the chain")
			assert.Equal(t, tc.retryable, IsRetryableAWSSigV4CredentialError(err), "retryable")
			assert.Equal(t, tc.permanent, IsPermanentAWSSigV4Error(err), "permanent")
			assert.NotContains(t, err.Error(), secret)
			assert.True(t, strings.HasPrefix(err.Error(), ErrAWSSigV4Credentials.Error()+" for region us-east-1"), err.Error())
		})
	}
}

// sseEndpointServer starts an HTTPS SSE server whose stream advertises endpoint as the URL
// to post messages to, and returns it with the transport every request Bifrost sends goes
// through below the signer.
func sseEndpointServer(t *testing.T, endpoint func(serverURL string) string) (*httptest.Server, *recordingTransport) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: endpoint\ndata: "+endpoint(server.URL)+"\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	return server, &recordingTransport{next: server.Client().Transport}
}

// TestAWSSigV4MCPClient_SSEEndpointOnAnotherSchemeIsNotSigned: an HTTPS SSE stream that
// advertises a plain http:// endpoint on the same host gets no signed request there: the
// signer ends the stream with ErrAWSSigV4OriginMismatch as soon as the endpoint event
// arrives, and the transport never starts. The same stream advertising a same-origin
// endpoint has its posts signed.
func TestAWSSigV4MCPClient_SSEEndpointOnAnotherSchemeIsNotSigned(t *testing.T) {
	withEnvCredentials(t, "")
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("sse"))}
	notification := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Notification: mcp.Notification{Method: "notifications/initialized"}}

	start := func(t *testing.T, endpoint func(string) string) (*transport.SSE, *recordingTransport) {
		server, rec := sseEndpointServer(t, endpoint)
		client, err := NewAWSSigV4MCPClient(&http.Client{Transport: rec}, cfg, server.URL+"/sse")
		require.NoError(t, err)
		sse, err := transport.NewSSE(server.URL+"/sse", transport.WithHTTPClient(client))
		require.NoError(t, err)
		t.Cleanup(func() { _ = sse.Close() })
		return sse, rec
	}

	t.Run("plain http endpoint", func(t *testing.T) {
		sse, rec := start(t, func(serverURL string) string {
			return "http://" + strings.TrimPrefix(serverURL, "https://") + "/sse/message?sessionId=1"
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lost := make(chan error, 1)
		sse.SetConnectionLostHandler(func(err error) {
			lost <- err
			cancel()
		})
		began := time.Now()
		require.Error(t, sse.Start(ctx), "the transport never takes the endpoint")
		require.ErrorIs(t, <-lost, ErrAWSSigV4OriginMismatch, "the stream ends with the signer's refusal")
		assert.Less(t, time.Since(began), 4*time.Second, "the refusal ends the start before its timeout")
		for _, req := range rec.requests() {
			assert.False(t, strings.HasPrefix(req, "POST "), "no request leaves for the http endpoint: %v", rec.requests())
		}
	})

	t.Run("same-origin endpoint", func(t *testing.T) {
		sse, rec := start(t, func(string) string { return "/sse/message?sessionId=1" })
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, sse.Start(ctx))
		require.NoError(t, sse.SendNotification(ctx, notification))
		rec.mu.Lock()
		defer rec.mu.Unlock()
		var posted *http.Request
		for _, req := range rec.seen {
			if req.Method == http.MethodPost {
				posted = req
			}
		}
		require.NotNil(t, posted, "the same-origin endpoint gets the post")
		assert.Equal(t, "https", posted.URL.Scheme)
		assert.True(t, strings.HasPrefix(posted.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "))
	})
}

// TestSSEEndpointGuard_ReadsTheEndpointEventAcrossReads: the guard on an aws_sigv4 SSE
// stream refuses an endpoint event on another origin and passes a same-origin one through
// unchanged, whatever the read boundaries, with CRLF line ends, multi-line data and
// events before the endpoint.
func TestSSEEndpointGuard_ReadsTheEndpointEventAcrossReads(t *testing.T) {
	base, err := url.Parse("https://gw.example.com/sse")
	require.NoError(t, err)
	pinned := &awsSigV4Transport{originScheme: "https", originHost: "gw.example.com", originPort: "443"}
	cases := []struct {
		name, stream string
		refused      bool
	}{
		{"relative endpoint", "event: endpoint\ndata: /sse/message?s=1\n\n", false},
		{"absolute same-origin endpoint, CRLF", "event: ping\r\ndata: x\r\n\r\nevent: endpoint\r\ndata: https://GW.example.com:443/m\r\n\r\n", false},
		{"plain http on the same host", "event: endpoint\ndata: http://gw.example.com/m\n\n", true},
		{"another host after a comment", ": hi\nevent: endpoint\ndata: https://evil.example.com/m\n\n", true},
		{"another port", "event:endpoint\ndata:https://gw.example.com:8443/m\n\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := &sseEndpointGuard{body: io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.stream))), base: base, t: pinned}
			got, err := io.ReadAll(guard)
			if tc.refused {
				require.ErrorIs(t, err, ErrAWSSigV4OriginMismatch)
				assert.False(t, strings.HasSuffix(string(got), "\n\n"), "the event's closing blank line is withheld, so it is never dispatched")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.stream, string(got))
			assert.True(t, guard.done, "the guard stops reading once the endpoint is accepted")
		})
	}
}

func TestAWSSigV4Credentials(t *testing.T) {
	assert.Equal(t, Config{}, AWSSigV4Credentials(nil))
	assert.Equal(t, Config{RoleARN: "arn:aws:iam::123456789012:role/r", ExternalID: "ext", SessionName: "s"}, AWSSigV4Credentials(&schemas.AWSSigV4Config{
		Region:      schemas.NewSecretVar("us-east-1"),
		RoleARN:     schemas.NewSecretVar(" arn:aws:iam::123456789012:role/r "),
		ExternalID:  schemas.NewSecretVar("ext"),
		SessionName: schemas.NewSecretVar(" s "),
	}))
}

// nopTransport answers every request without network.
type nopTransport struct{}

func (nopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// BenchmarkAWSSigV4Transport is the per-request cost an aws_sigv4 client adds: clone,
// body hash, a cached credential lookup and the signature, without and with the MCP
// client's origin pin.
func BenchmarkAWSSigV4Transport(b *testing.B) {
	withEnvCredentials(b, "")
	const target = "https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp"
	cfg := &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-sigv4-bench-1")}
	pinned, err := NewAWSSigV4MCPClient(&http.Client{Transport: nopTransport{}}, cfg, target)
	if err != nil {
		b.Fatal(err)
	}
	body := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"bifrost"}}}`)
	for _, bc := range []struct {
		name   string
		client *http.Client
	}{
		{"unpinned", NewAWSSigV4Client(&http.Client{Transport: nopTransport{}}, cfg, true)},
		{"pinned", pinned},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				req, _ := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp, err := bc.client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				resp.Body.Close()
			}
		})
	}
}

// TestAWSSigV4Client_CredentialLoadFailureIsPermanentOnlyWhenTheEndpointIsRejected: a
// failed load of the AWS credential configuration is permanent only when the container
// credentials endpoint is one the SDK refuses from the setting alone (no host, an http IP
// outside loopback and the container addresses); an http host name the SDK could not
// resolve, which a later lookup can resolve, is retried. The text stays the fixed reason.
func TestAWSSigV4Client_CredentialLoadFailureIsPermanentOnlyWhenTheEndpointIsRejected(t *testing.T) {
	for _, tc := range []struct {
		relative, full string
		rejected       bool
	}{
		{"", "", false},
		{"", "http://127.0.0.1:9/creds", false},
		{"", "http://169.254.170.23/v1/credentials", false},
		{"", "http://[fd00:ec2::23]/v1/credentials", false},
		{"", "https://creds.example.com/creds", false},
		{"", "http://creds.example.com/creds", false},
		{"", "http://10.1.2.3/creds", true},
		{"", "http:///creds", true},
		{"", "http://[::1/creds", true},
		{"/v2/credentials", "http://10.1.2.3/creds", false},
	} {
		assert.Equal(t, tc.rejected, containerEndpointRejected(tc.relative, tc.full), "%q %q", tc.relative, tc.full)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(server.Close)
	send := func(t *testing.T, endpoint string) error {
		t.Helper()
		withEnvCredentials(t, "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint)
		client, err := NewAWSSigV4MCPClient(&http.Client{}, &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(testRegion("load"))}, server.URL+"/mcp")
		require.NoError(t, err)
		resp, err := client.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorIs(t, err, ErrAWSSigV4Credentials)
		assert.NotContains(t, err.Error(), endpoint)
		return err
	}
	t.Run("an http IP the SDK refuses", func(t *testing.T) {
		err := send(t, "http://10.1.2.3/creds")
		assert.True(t, IsPermanentAWSSigV4Error(err), "%v", err)
	})
	t.Run("an http host name the SDK could not resolve", func(t *testing.T) {
		err := send(t, "http://creds.bifrost-test.invalid/creds")
		assert.True(t, IsRetryableAWSSigV4CredentialError(err), "%v", err)
		assert.False(t, IsPermanentAWSSigV4Error(err), "%v", err)
	})
}
