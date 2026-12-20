// Package handlers — MCP Auth Sessions tab API.
//
// Surfaces the per-user OAuth token rows and pending flow rows visible to the
// caller's identity. Mode-strict: the handler derives AuthMode at request time
// via ctx.AuthMode() and only returns rows whose identity column matches.
// Orphaned tokens are included in the listing so the UI can surface "needs
// re-auth"; they never satisfy a runtime token lookup (filtered at the
// resolver layer).
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// MCPCredentialCacheManager invalidates cached per-user MCP credentials
// (OAuth access tokens and header credentials) after a database write that
// bypasses the owning provider's own write paths. The base server
// implementation evicts from local memory; a clustered deployment overrides
// it to also notify peers so their caches stay current. Handlers call it
// directly after successful writes, so the server must always wire it (it is
// nil-safe internally when no provider is configured, but the interface
// value itself must be non-nil).
type MCPCredentialCacheManager interface {
	EvictOauthTokenCacheByID(ctx context.Context, tokenID string)
	EvictOauthTokenCacheByTarget(ctx context.Context, target schemas.CredentialTarget)
	EvictMCPHeaderCredentialCacheByID(ctx context.Context, credentialID string)
	EvictHeaderCredentialCacheByTarget(ctx context.Context, target schemas.CredentialTarget)
	EvictMCPPerUserDiscoveryCache(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string)
	EvictMCPPerUserDiscoveryCacheByMCPClient(ctx context.Context, mcpClientID string)
}

// evictRevokedCredentialDiscovery drops the cached discovery made with a revoked
// credential of mode and identity, on every node: its row was deleted with the
// credential. Only user and virtual-key callers of an MCP client keep one, so an
// empty mcpClientID (a credential for another kind of target) drops nothing.
func evictRevokedCredentialDiscovery(ctx context.Context, cache MCPCredentialCacheManager, mode schemas.MCPAuthMode, identity, mcpClientID string) {
	if cache == nil || identity == "" || mcpClientID == "" || (mode != schemas.MCPAuthModeUser && mode != schemas.MCPAuthModeVK) {
		return
	}
	cache.EvictMCPPerUserDiscoveryCache(ctx, mode, identity, mcpClientID)
}

// MCPSessionsHandler serves the sessions tab API.
type MCPSessionsHandler struct {
	store *lib.Config
	// mcpCredentialCacheManager invalidates cached per-user credentials after
	// this handler writes token or credential rows directly through the
	// configstore.
	mcpCredentialCacheManager MCPCredentialCacheManager
	mcpManager                MCPManager // discovers a caller's tools again on refresh, and says which MCP clients a user may connect to
}

// NewMCPSessionsHandler creates the handler.
func NewMCPSessionsHandler(store *lib.Config, mcpCredentialCacheManager MCPCredentialCacheManager, mcpManager MCPManager) *MCPSessionsHandler {
	return &MCPSessionsHandler{store: store, mcpCredentialCacheManager: mcpCredentialCacheManager, mcpManager: mcpManager}
}

// RegisterRoutes registers the sessions tab routes.
func (h *MCPSessionsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/mcp/sessions", lib.ChainMiddlewares(h.list, middlewares...))
	r.POST("/api/mcp/sessions/connect", lib.ChainMiddlewares(h.connect, middlewares...))
	r.POST("/api/mcp/sessions/{id}/reauth", lib.ChainMiddlewares(h.reauth, middlewares...))
	r.POST("/api/mcp/sessions/{id}/refresh", lib.ChainMiddlewares(h.refresh, middlewares...))
	r.DELETE("/api/mcp/sessions/{id}", lib.ChainMiddlewares(h.revoke, middlewares...))
	r.GET("/api/oauth/per-user/flows/{id}", lib.ChainMiddlewares(h.flowDetail, middlewares...))
	r.GET("/api/oauth/per-user/flows/{id}/start", lib.ChainMiddlewares(h.flowStart, middlewares...))
}

// mcpClientSummary is the minimal MCP client view embedded in session rows.
type mcpClientSummary struct {
	ClientID             string `json:"client_id"`
	Name                 string `json:"name"`
	PerUserDiscovery     bool   `json:"per_user_discovery,omitempty"` // Each caller keeps their own discovery on this client
	awaitingVerification bool   // the client serves no caller until an admin verifies it; not on the wire
}

// mcpSessionDiscovery is what Bifrost discovered with a credential row's
// binding on a client with per_user_discovery on.
type mcpSessionDiscovery struct {
	DiscoveredAt  string `json:"discovered_at"`
	ToolCount     int    `json:"tool_count"`
	PromptCount   int    `json:"prompt_count"`
	ResourceCount int    `json:"resource_count"` // Resources plus resource templates
}

// virtualKeySummary is the minimal VK view embedded in session rows.
type virtualKeySummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// userSummary is the minimal user view embedded in user-keyed session rows.
// Populated server-side from the enterprise SCIM user table; OSS leaves it
// nil so the UI falls back to rendering the raw user_id.
type userSummary struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// mcpSessionRow is the wire shape for OAuth tokens, OAuth pending flows,
// per-user header credentials, and per-user header pending flows. Kind
// discriminates the row TYPE; AuthKind disambiguates flow rows by auth
// surface (OAuth vs Headers) so the UI can route "Complete authentication"
// to the correct landing page. Per-kind-only fields use omitempty.
type mcpSessionRow struct {
	ID              string             `json:"id"`
	Kind            string             `json:"kind"`      // "token" | "flow" | "header"
	AuthKind        string             `json:"auth_kind"` // "oauth" | "headers" — disambiguates flow rows; tokens are always "oauth", header creds are always "headers"
	AuthMode        string             `json:"auth_mode"`
	UserID          *string            `json:"user_id,omitempty"`
	User            *userSummary       `json:"user,omitempty"` // Preloaded by enterprise on user-keyed rows; nil in OSS so UI falls back to user_id
	VirtualKey      *virtualKeySummary `json:"virtual_key,omitempty"`
	MCPClient       *mcpClientSummary  `json:"mcp_client,omitempty"`
	SessionID       *string            `json:"session_id,omitempty"`        // Session-mode identity: caller-issued x-bf-mcp-session-id value
	Status          string             `json:"status"`                      // OAuth: 'active' | 'orphaned' | 'pending' | 'needs_reauth'. Headers: 'active' | 'orphaned' | 'needs_update'.
	ExpiresAt       *string            `json:"expires_at,omitempty"`        // OAuth-only; nil for non-expiring tokens and always nil for headers
	CreatedAt       string             `json:"created_at"`                  // When the session was first authenticated
	LastRefreshedAt *string            `json:"last_refreshed_at,omitempty"` // OAuth token rows only; nil if never refreshed
	UpdatedAt       *string            `json:"updated_at,omitempty"`        // Headers rows: timestamp of last submission/edit
	OauthConfigID   string             `json:"oauth_config_id,omitempty"`   // OAuth rows only
	// Scopes are the scopes the provider reported when it issued the token.
	// Token rows only; empty when the provider omitted them from its token
	// response, which many do when granted equals requested.
	Scopes []string `json:"scopes,omitempty"`
	// HasRefreshToken reports whether the provider issued a refresh token for
	// this credential. Token rows only. Without one the access token cannot be
	// renewed at use time, so the row must be re-authenticated once it expires.
	HasRefreshToken *bool `json:"has_refresh_token,omitempty"`
	// CanReauth mirrors the server-side identity gate on POST /reauth: user-mode
	// rows are only reauthable by the bound user (admin DAC scope is enough to
	// see the row, but reauthing mints credentials for whoever clicks the URL).
	// Non-user-mode rows are always reauthable. The UI hides the action when false.
	// Always false for kind == "flow" — flow rows are completed via
	// /api/oauth/per-user/flows/{id}/start, not /reauth.
	CanReauth bool `json:"can_reauth"`
	// CanRefresh mirrors what POST /refresh accepts for this row: an active credential of a client
	// that keeps a discovery per caller, refreshable by the same callers as CanReauth, and by them
	// only if the row is their own or they may act on others' credentials.
	CanRefresh bool `json:"can_refresh"`
	// OwnedByCaller marks a row bound to the calling user's own identity (user mode, their user
	// ID), which the caller manages end to end.
	OwnedByCaller bool `json:"owned_by_caller"`
	// Discovery is what Bifrost discovered with this credential's binding, on a
	// client with per_user_discovery on. Token and header rows of user and
	// virtual-key callers only; nil when the binding holds none.
	Discovery *mcpSessionDiscovery `json:"discovery,omitempty"`
	// target is the row's credential target; not on the wire.
	target schemas.CredentialTarget
}

type mcpSessionsListResponse struct {
	Sessions   []mcpSessionRow `json:"sessions"`
	Count      int             `json:"count"`
	TotalCount int             `json:"total_count"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
}

const (
	mcpSessionsDefaultLimit = 50
	mcpSessionsMaxLimit     = 500
)

// mcpSessionsListQuery is the parsed query string for GET /api/mcp/sessions.
// Filters is forwarded to the four store list methods. Kinds is a wire-row
// taxonomy filter (token/header/flow) applied in the handler — it doesn't
// map to a column, just decides which store calls to skip. Limit/Offset
// apply to the merged result after cross-table de-dup, so they're handled
// here rather than in the store params struct.
type mcpSessionsListQuery struct {
	Filters configstore.MCPSessionsFilterParams
	Kinds   []string
	Limit   int
	Offset  int
}

// parseMCPSessionsListQuery extracts and validates pagination + filter params
// from the request query string. On validation failure it writes a 400
// response and returns ok=false — the caller must early-return without
// further writes.
func parseMCPSessionsListQuery(ctx *fasthttp.RequestCtx) (mcpSessionsListQuery, bool) {
	q := mcpSessionsListQuery{Limit: mcpSessionsDefaultLimit}
	args := ctx.QueryArgs()
	q.Filters.Search = strings.TrimSpace(string(args.Peek("q")))
	// Identity is an exact-match SQL key (bf_sub), unlike the fuzzy Search term —
	// pass it through verbatim so identities with significant leading/trailing
	// whitespace still resolve.
	q.Filters.Identity = string(args.Peek("identity"))
	q.Filters.Statuses = parseCommaSeparated(string(args.Peek("status")))
	q.Filters.AuthModes = parseCommaSeparated(string(args.Peek("auth_mode")))
	q.Filters.MCPClientIDs = parseCommaSeparated(string(args.Peek("mcp_client_id")))
	q.Filters.VirtualKeyIDs = parseCommaSeparated(string(args.Peek("virtual_key_id")))
	q.Filters.UserIDs = parseCommaSeparated(string(args.Peek("user_id")))
	q.Kinds = parseCommaSeparated(string(args.Peek("kind")))
	if s := string(args.Peek("limit")); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid limit parameter: must be a number")
			return q, false
		}
		if n <= 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid limit parameter: must be greater than zero")
			return q, false
		}
		if n > mcpSessionsMaxLimit {
			n = mcpSessionsMaxLimit
		}
		q.Limit = n
	}
	if s := string(args.Peek("offset")); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid offset parameter: must be a number")
			return q, false
		}
		if n < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid offset parameter: must be non-negative")
			return q, false
		}
		q.Offset = n
	}
	return q, true
}

// kindAllowed reports whether the given wire-row kind passes the optional
// kind filter. Empty filter matches all. The UI's Type column shows the
// auth kind (OAuth / Headers) for all rows — including pending flows —
// so flows follow the same filter as their eventual credential row:
// kindAllowed("token") admits both token credentials and OAuth flows;
// kindAllowed("header") admits both header credentials and header-
// submission flows.
func (q mcpSessionsListQuery) kindAllowed(kind string) bool {
	if len(q.Kinds) == 0 {
		return true
	}
	for _, k := range q.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// statusFilterAllowsPending reports whether the status filter would
// admit a row with status='pending'. Empty filter (no filter) admits
// everything, so returns true.
func (q mcpSessionsListQuery) statusFilterAllowsPending() bool {
	if len(q.Filters.Statuses) == 0 {
		return true
	}
	for _, s := range q.Filters.Statuses {
		if s == "pending" {
			return true
		}
	}
	return false
}

// list returns sessions visible to the caller, filtered + paginated. Each
// row's identity column matches the caller's derived AuthMode + identity
// (enforced by DAC scope at the configstore layer). Filtering is pushed
// to SQL via the four List* store methods; pagination + cross-table
// de-dup + sort happens here because per-table LIMIT/OFFSET would not
// compose into a correct global page.
func (h *MCPSessionsHandler) list(ctx *fasthttp.RequestCtx) {
	q, ok := parseMCPSessionsListQuery(ctx)
	if !ok {
		return
	}

	rows, err := collectSessionRows(ctx, h.store.ConfigStore, q)
	if err != nil {
		logger.Error("[mcp/sessions] list failed: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to list MCP sessions")
		return
	}

	caller := callerUserIDFromCtx(ctx)
	refreshOthers := h.mcpManager != nil && h.mcpManager.IsMCPCredentialActionAllowedOnOthers(ctx, MCPCredentialActionRefresh)
	for i := range rows {
		rows[i].OwnedByCaller = ownedByCaller(rows[i].AuthMode, rows[i].UserID, caller)
		// Flow rows are completed via /api/oauth/per-user/flows/{id}/start, not
		// /reauth — passing a flow ID to /reauth always 404s before the identity
		// gate runs. Leave CanReauth at its zero value so the wire field matches
		// the endpoint's actual behavior.
		if rows[i].Kind == "flow" {
			continue
		}
		rows[i].CanReauth = canAccessUserFlow(rows[i].AuthMode, rows[i].UserID, caller)
		rows[i].CanRefresh = rows[i].CanReauth && refreshable(rows[i]) && (rows[i].OwnedByCaller || refreshOthers)
	}

	totalCount := len(rows)
	start := min(q.Offset, totalCount)
	end := start + q.Limit
	if end > totalCount {
		end = totalCount
	}
	page := rows[start:end]
	if err := h.attachDiscoveries(ctx, page); err != nil {
		logger.Error("[mcp/sessions] reading discoveries failed: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to list MCP sessions")
		return
	}

	SendJSON(ctx, mcpSessionsListResponse{
		Sessions:   page,
		Count:      len(page),
		TotalCount: totalCount,
		Limit:      q.Limit,
		Offset:     q.Offset,
	})
}

// sessionRows reads per-user credential and flow rows by ID for one kind of target. A row held
// for another kind reads as missing, so the MCP and relay routes never show or act on each
// other's rows.
type sessionRows struct {
	store configstore.ConfigStore
	kind  schemas.CredentialTargetKind
}

// mcpSessionRows reads the rows of MCP clients only.
func mcpSessionRows(store configstore.ConfigStore) sessionRows {
	return sessionRows{store: store, kind: schemas.CredentialTargetMCPClient}
}

// headerCredential reads the header credential rowID of r's kind, or nil.
func (r sessionRows) headerCredential(ctx context.Context, rowID string) (*tables.TableMCPPerUserHeaderCredential, error) {
	row, err := r.store.GetMCPPerUserHeaderCredentialByID(ctx, rowID)
	if err != nil || row == nil || row.Target().Kind != r.kind {
		return nil, err
	}
	return row, nil
}

// headerFlow reads the pending header flow rowID of r's kind, or nil.
func (r sessionRows) headerFlow(ctx context.Context, rowID string) (*tables.TableMCPPerUserHeaderFlow, error) {
	row, err := r.store.GetMCPPerUserHeaderFlowByID(ctx, rowID)
	if err != nil || row == nil || row.Target().Kind != r.kind {
		return nil, err
	}
	return row, nil
}

// oauthFlow reads the OAuth flow rowID of r's kind, or nil.
func (r sessionRows) oauthFlow(ctx context.Context, rowID string) (*tables.TableMCPOauthFlow, error) {
	row, err := r.store.GetOauthUserSessionByID(ctx, rowID)
	if err != nil || row == nil || row.Target().Kind != r.kind {
		return nil, err
	}
	return row, nil
}

// oauthToken reads the per-identity OAuth token rowID of r's kind, or nil.
func (r sessionRows) oauthToken(ctx context.Context, rowID string) (*tables.TableMCPOauthToken, error) {
	row, err := r.store.GetOauthUserTokenByID(ctx, rowID)
	if err != nil || row == nil || row.Target().Kind != r.kind {
		return nil, err
	}
	return row, nil
}

// collectSessionRows reads the credential and pending flow rows q matches from the four
// per-user credential tables (only q.Filters.TargetKind's, MCP client when unset), drops a
// pending flow whose binding already holds a credential, and sorts them newest first. The
// caller pages the result.
func collectSessionRows(ctx context.Context, store configstore.ConfigStore, q mcpSessionsListQuery) ([]mcpSessionRow, error) {
	// Skip store calls we know can't contribute rows. Cuts pointless DB
	// work for common filter shapes:
	//   - kind=token only → only the tokens table
	//   - kind=header only → only the headers table
	//   - status excludes pending → skip both flow tables (flow rows are
	//     always status='pending')
	// We still fetch tokens/headers when their corresponding flow table is
	// queried, because cross-table de-dup (suppress a flow row when a
	// matching token/header credential exists) needs that data.
	var (
		tokens      []tables.TableMCPOauthToken
		flows       []tables.TableMCPOauthFlow
		headerCreds []tables.TableMCPPerUserHeaderCredential
		headerFlows []tables.TableMCPPerUserHeaderFlow
		err         error
	)
	queryFlows := q.kindAllowed("token") && q.statusFilterAllowsPending()
	queryHeaderFlows := q.kindAllowed("header") && q.statusFilterAllowsPending()
	queryTokens := q.kindAllowed("token")
	queryHeaders := q.kindAllowed("header")

	if queryTokens {
		tokens, err = store.ListOauthUserTokens(ctx, q.Filters)
	}
	if err == nil && queryFlows {
		flows, err = store.ListPendingOauthUserSessions(ctx, q.Filters)
	}
	if err == nil && queryHeaders {
		headerCreds, err = store.ListMCPPerUserHeaderCredentials(ctx, q.Filters)
	}
	if err == nil && queryHeaderFlows {
		headerFlows, err = store.ListPendingMCPPerUserHeaderFlows(ctx, q.Filters)
	}
	if err != nil {
		return nil, err
	}

	// A reauth in flight produces a token row (the live credential) and a
	// pending flow row (the in-flight OAuth attempt) for the same binding.
	// They're conceptually the same identity — surface the token row only and
	// suppress the flow row to avoid confusing duplicates in the UI. The flow
	// row is still in the DB; once the callback completes it moves to status
	// 'authorized' and stops being returned by the pending-flow query anyway.
	tokenBindings := make(map[sessionBindingKey]struct{}, len(tokens))
	for _, t := range tokens {
		tokenBindings[bindingKeyFromToken(t)] = struct{}{}
	}
	// Same de-dup model for headers: a credential row + a pending flow
	// for the same binding means the user re-initiated submission for an
	// already-stored credential. Surface the credential row only.
	headerCredBindings := make(map[sessionBindingKey]struct{}, len(headerCreds))
	for _, c := range headerCreds {
		headerCredBindings[bindingKeyFromHeaderCredential(c)] = struct{}{}
	}

	rows := make([]mcpSessionRow, 0, len(tokens)+len(flows)+len(headerCreds)+len(headerFlows))
	if q.kindAllowed("token") {
		for _, t := range tokens {
			rows = append(rows, tokenRow(t))
		}
	}
	if queryFlows {
		for _, f := range flows {
			if _, hasToken := tokenBindings[bindingKeyFromFlow(f)]; hasToken {
				continue
			}
			rows = append(rows, flowRow(f))
		}
	}
	if q.kindAllowed("header") {
		for _, c := range headerCreds {
			rows = append(rows, headerCredentialRow(c))
		}
	}
	if queryHeaderFlows {
		for _, f := range headerFlows {
			if _, hasCred := headerCredBindings[bindingKeyFromHeaderFlow(f)]; hasCred {
				continue
			}
			rows = append(rows, headerFlowRow(f))
		}
	}

	// Stable sort across the merged set so pagination is deterministic.
	// The per-table queries each ORDER BY created_at DESC, but cross-table
	// merge order is undefined without this step.
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].CreatedAt > rows[j].CreatedAt
	})
	return rows, nil
}

type sessionBindingKey struct {
	Mode       string
	Identity   string
	TargetKind schemas.CredentialTargetKind
	TargetID   string
}

// mcpClientIDOf is the MCP client a credential row's target names, or "" for a
// target of another kind, so a row of another kind is never read as one of an
// MCP client that happens to share its ID.
func mcpClientIDOf(target schemas.CredentialTarget) string {
	if target.Kind != schemas.CredentialTargetMCPClient {
		return ""
	}
	return target.ID
}

// attachDiscoveries sets Discovery on the page's credential rows whose client
// has per_user_discovery on, from one read of their bindings' discoveries. The
// read is skipped when no row on the page can hold one.
func (h *MCPSessionsHandler) attachDiscoveries(ctx context.Context, page []mcpSessionRow) error {
	var bindings []configstore.MCPPerUserDiscoveryBinding
	for _, row := range page {
		if binding, ok := discoveryBindingOf(row); ok {
			bindings = append(bindings, binding)
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	summaries, err := h.store.ConfigStore.GetMCPPerUserDiscoverySummaries(ctx, bindings)
	if err != nil {
		return err
	}
	for i := range page {
		binding, ok := discoveryBindingOf(page[i])
		if !ok {
			continue
		}
		if summary, held := summaries[binding]; held {
			page[i].Discovery = &mcpSessionDiscovery{
				DiscoveredAt:  summary.DiscoveredAt.UTC().Format(rfc3339Nano),
				ToolCount:     summary.ToolCount,
				PromptCount:   summary.PromptCount,
				ResourceCount: summary.ResourceCount,
			}
		}
	}
	return nil
}

// discoveryBindingOf is the binding whose discovery a row shows: a token or
// header credential of a user or virtual-key caller on a client with
// per_user_discovery on. A pending flow has no credential yet, and a
// session-bound caller keeps no discovery.
func discoveryBindingOf(row mcpSessionRow) (configstore.MCPPerUserDiscoveryBinding, bool) {
	if row.Kind == "flow" || row.MCPClient == nil || !row.MCPClient.PerUserDiscovery {
		return configstore.MCPPerUserDiscoveryBinding{}, false
	}
	binding := configstore.MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthMode(row.AuthMode), MCPClientID: row.MCPClient.ClientID}
	switch binding.Mode {
	case schemas.MCPAuthModeUser:
		if row.UserID != nil {
			binding.Identity = *row.UserID
		}
	case schemas.MCPAuthModeVK:
		if row.VirtualKey != nil {
			binding.Identity = row.VirtualKey.ID
		}
	}
	return binding, binding.Identity != ""
}

// clientSummaryOf is a session row's MCP client: the preloaded client, or only
// its id when the client row is gone. A row for another kind of target has none.
func clientSummaryOf(client *tables.TableMCPClient, target schemas.CredentialTarget) *mcpClientSummary {
	mcpClientID := mcpClientIDOf(target)
	if mcpClientID == "" {
		return nil
	}
	if client == nil {
		return &mcpClientSummary{ClientID: mcpClientID}
	}
	return &mcpClientSummary{
		ClientID:             client.ClientID,
		Name:                 client.Name,
		PerUserDiscovery:     client.PerUserDiscovery != nil && *client.PerUserDiscovery,
		awaitingVerification: client.PendingVerification,
	}
}

func bindingKeyFromToken(t tables.TableMCPOauthToken) sessionBindingKey {
	k := sessionBindingKey{Mode: t.AuthMode, TargetKind: t.TargetKind, TargetID: t.TargetID}
	switch schemas.MCPAuthMode(t.AuthMode) {
	case schemas.MCPAuthModeUser:
		if t.UserID != nil {
			k.Identity = *t.UserID
		}
	case schemas.MCPAuthModeVK:
		if t.VirtualKeyID != nil {
			k.Identity = *t.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		k.Identity = t.SessionID
	}
	return k
}

func bindingKeyFromFlow(f tables.TableMCPOauthFlow) sessionBindingKey {
	k := sessionBindingKey{Mode: f.FlowMode, TargetKind: f.TargetKind, TargetID: f.TargetID}
	switch schemas.MCPAuthMode(f.FlowMode) {
	case schemas.MCPAuthModeUser:
		if f.UserID != nil {
			k.Identity = *f.UserID
		}
	case schemas.MCPAuthModeVK:
		if f.VirtualKeyID != nil {
			k.Identity = *f.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		k.Identity = f.SessionID
	}
	return k
}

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

// MCPCredentialAction is an action a caller takes on a per-user MCP credential row.
type MCPCredentialAction string

const (
	// MCPCredentialActionRefresh discovers again with the row's stored credential.
	MCPCredentialActionRefresh MCPCredentialAction = "refresh"
	// MCPCredentialActionRevoke deletes the row: a credential or a pending sign-in.
	MCPCredentialActionRevoke MCPCredentialAction = "revoke"
)

// isCredentialActionAllowed reports whether the caller may take action on a credential row of authMode
// bound to rowUserID: on their own always, on anyone else's when the server allows it. Without a
// manager to ask, on their own only.
func isCredentialActionAllowed(ctx *fasthttp.RequestCtx, manager MCPManager, action MCPCredentialAction, authMode string, rowUserID *string) bool {
	if ownedByCaller(authMode, rowUserID, callerUserIDFromCtx(ctx)) {
		return true
	}
	return manager != nil && manager.IsMCPCredentialActionAllowedOnOthers(ctx, action)
}

// revokeOthersRefused answers a revoke of a row the caller may not act on.
const revokeOthersRefused = "You can only revoke your own MCP sessions."

// refreshable reports whether POST /refresh accepts row, before its identity gate: an active
// credential of a user or a virtual key on a client with per_user_discovery on that is serving
// callers.
func refreshable(row mcpSessionRow) bool {
	if _, ok := discoveryBindingOf(row); !ok {
		return false
	}
	return row.Status == "active" && !row.MCPClient.awaitingVerification
}

// refreshSession is the credential row a refresh is for.
type refreshSession struct {
	kind         string // "header" or "token"
	mcpClientID  string
	mode         schemas.MCPAuthMode
	identity     string
	userID       *string
	virtualKeyID *string
	status       string
	updatedAt    time.Time
}

// loadRefreshSession reads the header credential or OAuth token row rowID, or nil when there is
// neither.
func (h *MCPSessionsHandler) loadRefreshSession(ctx context.Context, rowID string) (*refreshSession, error) {
	rows := mcpSessionRows(h.store.ConfigStore)
	cred, err := rows.headerCredential(ctx, rowID)
	if err != nil {
		return nil, err
	}
	if cred != nil {
		session := &refreshSession{kind: "header", mcpClientID: mcpClientIDOf(cred.Target()), mode: schemas.MCPAuthMode(cred.AuthMode),
			userID: cred.UserID, virtualKeyID: cred.VirtualKeyID, status: cred.Status, updatedAt: cred.UpdatedAt}
		session.identity = bindingIdentity(session.mode, cred.UserID, cred.VirtualKeyID, cred.SessionID)
		return session, nil
	}
	tok, err := rows.oauthToken(ctx, rowID)
	if err != nil || tok == nil {
		return nil, err
	}
	session := &refreshSession{kind: "token", mcpClientID: mcpClientIDOf(tok.Target()), mode: schemas.MCPAuthMode(tok.AuthMode),
		userID: tok.UserID, virtualKeyID: tok.VirtualKeyID, status: tok.Status, updatedAt: tok.UpdatedAt}
	session.identity = bindingIdentity(session.mode, tok.UserID, tok.VirtualKeyID, tok.SessionID)
	return session, nil
}

// bindingIdentity is who a credential row belongs to under mode.
func bindingIdentity(mode schemas.MCPAuthMode, userID, virtualKeyID *string, sessionID string) string {
	switch mode {
	case schemas.MCPAuthModeUser:
		if userID != nil {
			return *userID
		}
	case schemas.MCPAuthModeVK:
		if virtualKeyID != nil {
			return *virtualKeyID
		}
	case schemas.MCPAuthModeSession:
		return sessionID
	}
	return ""
}

// refresh discovers the tools, prompts and resources of the caller a session row belongs to again,
// with the credential the row stores, and keeps what it finds as their discovery of the row's
// client, which every node then serves. It lets a caller pick up what their upstream added since
// they signed in.
//
// Only an active credential of a user or a virtual key, on a client with per_user_discovery on that
// is serving callers, can be refreshed, and a user's only by that user: the same rule as reauth,
// since the refresh dials as them. A virtual key's credential is refreshed only by a caller the
// server lets act on others' credentials. A refresh that cannot discover answers 502 and keeps the
// caller's discovery, since the credential it was made with is unchanged. The row is read again
// before storing, as a sign-in reads its credential again: if it was revoked or replaced meanwhile,
// nothing is stored and the refresh answers 409.
func (h *MCPSessionsHandler) refresh(ctx *fasthttp.RequestCtx) {
	rowID, ok := ctx.UserValue("id").(string)
	if !ok || rowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid session id")
		return
	}
	if h.store.ConfigStore == nil || h.mcpManager == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "MCP session refresh is unavailable: config store is disabled")
		return
	}
	session, err := h.loadRefreshSession(ctx, rowID)
	if err != nil {
		logger.Error("[mcp/sessions] load session to refresh failed: id=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load MCP session")
		return
	}
	if session == nil || session.mcpClientID == "" {
		SendError(ctx, fasthttp.StatusNotFound, "MCP session not found")
		return
	}
	if !canAccessUserFlow(string(session.mode), session.userID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "Only the bound user can refresh this session's tools.")
		return
	}
	if !isCredentialActionAllowed(ctx, h.mcpManager, MCPCredentialActionRefresh, string(session.mode), session.userID) {
		SendError(ctx, fasthttp.StatusForbidden, "You can only refresh tools for your own MCP sessions.")
		return
	}
	config, err := h.store.ConfigStore.GetMCPClientConfigByID(ctx, session.mcpClientID)
	if err != nil || config == nil {
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			logger.Error("[mcp/sessions] load MCP client to refresh failed: id=%s err=%v", session.mcpClientID, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load the session's MCP client")
			return
		}
		SendError(ctx, fasthttp.StatusNotFound, "The session's MCP client no longer exists")
		return
	}
	switch {
	case !perUserDiscoveryOn(config):
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("MCP client %s keeps one tool list for every caller; refresh it from the MCP registry instead", config.Name))
		return
	case !keepsSignInDiscovery(config, session.mode, session.identity):
		SendError(ctx, fasthttp.StatusBadRequest, "A session-bound caller keeps no discovery to refresh")
		return
	case config.PendingVerification:
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("MCP client %s is awaiting admin verification, which serves no caller until it completes", config.Name))
		return
	case session.status != "active" && session.kind == "header":
		SendError(ctx, fasthttp.StatusBadRequest, "Update this session's headers before refreshing its tools")
		return
	case session.status != "active":
		SendError(ctx, fasthttp.StatusBadRequest, "Reauthorize this session before refreshing its tools")
		return
	}

	discoverCtx, cancel := context.WithTimeout(ctx, signInDiscoveryTimeout)
	defer cancel()
	// The credential is read before the row the recheck below compares with: reading an expired
	// access token refreshes it and stores the new one, which moves the row, and that write is this
	// refresh's own, not a revoke or a replacement.
	credential, err := h.readStoredCredential(discoverCtx, config, session)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadGateway, fmt.Sprintf("Failed to discover the tools of MCP client %s: %v", config.Name, err))
		return
	}
	if session, err = h.loadRefreshSession(ctx, rowID); err != nil || session == nil || session.status != "active" {
		SendError(ctx, fasthttp.StatusConflict, "The session was revoked or replaced while its tools were being refreshed")
		return
	}
	discovery, err := h.discoverWithStoredCredential(discoverCtx, config, session, credential)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadGateway, fmt.Sprintf("Failed to discover the tools of MCP client %s: %v", config.Name, err))
		return
	}
	if again, err := h.loadRefreshSession(ctx, rowID); err != nil || again == nil || again.status != "active" || !again.updatedAt.Equal(session.updatedAt) {
		SendError(ctx, fasthttp.StatusConflict, "The session was revoked or replaced while its tools were being refreshed")
		return
	}
	discovery.DiscoveredAt = time.Now()
	if err := storeSignInDiscovery(ctx, perUserDiscoveryStore(h.store), config, session.mode, session.identity, discovery); err != nil {
		logger.Error("[mcp/sessions] store refreshed discovery failed: id=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to store the refreshed tools")
		return
	}
	lib.RecordAuditChange(ctx, "mcp_session.tools_refreshed", "mcp_session", rowID, config.Name, nil,
		auditMCPSession(refreshAuditKind(session.kind), config.ID, string(session.mode), session.userID, session.virtualKeyID))
	SendJSON(ctx, map[string]any{
		"status":         "success",
		"tool_count":     len(discovery.Tools),
		"prompt_count":   len(discovery.Prompts),
		"resource_count": len(discovery.Resources) + len(discovery.ResourceTemplates),
	})
}

// storedCredential is the credential a refresh discovers with: a header row's headers, or a token
// row's access token.
type storedCredential struct {
	headers     map[string]string
	accessToken string
}

// readStoredCredential reads the credential session stores. Reading an expired access token
// refreshes it and stores the new one, which writes the session's row.
func (h *MCPSessionsHandler) readStoredCredential(ctx context.Context, config *schemas.MCPClientConfig, session *refreshSession) (storedCredential, error) {
	if session.kind == "header" {
		if h.store.MCPHeadersProvider == nil {
			return storedCredential{}, errors.New("per-user headers credential provider is not configured")
		}
		cred, err := h.store.MCPHeadersProvider.GetCredentialByMode(ctx, session.mode, session.identity, config.CredentialTarget())
		if err != nil {
			return storedCredential{}, fmt.Errorf("failed to read the stored headers: %w", err)
		}
		return storedCredential{headers: cred.Headers}, nil
	}
	if h.store.OAuthProvider == nil {
		return storedCredential{}, errors.New("OAuth provider is not configured")
	}
	accessToken, err := h.store.OAuthProvider.GetUserAccessTokenByMode(ctx, session.mode, session.identity, config.CredentialTarget())
	if err != nil {
		return storedCredential{}, fmt.Errorf("failed to read the stored token: %w", err)
	}
	return storedCredential{accessToken: accessToken}, nil
}

// discoverWithStoredCredential discovers config's tools, prompts and resources with credential,
// the way verifying it at sign-in or submit does.
func (h *MCPSessionsHandler) discoverWithStoredCredential(ctx context.Context, config *schemas.MCPClientConfig, session *refreshSession, credential storedCredential) (*schemas.MCPDiscovery, error) {
	if session.kind == "header" {
		return h.mcpManager.VerifyHeadersConnection(ctx, config, credential.headers)
	}
	return h.mcpManager.VerifyPerUserOAuthConnection(ctx, config, credential.accessToken)
}

// refreshAuditKind is the audit record kind of a refreshed row.
func refreshAuditKind(kind string) string {
	if kind == "header" {
		return "header_credential"
	}
	return "oauth_token"
}

// reauth starts a fresh OAuth flow OR a fresh header-submission flow for
// the MCP client backing the given session row. The row's table determines
// the branch — header credential rows mint a header submission flow, OAuth
// token rows mint an OAuth flow. Returns the URL the caller must visit
// (authorize_url for OAuth, submit_url for headers) along with the new
// flow's ID under session_id (kept identical for UI symmetry).
func (h *MCPSessionsHandler) reauth(ctx *fasthttp.RequestCtx) {
	rowID, ok := ctx.UserValue("id").(string)
	if !ok || rowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid session id")
		return
	}
	bfCtx, cancel := lib.ConvertToBifrostContext(ctx, h.store)
	defer cancel()
	// Only an OAuth session has a callback to return from; a header credential ignores it.
	returnURL, ok := bodyOAuthReturnURL(ctx, h.store)
	if !ok {
		return
	}

	// Header credential rows and OAuth token rows are both UUIDs in
	// separate tables. Try headers first; on miss fall through to OAuth.
	// Don't swallow store errors here — a real DB outage would otherwise
	// surface as a misleading 404 from the OAuth fallback path, which
	// hides the outage from the caller and from any retry logic that
	// switches on status code.
	headerCred, headerCredErr := mcpSessionRows(h.store.ConfigStore).headerCredential(ctx, rowID)
	if headerCredErr != nil {
		logger.Error("[mcp/sessions] load header credential failed: id=%s err=%v", rowID, headerCredErr)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load MCP session")
		return
	}
	if headerCred != nil {
		h.reauthHeaderCredential(ctx, bfCtx, headerCred)
		return
	}

	tok, err := h.loadRowAuthorizedForCaller(ctx, rowID)
	if err != nil {
		// loadRowAuthorizedForCaller already wrote the error response.
		_ = err
		return
	}

	// Re-auth on an 'orphaned' row would be a no-op for the user: the
	// credential isn't dead, they've lost grant-level access. The OAuth
	// callback would mint a row keyed to a user who can't use it, and
	// the next AP sync would just orphan it again. Refuse with a
	// distinct status so the UI can show the right copy.
	if tok.Status == "orphaned" {
		SendError(ctx, fasthttp.StatusForbidden, "Access to this MCP has been revoked. Re-authenticating will not restore access - contact your administrator.")
		return
	}

	// Identity gate: user-mode rows can only be reauthed by the bound user.
	// Admin DAC scope is enough to see the row (revoke/list still work), but
	// the OAuth callback lands under whoever clicks the authorize URL — an
	// admin clicking would either get a "wrong user" credential or overwrite
	// the row's identity. Mirrored on the wire via mcpSessionRow.CanReauth.
	if !canAccessUserFlow(tok.AuthMode, tok.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "Only the bound user can re-authenticate this session.")
		return
	}

	// The new flow must reuse the existing row's identity so the callback's
	// upsert lands on the same (identity, mcp_client) row. Inject the row's
	// values into context; InitiateUserOAuthFlow reads them per-mode.
	rowMode := schemas.MCPAuthMode(tok.AuthMode)
	switch rowMode {
	case schemas.MCPAuthModeSession:
		if tok.SessionID != "" {
			bfCtx.SetValue(schemas.BifrostContextKeyMCPSessionID, tok.SessionID)
		}
	case schemas.MCPAuthModeVK:
		if tok.VirtualKeyID != nil && *tok.VirtualKeyID != "" {
			bfCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, *tok.VirtualKeyID)
		}
	case schemas.MCPAuthModeUser:
		if tok.UserID != nil && *tok.UserID != "" {
			bfCtx.SetValue(schemas.BifrostContextKeyUserID, *tok.UserID)
		}
	}

	provider := h.store.OAuthProvider
	if provider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
		return
	}
	redirectURI := lib.BuildBaseURL(ctx, h.store.GetMCPExternalClientURL()) + "/api/oauth/callback"
	flow, sessionID, err := provider.InitiateUserOAuthFlow(bfCtx, tok.OauthConfigID, tok.Target(), redirectURI, rowMode, "", returnURL)
	if err != nil {
		logger.Error("[mcp/sessions] reauth flow init failed: token=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to initiate reauthentication")
		return
	}
	logger.Debug("[mcp/sessions] reauth initiated: token=%s mcp_client=%s mode=%s flow=%s", rowID, tok.TargetID, rowMode, sessionID)
	lib.RecordAuditChange(ctx, "mcp_session.reauth_started", "mcp_session", rowID, mcpSessionAuditName(tok.MCPClient, tok.TargetID), nil, auditMCPSession("oauth_token", tok.TargetID, tok.AuthMode, tok.UserID, tok.VirtualKeyID))
	SendJSON(ctx, map[string]any{
		"authorize_url": flow.AuthorizeURL,
		"session_id":    sessionID,
	})
}

// reauthHeaderCredential is the header-credential branch of reauth: creates
// a fresh per-user-headers submission flow row keyed to the credential's
// existing identity, then returns the submission URL. Mirrors the OAuth
// branch's call to InitiateUserOAuthFlow — same shape on the wire so the UI
// can render a single "click → redirect" affordance for both kinds.
func (h *MCPSessionsHandler) reauthHeaderCredential(ctx *fasthttp.RequestCtx, bfCtx *schemas.BifrostContext, cred *tables.TableMCPPerUserHeaderCredential) {
	if cred.Status == "orphaned" {
		SendError(ctx, fasthttp.StatusForbidden, "Access to this MCP has been revoked. Re-submitting headers will not restore access - contact your administrator.")
		return
	}
	// Identity gate: user-mode header credentials can only be resubmitted by the
	// bound user. An admin clicking through would submit secret material under
	// their own identity, attached to the bound user's row. Same rule as the
	// OAuth branch; surfaced to the UI via mcpSessionRow.CanReauth.
	if !canAccessUserFlow(cred.AuthMode, cred.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "Only the bound user can re-submit headers for this session.")
		return
	}
	provider := h.store.MCPHeadersProvider
	if provider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Per-user headers provider not configured")
		return
	}

	rowMode := schemas.MCPAuthMode(cred.AuthMode)
	identity := ""
	switch rowMode {
	case schemas.MCPAuthModeUser:
		if cred.UserID != nil {
			identity = *cred.UserID
		}
	case schemas.MCPAuthModeVK:
		if cred.VirtualKeyID != nil {
			identity = *cred.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		identity = cred.SessionID
	}
	if identity == "" {
		SendError(ctx, fasthttp.StatusInternalServerError, "Credential row is missing an identity column for its auth mode")
		return
	}

	baseURL := lib.BuildBaseURL(ctx, h.store.GetMCPExternalClientURL())
	if baseURL == "" {
		SendError(ctx, fasthttp.StatusInternalServerError, "Could not derive callback base URL")
		return
	}
	initiation, err := provider.InitiateUserSubmissionFlow(bfCtx, rowMode, identity, cred.Target(), baseURL)
	if err != nil {
		logger.Error("[mcp/sessions] reauth header flow init failed: cred=%s err=%v", cred.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to initiate header resubmission")
		return
	}
	logger.Debug("[mcp/sessions] reauth header initiated: cred=%s mcp_client=%s mode=%s flow=%s", cred.ID, cred.TargetID, rowMode, initiation.FlowID)
	lib.RecordAuditChange(ctx, "mcp_session.reauth_started", "mcp_session", cred.ID, mcpSessionAuditName(cred.MCPClient, cred.TargetID), nil, auditMCPSession("header_credential", cred.TargetID, cred.AuthMode, cred.UserID, cred.VirtualKeyID))
	SendJSON(ctx, map[string]any{
		// submit_url is set so a future header-specific client can branch
		// cleanly; authorize_url stays compatible with the existing UI which
		// already does window.location.href = res.authorize_url.
		"authorize_url": initiation.FrontendURL,
		"submit_url":    initiation.FrontendURL,
		"session_id":    initiation.FlowID,
		"kind":          "headers",
	})
}

// mcpSessionConnectRequest is the body of POST /api/mcp/sessions/connect.
type mcpSessionConnectRequest struct {
	MCPClientID string `json:"mcp_client_id"`
	Origin      string `json:"origin,omitempty"`     // Deprecated: send the dashboard page as a return_url path instead
	ReturnURL   string `json:"return_url,omitempty"` // page the OAuth callback returns to: a /workspace/ path, or a URL whose origin is on mcp_oauth_return_url_allowlist
}

// connect starts the calling user's own sign-in to an MCP client: the first
// one, or a fresh one in place of a pending, expired or rejected credential.
// It needs a signed-in user allowed to call the client
// (MCPManager.IsMCPAllowedForUser); a client they may not call answers 404 as
// if it did not exist. Only an
// enabled, verified per_user_oauth or per_user_headers client takes a caller's
// own credential.
//
// per_user_oauth: starts or reuses the user's pending flow for the client and
// answers the provider's authorize URL, for the browser to open directly. A
// return_url makes the callback return to that dashboard path or to the
// caller's own page; the deprecated origin names the Home page.
// per_user_headers: starts a submission flow and answers its ID and the header
// names to submit, for PUT /api/mcp/per-user-headers/flows/{id}.
func (h *MCPSessionsHandler) connect(ctx *fasthttp.RequestCtx) {
	var req mcpSessionConnectRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || req.MCPClientID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "mcp_client_id is required")
		return
	}
	if req.Origin != "" && req.Origin != tables.MCPOauthFlowOriginHome {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Unknown origin %q", req.Origin))
		return
	}
	returnURL, ok := checkOAuthReturnURL(ctx, h.store, req.ReturnURL)
	if !ok {
		return
	}
	userID := callerUserIDFromCtx(ctx)
	if userID == "" {
		SendError(ctx, fasthttp.StatusForbidden, "Connecting to an MCP server needs a signed-in user.")
		return
	}
	config, err := h.store.GetMCPClient(req.MCPClientID)
	if err != nil || config == nil || h.mcpManager == nil || !h.mcpManager.IsMCPAllowedForUser(ctx, config.Name, userID) {
		SendError(ctx, fasthttp.StatusNotFound, "MCP server not found")
		return
	}
	switch {
	case config.Disabled:
		SendError(ctx, fasthttp.StatusConflict, "This MCP server is disabled.")
		return
	case config.PendingVerification:
		SendError(ctx, fasthttp.StatusConflict, "This MCP server is waiting for an administrator to verify it.")
		return
	}
	bfCtx, cancel := lib.ConvertToBifrostContext(ctx, h.store)
	defer cancel()
	switch config.AuthType {
	case schemas.MCPAuthTypePerUserOauth:
		h.connectOAuth(ctx, bfCtx, userID, config, req.Origin, returnURL)
	case schemas.MCPAuthTypePerUserHeaders:
		h.connectHeaders(ctx, bfCtx, userID, config)
	default:
		SendError(ctx, fasthttp.StatusConflict, "This MCP server does not take your own credentials.")
	}
}

// connectOAuth is connect's per_user_oauth branch.
func (h *MCPSessionsHandler) connectOAuth(ctx *fasthttp.RequestCtx, bfCtx *schemas.BifrostContext, userID string, config *schemas.MCPClientConfig, origin, returnURL string) {
	if h.store.OAuthProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
		return
	}
	if config.OauthConfigID == nil || *config.OauthConfigID == "" {
		SendError(ctx, fasthttp.StatusInternalServerError, "This MCP server has no OAuth configuration")
		return
	}
	flowID, authorizeURL, ok := startUserSignIn(ctx, bfCtx, h.store, userID, config.CredentialTarget(), origin, returnURL, "[mcp/sessions]")
	if !ok {
		return
	}
	lib.RecordAuditChange(ctx, "mcp_session.connect_started", "mcp_session", flowID, config.Name, nil, auditMCPSession("oauth_flow", config.ID, string(schemas.MCPAuthModeUser), &userID, nil))
	SendJSON(ctx, map[string]any{
		"kind":          "oauth",
		"flow_id":       flowID,
		"authorize_url": authorizeURL,
	})
}

// startUserSignIn starts or reuses userID's own sign-in to target, whose OAuth config is set, and
// returns its flow ID and the provider's authorize URL for the browser to open directly. On
// failure it has written the answer and returns false.
func startUserSignIn(ctx *fasthttp.RequestCtx, bfCtx *schemas.BifrostContext, store *lib.Config, userID string, target schemas.CredentialTarget, origin, returnURL, logScope string) (string, string, bool) {
	provider := store.OAuthProvider
	bfCtx.SetValue(schemas.BifrostContextKeyUserID, userID)
	redirectURI := lib.BuildBaseURL(ctx, store.GetMCPExternalClientURL()) + "/api/oauth/callback"
	_, flowID, err := provider.InitiateUserOAuthFlow(bfCtx, target.OauthConfigID, target, redirectURI, schemas.MCPAuthModeUser, origin, returnURL)
	if err != nil {
		logger.Error("%s connect flow init failed: %s=%s err=%v", logScope, target.Kind, target.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to start signing in")
		return "", "", false
	}
	authorizeURL, err := provider.BuildUpstreamAuthorizeURL(ctx, flowID)
	if err != nil {
		switch {
		case errors.Is(err, schemas.ErrOAuth2FlowExpired),
			errors.Is(err, schemas.ErrOAuth2FlowNotPending),
			errors.Is(err, schemas.ErrOAuth2NotPerUserSession):
			SendError(ctx, fasthttp.StatusConflict, "Signing in was started again elsewhere; try again")
			return "", "", false
		}
		logger.Error("%s connect authorize URL failed: flow=%s err=%v", logScope, flowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to build upstream authorize URL")
		return "", "", false
	}
	return flowID, authorizeURL, true
}

// connectHeaders is connect's per_user_headers branch.
func (h *MCPSessionsHandler) connectHeaders(ctx *fasthttp.RequestCtx, bfCtx *schemas.BifrostContext, userID string, config *schemas.MCPClientConfig) {
	target := config.CredentialTarget()
	flowID, ok := startUserHeaderSubmission(ctx, bfCtx, h.store, userID, target, "[mcp/sessions]")
	if !ok {
		return
	}
	lib.RecordAuditChange(ctx, "mcp_session.connect_started", "mcp_session", flowID, config.Name, nil, auditMCPSession("header_flow", config.ID, string(schemas.MCPAuthModeUser), &userID, nil))
	keys := config.PerUserHeaderKeys
	if keys == nil {
		keys = []string{}
	}
	SendJSON(ctx, map[string]any{
		"kind":                 "headers",
		"flow_id":              flowID,
		"required_header_keys": keys,
		"missing_header_keys":  missingCallerHeaderKeys(bfCtx, h.store.MCPHeadersProvider, userID, target, keys, "[mcp/sessions]"),
	})
}

// startUserHeaderSubmission starts userID's own header submission flow for target and returns its
// ID, for PUT on the flow's submission route. On failure it has written the answer and returns
// false.
func startUserHeaderSubmission(ctx *fasthttp.RequestCtx, bfCtx *schemas.BifrostContext, store *lib.Config, userID string, target schemas.CredentialTarget, logScope string) (string, bool) {
	provider := store.MCPHeadersProvider
	if provider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Per-user headers provider not configured")
		return "", false
	}
	baseURL := lib.BuildBaseURL(ctx, store.GetMCPExternalClientURL())
	if baseURL == "" {
		SendError(ctx, fasthttp.StatusInternalServerError, "Could not derive callback base URL")
		return "", false
	}
	initiation, err := provider.InitiateUserSubmissionFlow(bfCtx, schemas.MCPAuthModeUser, userID, target, baseURL)
	if err != nil {
		logger.Error("%s connect header flow init failed: %s=%s err=%v", logScope, target.Kind, target.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to start submitting your headers")
		return "", false
	}
	return initiation.FlowID, true
}

// missingCallerHeaderKeys is which of the required header keys the user's stored credential for
// the client does not hold, the keys an admin added since they last submitted, so a resubmission
// can point them out. A user with no stored credential is missing none: everything is new to
// them. Only key names are compared; no value leaves the store. A failed read is logged and
// reports none, since it only drives a hint.
func missingCallerHeaderKeys(ctx context.Context, provider schemas.MCPHeadersProvider, userID string, target schemas.CredentialTarget, required []string, logScope string) []string {
	missing := []string{}
	cred, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeUser, userID, target)
	if err != nil {
		if !errors.Is(err, schemas.ErrHeadersCredentialNotFound) {
			logger.Warn("%s connect could not read the stored header keys: %s=%s err=%v", logScope, target.Kind, target.ID, err)
		}
		return missing
	}
	if cred == nil {
		return missing
	}
	// Required keys and stored keys are both canonical (lowercase, trimmed) by the write-side
	// invariant, so an exact lookup is correct.
	for _, key := range required {
		if value, ok := cred.Headers[key]; !ok || value == "" {
			missing = append(missing, key)
		}
	}
	return missing
}

// revoke hard-deletes an MCP client's per-user credential or pending flow row and any pending
// flow rows of the same identity and client (revokeSessionRow). Of the rows they can see, a caller
// revokes their own, and anyone else's only when the server lets them act on others'
// credentials; otherwise 403. A revoked credential's discovery is dropped on every node.
func (h *MCPSessionsHandler) revoke(ctx *fasthttp.RequestCtx) {
	revokeSessionRow(ctx, sessionRevoke{
		rows:          mcpSessionRows(h.store.ConfigStore),
		cache:         h.mcpCredentialCacheManager,
		logScope:      "[mcp/sessions]",
		failure:       "Failed to delete MCP session",
		loadFailure:   "Failed to load MCP session",
		notFound:      "MCP session not found",
		othersRefused: revokeOthersRefused,
		mayActOnOthers: func(ctx *fasthttp.RequestCtx) bool {
			return h.mcpManager != nil && h.mcpManager.IsMCPCredentialActionAllowedOnOthers(ctx, MCPCredentialActionRevoke)
		},
		afterCredentialRevoked: func(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) {
			evictRevokedCredentialDiscovery(ctx, h.mcpCredentialCacheManager, mode, identity, mcpClientIDOf(target))
		},
		auditEvent:    "mcp_session.revoked",
		auditResource: "mcp_session",
		auditName:     mcpSessionAuditName,
		auditSnapshot: func(kind string, target schemas.CredentialTarget, authMode string, userID, virtualKeyID *string) map[string]any {
			return auditMCPSession(kind, target.ID, authMode, userID, virtualKeyID)
		},
	}, ctx.UserValue("id"))
}

// sessionRevoke is what a revoke of a per-user credential row differs in between the routes that
// serve those rows: which kind of target's rows it may reach, its messages and its audit event.
type sessionRevoke struct {
	rows                   sessionRows
	cache                  MCPCredentialCacheManager
	logScope               string
	failure                string
	loadFailure            string
	notFound               string
	othersRefused          string
	mayActOnOthers         func(ctx *fasthttp.RequestCtx) bool
	afterCredentialRevoked func(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget)
	auditEvent             string
	auditResource          string
	auditName              func(client *tables.TableMCPClient, targetID string) string
	auditSnapshot          func(kind string, target schemas.CredentialTarget, authMode string, userID, virtualKeyID *string) map[string]any
}

// allowed reports whether the caller may revoke a row of authMode bound to rowUserID: their own
// always, anyone else's when r.mayActOnOthers says so.
func (r sessionRevoke) allowed(ctx *fasthttp.RequestCtx, authMode string, rowUserID *string) bool {
	if ownedByCaller(authMode, rowUserID, callerUserIDFromCtx(ctx)) {
		return true
	}
	return r.mayActOnOthers != nil && r.mayActOnOthers(ctx)
}

// revokeSessionRow hard-deletes the per-user credential or pending flow row id names, of the kind
// r reaches, and any pending flow rows of the same identity and target. Upstream revocation
// against the OAuth provider is NOT performed — the per-user OAuth template config doesn't carry
// a revocation endpoint, and discovery for it is not yet wired up. The provider token therefore
// remains live upstream until natural expiry. Every row kind the list returns can be revoked: a
// header credential, a pending header flow, a pending OAuth flow and an OAuth token.
//
// A row the caller cannot see, or one held for another kind of target, answers 404. Of the rows
// they can see, a caller revokes their own, and anyone else's only when r allows it; otherwise
// 403.
func revokeSessionRow(ctx *fasthttp.RequestCtx, r sessionRevoke, id any) {
	rowID, ok := id.(string)
	if !ok || rowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid session id")
		return
	}
	// Row IDs from four tables (OAuth tokens, OAuth flows, header credentials,
	// header flows) are all UUIDs. Try headers first (credential, then pending
	// flow), then OAuth flows; on miss fall through to OAuth tokens. Each
	// branch returns; only one delete runs per request. Store errors must surface as 500
	// (not be swallowed into a miss) so a DB outage doesn't manifest as
	// a misleading 404 from the OAuth fallback.
	headerCred, headerCredErr := r.rows.headerCredential(ctx, rowID)
	if headerCredErr != nil {
		logger.Error("%s load header credential failed: id=%s err=%v", r.logScope, rowID, headerCredErr)
		SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
		return
	}
	if headerCred != nil {
		if !r.allowed(ctx, headerCred.AuthMode, headerCred.UserID) {
			SendError(ctx, fasthttp.StatusForbidden, r.othersRefused)
			return
		}
		// Drop pending submission flow rows for the same binding BEFORE
		// the credential. If a flow finishes (submit lands) after the
		// credential is gone, the upsert would mint a fresh credential and
		// undo the revoke — same race protection as the OAuth revoke path.
		credMode := schemas.MCPAuthMode(headerCred.AuthMode)
		credIdentity := bindingIdentity(credMode, headerCred.UserID, headerCred.VirtualKeyID, headerCred.SessionID)
		if credIdentity != "" {
			if delErr := r.rows.store.DeleteMCPPerUserHeaderFlowsByModeIdentityAndTarget(ctx, credMode, credIdentity, headerCred.Target()); delErr != nil {
				logger.Error("%s clearing header flow rows failed: cred=%s err=%v", r.logScope, rowID, delErr)
				SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
				return
			}
		}
		if err := r.rows.store.DeleteMCPPerUserHeaderCredential(ctx, headerCred.ID); err != nil {
			logger.Error("%s delete header credential failed: id=%s err=%v", r.logScope, rowID, err)
			SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
			return
		}
		r.cache.EvictMCPHeaderCredentialCacheByID(ctx, headerCred.ID)
		if r.afterCredentialRevoked != nil {
			r.afterCredentialRevoked(ctx, credMode, credIdentity, headerCred.Target())
		}
		logger.Debug("%s revoked header credential: id=%s target=%s mode=%s", r.logScope, rowID, headerCred.TargetID, headerCred.AuthMode)
		lib.RecordAuditChange(ctx, r.auditEvent, r.auditResource, headerCred.ID, r.auditName(headerCred.MCPClient, headerCred.TargetID), r.auditSnapshot("header_credential", headerCred.Target(), headerCred.AuthMode, headerCred.UserID, headerCred.VirtualKeyID), nil)
		ctx.SetStatusCode(fasthttp.StatusNoContent)
		return
	}
	headerFlow, headerFlowErr := r.rows.headerFlow(ctx, rowID)
	if headerFlowErr != nil {
		logger.Error("%s load header flow failed: id=%s err=%v", r.logScope, rowID, headerFlowErr)
		SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
		return
	}
	if headerFlow != nil {
		if !r.allowed(ctx, headerFlow.FlowMode, headerFlow.UserID) {
			SendError(ctx, fasthttp.StatusForbidden, r.othersRefused)
			return
		}
		if err := r.rows.store.DeleteMCPPerUserHeaderFlow(ctx, headerFlow.ID); err != nil {
			logger.Error("%s delete header flow failed: id=%s err=%v", r.logScope, rowID, err)
			SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
			return
		}
		logger.Debug("%s revoked header flow: id=%s target=%s mode=%s", r.logScope, rowID, headerFlow.TargetID, headerFlow.FlowMode)
		lib.RecordAuditChange(ctx, r.auditEvent, r.auditResource, headerFlow.ID, r.auditName(headerFlow.MCPClient, headerFlow.TargetID), r.auditSnapshot("header_flow", headerFlow.Target(), headerFlow.FlowMode, headerFlow.UserID, headerFlow.VirtualKeyID), nil)
		ctx.SetStatusCode(fasthttp.StatusNoContent)
		return
	}
	// A pending OAuth flow is listed beside the tokens. Deleting its row is the
	// whole revoke: the callback then finds no flow for its state, so no token is
	// minted. The lookup never returns an admin-mode flow, the same visibility the
	// token lookup below has.
	oauthFlow, oauthFlowErr := r.rows.oauthFlow(ctx, rowID)
	if oauthFlowErr != nil {
		logger.Error("%s load oauth flow failed: id=%s err=%v", r.logScope, rowID, oauthFlowErr)
		SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
		return
	}
	if oauthFlow != nil {
		if !r.allowed(ctx, oauthFlow.FlowMode, oauthFlow.UserID) {
			SendError(ctx, fasthttp.StatusForbidden, r.othersRefused)
			return
		}
		if err := r.rows.store.DeleteOauthUserSession(ctx, oauthFlow.ID); err != nil {
			logger.Error("%s delete oauth flow failed: id=%s err=%v", r.logScope, rowID, err)
			SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
			return
		}
		logger.Debug("%s revoked oauth flow: id=%s target=%s mode=%s", r.logScope, rowID, oauthFlow.TargetID, oauthFlow.FlowMode)
		lib.RecordAuditChange(ctx, r.auditEvent, r.auditResource, oauthFlow.ID, r.auditName(oauthFlow.MCPClient, oauthFlow.TargetID), r.auditSnapshot("oauth_flow", oauthFlow.Target(), oauthFlow.FlowMode, oauthFlow.UserID, oauthFlow.VirtualKeyID), nil)
		ctx.SetStatusCode(fasthttp.StatusNoContent)
		return
	}
	tok, err := r.rows.oauthToken(ctx, rowID)
	if err != nil {
		logger.Error("%s load row failed: token=%s err=%v", r.logScope, rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, r.loadFailure)
		return
	}
	if tok == nil {
		SendError(ctx, fasthttp.StatusNotFound, r.notFound)
		return
	}
	if !r.allowed(ctx, tok.AuthMode, tok.UserID) {
		SendError(ctx, fasthttp.StatusForbidden, r.othersRefused)
		return
	}
	// Delete pending flow rows BEFORE the token row. If a flow finishes
	// upstream and lands on /api/oauth/callback after a successful revoke,
	// CompleteUserOAuthFlow would mint a brand-new token for the same
	// binding — the revoke would be effectively undone. Dropping flows
	// first closes that window; if this step fails we bail without
	// touching the token, so the caller retries cleanly.
	rowMode, rowIdentity := identityFromTokenRow(tok)
	if rowIdentity != "" {
		if delErr := r.rows.store.DeleteOauthUserSessionsByModeIdentityAndTarget(ctx, rowMode, rowIdentity, tok.Target()); delErr != nil {
			logger.Error("%s clearing flow rows failed: token=%s err=%v", r.logScope, rowID, delErr)
			SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
			return
		}
	}
	if err := r.rows.store.DeleteOauthUserToken(ctx, tok.ID); err != nil {
		logger.Error("%s delete row failed: token=%s err=%v", r.logScope, rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, r.failure)
		return
	}
	r.cache.EvictOauthTokenCacheByID(ctx, tok.ID)
	if r.afterCredentialRevoked != nil {
		r.afterCredentialRevoked(ctx, rowMode, rowIdentity, tok.Target())
	}
	logger.Debug("%s revoked: token=%s target=%s mode=%s", r.logScope, rowID, tok.TargetID, tok.AuthMode)
	lib.RecordAuditChange(ctx, r.auditEvent, r.auditResource, tok.ID, r.auditName(tok.MCPClient, tok.TargetID), r.auditSnapshot("oauth_token", tok.Target(), tok.AuthMode, tok.UserID, tok.VirtualKeyID), nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// mcpFlowDetailResponse is the wire shape for GET /api/oauth/per-user/flows/{id}.
type mcpFlowDetailResponse struct {
	ID            string             `json:"id"`
	FlowMode      string             `json:"flow_mode"`
	Status        string             `json:"status"`
	MCPClient     *mcpClientSummary  `json:"mcp_client,omitempty"`
	OauthConfigID string             `json:"oauth_config_id"`
	UserID        *string            `json:"user_id,omitempty"`
	User          *userSummary       `json:"user,omitempty"`
	VirtualKey    *virtualKeySummary `json:"virtual_key,omitempty"`
	SessionID     *string            `json:"session_id,omitempty"`
	ExpiresAt     string             `json:"expires_at"`
	CreatedAt     string             `json:"created_at"`
	// HasActiveToken is true when an active token already exists for the
	// flow's (mode, identity, mcp_client) binding. A pending flow with this
	// set means the user re-initiated OAuth (or a stale caller did) on a
	// binding that already has a working token — the auth page should treat
	// it as "no auth needed" rather than prompting the user.
	HasActiveToken bool `json:"has_active_token"`
}

// flowDetail returns the pending flow row's metadata so the frontend sessions
// auth page can render a "you're about to authenticate X" view.
//
// Permission model: the caller's identity must match the row's identity column
// for the row's flow_mode. Enforced at the configstore layer via DAC scope.
func (h *MCPSessionsHandler) flowDetail(ctx *fasthttp.RequestCtx) {
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || flowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return
	}

	flow, err := h.loadAuthorizedFlow(ctx, flowID)
	if err != nil {
		_ = err
		return
	}
	if !canAccessUserFlow(flow.FlowMode, flow.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "This authentication link is bound to a different user.")
		return
	}
	resp := mcpFlowDetailResponse{
		ID:            flow.ID,
		FlowMode:      flow.FlowMode,
		Status:        flow.Status,
		OauthConfigID: flow.OauthConfigID,
		UserID:        flow.UserID,
		ExpiresAt:     flow.ExpiresAt.UTC().Format(rfc3339Nano),
		CreatedAt:     flow.CreatedAt.UTC().Format(rfc3339Nano),
	}
	if flow.MCPClient != nil {
		resp.MCPClient = &mcpClientSummary{ClientID: flow.MCPClient.ClientID, Name: flow.MCPClient.Name}
	} else if mcpClientID := mcpClientIDOf(flow.Target()); mcpClientID != "" {
		resp.MCPClient = &mcpClientSummary{ClientID: mcpClientID}
	}
	if flow.VirtualKey != nil {
		resp.VirtualKey = &virtualKeySummary{ID: flow.VirtualKey.ID, Name: flow.VirtualKey.Name}
	} else if flow.VirtualKeyID != nil {
		resp.VirtualKey = &virtualKeySummary{ID: *flow.VirtualKeyID}
	}
	if flow.User != nil {
		resp.User = &userSummary{ID: flow.User.ID, Name: flow.User.Name}
	}
	if flow.FlowMode == string(schemas.MCPAuthModeSession) && flow.SessionID != "" {
		sid := flow.SessionID
		resp.SessionID = &sid
	}
	resp.HasActiveToken = oauthFlowHasActiveToken(ctx, h.store.ConfigStore, flow)
	SendJSON(ctx, resp)
}

// oauthFlowHasActiveToken reports whether an active token already exists for the flow's binding.
// A pending flow on top of a working token means OAuth was re-initiated for some reason; the auth
// page should display this as "already authenticated" rather than prompt the user to
// authenticate again.
func oauthFlowHasActiveToken(ctx context.Context, store configstore.ConfigStore, flow *tables.TableMCPOauthFlow) bool {
	flowMode := schemas.MCPAuthMode(flow.FlowMode)
	if flowMode == "" {
		return false
	}
	identity := bindingIdentity(flowMode, flow.UserID, flow.VirtualKeyID, flow.SessionID)
	if identity == "" {
		return false
	}
	tok, lookupErr := store.GetOauthUserTokenByMode(ctx, flowMode, identity, flow.Target())
	return lookupErr == nil && tok != nil
}

// flowStart reconstructs the upstream provider authorize URL for a pending
// flow and returns it. The frontend redirects the browser to that URL; the
// user completes upstream auth; upstream redirects back to /api/oauth/callback
// which calls CompleteUserOAuthFlow.
func (h *MCPSessionsHandler) flowStart(ctx *fasthttp.RequestCtx) {
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || flowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return
	}
	flow, err := h.loadAuthorizedFlow(ctx, flowID)
	if err != nil {
		_ = err
		return
	}
	if !canAccessUserFlow(flow.FlowMode, flow.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "This authentication link is bound to a different user.")
		return
	}
	sendUpstreamAuthorizeURL(ctx, h.store, flowID, "[mcp/sessions]")
}

// sendUpstreamAuthorizeURL answers the upstream provider authorize URL of the pending flow
// flowID, which the caller has already loaded and checked: a stale flow answers 410.
func sendUpstreamAuthorizeURL(ctx *fasthttp.RequestCtx, store *lib.Config, flowID, logScope string) {
	if store.OAuthProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
		return
	}
	upstreamURL, err := store.OAuthProvider.BuildUpstreamAuthorizeURL(ctx, flowID)
	if err != nil {
		// Stale flow state is a client-recoverable condition (restart the auth
		// flow), not an outage. Map it to a 4xx so the frontend can show
		// "expired / restart auth" instead of a generic error.
		switch {
		case errors.Is(err, schemas.ErrOAuth2FlowExpired),
			errors.Is(err, schemas.ErrOAuth2FlowNotPending),
			errors.Is(err, schemas.ErrOAuth2NotPerUserSession):
			logger.Debug("%s flow start refused (stale): flow=%s err=%v", logScope, flowID, err)
			SendError(ctx, fasthttp.StatusGone, "OAuth flow is no longer pending; restart authentication")
			return
		}
		logger.Error("%s flow start failed: flow=%s err=%v", logScope, flowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to build upstream authorize URL")
		return
	}
	SendJSON(ctx, map[string]any{"authorize_url": upstreamURL})
}

// loadAuthorizedFlow looks up the pending flow row. Visibility is enforced
// at the enterprise configstore layer via DAC scope on
// GetOauthUserSessionByID: if the caller is not allowed to see this row,
// the store returns (nil, nil) and we surface 404. Writes the appropriate
// HTTP error response and returns a sentinel error on failure.
func (h *MCPSessionsHandler) loadAuthorizedFlow(ctx *fasthttp.RequestCtx, flowID string) (*tables.TableMCPOauthFlow, error) {
	return loadSessionFlow(ctx, mcpSessionRows(h.store.ConfigStore), flowID, "[mcp/sessions]")
}

// loadSessionFlow loads the OAuth flow flowID of the kind rows reaches, writing the 404 or 500
// answer and returning an error when there is none to serve.
func loadSessionFlow(ctx *fasthttp.RequestCtx, rows sessionRows, flowID, logScope string) (*tables.TableMCPOauthFlow, error) {
	flow, err := rows.oauthFlow(ctx, flowID)
	if err != nil {
		logger.Error("%s load flow failed: flow=%s err=%v", logScope, flowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load OAuth flow")
		return nil, err
	}
	if flow == nil {
		SendError(ctx, fasthttp.StatusNotFound, "OAuth flow not found")
		return nil, errNotFound
	}
	return flow, nil
}

// identityFromTokenRow returns the (mode, identity) pair recorded on the row.
// Inverse of the mode/identity routing used when creating the row; the row's
// AuthMode column is the source of truth for which identity column is keyed.
func identityFromTokenRow(tok *tables.TableMCPOauthToken) (schemas.MCPAuthMode, string) {
	switch schemas.MCPAuthMode(tok.AuthMode) {
	case schemas.MCPAuthModeUser:
		if tok.UserID != nil {
			return schemas.MCPAuthModeUser, *tok.UserID
		}
	case schemas.MCPAuthModeVK:
		if tok.VirtualKeyID != nil {
			return schemas.MCPAuthModeVK, *tok.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		return schemas.MCPAuthModeSession, tok.SessionID
	}
	return schemas.MCPAuthMode(tok.AuthMode), ""
}

// loadRowAuthorizedForCaller loads a per-user token row. Visibility is
// enforced at the enterprise configstore layer via DAC scope on
// GetOauthUserTokenByID: if the caller is not allowed to see this row, the
// store returns (nil, nil) and we surface 404 — the same "if you can see it,
// you can act on it" model used by GetVirtualKey / DeleteVirtualKey.
// GetOauthUserTokenByID also filters to auth_mode IN ('user','vk','session')
// at the store layer, so a rowID belonging to the shared credential 404s
// here rather than being readable through this per-user-scoped endpoint.
// Writes the HTTP error response on failure.
func (h *MCPSessionsHandler) loadRowAuthorizedForCaller(ctx *fasthttp.RequestCtx, rowID string) (*tables.TableMCPOauthToken, error) {
	tok, err := mcpSessionRows(h.store.ConfigStore).oauthToken(ctx, rowID)
	if err != nil {
		logger.Error("[mcp/sessions] load row failed: token=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load MCP session")
		return nil, err
	}
	if tok == nil {
		SendError(ctx, fasthttp.StatusNotFound, "MCP session not found")
		return nil, errNotFound
	}
	return tok, nil
}

// errNotFound is a sentinel so handlers can early-return without
// re-writing the HTTP response.
var errNotFound = errSentinel("not found")

type errSentinel string

func (e errSentinel) Error() string { return string(e) }

// tokenRow maps a per-user mcp_oauth_tokens row (auth_mode 'user'|'vk'|'session')
// to the wire shape.
func tokenRow(t tables.TableMCPOauthToken) mcpSessionRow {
	row := mcpSessionRow{
		ID:            t.ID,
		Kind:          "token",
		AuthKind:      "oauth",
		AuthMode:      t.AuthMode,
		UserID:        t.UserID,
		Status:        t.Status,
		CreatedAt:     t.CreatedAt.UTC().Format(rfc3339Nano),
		OauthConfigID: t.OauthConfigID,
	}
	row.MCPClient = clientSummaryOf(t.MCPClient, t.Target())
	row.target = t.Target()
	if t.VirtualKey != nil {
		row.VirtualKey = &virtualKeySummary{ID: t.VirtualKey.ID, Name: t.VirtualKey.Name}
	} else if t.VirtualKeyID != nil {
		row.VirtualKey = &virtualKeySummary{ID: *t.VirtualKeyID}
	}
	if t.User != nil {
		row.User = &userSummary{ID: t.User.ID, Name: t.User.Name}
	}
	if t.AuthMode == string(schemas.MCPAuthModeSession) && t.SessionID != "" {
		s := t.SessionID
		row.SessionID = &s
	}
	if t.ExpiresAt != nil {
		s := t.ExpiresAt.UTC().Format(rfc3339Nano)
		row.ExpiresAt = &s
	}
	if t.LastRefreshedAt != nil {
		s := t.LastRefreshedAt.UTC().Format(rfc3339Nano)
		row.LastRefreshedAt = &s
	}
	row.Scopes = parseOauthScopesJSON(t.Scopes)
	hasRefreshToken := t.RefreshToken != ""
	row.HasRefreshToken = &hasRefreshToken
	return row
}

// parseOauthScopesJSON decodes the JSON scope list stored on an oauth token
// row. The column holds a JSON array of strings, but a token issued by a
// provider that omitted the scope field is stored as "null", and rows created
// before scopes were captured may hold "". Every such shape, along with
// malformed content, decodes to nil rather than an error: the scope list is
// display-only and an unreadable one must not fail a listing.
func parseOauthScopesJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var scopes []string
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil {
		return nil
	}
	out := scopes[:0]
	for _, s := range scopes {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// flowRow maps an oauth_user_sessions (pending flow) row to the wire shape.
func flowRow(f tables.TableMCPOauthFlow) mcpSessionRow {
	exp := f.ExpiresAt.UTC().Format(rfc3339Nano)
	row := mcpSessionRow{
		ID:            f.ID,
		Kind:          "flow",
		AuthKind:      "oauth",
		AuthMode:      f.FlowMode,
		UserID:        f.UserID,
		Status:        f.Status,
		ExpiresAt:     &exp,
		CreatedAt:     f.CreatedAt.UTC().Format(rfc3339Nano),
		OauthConfigID: f.OauthConfigID,
	}
	row.MCPClient = clientSummaryOf(f.MCPClient, f.Target())
	row.target = f.Target()
	if f.VirtualKey != nil {
		row.VirtualKey = &virtualKeySummary{ID: f.VirtualKey.ID, Name: f.VirtualKey.Name}
	} else if f.VirtualKeyID != nil {
		row.VirtualKey = &virtualKeySummary{ID: *f.VirtualKeyID}
	}
	if f.User != nil {
		row.User = &userSummary{ID: f.User.ID, Name: f.User.Name}
	}
	if f.FlowMode == string(schemas.MCPAuthModeSession) && f.SessionID != "" {
		s := f.SessionID
		row.SessionID = &s
	}
	return row
}

// headerCredentialRow maps a per-user MCP header credential row to the wire
// shape. No expires_at / last_refreshed_at / oauth_config_id — those are
// OAuth-specific. updated_at is included so the UI can show "submitted Xm
// ago" / "edited Xm ago".
func headerCredentialRow(c tables.TableMCPPerUserHeaderCredential) mcpSessionRow {
	updated := c.UpdatedAt.UTC().Format(rfc3339Nano)
	row := mcpSessionRow{
		ID:        c.ID,
		Kind:      "header",
		AuthKind:  "headers",
		AuthMode:  c.AuthMode,
		UserID:    c.UserID,
		Status:    c.Status,
		CreatedAt: c.CreatedAt.UTC().Format(rfc3339Nano),
		UpdatedAt: &updated,
	}
	row.MCPClient = clientSummaryOf(c.MCPClient, c.Target())
	row.target = c.Target()
	if c.VirtualKey != nil {
		row.VirtualKey = &virtualKeySummary{ID: c.VirtualKey.ID, Name: c.VirtualKey.Name}
	} else if c.VirtualKeyID != nil {
		row.VirtualKey = &virtualKeySummary{ID: *c.VirtualKeyID}
	}
	if c.User != nil {
		row.User = &userSummary{ID: c.User.ID, Name: c.User.Name}
	}
	if c.AuthMode == string(schemas.MCPAuthModeSession) && c.SessionID != "" {
		s := c.SessionID
		row.SessionID = &s
	}
	return row
}

// headerFlowRow maps a pending per-user header submission flow row to the
// wire shape. Mirrors flowRow for OAuth — same "Pending" kind status so the
// UI renders it uniformly with OAuth pending flows.
func headerFlowRow(f tables.TableMCPPerUserHeaderFlow) mcpSessionRow {
	exp := f.ExpiresAt.UTC().Format(rfc3339Nano)
	row := mcpSessionRow{
		ID:        f.ID,
		Kind:      "flow",
		AuthKind:  "headers",
		AuthMode:  f.FlowMode,
		UserID:    f.UserID,
		Status:    f.Status,
		ExpiresAt: &exp,
		CreatedAt: f.CreatedAt.UTC().Format(rfc3339Nano),
	}
	row.MCPClient = clientSummaryOf(f.MCPClient, f.Target())
	row.target = f.Target()
	if f.VirtualKey != nil {
		row.VirtualKey = &virtualKeySummary{ID: f.VirtualKey.ID, Name: f.VirtualKey.Name}
	} else if f.VirtualKeyID != nil {
		row.VirtualKey = &virtualKeySummary{ID: *f.VirtualKeyID}
	}
	if f.User != nil {
		row.User = &userSummary{ID: f.User.ID, Name: f.User.Name}
	}
	if f.FlowMode == string(schemas.MCPAuthModeSession) && f.SessionID != "" {
		s := f.SessionID
		row.SessionID = &s
	}
	return row
}

// bindingKeyFromHeaderCredential / bindingKeyFromHeaderFlow build a comparable
// key for de-dup between credentials and their in-flight resubmission flow.
// Mirrors bindingKeyFromToken / bindingKeyFromFlow on the OAuth side.
func bindingKeyFromHeaderCredential(c tables.TableMCPPerUserHeaderCredential) sessionBindingKey {
	k := sessionBindingKey{Mode: c.AuthMode, TargetKind: c.TargetKind, TargetID: c.TargetID}
	switch schemas.MCPAuthMode(c.AuthMode) {
	case schemas.MCPAuthModeUser:
		if c.UserID != nil {
			k.Identity = *c.UserID
		}
	case schemas.MCPAuthModeVK:
		if c.VirtualKeyID != nil {
			k.Identity = *c.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		k.Identity = c.SessionID
	}
	return k
}

func bindingKeyFromHeaderFlow(f tables.TableMCPPerUserHeaderFlow) sessionBindingKey {
	k := sessionBindingKey{Mode: f.FlowMode, TargetKind: f.TargetKind, TargetID: f.TargetID}
	switch schemas.MCPAuthMode(f.FlowMode) {
	case schemas.MCPAuthModeUser:
		if f.UserID != nil {
			k.Identity = *f.UserID
		}
	case schemas.MCPAuthModeVK:
		if f.VirtualKeyID != nil {
			k.Identity = *f.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		k.Identity = f.SessionID
	}
	return k
}

const rfc3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

// auditMCPSession snapshots an MCP auth session's binding; session ids and credential material are left out.
func auditMCPSession(kind, mcpClientID, authMode string, userID, virtualKeyID *string) map[string]any {
	snap := map[string]any{
		"kind":          kind,
		"mcp_client_id": mcpClientID,
		"auth_mode":     authMode,
	}
	if userID != nil {
		snap["user_id"] = *userID
	}
	if virtualKeyID != nil {
		snap["virtual_key_id"] = *virtualKeyID
	}
	return snap
}

// mcpSessionAuditName names an MCP auth session after its MCP client, falling back to the client id.
func mcpSessionAuditName(client *tables.TableMCPClient, mcpClientID string) string {
	if client != nil && client.Name != "" {
		return client.Name
	}
	return mcpClientID
}
