// Package agentgateway holds end-to-end tests for the Agent Gateway. They run
// against a deployed Bifrost whose config sets
// server.a2a_allow_private_push_callbacks to true, and skip when
// AGENTGATEWAY_URL is unset.
package agentgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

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

	fx, err := fixture.Start(bind, host)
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
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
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

// TestAuthenticationRefusalIsLogged checks that a JSON-RPC request refused for
// an invalid virtual key is answered 401 and leaves one Agent Logs error row
// with the refusal's status and reason, and with no caller identity.
func TestAuthenticationRefusalIsLogged(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	fx, err := fixture.Start(envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })

	agent := fmt.Sprintf("refusal-fixture-%d", time.Now().UnixNano())
	if err := gw.RegisterAgent(ctx, agent, fx.CardURL, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := gw.DeleteAgent(c, agent); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	requestID := fmt.Sprintf("refusal-%d", time.Now().UnixNano())
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "SendMessage", "params": map[string]any{
		"message": map[string]any{"messageId": requestID, "role": "ROLE_USER", "parts": []any{map[string]any{"text": "hello"}}},
	}}
	header := http.Header{"X-Bf-Vk": {"sk-bf-refusal-no-such-key"}, "A2a-Version": {"1.0"}, "X-Request-Id": {requestID}}
	status, respBody, err := gw.WithoutCredentials().Do(ctx, http.MethodPost, "/agents/a2a/"+agent+"/json-rpc", body, header)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("SendMessage with an invalid key: HTTP %d, want 401: %s", status, respBody)
	}

	type refusalRow struct {
		Operation    string `json:"operation"`
		Status       string `json:"status"`
		RequestID    string `json:"request_id"`
		UserID       string `json:"user_id"`
		VirtualKeyID string `json:"virtual_key_id"`
		ErrorDetails *struct {
			StatusCode int    `json:"status_code"`
			Type       string `json:"type"`
		} `json:"error_details"`
	}
	var rows []refusalRow
	deadline := time.Now().Add(15 * time.Second)
	for {
		q := url.Values{"hydrate": {"true"}, "agent_name": {agent}, "limit": {"50"}, "record_kind": {"request"}}
		status, history, err := gw.Do(ctx, http.MethodGet, "/api/agents/history?"+q.Encode(), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("agent history: HTTP %d: %v: %s", status, err, history)
		}
		var out struct {
			Logs []refusalRow `json:"logs"`
		}
		if err := json.Unmarshal(history, &out); err != nil {
			t.Fatal(err)
		}
		rows = rows[:0]
		for _, row := range out.Logs {
			if row.RequestID == requestID {
				rows = append(rows, row)
			}
		}
		if len(rows) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(rows) != 1 {
		t.Fatalf("rows for request %s: %d, want 1", requestID, len(rows))
	}
	row := rows[0]
	if row.Operation != "SendMessage" || row.Status != "error" {
		t.Fatalf("row: operation %q status %q, want SendMessage error", row.Operation, row.Status)
	}
	if row.ErrorDetails == nil || row.ErrorDetails.StatusCode != http.StatusUnauthorized || row.ErrorDetails.Type != "credential_invalid" {
		t.Fatalf("row error details: %+v, want 401 credential_invalid", row.ErrorDetails)
	}
	if row.UserID != "" || row.VirtualKeyID != "" {
		t.Fatalf("row carries caller identity: user %q virtual key %q", row.UserID, row.VirtualKeyID)
	}
}
