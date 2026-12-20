// Package mcp_headers implements schemas.MCPHeadersProvider against the
// configstore. It is the storage backend for MCPAuthTypePerUserHeaders MCP
// clients — the parallel of framework/oauth2 for the OAuth-flavored per-user
// auth type.
//
// The provider is intentionally storage-only: it does not run upstream
// verification (that's clientmanager.VerifyHeadersConnection) and does not
// build inline-401 errors (that's the credstore resolver). It just maps
// between the table type and the in-memory schema view.
package mcp_headers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/temptoken"
)

// SubmissionFlowTTL caps how long a pending headers submission flow row
// (and the temp token bound to it) remains valid. Mirrors the OAuth flow
// expiry so the two per-user-auth surfaces feel uniform to the user.
const SubmissionFlowTTL = 15 * time.Minute

// Provider implements schemas.MCPHeadersProvider.
type Provider struct {
	configStore configstore.ConfigStore
	logger      schemas.Logger

	// tempTokens, when non-nil and enabled in client config, is used by
	// InitiateUserSubmissionFlow to mint a short-lived mcp_headers_auth
	// token and embed it in the returned auth-page URL as a fragment.
	// Optional — when nil or disabled, the URL is returned without a
	// fragment and the page works only for callers already authenticated
	// to the dashboard. Held as an atomic.Pointer so it can be installed
	// once at startup and read lock-free on the request path. Mirrors
	// oauth2.OAuth2Provider.tempTokens exactly.
	tempTokens atomic.Pointer[temptoken.Service]

	// credentials caches per-user header credential lookups keyed by
	// (auth mode, identity, mcp client). It owns its own locking; the
	// provider itself is lock-free, so the cache's mutexes only ever guard
	// map and list surgery. Header credentials have no expiry and no
	// refresh machinery, so cached entries never self-heal: write paths in
	// this file evict through credentialWritten, and handler-level database
	// writes that bypass the provider evict through the exported eviction
	// methods.
	credentials *headerCredentialCache

	// onCredentialWritten, when set, runs after this provider writes a
	// credential row; see SetOnCredentialWritten. Same atomic-pointer
	// rationale as tempTokens.
	onCredentialWritten atomic.Pointer[func(ctx context.Context, credentialID string)]
}

// NewProvider constructs a configstore-backed MCPHeadersProvider. Mirrors
// oauth2.NewOAuth2Provider so the wiring in transports/bifrost-http stays
// symmetric between the two per-user auth surfaces.
func NewProvider(configStore configstore.ConfigStore, logger schemas.Logger) *Provider {
	if logger == nil {
		logger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	}
	return &Provider{
		configStore: configStore,
		logger:      logger,
		credentials: newHeaderCredentialCache(defaultCredentialCacheCapacity),
	}
}

// SetTempTokenService installs the temp-token service used by
// InitiateUserSubmissionFlow to mint the mcp_headers_auth token embedded
// in the auth-page URL fragment. Called by server startup once both
// services have been constructed (the provider is built first by
// lib/config.go, the service later by the HTTP transport).
func (p *Provider) SetTempTokenService(svc *temptoken.Service) {
	p.tempTokens.Store(svc)
}

// tempTokenService returns the current temp-token service. Lock-free read
// off the atomic.Pointer.
func (p *Provider) tempTokenService() *temptoken.Service {
	return p.tempTokens.Load()
}

// mcpTempTokenAuthEnabled reports whether MCP per-user-headers auth links may
// include temp-token auth. Reads the same MCPEnableTempTokenAuth client-config
// toggle the OAuth surface uses so the UI switch controls both per-user auth
// kinds uniformly. Mirrors oauth2.OAuth2Provider.mcpTempTokenAuthEnabled.
func (p *Provider) mcpTempTokenAuthEnabled(ctx context.Context) bool {
	if p.configStore == nil {
		return false
	}
	clientConfig, err := p.configStore.GetClientConfig(ctx)
	if err != nil {
		p.logger.Warn("Failed to read MCP temp-token auth setting: %v", err)
		return false
	}
	return clientConfig != nil && clientConfig.MCPEnableTempTokenAuth
}

// GetCredentialByMode looks up the active credential row for the given
// identity dimension. Returns ErrHeadersCredentialNotFound when the row is
// absent so callers can switch on the sentinel. mode can also be
// MCPAuthModeAdmin: the retained bootstrap credential has no per-caller
// identity, so identity is allowed empty in that case alone.
//
// Reads are served from an in-memory cache when possible. Both 'active' and
// 'needs_update' rows are cached with their status carried through, since
// the store lookup deliberately returns both and callers decide usability
// themselves. Header credentials have no expiry, so a cached entry is
// served until an eviction removes it. Failed lookups (including not-found)
// are never cached, so a caller completing a submission flow becomes
// visible on the very next call. Every hit returns a fresh deep copy so a
// caller mutating the result can never corrupt the cached value.
func (p *Provider) GetCredentialByMode(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (*schemas.MCPHeadersUserCredential, error) {
	if p.configStore == nil {
		return nil, schemas.ErrHeadersCredentialProviderNotAvailable
	}
	if target.Kind == "" || strings.TrimSpace(target.ID) == "" {
		return nil, schemas.ErrHeadersCredentialNotFound
	}
	if mode != schemas.MCPAuthModeAdmin && strings.TrimSpace(identity) == "" {
		return nil, schemas.ErrHeadersCredentialNotFound
	}
	if mode == schemas.MCPAuthModeAdmin {
		// The store lookup ignores identity for admin mode (the retained
		// bootstrap credential is keyed by target alone), so normalize it
		// before building the cache key. A non-empty identity would alias
		// the same row under multiple keys, and the byID index can only
		// evict one of them.
		identity = ""
	}
	key := headerCredentialCacheKey(mode, identity, target)
	if cached, ok := p.credentials.Get(key); ok {
		return copyHeaderCredential(cached.credential), nil
	}
	cached, err := p.credentials.Fill(ctx, key, func() (cachedHeaderCredential, error) {
		return p.loadCredentialByMode(ctx, mode, identity, target)
	})
	if err != nil {
		return nil, err
	}
	return copyHeaderCredential(cached.credential), nil
}

// loadCredentialByMode is GetCredentialByMode's cache-miss path: the full
// database lookup plus row-to-schema conversion.
func (p *Provider) loadCredentialByMode(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (cachedHeaderCredential, error) {
	row, err := p.configStore.GetMCPPerUserHeaderCredentialByMode(ctx, mode, identity, target)
	if err != nil {
		return cachedHeaderCredential{}, fmt.Errorf("load mcp per-user header credential: %w", err)
	}
	if row == nil {
		return cachedHeaderCredential{}, schemas.ErrHeadersCredentialNotFound
	}
	cred, err := rowToCredential(row)
	if err != nil {
		return cachedHeaderCredential{}, err
	}
	return cachedHeaderCredential{credentialID: cred.ID, credential: cred}, nil
}

// copyHeaderCredential returns a deep copy of a cached credential: fresh
// Headers map and fresh identity pointers, so no two callers (and never the
// cache itself) share mutable state.
func copyHeaderCredential(cred *schemas.MCPHeadersUserCredential) *schemas.MCPHeadersUserCredential {
	if cred == nil {
		return nil
	}
	out := *cred
	if cred.Headers != nil {
		headers := make(map[string]string, len(cred.Headers))
		maps.Copy(headers, cred.Headers)
		out.Headers = headers
	}
	if cred.UserID != nil {
		v := *cred.UserID
		out.UserID = &v
	}
	if cred.VirtualKeyID != nil {
		v := *cred.VirtualKeyID
		out.VirtualKeyID = &v
	}
	if cred.SessionID != nil {
		v := *cred.SessionID
		out.SessionID = &v
	}
	return &out
}

// UpsertCredential persists the caller-supplied credential. The caller is
// expected to have run clientmanager.VerifyHeadersConnection before invoking
// this — the provider trusts the values and only handles serialization +
// storage.
func (p *Provider) UpsertCredential(ctx context.Context, cred *schemas.MCPHeadersUserCredential) error {
	if p.configStore == nil {
		return schemas.ErrHeadersCredentialProviderNotAvailable
	}
	if cred == nil {
		return errors.New("nil credential")
	}
	if cred.Target.Kind == "" || strings.TrimSpace(cred.Target.ID) == "" {
		return errors.New("a credential target is required")
	}
	row, err := credentialToRow(cred)
	if err != nil {
		return err
	}
	if err := p.configStore.UpsertMCPPerUserHeaderCredential(ctx, row); err != nil {
		return fmt.Errorf("upsert mcp per-user header credential: %w", err)
	}
	// Propagate the row ID back so the caller can reference it (e.g. revoke later).
	cred.ID = row.ID
	cred.CreatedAt = row.CreatedAt
	cred.UpdatedAt = row.UpdatedAt
	// UpsertMCPPerUserHeaderCredential upserts by binding and rewrites
	// row.ID to the reused row's ID when one existed, so this evicts exactly
	// the row that was written; the next lookup for this binding reads the
	// new values. A fresh row has nothing cached and the evict is a no-op.
	p.credentialWritten(ctx, row.ID)
	return nil
}

// CompleteFlow is UpsertCredential for a submission flow: it stores cred only
// while the flow row flowID still exists, consuming the row in the same write.
// A flow that is gone (revoked, expired or already submitted) stores nothing
// and returns an error wrapping configstore.ErrNotFound.
func (p *Provider) CompleteFlow(ctx context.Context, flowID string, cred *schemas.MCPHeadersUserCredential) error {
	if p.configStore == nil {
		return schemas.ErrHeadersCredentialProviderNotAvailable
	}
	if cred == nil {
		return errors.New("nil credential")
	}
	if cred.Target.Kind == "" || strings.TrimSpace(cred.Target.ID) == "" {
		return errors.New("a credential target is required")
	}
	row, err := credentialToRow(cred)
	if err != nil {
		return err
	}
	if err := p.configStore.CompleteMCPPerUserHeaderFlow(ctx, flowID, row); err != nil {
		return fmt.Errorf("complete mcp per-user header flow: %w", err)
	}
	cred.ID = row.ID
	cred.CreatedAt = row.CreatedAt
	cred.UpdatedAt = row.UpdatedAt
	p.credentialWritten(ctx, row.ID)
	return nil
}

// DeleteCredential removes a credential by primary key.
func (p *Provider) DeleteCredential(ctx context.Context, id string) error {
	if p.configStore == nil {
		return schemas.ErrHeadersCredentialProviderNotAvailable
	}
	if strings.TrimSpace(id) == "" {
		return nil
	}
	if err := p.configStore.DeleteMCPPerUserHeaderCredential(ctx, id); err != nil {
		return fmt.Errorf("delete mcp per-user header credential: %w", err)
	}
	p.credentialWritten(ctx, id)
	return nil
}

// EvictCredential drops the cached credential for one (mode, identity,
// target) binding. Side-effect only and safe to call when the cache is
// absent; the next lookup for the binding reads the database.
func (p *Provider) EvictCredential(mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) {
	if p == nil {
		return
	}
	if mode == schemas.MCPAuthModeAdmin {
		// Admin-mode entries are always cached under an empty identity (see
		// GetCredentialByMode's normalization); without this, an eviction
		// call carrying a non-empty identity would compute a key that was
		// never installed, leaving the stale admin credential cached.
		identity = ""
	}
	p.credentials.Evict(headerCredentialCacheKey(mode, identity, target))
}

// EvictCredentialByID drops the cached credential backed by the given row
// ID, if any binding currently holds it. Side-effect only and safe to call
// when the cache is absent or the ID is not cached.
func (p *Provider) EvictCredentialByID(id string) {
	if p == nil {
		return
	}
	p.credentials.EvictByCredentialID(id)
}

// SetOnCredentialWritten registers a callback invoked after this provider
// writes a credential row (a submission, a resubmission or a deletion), with
// the row's ID, once the row is written and dropped from this process's
// cache. That eviction reaches only this process; a deployment running
// several processes over one credential store uses the callback to have the
// others drop the row too. The callback runs inline on the write path, so it
// must return promptly. Safe to call at any time; nil clears it.
func (p *Provider) SetOnCredentialWritten(cb func(ctx context.Context, credentialID string)) {
	if p == nil {
		return
	}
	if cb == nil {
		p.onCredentialWritten.Store(nil)
		return
	}
	p.onCredentialWritten.Store(&cb)
}

// credentialWritten drops credentialID from this process's cache after this
// provider wrote its row, then runs the SetOnCredentialWritten callback.
// EvictCredentialByID stays local-only, so a process applying another
// process's eviction never announces it again.
func (p *Provider) credentialWritten(ctx context.Context, credentialID string) {
	p.credentials.EvictByCredentialID(credentialID)
	if cb := p.onCredentialWritten.Load(); cb != nil {
		(*cb)(ctx, credentialID)
	}
}

// EvictCredentialsByTarget drops every cached credential bound to target,
// across all auth modes and identities. Used after target-level mutations
// that invalidate its credential rows as a set, such as a needs_update schema
// flip, access reconciliation, or the target's deletion. Side-effect only and
// safe to call when the cache is absent.
func (p *Provider) EvictCredentialsByTarget(target schemas.CredentialTarget) {
	if p == nil {
		return
	}
	p.credentials.EvictByTarget(target)
}

// EvictCredentialsByVirtualKey drops every cached vk-mode credential bound
// to the given virtual key, across all targets. Used after virtual key
// mutations that orphan or delete its credential rows as a set. Side-effect
// only and safe to call when the cache is absent.
func (p *Provider) EvictCredentialsByVirtualKey(virtualKeyID string) {
	if p == nil {
		return
	}
	p.credentials.EvictByVirtualKey(virtualKeyID)
}

// EvictCredentialsByUser drops every cached user-mode credential bound to
// the given user, across all targets. Used after user-level mutations
// that orphan or delete the user's credential rows as a set. Side-effect
// only and safe to call when the cache is absent.
func (p *Provider) EvictCredentialsByUser(userID string) {
	if p == nil {
		return
	}
	p.credentials.EvictByUser(userID)
}

// FlushCredentialCache drops every cached per-user header credential. The
// coarse fallback for mutations whose blast radius cannot be scoped to one
// client or virtual key. Side-effect only.
func (p *Provider) FlushCredentialCache() {
	if p == nil {
		return
	}
	p.credentials.Flush()
}

// InitiateUserSubmissionFlow creates a pending mcp_per_user_header_flows
// row keyed by (mode, identity, target), mints a
// mcp_headers_auth temp-token bound to the new row's ID, and returns the
// auth-page URL with the token embedded as a `#t=<token>` fragment.
// Mirrors oauth2.OAuth2Provider.InitiateUserOAuthFlow.
//
// The temp-token mint is best-effort: if it fails, the URL is returned
// without a fragment and remains usable for callers already authenticated
// to the dashboard. The behavior is the same as the OAuth equivalent so
// the two surfaces feel uniform.
func (p *Provider) InitiateUserSubmissionFlow(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget, baseURL string) (*schemas.MCPHeadersFlowInitiation, error) {
	if p.configStore == nil {
		return nil, schemas.ErrHeadersCredentialProviderNotAvailable
	}
	if target.Kind == "" || strings.TrimSpace(target.ID) == "" {
		return nil, errors.New("a credential target is required")
	}
	if strings.TrimSpace(identity) == "" {
		return nil, errors.New("identity is required to initiate per-user-headers submission flow")
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("base URL is required to build the submission auth page URL")
	}

	// Single canonical lookup: at most one pending row per (mode, identity,
	// target). If a pending row already exists, refresh its ExpiresAt
	// in place rather than spawning a duplicate (which a user clicking
	// "Edit values" repeatedly would otherwise produce). Mirrors
	// oauth2.InitiateUserOAuthFlow's find-or-update pattern.
	existing, lookupErr := p.configStore.GetMCPPerUserHeaderFlowByModeIdentityAndTarget(ctx, mode, identity, target)
	if lookupErr != nil {
		return nil, fmt.Errorf("look up existing header flow: %w", lookupErr)
	}

	now := time.Now()
	var flow *tables.TableMCPPerUserHeaderFlow
	if existing != nil && existing.Status == "pending" {
		// Re-init path: keep the same row, rotate the expiry.
		existing.ExpiresAt = now.Add(SubmissionFlowTTL)
		existing.UpdatedAt = now
		if err := p.configStore.UpdateMCPPerUserHeaderFlow(ctx, existing); err != nil {
			return nil, fmt.Errorf("update mcp per-user header flow: %w", err)
		}
		flow = existing
	} else {
		// Fresh row. Exactly one of (UserID, VirtualKeyID, SessionID) is
		// populated based on mode — same convention as TableOauthUserSession
		// so the sessions UI rendering stays uniform.
		flow = &tables.TableMCPPerUserHeaderFlow{
			ID:         uuid.NewString(),
			TargetKind: target.Kind,
			TargetID:   target.ID,
			FlowMode:   string(mode),
			Status:     "pending",
			ExpiresAt:  now.Add(SubmissionFlowTTL),
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		switch mode {
		case schemas.MCPAuthModeUser:
			v := identity
			flow.UserID = &v
		case schemas.MCPAuthModeVK:
			v := identity
			flow.VirtualKeyID = &v
		case schemas.MCPAuthModeSession:
			flow.SessionID = identity
		default:
			return nil, fmt.Errorf("unknown auth mode for headers flow: %s", mode)
		}
		if err := p.configStore.CreateMCPPerUserHeaderFlow(ctx, flow); err != nil {
			return nil, fmt.Errorf("create mcp per-user header flow: %w", err)
		}
	}

	// Build the frontend URL: {base}/workspace/mcp-sessions/auth?flow={id}&kind=headers.
	// The auth page hosts both per-user-OAuth and per-user-headers flows on
	// the same URL pattern; `kind=headers` tells the page to call the
	// per-user-headers flow APIs instead of the OAuth ones. The OAuth
	// counterpart omits the `kind` param (default branch).
	pagePath, tempTokenScope := headersSubmissionPage(target)
	frontendURL := strings.TrimRight(baseURL, "/") + pagePath + "?flow=" + flow.ID + "&kind=headers"

	// Mint a mcp_headers_auth temp token bound to this flow's row ID and
	// embed it in the URL as a fragment so a browser hitting the auth page
	// without a dashboard session can still call the per-user submission
	// endpoints. The fragment never leaves the browser (not in server
	// logs, not in upstream Referer), unlike a query param. Best-effort:
	// mint failure does not fail the flow init.
	//
	// User-mode flows skip the mint: the handler-side identity gate requires
	// caller's user_id to match flow.UserID, which is only populated by
	// normal SCIM enforcement on the auth-page route. Minting a temp token
	// would route the request through the temp-token middleware branch that
	// bypasses cookie resolution, leaving caller user_id empty and the gate
	// would 403 even legitimate users. VK and session-mode flows are
	// intentionally shareable and continue to mint.
	// Gated by the same MCPEnableTempTokenAuth client-config toggle the
	// OAuth surface reads, so the UI switch controls both per-user auth
	// kinds uniformly.
	if svc := p.tempTokenService(); svc != nil && p.mcpTempTokenAuthEnabled(ctx) && mode != schemas.MCPAuthModeUser {
		ttl := time.Until(flow.ExpiresAt)
		if ttl > 0 {
			plaintext, mintErr := svc.Mint(ctx, tempTokenScope, flow.ID, ttl)
			if mintErr != nil {
				p.logger.Warn("Failed to mint %s temp token for flow %s: %v (link still usable for dashboard-authenticated callers)", tempTokenScope, flow.ID, mintErr)
			} else {
				frontendURL = frontendURL + "#t=" + plaintext
			}
		}
	}

	return &schemas.MCPHeadersFlowInitiation{
		FlowID:      flow.ID,
		FrontendURL: frontendURL,
		ExpiresAt:   flow.ExpiresAt,
	}, nil
}

// headersSubmissionPage is the dashboard page a header submission link for target opens and the
// temp-token scope minted for it: a relay's submission has its own page and routes, apart from MCP's.
func headersSubmissionPage(target schemas.CredentialTarget) (path, tempTokenScope string) {
	if target.Kind == schemas.CredentialTargetRelay {
		return "/workspace/relay-sessions/auth", temptoken.RelayHeadersAuthScopeName
	}
	return "/workspace/mcp-sessions/auth", temptoken.MCPHeadersAuthScopeName
}

// rowToCredential converts the gorm row into the in-memory schema view,
// decrypting and deserializing HeadersJSON in the process.
func rowToCredential(row *tables.TableMCPPerUserHeaderCredential) (*schemas.MCPHeadersUserCredential, error) {
	headers, err := row.GetHeaders()
	if err != nil {
		return nil, err
	}
	return &schemas.MCPHeadersUserCredential{
		ID:           row.ID,
		Target:       row.Target(),
		AuthMode:     schemas.MCPAuthMode(row.AuthMode),
		UserID:       row.UserID,
		VirtualKeyID: row.VirtualKeyID,
		SessionID:    nilIfEmpty(row.SessionID),
		Headers:      headers,
		Status:       schemas.MCPHeadersUserCredentialStatus(row.Status),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}, nil
}

// credentialToRow builds a fresh table row from the in-memory credential.
// Sets timestamps when zero so a re-upsert behaves like an update.
func credentialToRow(cred *schemas.MCPHeadersUserCredential) (*tables.TableMCPPerUserHeaderCredential, error) {
	status := string(cred.Status)
	if status == "" {
		status = string(schemas.MCPHeadersUserCredentialStatusActive)
	}
	row := &tables.TableMCPPerUserHeaderCredential{
		ID:           cred.ID,
		TargetKind:   cred.Target.Kind,
		TargetID:     cred.Target.ID,
		AuthMode:     string(cred.AuthMode),
		UserID:       cred.UserID,
		VirtualKeyID: cred.VirtualKeyID,
		Status:       status,
		CreatedAt:    cred.CreatedAt,
		UpdatedAt:    cred.UpdatedAt,
	}
	if cred.SessionID != nil {
		row.SessionID = *cred.SessionID
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	row.UpdatedAt = time.Now()
	if err := row.SetHeaders(cred.Headers); err != nil {
		return nil, err
	}
	return row, nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
