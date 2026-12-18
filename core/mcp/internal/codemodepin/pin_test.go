package codemodepin

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// TestPinKeepsTheFirstRecord checks that a request's first pin wins, that a child context reads
// it, and that nothing is pinned on a context that is not a BifrostContext.
func TestPinKeepsTheFirstRecord(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	if Pinned(ctx) != nil {
		t.Fatal("a fresh context holds a pin")
	}
	first, second := new(int), new(int)
	if Pin(ctx, first) != first || Pin(ctx, second) != first {
		t.Fatal("a later pin replaced the first")
	}
	child := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	defer child.Cancel()
	if Pinned(child) != first {
		t.Fatal("a child context does not read its request's pin")
	}
	if Pinned(context.Background()) != nil {
		t.Fatal("a plain context holds a pin")
	}
	if v := ctx.Value(key{}); v != nil {
		t.Fatalf("Value exposes the pin: %v", v)
	}
}
