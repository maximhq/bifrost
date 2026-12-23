package bedrockmantle

import (
	"context"
	"testing"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// TestResolveRegion_ClearsStaleStampForDefaultRegion verifies that a stale
// BifrostContextKeyBedrockRegion stamp is cleared when the resolved region is
// the default one, so a non-default run cannot leak into a later default-region
// run sharing the same context.
func TestResolveRegion_ClearsStaleStampForDefaultRegion(t *testing.T) {
	provider := &BedrockMantleProvider{}
	key := schemas.Key{BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	ctx.SetValue(schemas.BifrostContextKeyBedrockRegion, "us-gov-west-1")

	got := provider.resolveRegion(ctx, key, "chirp")
	if got != defaultMantleRegion {
		t.Fatalf("resolveRegion = %q, want %q", got, defaultMantleRegion)
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string); ok {
		t.Fatal("default region must clear the stale stamp")
	}
}

// TestResolveRegion_StampsNonDefaultRegion verifies the resolved region is
// stamped on ctx for a non-default region (key-level and model-prefix).
func TestResolveRegion_StampsNonDefaultRegion(t *testing.T) {
	provider := &BedrockMantleProvider{}
	key := schemas.Key{BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{Region: schemas.NewSecretVar("us-gov-west-1")}}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	if got := provider.resolveRegion(ctx, key, "chirp"); got != "us-gov-west-1" {
		t.Fatalf("resolveRegion = %q, want us-gov-west-1", got)
	}
	if v, ok := ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string); !ok || v != "us-gov-west-1" {
		t.Fatalf("ctx not stamped with key-level region: v=%q ok=%v", v, ok)
	}

	ctx2 := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx2.Cancel()
	if got := provider.resolveRegion(ctx2, key, "us-gov-east-1/chirp"); got != "us-gov-east-1" {
		t.Fatalf("resolveRegion = %q, want us-gov-east-1", got)
	}
	if v, ok := ctx2.Value(schemas.BifrostContextKeyBedrockRegion).(string); !ok || v != "us-gov-east-1" {
		t.Fatalf("ctx not stamped with model-prefix region: v=%q ok=%v", v, ok)
	}
}

// TestResolveRegion_StampsNonGovCloudRegion verifies the non-GovCloud case
// too: an explicitly configured non-default region (e.g. eu-west-1) is
// stamped on ctx so the pricing path resolves the same region.
func TestResolveRegion_StampsNonGovCloudRegion(t *testing.T) {
	provider := &BedrockMantleProvider{}
	key := schemas.Key{BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{Region: schemas.NewSecretVar("eu-west-1")}}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	if got := provider.resolveRegion(ctx, key, "chirp"); got != "eu-west-1" {
		t.Fatalf("resolveRegion = %q, want eu-west-1", got)
	}
	if v, ok := ctx.Value(schemas.BifrostContextKeyBedrockRegion).(string); !ok || v != "eu-west-1" {
		t.Fatalf("ctx not stamped with key-level region: v=%q ok=%v", v, ok)
	}
}
