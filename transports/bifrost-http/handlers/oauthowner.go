package handlers

import (
	"context"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/valyala/fasthttp"
)

// Owner checks and the revoke sequence shared by every surface that acts on a
// per-user OAuth row, whatever upstream the row is for.

// callerUserIDFromCtx pulls the SCIM-authenticated user_id off the request
// context. Returns "" when unauthenticated or in OSS — callers should treat
// empty as "no user identity" (which fails the user-mode access gate).
func callerUserIDFromCtx(ctx *fasthttp.RequestCtx) string {
	v, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
	return v
}

// canAccessUserFlow is the single identity gate for user-mode flow/credential
// rows across every surface that lets a caller act on one: POST /reauth,
// the per-user OAuth flow detail / start endpoints, and the per-user-headers
// flow detail / submit endpoints. The CanReauth field on the sessions list
// rows uses it too so the UI hides actions the caller cannot perform.
//
// For user-mode rows the caller's user_id must match the row's user_id —
// admin DAC scope lets them see the row, but the OAuth callback or header
// submission lands under whoever clicks the URL, so an admin acting here
// would either overwrite identity or plant secret material under the bound
// user's name. VK / session rows are intentionally shared and have no
// identity-of-clicker problem; the gate passes through for those modes.
func canAccessUserFlow(authMode string, rowUserID *string, callerUserID string) bool {
	if authMode != string(schemas.MCPAuthModeUser) {
		return true
	}
	if rowUserID == nil || *rowUserID == "" {
		return false
	}
	return callerUserID != "" && callerUserID == *rowUserID
}

// ownedByCaller reports whether a row of authMode bound to rowUserID is the calling user's
// own: a user-mode row of their user ID. A caller without a user identity owns no row.
func ownedByCaller(authMode string, rowUserID *string, callerUserID string) bool {
	return authMode == string(schemas.MCPAuthModeUser) && callerUserID != "" && rowUserID != nil && *rowUserID == callerUserID
}

// OAuthTokenCacheEvictor drops a credential from the cached OAuth tokens on every node.
type OAuthTokenCacheEvictor interface {
	EvictOauthTokenCacheByID(ctx context.Context, tokenID string)
}

// revokeOAuthToken deletes a per-user OAuth credential with the pending
// sign-ins for its binding, in one transaction, then evicts it on every node.
// The sign-ins go even when the credential is already gone. A failed delete
// leaves both, so the caller can retry.
func revokeOAuthToken(ctx context.Context, store configstore.ConfigStore, cache OAuthTokenCacheEvictor, tok *tables.TableMCPOauthToken) error {
	if err := store.DeleteOauthUserToken(ctx, tok); err != nil {
		return fmt.Errorf("failed to delete credential: %w", err)
	}
	cache.EvictOauthTokenCacheByID(ctx, tok.ID)
	return nil
}
