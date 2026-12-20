package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// RelayCredentialAction is an action a caller takes on per-user relay credentials that are not
// their own.
type RelayCredentialAction string

const (
	// RelayCredentialActionList lists other users' and virtual keys' relay credentials.
	RelayCredentialActionList RelayCredentialAction = "list"
	// RelayCredentialActionRevoke deletes another identity's relay credential or pending sign-in.
	RelayCredentialActionRevoke RelayCredentialAction = "revoke"
)

// RelayCredentialManager decides who may connect, see and revoke per-user relay credentials.
type RelayCredentialManager interface {
	// IsRelayAllowedForUser reports whether the user may call the relay named relayName, which
	// decides whether they may connect their own credential to it.
	IsRelayAllowedForUser(ctx context.Context, relayName, userID string) bool
	// IsRelayCredentialActionAllowedOnOthers reports whether the caller of ctx may take action on
	// relay credentials that are not their own. A caller may always act on their own.
	IsRelayCredentialActionAllowedOnOthers(ctx *fasthttp.RequestCtx, action RelayCredentialAction) bool
}

// RelaySessionsHandler serves the per-user relay credential routes: the list of credentials and
// pending sign-ins, connect, revoke, and the sign-in and header submission pages a
// relay_auth_required error links to. It reads and writes the same credential rows as the MCP
// sessions routes, only those held for relays.
type RelaySessionsHandler struct {
	store        *lib.Config
	cacheManager MCPCredentialCacheManager
	relayManager RelayCredentialManager
	tempTokens   *temptoken.Service // optional: when set, a submission deletes the temp token bound to its flow
}

// NewRelaySessionsHandler creates the handler. tempTokens is optional.
func NewRelaySessionsHandler(store *lib.Config, cacheManager MCPCredentialCacheManager, relayManager RelayCredentialManager, tempTokens *temptoken.Service) *RelaySessionsHandler {
	return &RelaySessionsHandler{store: store, cacheManager: cacheManager, relayManager: relayManager, tempTokens: tempTokens}
}

// RegisterRoutes registers the relay sessions routes. They sit under their own prefix, not under
// /api/relays/{name}, so no relay name can collide with them.
func (h *RelaySessionsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/relay-sessions", lib.ChainMiddlewares(h.list, middlewares...))
	r.POST("/api/relay-sessions/connect", lib.ChainMiddlewares(h.connect, middlewares...))
	r.DELETE("/api/relay-sessions/{id}", lib.ChainMiddlewares(h.revoke, middlewares...))
	r.GET("/api/relay-sessions/oauth-flows/{id}", lib.ChainMiddlewares(h.oauthFlowDetail, middlewares...))
	r.GET("/api/relay-sessions/oauth-flows/{id}/start", lib.ChainMiddlewares(h.oauthFlowStart, middlewares...))
	r.GET("/api/relay-sessions/header-flows/{id}", lib.ChainMiddlewares(h.headerFlowDetail, middlewares...))
	r.PUT("/api/relay-sessions/header-flows/{id}", lib.ChainMiddlewares(h.headerFlowSubmit, middlewares...))
}

// rows reads relay rows only.
func (h *RelaySessionsHandler) rows() sessionRows {
	return sessionRows{store: h.store.ConfigStore, kind: schemas.CredentialTargetRelay}
}

// relaySummary names the relay a credential or flow row is held for.
type relaySummary struct {
	Name string `json:"name"`
}

// relaySessionRow is one per-user relay credential or pending sign-in on the wire.
type relaySessionRow struct {
	ID              string             `json:"id"`
	Kind            string             `json:"kind"`      // "token" | "flow" | "header"
	AuthKind        string             `json:"auth_kind"` // "oauth" | "headers"
	AuthMode        string             `json:"auth_mode"` // "user" | "vk"
	Relay           relaySummary       `json:"relay"`
	UserID          *string            `json:"user_id,omitempty"`
	User            *userSummary       `json:"user,omitempty"`
	VirtualKey      *virtualKeySummary `json:"virtual_key,omitempty"`
	Status          string             `json:"status"` // OAuth: 'active' | 'orphaned' | 'pending' | 'needs_reauth'. Headers: 'active' | 'orphaned' | 'needs_update'.
	ExpiresAt       *string            `json:"expires_at,omitempty"`
	CreatedAt       string             `json:"created_at"`
	LastRefreshedAt *string            `json:"last_refreshed_at,omitempty"`
	UpdatedAt       *string            `json:"updated_at,omitempty"`
	Scopes          []string           `json:"scopes,omitempty"`
	HasRefreshToken *bool              `json:"has_refresh_token,omitempty"`
	// OwnedByCaller marks a row bound to the calling user's own identity (user mode, their user
	// ID), which the caller manages end to end.
	OwnedByCaller bool `json:"owned_by_caller"`
}

// relaySessionRowOf is the relay wire shape of a row read from the credential tables.
func relaySessionRowOf(row mcpSessionRow) relaySessionRow {
	return relaySessionRow{
		ID:              row.ID,
		Kind:            row.Kind,
		AuthKind:        row.AuthKind,
		AuthMode:        row.AuthMode,
		Relay:           relaySummary{Name: row.target.ID},
		UserID:          row.UserID,
		User:            row.User,
		VirtualKey:      row.VirtualKey,
		Status:          row.Status,
		ExpiresAt:       row.ExpiresAt,
		CreatedAt:       row.CreatedAt,
		LastRefreshedAt: row.LastRefreshedAt,
		UpdatedAt:       row.UpdatedAt,
		Scopes:          row.Scopes,
		HasRefreshToken: row.HasRefreshToken,
		OwnedByCaller:   row.OwnedByCaller,
	}
}

type relaySessionsListResponse struct {
	Sessions   []relaySessionRow `json:"sessions"`
	Count      int               `json:"count"`
	TotalCount int               `json:"total_count"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
}

// list returns the relay credentials and pending sign-ins visible to the caller, filtered and
// paginated as the MCP sessions list is (q, status, auth_mode, kind, virtual_key_id, user_id,
// identity, limit, offset), with relay_name in place of mcp_client_id. A caller who may not list
// others' credentials sees only their own user-mode rows.
func (h *RelaySessionsHandler) list(ctx *fasthttp.RequestCtx) {
	q, ok := parseMCPSessionsListQuery(ctx)
	if !ok {
		return
	}
	q.Filters.MCPClientIDs = nil
	q.Filters.TargetKind = schemas.CredentialTargetRelay
	q.Filters.TargetIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("relay_name")))
	caller := callerUserIDFromCtx(ctx)
	rows := []mcpSessionRow{}
	if h.relayManager.IsRelayCredentialActionAllowedOnOthers(ctx, RelayCredentialActionList) || narrowToOwnRows(&q.Filters, caller) {
		var err error
		rows, err = collectSessionRows(ctx, h.store.ConfigStore, q)
		if err != nil {
			logger.Error("[relay/sessions] list failed: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to list relay sessions")
			return
		}
	}
	totalCount := len(rows)
	start := min(q.Offset, totalCount)
	end := min(start+q.Limit, totalCount)
	page := make([]relaySessionRow, 0, end-start)
	for _, row := range rows[start:end] {
		row.OwnedByCaller = ownedByCaller(row.AuthMode, row.UserID, caller)
		page = append(page, relaySessionRowOf(row))
	}
	SendJSON(ctx, relaySessionsListResponse{
		Sessions:   page,
		Count:      len(page),
		TotalCount: totalCount,
		Limit:      q.Limit,
		Offset:     q.Offset,
	})
}

// narrowToOwnRows limits filters to caller's own user-mode rows and reports whether any row can
// still match: none can for a request with no signed-in user, or one that filters to other modes
// or other users.
func narrowToOwnRows(filters *configstore.MCPSessionsFilterParams, caller string) bool {
	if caller == "" {
		return false
	}
	if len(filters.AuthModes) > 0 && !slices.Contains(filters.AuthModes, string(schemas.MCPAuthModeUser)) {
		return false
	}
	if len(filters.UserIDs) > 0 && !slices.Contains(filters.UserIDs, caller) {
		return false
	}
	filters.AuthModes = []string{string(schemas.MCPAuthModeUser)}
	filters.UserIDs = []string{caller}
	return true
}

// relaySessionConnectRequest is the body of POST /api/relay-sessions/connect.
type relaySessionConnectRequest struct {
	RelayName string `json:"relay_name"`
	Origin    string `json:"origin,omitempty"`     // "home": the OAuth callback returns to the Home page
	ReturnURL string `json:"return_url,omitempty"` // page the OAuth callback returns to: a /workspace/ path, or a URL whose origin is on mcp_oauth_return_url_allowlist
}

// connect starts the calling user's own sign-in to a relay: the first one, or a fresh one in
// place of a pending, expired or rejected credential. It needs a signed-in user allowed to call
// the relay (RelayCredentialManager.IsRelayAllowedForUser); a relay they may not call answers 404
// as if it did not exist.
//
// per_user_oauth: starts or reuses the user's pending flow and answers the provider's authorize
// URL, for the browser to open directly. per_user_headers: starts a submission flow and answers
// its ID and the header names to submit, for PUT /api/relay-sessions/header-flows/{id}.
func (h *RelaySessionsHandler) connect(ctx *fasthttp.RequestCtx) {
	var req relaySessionConnectRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || strings.TrimSpace(req.RelayName) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "relay_name is required")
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
		SendError(ctx, fasthttp.StatusForbidden, "Connecting to a relay needs a signed-in user.")
		return
	}
	if !h.relayManager.IsRelayAllowedForUser(ctx, req.RelayName, userID) {
		SendError(ctx, fasthttp.StatusNotFound, "Relay not found")
		return
	}
	cfg, err := h.store.ConfigStore.GetRelay(ctx, req.RelayName)
	if errors.Is(err, configstore.ErrNotFound) || (err == nil && cfg == nil) {
		SendError(ctx, fasthttp.StatusNotFound, "Relay not found")
		return
	}
	if err != nil {
		logger.Error("[relay/sessions] connect could not load relay %s: %v", req.RelayName, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load relay")
		return
	}
	bfCtx, cancel := lib.ConvertToBifrostContext(ctx, h.store)
	defer cancel()
	target := cfg.CredentialTarget()
	switch cfg.AuthType() {
	case schemas.RelayAuthPerUserOAuth:
		if h.store.OAuthProvider == nil {
			SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
			return
		}
		if target.OauthConfigID == "" {
			SendError(ctx, fasthttp.StatusConflict, "This relay has no registered OAuth client yet.")
			return
		}
		flowID, authorizeURL, ok := startUserSignIn(ctx, bfCtx, h.store, userID, target, req.Origin, returnURL, "[relay/sessions]")
		if !ok {
			return
		}
		lib.RecordAuditChange(ctx, "relay_session.connect_started", "relay_session", flowID, target.Name, nil, auditRelaySession("oauth_flow", target.ID, string(schemas.MCPAuthModeUser), &userID, nil))
		SendJSON(ctx, map[string]any{
			"kind":          "oauth",
			"flow_id":       flowID,
			"authorize_url": authorizeURL,
		})
	case schemas.RelayAuthPerUserHeaders:
		flowID, ok := startUserHeaderSubmission(ctx, bfCtx, h.store, userID, target, "[relay/sessions]")
		if !ok {
			return
		}
		lib.RecordAuditChange(ctx, "relay_session.connect_started", "relay_session", flowID, target.Name, nil, auditRelaySession("header_flow", target.ID, string(schemas.MCPAuthModeUser), &userID, nil))
		keys := target.PerUserHeaderKeys
		if keys == nil {
			keys = []string{}
		}
		SendJSON(ctx, map[string]any{
			"kind":                 "headers",
			"flow_id":              flowID,
			"required_header_keys": keys,
			"missing_header_keys":  missingCallerHeaderKeys(bfCtx, h.store.MCPHeadersProvider, userID, target, keys, "[relay/sessions]"),
		})
	default:
		SendError(ctx, fasthttp.StatusConflict, "This relay does not take your own credentials.")
	}
}

// revoke hard-deletes a relay credential or pending sign-in and any pending flow rows of the same
// identity and relay (revokeSessionRow). A caller revokes their own rows, and anyone else's only
// when the server lets them act on others' relay credentials; otherwise 403.
func (h *RelaySessionsHandler) revoke(ctx *fasthttp.RequestCtx) {
	revokeSessionRow(ctx, sessionRevoke{
		rows:          h.rows(),
		cache:         h.cacheManager,
		logScope:      "[relay/sessions]",
		failure:       "Failed to delete relay session",
		loadFailure:   "Failed to load relay session",
		notFound:      "Relay session not found",
		othersRefused: "You can only revoke your own relay sessions.",
		mayActOnOthers: func(ctx *fasthttp.RequestCtx) bool {
			return h.relayManager.IsRelayCredentialActionAllowedOnOthers(ctx, RelayCredentialActionRevoke)
		},
		auditEvent:    "relay_session.revoked",
		auditResource: "relay_session",
		auditName: func(_ *tables.TableMCPClient, relayName string) string {
			return relayName
		},
		auditSnapshot: func(kind string, target schemas.CredentialTarget, authMode string, userID, virtualKeyID *string) map[string]any {
			return auditRelaySession(kind, target.ID, authMode, userID, virtualKeyID)
		},
	}, ctx.UserValue("id"))
}

// relayOAuthFlowDetailResponse is the wire shape of GET /api/relay-sessions/oauth-flows/{id}.
type relayOAuthFlowDetailResponse struct {
	ID         string             `json:"id"`
	FlowMode   string             `json:"flow_mode"`
	Status     string             `json:"status"`
	Relay      relaySummary       `json:"relay"`
	UserID     *string            `json:"user_id,omitempty"`
	User       *userSummary       `json:"user,omitempty"`
	VirtualKey *virtualKeySummary `json:"virtual_key,omitempty"`
	ExpiresAt  string             `json:"expires_at"`
	CreatedAt  string             `json:"created_at"`
	// HasActiveToken is true when the flow's identity already holds an active token for the
	// relay, for the page to say no sign-in is needed.
	HasActiveToken bool `json:"has_active_token"`
}

// oauthFlowDetail returns a pending relay sign-in for the sign-in page. A dashboard session the
// row is visible to, or the relay_auth temp token bound to the flow, reaches it; a user-mode flow
// only its own user.
func (h *RelaySessionsHandler) oauthFlowDetail(ctx *fasthttp.RequestCtx) {
	flow, ok := h.loadOAuthFlow(ctx)
	if !ok {
		return
	}
	resp := relayOAuthFlowDetailResponse{
		ID:             flow.ID,
		FlowMode:       flow.FlowMode,
		Status:         flow.Status,
		Relay:          relaySummary{Name: flow.TargetID},
		UserID:         flow.UserID,
		VirtualKey:     virtualKeySummaryOf(flow.VirtualKey, flow.VirtualKeyID),
		ExpiresAt:      flow.ExpiresAt.UTC().Format(rfc3339Nano),
		CreatedAt:      flow.CreatedAt.UTC().Format(rfc3339Nano),
		HasActiveToken: oauthFlowHasActiveToken(ctx, h.store.ConfigStore, flow),
	}
	if flow.User != nil {
		resp.User = &userSummary{ID: flow.User.ID, Name: flow.User.Name}
	}
	SendJSON(ctx, resp)
}

// oauthFlowStart answers the provider authorize URL of a pending relay sign-in, for the page to
// send the browser to. The provider redirects back to /api/oauth/callback.
func (h *RelaySessionsHandler) oauthFlowStart(ctx *fasthttp.RequestCtx) {
	flow, ok := h.loadOAuthFlow(ctx)
	if !ok {
		return
	}
	sendUpstreamAuthorizeURL(ctx, h.store, flow.ID, "[relay/sessions]")
}

// loadOAuthFlow loads the relay sign-in the path names for a caller allowed to complete it. On
// failure it has written the answer and returns false.
func (h *RelaySessionsHandler) loadOAuthFlow(ctx *fasthttp.RequestCtx) (*tables.TableMCPOauthFlow, bool) {
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || flowID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return nil, false
	}
	flow, err := loadSessionFlow(ctx, h.rows(), flowID, "[relay/sessions]")
	if err != nil {
		return nil, false
	}
	if !canAccessUserFlow(flow.FlowMode, flow.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "This authentication link is bound to a different user.")
		return nil, false
	}
	return flow, true
}

// relayHeadersFlowDetailResponse is the wire shape of GET /api/relay-sessions/header-flows/{id}.
type relayHeadersFlowDetailResponse struct {
	ID                  string             `json:"id"`
	FlowMode            string             `json:"flow_mode"`
	Status              string             `json:"status"`
	Relay               relaySummary       `json:"relay"`
	UserID              *string            `json:"user_id,omitempty"`
	User                *userSummary       `json:"user,omitempty"`
	VirtualKey          *virtualKeySummary `json:"virtual_key,omitempty"`
	ExpiresAt           string             `json:"expires_at"`
	CreatedAt           string             `json:"created_at"`
	RequiredHeaderKeys  []string           `json:"required_header_keys"`
	SubmittedKeys       []string           `json:"submitted_keys,omitempty"` // names of the keys the active credential already holds, never values
	HasActiveCredential bool               `json:"has_active_credential"`
}

// headerFlowDetail returns a pending relay header submission for the submission page: the header
// names the relay declares and which ones the caller already submitted. Reached as
// oauthFlowDetail is, with the relay_headers_auth temp token.
func (h *RelaySessionsHandler) headerFlowDetail(ctx *fasthttp.RequestCtx) {
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(flowID) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return
	}
	flow, err := h.rows().headerFlow(ctx, flowID)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to load flow: %v", err))
		return
	}
	if flow == nil {
		SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
		return
	}
	if !canAccessUserFlow(flow.FlowMode, flow.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "This submission link is bound to a different user.")
		return
	}
	required, ok := h.declaredHeaderKeys(ctx, flow.TargetID)
	if !ok {
		return
	}
	resp := relayHeadersFlowDetailResponse{
		ID:                 flow.ID,
		FlowMode:           flow.FlowMode,
		Status:             flow.Status,
		Relay:              relaySummary{Name: flow.TargetID},
		UserID:             flow.UserID,
		VirtualKey:         virtualKeySummaryOf(flow.VirtualKey, flow.VirtualKeyID),
		ExpiresAt:          flow.ExpiresAt.UTC().Format(rfc3339Nano),
		CreatedAt:          flow.CreatedAt.UTC().Format(rfc3339Nano),
		RequiredHeaderKeys: required,
	}
	if flow.User != nil {
		resp.User = &userSummary{ID: flow.User.ID, Name: flow.User.Name}
	}
	resp.HasActiveCredential, resp.SubmittedKeys = storedHeaderCredential(ctx, h.store.MCPHeadersProvider, flow)
	SendJSON(ctx, resp)
}

// headerFlowSubmit stores the caller's values for a pending relay header submission, checked
// against the header names the relay declares, and consumes the flow. Nothing is dialed: the
// relay sends the values on the caller's next call.
func (h *RelaySessionsHandler) headerFlowSubmit(ctx *fasthttp.RequestCtx) {
	if h.store.MCPHeadersProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "per-user headers credential provider is not configured")
		return
	}
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(flowID) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return
	}
	var req flowSubmitRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	flow, ok := loadSubmittableHeaderFlow(ctx, h.rows(), flowID)
	if !ok {
		return
	}
	required, ok := h.declaredHeaderKeys(ctx, flow.TargetID)
	if !ok {
		return
	}
	filtered, ok := submittedHeaderValues(ctx, h.store.MCPHeadersProvider, flow, required, req.Headers)
	if !ok {
		return
	}
	cred, ok := completeHeaderFlow(ctx, h.store.MCPHeadersProvider, flow, filtered)
	if !ok {
		return
	}
	deleteHeaderFlowTempToken(ctx, h.tempTokens, temptoken.RelayHeadersAuthScopeName, flow.ID, "[relay/sessions]")
	snapshot := auditRelaySession("header_credential", cred.Target.ID, string(cred.AuthMode), cred.UserID, cred.VirtualKeyID)
	snapshot["header_keys"] = sortedKeys(cred.Headers)
	lib.RecordAuditChange(ctx, "relay_header_credential.submitted", "relay_header_credential", cred.ID, cred.Target.ID, nil, snapshot)
	SendJSON(ctx, map[string]any{
		"status":        "success",
		"credential_id": cred.ID,
		"updated_at":    cred.UpdatedAt,
	})
}

// declaredHeaderKeys is the header names the per_user_headers relay named declares. A relay that
// is gone or takes per-user headers no more answers 404, since its flow can no longer complete;
// on any failure the answer is written and it returns false.
func (h *RelaySessionsHandler) declaredHeaderKeys(ctx *fasthttp.RequestCtx, relayName string) ([]string, bool) {
	cfg, err := h.store.ConfigStore.GetRelay(ctx, relayName)
	if errors.Is(err, configstore.ErrNotFound) || (err == nil && (cfg == nil || cfg.AuthType() != schemas.RelayAuthPerUserHeaders)) {
		SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
		return nil, false
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to load relay: %v", err))
		return nil, false
	}
	keys := cfg.CredentialTarget().PerUserHeaderKeys
	if keys == nil {
		keys = []string{}
	}
	return keys, true
}

// virtualKeySummaryOf names a row's virtual key: the preloaded key, or only its ID when the key
// row is gone.
func virtualKeySummaryOf(vk *tables.TableVirtualKey, virtualKeyID *string) *virtualKeySummary {
	if vk != nil {
		return &virtualKeySummary{ID: vk.ID, Name: vk.Name}
	}
	if virtualKeyID != nil {
		return &virtualKeySummary{ID: *virtualKeyID}
	}
	return nil
}

// auditRelaySession snapshots a relay credential row's binding for an audit event; it never holds
// a token or a header value.
func auditRelaySession(kind, relayName, authMode string, userID, virtualKeyID *string) map[string]any {
	snap := map[string]any{
		"kind":       kind,
		"relay_name": relayName,
		"auth_mode":  authMode,
	}
	if userID != nil {
		snap["user_id"] = *userID
	}
	if virtualKeyID != nil {
		snap["virtual_key_id"] = *virtualKeyID
	}
	return snap
}
