package main

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// captureStdout runs fn and returns what it printed to standard output.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	return <-done
}

// TestHTTPTransportPreHookNeverPrintsTheSecret: the hook stamps the resolved
// secret on the request header and reports what it did without printing the
// secret itself.
func TestHTTPTransportPreHookNeverPrintsTheSecret(t *testing.T) {
	const secret = "sk-secret-marker-5521"
	if err := Init(map[string]any{"api_key": secret}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { resolvedConfig.Store(nil) })
	req := &schemas.HTTPRequest{}
	out := captureStdout(t, func() {
		if _, err := HTTPTransportPreHook(nil, req); err != nil {
			t.Errorf("HTTPTransportPreHook: %v", err)
		}
	})
	if got := req.Headers[apiKeyHeader]; got != secret {
		t.Errorf("header %s = %q, want the resolved secret", apiKeyHeader, got)
	}
	if strings.Contains(out, secret) {
		t.Errorf("the hook printed the secret: %q", out)
	}
}
