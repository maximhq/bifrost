package azure

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
)

// TestAzureChatCompletionURL pins that an On Your Data request (data_sources) reaches the
// classic deployments route, which runs the data source, instead of the v1 surface, which
// ignores the field and answers 200. Every other chat request stays on v1.
func TestAzureChatCompletionURL(t *testing.T) {
	t.Parallel()

	const endpoint = "https://my-resource.openai.azure.com"
	cases := []struct {
		name    string
		request *schemas.BifrostChatRequest
		want    string
	}{
		{
			name:    "no params stays on v1",
			request: &schemas.BifrostChatRequest{Model: "gpt-4o"},
			want:    endpoint + "/openai/v1/chat/completions",
		},
		{
			name:    "other extra params stay on v1",
			request: &schemas.BifrostChatRequest{Model: "gpt-4o", Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{"x_future_field": 1}}},
			want:    endpoint + "/openai/v1/chat/completions",
		},
		{
			name:    "data_sources goes to the deployment with an api-version",
			request: &schemas.BifrostChatRequest{Model: "gpt-4o", Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{"data_sources": []interface{}{map[string]interface{}{"type": "azure_search"}}}}},
			want:    endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version=" + DefaultAzureAPIVersion,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := azureChatCompletionURL(nil, endpoint, tc.request); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAzureChatCompletionURLKeepsCallerAPIVersion pins the api-version an On Your Data request
// sends to the deployments route: the version the caller put on the Azure SDK route wins, then an
// alias's configured version, then Bifrost's default. Sending Bifrost's own version silently moved
// the caller onto a different Azure API contract. The caller's value is escaped into the query.
func TestAzureChatCompletionURLKeepsCallerAPIVersion(t *testing.T) {
	const endpoint = "https://my-resource.openai.azure.com"
	onYourData := &schemas.BifrostChatRequest{Model: "gpt-4o", Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{"data_sources": []interface{}{}}}}
	plain := &schemas.BifrostChatRequest{Model: "gpt-4o"}
	aliasVersion := "2024-08-01-preview"
	withAlias := func(ctx *schemas.BifrostContext) *schemas.BifrostContext {
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "gpt-4o", Config: &schemas.AliasConfig{AzureAliasCfg: &schemas.AzureAliasCfg{APIVersion: &aliasVersion}}})
		return ctx
	}
	newCtx := func(callerVersion string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if callerVersion != "" {
			ctx.SetValue(schemas.BifrostContextKeyAzureDeploymentAPIVersion, callerVersion)
		}
		return ctx
	}
	deployments := endpoint + "/openai/deployments/gpt-4o/chat/completions?api-version="
	cases := []struct {
		name    string
		ctx     *schemas.BifrostContext
		request *schemas.BifrostChatRequest
		want    string
	}{
		{"caller version", newCtx("2024-10-21"), onYourData, deployments + "2024-10-21"},
		{"caller version beats the alias", withAlias(newCtx("2024-10-21")), onYourData, deployments + "2024-10-21"},
		{"alias version without a caller version", withAlias(newCtx("")), onYourData, deployments + aliasVersion},
		{"default without either", newCtx(""), onYourData, deployments + DefaultAzureAPIVersion},
		{"caller version is escaped", newCtx("2024-10-21&x=1"), onYourData, deployments + "2024-10-21%26x%3D1"},
		{"v1 requests carry no api-version", newCtx("2024-10-21"), plain, endpoint + "/openai/v1/chat/completions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := azureChatCompletionURL(tc.ctx, endpoint, tc.request); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// BenchmarkAzureChatCompletionURL measures the URL choice on the common path (no data_sources).
func BenchmarkAzureChatCompletionURL(b *testing.B) {
	const endpoint = "https://my-resource.openai.azure.com"
	request := &schemas.BifrostChatRequest{Model: "gpt-4o", Params: &schemas.ChatParameters{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = azureChatCompletionURL(nil, endpoint, request)
	}
}

// TestSpeechEventFramerSplitsAsBefore: the framer prefers a CRLF pair anywhere
// in the window over an earlier LF pair, finds separators split across writes,
// and yields many LF events from one write in order.
func TestSpeechEventFramerSplitsAsBefore(t *testing.T) {
	collect := func(writes ...string) []string {
		f := &speechEventFramer{}
		var out []string
		for _, w := range writes {
			f.write([]byte(w))
			for {
				event, ok := f.next()
				if !ok {
					break
				}
				out = append(out, string(event))
			}
		}
		return out
	}
	assert.Equal(t, []string{"a\n\nb"}, collect("a\n\nb\r\n\r\n"), "a CRLF pair in the window wins over an earlier LF pair")
	assert.Equal(t, []string{"a", "b"}, collect("a\r", "\n\r", "\nb\n", "\n"), "separators split across writes")
	assert.Equal(t, []string{"1", "2", "3"}, collect("1\n\n2\n\n3\n\n"), "several LF events in one write")
	assert.Equal(t, []string{"x", "y"}, collect("x\n\n", "y\r\n\r\n"), "an LF event, then a CRLF event in a later write")
}

// stallingErrorServer answers every request with status and the start of a JSON
// error body, then sends nothing more until the test ends.
func stallingErrorServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"slow`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	return server
}

// TestAzureNativeSpeechStreamErrorBodyIsBoundedByTheIdleTimeout: on the Azure AI
// Speech endpoints, a non-200 speech stream reply whose body stops arriving is
// given up at the provider's configured stream idle timeout (no request override
// set) instead of being read until the upstream closes, and a small ordinary
// error still returns its status and the provider's message.
func TestAzureNativeSpeechStreamErrorBodyIsBoundedByTheIdleTimeout(t *testing.T) {
	provider, err := NewAzureProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{
		DefaultRequestTimeoutInSeconds: 30,
		StreamIdleTimeoutInSeconds:     1,
	}}, &authTestLogger{})
	if err != nil {
		t.Fatalf("NewAzureProvider: %v", err)
	}
	request := &schemas.BifrostSpeechRequest{
		Provider: schemas.Azure,
		Model:    azureSpeechNeuralModel,
		Input:    &schemas.SpeechInput{Input: "hello"},
		Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: schemas.Ptr("en-US-AvaNeural")}},
	}
	passThrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	stream := func(endpoint string) *schemas.BifrostError {
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, bifrostErr := provider.SpeechStream(ctx, passThrough, nil, newAzureSpeechTestKey(endpoint), request)
		return bifrostErr
	}

	stalled := stallingErrorServer(t, http.StatusTooManyRequests)
	done := make(chan *schemas.BifrostError, 1)
	go func() { done <- stream(stalled.URL) }()
	select {
	case bifrostErr := <-done:
		if bifrostErr == nil {
			t.Fatal("a 429 reply must fail the call")
		}
	case <-time.After(2500 * time.Millisecond):
		// The total deadline would end the read at 3s (three idle periods), so
		// returning within 2.5s shows the 1s per-read idle timeout ended it.
		t.Fatal("the stalled error body held the native speech stream past the provider's 1 second idle timeout")
	}

	ordinary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"InvalidVoice","message":"voice is not supported"}}`))
	}))
	t.Cleanup(ordinary.Close)
	bifrostErr := stream(ordinary.URL)
	if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("an ordinary 400 must fail the call with its status, got %+v", bifrostErr)
	}
	if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, "voice is not supported") {
		t.Fatalf("the provider's message was lost: %+v", bifrostErr.Error)
	}
}

// TestSpeechEventFramerPendingExcludesAPartialSeparator: an event of exactly the
// bound is within it whatever part of its separator a read already brought, and
// one byte more is not.
func TestSpeechEventFramerPendingExcludesAPartialSeparator(t *testing.T) {
	event := append([]byte("data: "), bytes.Repeat([]byte("A"), maxSpeechStreamEventBytes-6)...)
	for _, sep := range []string{"\r\n\r\n", "\n\n"} {
		for k := 0; k < len(sep); k++ {
			f := &speechEventFramer{}
			f.write(append(append([]byte{}, event...), sep[:k]...))
			if _, ok := f.next(); ok {
				t.Fatalf("separator %q split after %d bytes: an event came out before its separator", sep, k)
			}
			assert.Equal(t, maxSpeechStreamEventBytes, f.pending(), "separator %q split after %d bytes", sep, k)
			f.write([]byte(sep[k:]))
			got, ok := f.next()
			assert.True(t, ok)
			assert.Len(t, got, maxSpeechStreamEventBytes, "the whole event comes out once its separator arrives")
		}
	}
	over := &speechEventFramer{}
	over.write(append(append([]byte{}, event...), 'A'))
	assert.Greater(t, over.pending(), maxSpeechStreamEventBytes, "one byte past the bound is over it")
}
