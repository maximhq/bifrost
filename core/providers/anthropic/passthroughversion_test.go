package anthropic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// The caller's anthropic-version selects API behavior, so passthrough must
// forward it instead of replacing it with the provider default.
func TestPassthroughForwardsClientAnthropicVersion(t *testing.T) {
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	provider := newTruncationTestProvider(server.URL)
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}

	for _, tc := range []struct{ name, sent, want string }{
		{"client version kept", "2026-10-21", "2026-10-21"},
		{"default when absent", "", provider.apiVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Content-Type": "application/json"}
			if tc.sent != "" {
				headers["anthropic-version"] = tc.sent
			}
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: "/v1/messages", Body: []byte(`{}`), SafeHeaders: headers}

			got = ""
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if _, err := provider.Passthrough(ctx, key, req); err != nil {
				t.Fatalf("Passthrough: %v", err.Error)
			}
			if got != tc.want {
				t.Errorf("Passthrough sent anthropic-version %q, want %q", got, tc.want)
			}

			got = ""
			ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			stream, err := provider.PassthroughStream(ctx, truncationPassthroughPostHook, nil, key, req)
			if err != nil {
				t.Fatalf("PassthroughStream: %v", err.Error)
			}
			collectTruncationChunks(t, stream)
			if got != tc.want {
				t.Errorf("PassthroughStream sent anthropic-version %q, want %q", got, tc.want)
			}
		})
	}
}

// BenchmarkPassthroughAnthropicVersion measures unary passthrough with and without a
// client-supplied anthropic-version.
func BenchmarkPassthroughAnthropicVersion(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer server.Close()
	provider := newTruncationTestProvider(server.URL)
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}

	for _, bc := range []struct{ name, sent string }{{"supplied", "2026-10-21"}, {"default", ""}} {
		b.Run(bc.name, func(b *testing.B) {
			headers := map[string]string{"Content-Type": "application/json"}
			if bc.sent != "" {
				headers["anthropic-version"] = bc.sent
			}
			req := &schemas.BifrostPassthroughRequest{Method: http.MethodPost, Path: "/v1/messages", Body: []byte(`{}`), SafeHeaders: headers}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if _, err := provider.Passthrough(ctx, key, req); err != nil {
					b.Fatal(err.Error)
				}
			}
		})
	}
}
