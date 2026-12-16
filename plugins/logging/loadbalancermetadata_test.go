package logging

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
)

// TestMergeLoadBalancerMetadata covers the pure merge rules: nothing on the context leaves the map
// untouched, unprefixed keys are dropped, and a prefixed key overrides a caller's value.
func TestMergeLoadBalancerMetadata(t *testing.T) {
	prefix := schemas.LoadBalancerMetadataPrefix
	if got := mergeLoadBalancerMetadata(nil, nil); got != nil {
		t.Fatalf("expected nil metadata for nil ctx, got %#v", got)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if got := mergeLoadBalancerMetadata(nil, ctx); got != nil {
		t.Fatalf("expected nil metadata when the context carries no attempt, got %#v", got)
	}
	ctx.SetValue(schemas.BifrostContextKeyLoadBalancerAttempt, map[string]string{
		prefix + "decision": "pinned_rerouted",
		prefix + "rerouted": "true",
		"decision":          "leaked",
	})
	got := mergeLoadBalancerMetadata(map[string]interface{}{prefix + "decision": "spoofed", "tenant": "acme"}, ctx)
	if got[prefix+"decision"] != "pinned_rerouted" {
		t.Fatalf("expected the load balancer's decision to win over the caller's, got %#v", got[prefix+"decision"])
	}
	if got[prefix+"rerouted"] != "true" {
		t.Fatalf("expected rerouted flag to be merged, got %#v", got[prefix+"rerouted"])
	}
	if _, leaked := got["decision"]; leaked {
		t.Fatalf("expected an unprefixed key to be dropped, got %#v", got["decision"])
	}
	if got["tenant"] != "acme" {
		t.Fatalf("expected caller metadata to be preserved, got %#v", got["tenant"])
	}
	if got := mergeLoadBalancerMetadata(nil, ctx); got == nil || got[prefix+"decision"] != "pinned_rerouted" {
		t.Fatalf("expected a fresh map when metadata was nil, got %#v", got)
	}
}

// TestMergeLoadBalancerMetadataSizesTheMapForWhatItKeeps: a map the merge
// creates is allocated for the keys it keeps, not for every key of the
// attempt, so a row's metadata holds no slots it is not charged for.
func TestMergeLoadBalancerMetadataSizesTheMapForWhatItKeeps(t *testing.T) {
	attempt := make(map[string]string, 4097)
	for i := 0; i < 4096; i++ {
		attempt[fmt.Sprintf("other_%d", i)] = "x"
	}
	attempt[schemas.LoadBalancerMetadataPrefix+"decision"] = "pinned"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLoadBalancerAttempt, attempt)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := mergeLoadBalancerMetadata(nil, ctx)
	runtime.ReadMemStats(&after)
	if len(got) != 1 {
		t.Fatalf("kept %d keys, want 1", len(got))
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<10 {
		t.Fatalf("the merge allocated %d bytes for one kept key", allocated)
	}
}

// TestPostLLMHookMergesLoadBalancerMetadata drives the pending-entry path: the decision stamped on
// the context reaches the persisted row, and a caller header spelling the same key does not.
func TestPostLLMHookMergesLoadBalancerMetadata(t *testing.T) {
	prefix := schemas.LoadBalancerMetadataPrefix
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-lb-metadata")
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		"x-bf-lh-tenant":                 "acme",
		"x-bf-lh-" + prefix + "decision": "spoofed",
	})

	req := &schemas.BifrostRequest{
		RequestType: schemas.ResponsesStreamRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "us.anthropic.claude-opus-4-7",
			Params:   &schemas.ResponsesParameters{},
		},
	}
	if _, _, err = plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook() error = %v", err)
	}
	// Key selection runs after PreLLMHook, so the decision lands on the context between the hooks.
	ctx.SetValue(schemas.BifrostContextKeyLoadBalancerAttempt, map[string]string{
		prefix + "decision":     "pinned_kept_failed",
		prefix + "key_decision": "weighted",
	})

	statusCode := 500
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: "provider failed"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ResponsesStreamRequest,
			Provider:               schemas.Bedrock,
			OriginalModelRequested: "us.anthropic.claude-opus-4-7",
			ResolvedModelUsed:      "us.anthropic.claude-opus-4-7",
		},
	}
	if _, _, err = plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), "req-lb-metadata")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if logEntry.MetadataParsed == nil {
		t.Fatalf("expected metadata to be persisted")
	}
	if got := logEntry.MetadataParsed[prefix+"decision"]; got != "pinned_kept_failed" {
		t.Fatalf("expected the load balancer decision on the row, got %#v", got)
	}
	if got := logEntry.MetadataParsed[prefix+"key_decision"]; got != "weighted" {
		t.Fatalf("expected the key decision on the row, got %#v", got)
	}
	if got := logEntry.MetadataParsed["tenant"]; got != "acme" {
		t.Fatalf("expected caller metadata to survive the merge, got %#v", got)
	}
}

// TestPostLLMHookNoPendingMergesLoadBalancerMetadata drives the minimal error entry written when
// no pending log data exists; a failed attempt must still carry its routing decision.
func TestPostLLMHookNoPendingMergesLoadBalancerMetadata(t *testing.T) {
	prefix := schemas.LoadBalancerMetadataPrefix
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-lb-metadata-no-pending")
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-bf-lh-tenant": "acme"})
	ctx.SetValue(schemas.BifrostContextKeyLoadBalancerAttempt, map[string]string{
		prefix + "decision": "pinned",
		prefix + "rerouted": "false",
	})

	statusCode := 500
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: "provider failed"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ChatCompletionRequest,
			Provider:               schemas.OpenAI,
			OriginalModelRequested: "gpt-4o",
			ResolvedModelUsed:      "gpt-4o",
		},
	}
	if _, _, err = plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), "req-lb-metadata-no-pending")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if logEntry.Status != "error" {
		t.Fatalf("expected error status, got %q", logEntry.Status)
	}
	if got := logEntry.MetadataParsed[prefix+"decision"]; got != "pinned" {
		t.Fatalf("expected the load balancer decision on the minimal error row, got %#v", got)
	}
	if got := logEntry.MetadataParsed[prefix+"rerouted"]; got != "false" {
		t.Fatalf("expected the rerouted flag on the minimal error row, got %#v", got)
	}
	if got := logEntry.MetadataParsed["tenant"]; got != "acme" {
		t.Fatalf("expected caller metadata to survive the merge, got %#v", got)
	}
}

// TestCaptureLoggingHeadersDropsLoadBalancerKeys covers every way a caller reaches metadata: a
// configured logging header, an x-bf-lh-* label and an x-bf-dim-* dimension. None of them may land
// a key under the load balancer's prefix, since routing history reads those keys as decisions.
func TestCaptureLoggingHeadersDropsLoadBalancerKeys(t *testing.T) {
	prefix := schemas.LoadBalancerMetadataPrefix
	plugin := &LoggerPlugin{live: livestoretest.WithClientSettings(t, configstore.ClientConfig{LoggingHeaders: []string{prefix + "*"}})}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		"x-bf-lh-tenant":                 "acme",
		"x-bf-lh-" + prefix + "decision": "pinned_kept_failed",
		prefix + "key_decision":          "weighted",
	})
	ctx.SetValue(schemas.BifrostContextKeyDimensions, map[string]string{
		"region":            "us-east",
		prefix + "rerouted": "true",
	})

	got := plugin.captureLoggingHeaders(ctx)
	for key := range got {
		if strings.HasPrefix(key, prefix) {
			t.Errorf("expected no caller key under %q, got %s=%#v", prefix, key, got[key])
		}
	}
	if got["tenant"] != "acme" || got["region"] != "us-east" {
		t.Fatalf("expected caller metadata outside the prefix to survive, got %#v", got)
	}

	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-bf-lh-" + prefix + "decision": "pinned"})
	ctx.SetValue(schemas.BifrostContextKeyDimensions, map[string]string{})
	if got := plugin.captureLoggingHeaders(ctx); got != nil {
		t.Fatalf("expected nil metadata when only prefixed keys were sent, got %#v", got)
	}
}

// TestPostLLMHookDropsCallerLoadBalancerMetadataWithoutAnAttempt drives the pending-entry path with
// no attempt on the context, where the merge has nothing to overwrite a caller's header with.
func TestPostLLMHookDropsCallerLoadBalancerMetadataWithoutAnAttempt(t *testing.T) {
	prefix := schemas.LoadBalancerMetadataPrefix
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-lb-metadata-no-attempt")
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
		"x-bf-lh-tenant":                 "acme",
		"x-bf-lh-" + prefix + "decision": "pinned_kept_failed",
	})

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o", Params: &schemas.ChatParameters{}},
	}
	if _, _, err = plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook() error = %v", err)
	}

	statusCode := 500
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: "provider failed"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ChatCompletionRequest,
			Provider:               schemas.OpenAI,
			OriginalModelRequested: "gpt-4o",
			ResolvedModelUsed:      "gpt-4o",
		},
	}
	if _, _, err = plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	logEntry, err := store.FindByID(context.Background(), "req-lb-metadata-no-attempt")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if got, forged := logEntry.MetadataParsed[prefix+"decision"]; forged {
		t.Fatalf("expected no routing decision on a row the load balancer never stamped, got %#v", got)
	}
	if got := logEntry.MetadataParsed["tenant"]; got != "acme" {
		t.Fatalf("expected caller metadata to survive, got %#v", got)
	}
}

// TestMergeVirtualKeyMetadata covers the pure merge rules: nothing on the context leaves the map
// untouched, the key's values win over caller-supplied ones, other caller keys survive, and a
// load balancer key is never written.
func TestMergeVirtualKeyMetadata(t *testing.T) {
	if got := mergeVirtualKeyMetadata(nil, nil); got != nil {
		t.Fatalf("expected nil metadata for nil ctx, got %#v", got)
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if got := mergeVirtualKeyMetadata(nil, ctx); got != nil {
		t.Fatalf("expected nil metadata when the context carries no key metadata, got %#v", got)
	}
	ctx.SetValue(virtualKeyMetadataContextKey, map[string]string{
		"cost_center": "cc-42",
		schemas.LoadBalancerMetadataPrefix + "decision": "forged",
	})
	got := mergeVirtualKeyMetadata(map[string]interface{}{"cost_center": "spoofed", "tenant": "acme"}, ctx)
	if got["cost_center"] != "cc-42" {
		t.Fatalf("expected the virtual key's value to win over the caller's, got %#v", got["cost_center"])
	}
	if got["tenant"] != "acme" {
		t.Fatalf("expected caller metadata to be preserved, got %#v", got["tenant"])
	}
	if _, leaked := got[schemas.LoadBalancerMetadataPrefix+"decision"]; leaked {
		t.Fatalf("expected a load balancer key to be skipped, got %#v", got)
	}
	if got := mergeVirtualKeyMetadata(nil, ctx); got == nil || got["cost_center"] != "cc-42" {
		t.Fatalf("expected a fresh map when metadata was nil, got %#v", got)
	}
}

// TestPostLLMHookSnapshotsVirtualKeyMetadata drives the pending-entry path end to end. The key is
// stamped either before PreLLMHook (the usual HTTP path) or between the hooks (the passthrough
// path); either way the persisted row carries the key's metadata, and an x-bf-lh-* header or
// x-bf-dim-* dimension spelling the same key cannot override it.
func TestPostLLMHookSnapshotsVirtualKeyMetadata(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stampBeforePre bool
		requestID      string
	}{
		{name: "stamped before PreLLMHook", stampBeforePre: true, requestID: "req-vk-metadata-pre"},
		{name: "stamped between hooks", stampBeforePre: false, requestID: "req-vk-metadata-post"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, tc.requestID)
			ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{
				"x-bf-lh-tenant":      "acme",
				"x-bf-lh-cost_center": "spoofed-by-header",
			})
			ctx.SetValue(schemas.BifrostContextKeyDimensions, map[string]string{"owner": "spoofed-by-dimension"})
			vkMetadata := map[string]string{"cost_center": "cc-42", "owner": "a@example.com"}
			if tc.stampBeforePre {
				ctx.SetValue(virtualKeyMetadataContextKey, vkMetadata)
			}

			req := &schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o", Params: &schemas.ChatParameters{}},
			}
			if _, _, err = plugin.PreLLMHook(ctx, req); err != nil {
				t.Fatalf("PreLLMHook() error = %v", err)
			}
			if !tc.stampBeforePre {
				ctx.SetValue(virtualKeyMetadataContextKey, vkMetadata)
			}

			statusCode := 500
			bifrostErr := &schemas.BifrostError{
				IsBifrostError: true,
				StatusCode:     &statusCode,
				Error:          &schemas.ErrorField{Message: "provider failed"},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            schemas.ChatCompletionRequest,
					Provider:               schemas.OpenAI,
					OriginalModelRequested: "gpt-4o",
					ResolvedModelUsed:      "gpt-4o",
				},
			}
			if _, _, err = plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
				t.Fatalf("PostLLMHook() error = %v", err)
			}
			if err := plugin.Cleanup(); err != nil {
				t.Fatalf("Cleanup() error = %v", err)
			}

			logEntry, err := store.FindByID(context.Background(), tc.requestID)
			if err != nil {
				t.Fatalf("FindByID() error = %v", err)
			}
			for key, want := range map[string]string{"cost_center": "cc-42", "owner": "a@example.com", "tenant": "acme"} {
				if got := logEntry.MetadataParsed[key]; got != want {
					t.Fatalf("metadata[%q] = %#v, want %q (row metadata %#v)", key, got, want, logEntry.MetadataParsed)
				}
			}
		})
	}
}

// TestVirtualKeyMetadataContextKeyValue pins the context key's wire string to the one the
// governance plugin stamps (governance.VirtualKeyMetadataContextKey), which this module cannot
// import.
func TestVirtualKeyMetadataContextKeyValue(t *testing.T) {
	if virtualKeyMetadataContextKey != schemas.BifrostContextKey("bifrost-governance-virtual-key-metadata") {
		t.Fatalf("virtualKeyMetadataContextKey = %q, must match the governance plugin's key", virtualKeyMetadataContextKey)
	}
}
