package schemas

import (
	"context"
	"slices"
	"testing"
)

func TestFilterCustomLabels(t *testing.T) {
	kept, ignored := FilterCustomLabels(
		[]string{"app_id", " environment ", "app_id", "", "model", "status-code", "model"},
		[]string{"model", "provider"}, []string{"status_code"},
	)
	if want := []string{"app_id", "environment"}; !slices.Equal(kept, want) {
		t.Errorf("kept = %v, want %v", kept, want)
	}
	if want := []string{"model", "status-code"}; !slices.Equal(ignored, want) {
		t.Errorf("ignored = %v, want %v", ignored, want)
	}
	if kept, ignored := FilterCustomLabels(nil, []string{"model"}); kept != nil || ignored != nil {
		t.Errorf("no labels = %v / %v, want nil / nil", kept, ignored)
	}
}

func TestCustomLabelValue(t *testing.T) {
	ctx := NewBifrostContext(context.Background(), NoDeadline)
	defer ctx.Cancel()
	ctx.SetValue(BifrostContextKeyDimensions, map[string]string{"environment": "prod", "both": "from-dim"})
	ctx.SetValue(BifrostContextKey("app_id"), "billing")
	ctx.SetValue(BifrostContextKey("both"), "from-key")
	ctx.SetValue(BifrostContextKey("not_a_string"), 42)

	dims := ContextDimensions(ctx)
	for label, want := range map[string]string{"environment": "prod", "app_id": "billing", "both": "from-dim"} {
		if got, ok := CustomLabelValue(ctx, dims, label); !ok || got != want {
			t.Errorf("%s = %q (found %v), want %q", label, got, ok, want)
		}
	}
	for _, label := range []string{"unset", "not_a_string"} {
		if got, ok := CustomLabelValue(ctx, dims, label); ok || got != "" {
			t.Errorf("%s = %q (found %v), want not found", label, got, ok)
		}
	}
	// A label named after a credential-bearing context key must not export the credential.
	ctx.SetValue(BifrostContextKeyVirtualKey, "sk-bf-secret")
	ctx.SetValue(BifrostContextKeySessionToken, "session-secret")
	ctx.SetValue(BifrostContextKeyExchangeSubjectToken, "bearer-secret")
	for _, key := range []BifrostContextKey{BifrostContextKeyVirtualKey, BifrostContextKeySessionToken, BifrostContextKeyExchangeSubjectToken} {
		if got, ok := CustomLabelValue(ctx, dims, string(key)); ok || got != "" {
			t.Errorf("%s = %q (found %v), want the credential withheld", key, got, ok)
		}
	}
	if ContextDimensions(nil) != nil {
		t.Error("ContextDimensions(nil) must be nil")
	}
	if _, ok := CustomLabelValue(nil, nil, "app_id"); ok {
		t.Error("a nil context resolves nothing")
	}
}
