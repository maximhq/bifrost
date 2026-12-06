package cliproxyapi

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
)

func quotaKey() tables.TableVirtualKey {
	key := testKey()
	reset := time.Now().Add(-time.Hour)
	key.Budgets = []tables.TableBudget{{
		ID:            "budget-1",
		MaxLimit:      100,
		CurrentUsage:  25,
		ResetDuration: "1d",
		LastReset:     reset,
		CreatedAt:     reset,
	}}
	maxTokens := int64(1000)
	duration := "1w"
	key.RateLimit = &tables.TableRateLimit{
		ID:                 "rl-1",
		TokenMaxLimit:      &maxTokens,
		TokenCurrentUsage:  500,
		TokenResetDuration: &duration,
		TokenLastReset:     reset,
	}
	return key
}

func TestUsageSnapshot(t *testing.T) {
	key := quotaKey()
	snapshot := usageSnapshot(&key, time.Now())
	if len(snapshot.Windows) != 2 {
		t.Fatalf("got %d windows, want 2: %+v", len(snapshot.Windows), snapshot.Windows)
	}
	byID := make(map[string]UsageWindow)
	for _, w := range snapshot.Windows {
		byID[w.ID] = w
	}
	if got := byID["budget-1"].UsedPercent; got != 25 {
		t.Errorf("budget used percent = %v, want 25", got)
	}
	if got := byID["budget-1"].Seconds; got != 86400 {
		t.Errorf("budget window = %d, want 86400", got)
	}
	if got := byID["token"].UsedPercent; got != 50 {
		t.Errorf("token used percent = %v, want 50", got)
	}
}

func TestAPICallShapes(t *testing.T) {
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{quotaKey()}})
	for _, tc := range []struct {
		name, url, wantKey string
	}{
		{"codex", "https://chatgpt.com/backend-api/wham/usage", "rate_limit"},
		{"claude", "https://api.anthropic.com/api/oauth/usage", "five_hour"},
		{"grok", "https://cli-chat-proxy.grok.com/v1/billing?format=credits", "config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := p.APICall(t.Context(), APICallRequest{
				AuthIndex: "vk-1",
				Method:    "GET",
				URL:       tc.url,
			})
			if err != nil {
				t.Fatalf("APICall: %v", err)
			}
			if resp.StatusCode != 200 || resp.Body == "" {
				t.Fatalf("unexpected response: %+v", resp)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(resp.Body), &body); err != nil {
				t.Fatalf("body is not JSON: %v", err)
			}
			if _, ok := body[tc.wantKey]; !ok {
				t.Errorf("body missing %q: %s", tc.wantKey, resp.Body)
			}
		})
	}
}

func TestAPICallRejectsUnsupportedRequests(t *testing.T) {
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{quotaKey()}})
	for _, tc := range []struct {
		name string
		req  APICallRequest
		want error
	}{
		{"missing auth index", APICallRequest{URL: "https://chatgpt.com/backend-api/wham/usage"}, ErrInvalidRequest},
		{"arbitrary url", APICallRequest{AuthIndex: "vk-1", URL: "https://example.com/secret"}, ErrUnsupportedURL},
		{"upstream write", APICallRequest{AuthIndex: "vk-1", URL: "https://chatgpt.com/backend-api/wham/usage", Method: "POST", Data: "{}"}, ErrUnsupportedURL},
		{"reset credits", APICallRequest{AuthIndex: "vk-1", URL: "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"}, ErrUnsupportedReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.APICall(t.Context(), tc.req); !errors.Is(err, tc.want) {
				t.Errorf("APICall error = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := p.APICall(t.Context(), APICallRequest{AuthIndex: "missing", URL: "https://chatgpt.com/backend-api/wham/usage"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key error = %v, want ErrNotFound", err)
	}
}

func TestResetCooldownIsExplicitlyUnsupported(t *testing.T) {
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{quotaKey()}})
	if _, err := p.ResetCooldown(t.Context(), "vk-1"); !errors.Is(err, ErrUnsupportedReset) {
		t.Errorf("ResetCooldown error = %v, want ErrUnsupportedReset", err)
	}
	if _, err := p.ResetCooldown(t.Context(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key error = %v, want ErrNotFound", err)
	}
}
