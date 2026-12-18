// Package codemodepin keeps the code mode record a request pinned, in the request context's
// trusted store. Only packages under core/mcp can import it, so the record it hands back, which
// is shared by every reader of the request, is never handed to code outside them: the exported
// accessor in package mcp returns a copy.
package codemodepin

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
)

// key is the trusted store's key for the pinned record. Its type is unexported, so no code
// outside this package can read, set or replace the pin.
type key struct{}

// Pin stores record as ctx's pin unless the request pinned one already, and returns the pin: the
// look-up and the store are one step on the context (schemas.BifrostContext.TrustedValueOrSet),
// so concurrent first pins agree on one record. record is never modified afterwards.
func Pin(ctx *schemas.BifrostContext, record any) any {
	return ctx.TrustedValueOrSet(key{}, record)
}

// Pinned returns the record the request on ctx pinned, nil when it pinned none or ctx is not a
// *schemas.BifrostContext. The caller must not modify it.
func Pinned(ctx context.Context) any {
	bc, ok := ctx.(*schemas.BifrostContext)
	if !ok || bc == nil {
		return nil
	}
	return bc.TrustedValue(key{})
}
