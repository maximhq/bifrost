package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// TestBuildPassthroughURLWithUpstreamOverride verifies host-backed passthrough
// routes do not receive OpenAI's /v1 prefix.
func TestBuildPassthroughURLWithUpstreamOverride(t *testing.T) {
	provider := NewOpenAIProvider(&schemas.ProviderConfig{}, passthroughTestLogger{})

	req := &schemas.BifrostPassthroughRequest{
		Path:        "/backend-api/codex/responses",
		RawQuery:    "conversation=abc",
		UpstreamURL: "https://chatgpt.com",
	}

	got, err := provider.buildPassthroughURL(req)
	if err != nil {
		t.Fatalf("buildPassthroughURL unexpected error: %v", err)
	}
	want := "https://chatgpt.com/backend-api/codex/responses?conversation=abc"
	if got != want {
		t.Fatalf("buildPassthroughURL = %q, want %q", got, want)
	}
}

// TestBuildPassthroughURLRejectsForeignAuthority verifies a remainder that would move the
// resolved authority off the configured upstream is refused instead of being dialed. Only
// the upstream-override branch forwards the path verbatim; the default branch always
// prepends /v1, which anchors the path on the OpenAI host.
func TestBuildPassthroughURLRejectsForeignAuthority(t *testing.T) {
	provider := NewOpenAIProvider(&schemas.ProviderConfig{}, passthroughTestLogger{})

	req := &schemas.BifrostPassthroughRequest{Path: "//evil.example/x", UpstreamURL: "https://chatgpt.com"}
	if got, err := provider.buildPassthroughURL(req); err == nil {
		t.Fatalf("buildPassthroughURL(%q) = %q, want error", req.Path, got)
	}
}

// TestBuildPassthroughURLDefaultsToOpenAIV1 verifies normal OpenAI passthrough
// routes keep the existing /v1 URL construction.
func TestBuildPassthroughURLDefaultsToOpenAIV1(t *testing.T) {
	provider := NewOpenAIProvider(&schemas.ProviderConfig{}, passthroughTestLogger{})

	req := &schemas.BifrostPassthroughRequest{
		Path:     "/v1/responses",
		RawQuery: "stream=true",
	}

	got, err := provider.buildPassthroughURL(req)
	if err != nil {
		t.Fatalf("buildPassthroughURL unexpected error: %v", err)
	}
	want := "https://api.openai.com/v1/responses?stream=true"
	if got != want {
		t.Fatalf("buildPassthroughURL = %q, want %q", got, want)
	}
}

// passthroughTestLogger discards provider logs in passthrough URL tests.
type passthroughTestLogger struct{}

// Debug discards a debug log.
func (passthroughTestLogger) Debug(string, ...any) {}

// Info discards an info log.
func (passthroughTestLogger) Info(string, ...any) {}

// Warn discards a warning log.
func (passthroughTestLogger) Warn(string, ...any) {}

// Error discards an error log.
func (passthroughTestLogger) Error(string, ...any) {}

// Fatal discards a fatal log.
func (passthroughTestLogger) Fatal(string, ...any) {}

// SetLevel ignores log level changes.
func (passthroughTestLogger) SetLevel(schemas.LogLevel) {}

// SetOutputType ignores output type changes.
func (passthroughTestLogger) SetOutputType(schemas.LoggerOutputType) {}

// LogHTTPRequest returns a no-op structured log builder.
func (passthroughTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return passthroughTestLogEvent{}
}

// passthroughTestLogEvent discards structured HTTP log fields.
type passthroughTestLogEvent struct{}

// Str discards a string field.
func (passthroughTestLogEvent) Str(string, string) schemas.LogEventBuilder {
	return passthroughTestLogEvent{}
}

// Int discards an integer field.
func (passthroughTestLogEvent) Int(string, int) schemas.LogEventBuilder {
	return passthroughTestLogEvent{}
}

// Int64 discards an int64 field.
func (passthroughTestLogEvent) Int64(string, int64) schemas.LogEventBuilder {
	return passthroughTestLogEvent{}
}

// Send discards the built log event.
func (passthroughTestLogEvent) Send() {}

// passthroughUpstreamBody sends req through PassthroughStream to a local server that
// answers with an empty event stream, and returns the body the server received.
func passthroughUpstreamBody(t *testing.T, req *schemas.BifrostPassthroughRequest) string {
	t.Helper()
	var mu sync.Mutex
	var got []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = b
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(server.Close)

	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10},
	}, passthroughTestLogger{})
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	noHooks := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return resp, bErr
	}
	key := schemas.Key{Models: []string{"*"}, Value: *schemas.NewSecretVar("test-key")}
	ch, bErr := provider.PassthroughStream(ctx, noHooks, nil, key, req)
	if bErr != nil {
		t.Fatalf("PassthroughStream: %+v", bErr)
	}
	timeout := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case _, ok := <-ch:
			done = !ok
		case <-timeout:
			t.Fatal("stream did not close")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return string(got)
}

// A streamed chat or text completion sent through passthrough asks the upstream for
// its usage frame, as the typed routes do, so the stream is metered whatever the
// caller wrote. The caller's request is left as it was, since retries and fallbacks
// reuse it.
func TestPassthroughStreamRequestsUsageOnStreamedCompletions(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, want string
	}{
		{name: "streamed chat", path: "/v1/chat/completions", body: `{"model":"gpt-4o","stream":true}`, want: `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true}}`},
		{name: "streamed text completion", path: "/v1/completions", body: `{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true}`, want: `{"model":"gpt-3.5-turbo-instruct","prompt":"hi","stream":true,"stream_options":{"include_usage":true}}`},
		{name: "include_usage false is turned on", path: "/v1/chat/completions", body: `{"stream":true,"stream_options":{"include_usage":false}}`, want: `{"stream":true,"stream_options":{"include_usage":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: tc.path, Body: []byte(tc.body)}
			if got := passthroughUpstreamBody(t, req); got != tc.want {
				t.Errorf("upstream body:\ngot:  %s\nwant: %s", got, tc.want)
			}
			if string(req.Body) != tc.body {
				t.Errorf("caller body changed: %s", req.Body)
			}
		})
	}
}

// Every other passthrough body goes upstream byte for byte: a stream that already
// asks for usage, a Responses stream (it reports usage on its own), a chat with
// data_sources, a non-streamed body and a body that is not a JSON object.
func TestPassthroughStreamSendsOtherBodiesAsWritten(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
	}{
		{name: "usage already requested", path: "/v1/chat/completions", body: `{"stream":true, "stream_options":{"include_usage":true}}`},
		{name: "responses stream", path: "/v1/responses", body: `{"model":"gpt-4o","stream":true}`},
		{name: "chat with data_sources", path: "/v1/chat/completions", body: `{"stream":true,"data_sources":[{"type":"azure_search"}]}`},
		{name: "not streamed", path: "/v1/chat/completions", body: `{"model":"gpt-4o","stream":false}`},
		{name: "not a JSON object", path: "/v1/chat/completions", body: `[1,2,3]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: tc.path, Body: []byte(tc.body)}
			if got := passthroughUpstreamBody(t, req); got != tc.body {
				t.Errorf("upstream body:\ngot:  %s\nwant: %s", got, tc.body)
			}
		})
	}
}
