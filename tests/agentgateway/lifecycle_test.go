// Package agentgateway holds end-to-end tests for the Agent Gateway. They run
// against a deployed Bifrost whose config sets
// server.a2a_allow_private_push_callbacks to true, and skip when
// AGENTGATEWAY_URL is unset.
package agentgateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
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
	runLifecycle(t, "", nil, nil)
}

// TestLifecycleKeepsRegisteredQuery runs the lifecycle against an Agent that
// refuses any request without the query parameters of its registered card URL.
func TestLifecycleKeepsRegisteredQuery(t *testing.T) {
	runLifecycle(t, "?qualifier=prod%20blue&accountId=123456789012", nil, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want := url.Values{"qualifier": {"prod blue"}, "accountId": {"123456789012"}}
			if got := r.URL.Query(); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s query %v, want %v", r.Method, r.URL.Path, got, want)
				http.Error(w, "missing registered query", http.StatusBadRequest)
				return
			}
			if types := r.Header.Values("Content-Type"); r.Method == http.MethodPost && len(types) != 1 {
				t.Errorf("%s %s sent Content-Type %q, want one value", r.Method, r.URL.Path, types)
			}
			next.ServeHTTP(w, r)
		})
	})
}

// TestLifecycleSignsWithSigV4 runs the lifecycle against an Agent that, like one on
// Amazon Bedrock AgentCore Runtime, refuses every request without a valid AWS
// signature. The gateway must run with the same AWS keys as this process; the test
// skips unless AGENTGATEWAY_SIGV4_REGION names the region to sign for.
func TestLifecycleSignsWithSigV4(t *testing.T) {
	region := os.Getenv("AGENTGATEWAY_SIGV4_REGION")
	if region == "" {
		t.Skip("AGENTGATEWAY_SIGV4_REGION is not set")
	}
	auth := map[string]any{"type": "aws_sigv4", "advanced": true, "aws_sigv4": map[string]any{"region": region}}
	runLifecycle(t, "?qualifier=prod", auth, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err == nil {
				err = verifySigV4(r, body, region)
			}
			if err != nil {
				t.Errorf("%s %s: %v", r.Method, r.RequestURI, err)
				http.Error(w, "signature refused", http.StatusForbidden)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	})
}

// verifySigV4 recomputes the signature of a request signed for bedrock-agentcore with
// this process's AWS keys. Fixture paths and queries need no canonical escaping.
func verifySigV4(r *http.Request, body []byte, region string) error {
	fields := map[string]string{}
	for field := range strings.SplitSeq(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "), ", ") {
		name, value, _ := strings.Cut(field, "=")
		fields[name] = value
	}
	date := r.Header.Get("X-Amz-Date")
	scope := date[:min(8, len(date))] + "/" + region + "/bedrock-agentcore/aws4_request"
	if want := os.Getenv("AWS_ACCESS_KEY_ID") + "/" + scope; fields["Credential"] != want {
		return fmt.Errorf("credential %q, want %q", fields["Credential"], want)
	}
	var headers strings.Builder
	for name := range strings.SplitSeq(fields["SignedHeaders"], ";") {
		value := strings.Join(r.Header.Values(name), ",")
		switch name {
		case "host":
			value = r.Host
		case "content-length":
			value = strconv.FormatInt(r.ContentLength, 10)
		}
		headers.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	sign := func(key []byte, data string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(data))
		return mac.Sum(nil)
	}
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, headers.String(), fields["SignedHeaders"], digest(body)}, "\n")
	key := []byte("AWS4" + os.Getenv("AWS_SECRET_ACCESS_KEY"))
	for part := range strings.SplitSeq(scope, "/") {
		key = sign(key, part)
	}
	if hex.EncodeToString(sign(key, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+digest([]byte(canonical)))) != fields["Signature"] {
		return errors.New("signature does not match the request")
	}
	return nil
}

// runLifecycle registers the fixture with cardQuery appended to its card URL and
// auth as its upstream authentication, and runs the lifecycle with wrap around
// every fixture route.
func runLifecycle(t *testing.T, cardQuery string, auth map[string]any, wrap func(http.Handler) http.Handler) {
	t.Helper()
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

	fx, err := fixture.Start(bind, host, wrap)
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
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL+cardQuery, true, auth); err != nil {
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

// pushSecretRecorder is a push callback that accepts every delivery and
// records its path and secret-bearing headers, so a test can see exactly what
// the gateway sent to which registration.
type pushSecretRecorder struct {
	mu     sync.Mutex
	paths  []string
	tokens []string
	authz  []string
}

// ServeHTTP records one delivery and acknowledges it.
func (r *pushSecretRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_, _ = io.Copy(io.Discard, io.LimitReader(req.Body, 1<<20))
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.tokens = append(r.tokens, req.Header.Get("A2A-Notification-Token"))
	r.authz = append(r.authz, req.Header.Get("Authorization"))
	r.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// snapshot returns copies of the recorded paths and headers.
func (r *pushSecretRecorder) snapshot() (paths, tokens, authz []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...), append([]string(nil), r.tokens...), append([]string(nil), r.authz...)
}

// vkInterceptor adds the optional virtual key to every A2A call.
type vkInterceptor struct {
	a2aclient.PassthroughInterceptor
	virtualKey string
}

// Before adds the virtual key header when one is configured.
func (i vkInterceptor) Before(ctx context.Context, req *a2aclient.Request) (context.Context, any, error) {
	if i.virtualKey != "" {
		req.ServiceParams.Append("x-bf-vk", i.virtualKey)
	}
	return ctx, nil, nil
}

// TestPushCallbackSecretsAreDeliveredLiterally registers push callbacks whose
// token and credentials are spelled like a reference to an environment
// variable the gateway process holds, through both A2A registration forms,
// and requires every delivery to carry the caller's literal string and never
// the gateway's value.
//
// Environment (set by .github/workflows/scripts/test-agentgateway-e2e.sh):
//
//	AGENTGATEWAY_PUSH_ENV_PROBE_NAME  variable exported only to the gateway process
//	AGENTGATEWAY_PUSH_ENV_PROBE_VALUE its value, which must never reach a callback
func TestPushCallbackSecretsAreDeliveredLiterally(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	probeName, probeValue := os.Getenv("AGENTGATEWAY_PUSH_ENV_PROBE_NAME"), os.Getenv("AGENTGATEWAY_PUSH_ENV_PROBE_VALUE")
	if probeName == "" || probeValue == "" {
		t.Fatal("AGENTGATEWAY_PUSH_ENV_PROBE_NAME and AGENTGATEWAY_PUSH_ENV_PROBE_VALUE must be set with the gateway's probe variable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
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
	fx, err := fixture.Start(bind, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &pushSecretRecorder{}
	callback := &http.Server{Handler: recorder, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = callback.Serve(listener) }()
	t.Cleanup(func() { _ = callback.Close() })
	callbackURL := "http://" + net.JoinHostPort(host, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)) + "/callback"

	agentName := fmt.Sprintf("push-secret-fixture-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agentName, fx.CardURL, true, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agentName); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	vk := os.Getenv("AGENTGATEWAY_VK")
	card, err := gw.WaitForCard(ctx, agentName, vk, "")
	if err != nil {
		t.Fatal(err)
	}
	client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithCallInterceptors(vkInterceptor{virtualKey: vk}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Destroy()

	reference := "env." + probeName
	// Each registration form has its own callback path, so every delivery is
	// matched to the form that registered it whatever order deliveries arrive in.
	embeddedURL, explicitURL := callbackURL+"/embedded", callbackURL+"/explicit"
	wantScheme := map[string]string{"/callback/embedded": "Bearer ", "/callback/explicit": "Basic "}
	// waitForDelivery waits until the callback has a delivery on path.
	waitForDelivery := func(path string) {
		t.Helper()
		for {
			paths, _, _ := recorder.snapshot()
			if slices.Contains(paths, path) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for a push delivery on %s, got %v", path, paths)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	// Form 1: a push config embedded in SendMessage.
	embedded := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("static request"))
	if _, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: embedded, Config: &a2a.SendMessageConfig{PushConfig: &a2a.PushConfig{
		URL:   embeddedURL,
		Token: reference,
		Auth:  &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: reference},
	}}}); err != nil {
		t.Fatalf("send with embedded push config: %v", err)
	}
	waitForDelivery("/callback/embedded")

	// Form 2: an explicit push-config create on a task that is still open.
	started, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("start lifecycle"))})
	if err != nil {
		t.Fatalf("start lifecycle: %v", err)
	}
	task, ok := started.(*a2a.Task)
	if !ok {
		t.Fatalf("start lifecycle returned %T, want task", started)
	}
	if _, err := client.CreateTaskPushConfig(ctx, &a2a.PushConfig{TaskID: task.ID, ID: "push-secret-explicit", URL: explicitURL, Token: reference, Auth: &a2a.PushAuthInfo{Scheme: "Basic", Credentials: reference}}); err != nil {
		t.Fatalf("create push config: %v", err)
	}
	continued := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("continue: 3 days"))
	continued.ContextID, continued.TaskID = task.ContextID, task.ID
	if _, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: continued}); err != nil {
		t.Fatalf("continue lifecycle: %v", err)
	}
	waitForDelivery("/callback/explicit")

	paths, tokens, authz := recorder.snapshot()
	for i := range tokens {
		if strings.Contains(tokens[i], probeValue) || strings.Contains(authz[i], probeValue) {
			t.Fatalf("delivery %d carried the gateway's environment value instead of the caller's literal secret", i)
		}
		scheme, ok := wantScheme[paths[i]]
		if !ok {
			t.Fatalf("delivery %d reached unexpected callback path %q", i, paths[i])
		}
		if tokens[i] != reference || authz[i] != scheme+reference {
			t.Fatalf("delivery %d to %s headers token=%q authorization=%q, want token=%q authorization=%q", i, paths[i], tokens[i], authz[i], reference, scheme+reference)
		}
	}
	t.Logf("%d push deliveries across both registration forms carried the literal reference-looking secret", len(tokens))
}
