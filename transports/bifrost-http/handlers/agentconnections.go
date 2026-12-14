package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// AgentConnectionAccess decides who may connect to an agent and act on
// another user's agent connection.
type AgentConnectionAccess interface {
	IsAgentAllowedForUser(ctx context.Context, agentName, userID string) bool
	IsAgentConnectionActionAllowedOnOthers(ctx *fasthttp.RequestCtx) bool
}

// AgentConnectionsHandler serves the per-user OAuth connections callers hold
// to per_user_oauth agents: listing, connecting, reconnecting and revoking
// them, and re-registering an agent's OAuth client.
type AgentConnectionsHandler struct {
	runtime *agent.Manager
	manager AgentManager
	access  AgentConnectionAccess
	cache   OAuthTokenCacheEvictor
	config  *lib.Config
}

// NewAgentConnectionsHandler builds the handler. runtime, manager, access, cache and config (with
// its config store) are required.
func NewAgentConnectionsHandler(runtime *agent.Manager, manager AgentManager, access AgentConnectionAccess, cache OAuthTokenCacheEvictor, config *lib.Config) (*AgentConnectionsHandler, error) {
	if runtime == nil {
		return nil, MissingDependency("agent connections", "runtime")
	}
	if manager == nil {
		return nil, MissingDependency("agent connections", "manager")
	}
	if access == nil {
		return nil, MissingDependency("agent connections", "access")
	}
	if cache == nil {
		return nil, MissingDependency("agent connections", "cache")
	}
	if config == nil {
		return nil, MissingDependency("agent connections", "config")
	}
	if config.ConfigStore == nil {
		return nil, MissingDependency("agent connections", "config.ConfigStore")
	}
	return &AgentConnectionsHandler{runtime: runtime, manager: manager, access: access, cache: cache, config: config}, nil
}

// RegisterRoutes registers the agent connection routes.
func (h *AgentConnectionsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/agents/connections", lib.ChainMiddlewares(h.list, middlewares...))
	r.POST("/api/agents/connections/connect", lib.ChainMiddlewares(h.connect, middlewares...))
	r.POST("/api/agents/connections/{id}/reauth", lib.ChainMiddlewares(h.reauth, middlewares...))
	r.DELETE("/api/agents/connections/{id}", lib.ChainMiddlewares(h.revoke, middlewares...))
	r.POST("/api/agents/{name}/oauth/reregister", lib.ChainMiddlewares(h.reregister, middlewares...))
}

// agentConnectionRow is one connection, or one sign-in in progress for a
// binding that has no connection yet, in GET /api/agents/connections.
type agentConnectionRow struct {
	ID              string             `json:"id"`
	Kind            string             `json:"kind"` // "connection" or "sign_in"
	AgentName       string             `json:"agent_name"`
	AuthMode        string             `json:"auth_mode"`
	UserID          *string            `json:"user_id,omitempty"`
	User            *userSummary       `json:"user,omitempty"`
	VirtualKey      *virtualKeySummary `json:"virtual_key,omitempty"`
	Status          string             `json:"status"`
	StatusReason    string             `json:"status_reason,omitempty"`
	Scopes          []string           `json:"scopes,omitempty"`
	ExpiresAt       *string            `json:"expires_at,omitempty"`
	LastRefreshedAt *string            `json:"last_refreshed_at,omitempty"`
	CreatedAt       string             `json:"created_at"`
	CanReconnect    bool               `json:"can_reconnect"`
	CanRevoke       bool               `json:"can_revoke"`
	created         time.Time
}

// agentConnectionsListResponse is the GET /api/agents/connections answer.
type agentConnectionsListResponse struct {
	Connections []agentConnectionRow `json:"connections"`
	Total       int                  `json:"total"`
	Limit       int                  `json:"limit"`
	Offset      int                  `json:"offset"`
}

const (
	agentConnectionsDefaultLimit = 50
	agentConnectionsMaxLimit     = 200
)

// list answers the connections the caller can see, filtered by agent, owner
// mode, user, virtual key and status (each repeatable or comma-separated),
// newest first, paged by limit and offset.
func (h *AgentConnectionsHandler) list(ctx *fasthttp.RequestCtx) {
	args := ctx.QueryArgs()
	values := func(name string) []string {
		var out []string
		for _, raw := range args.PeekMulti(name) {
			for _, value := range strings.Split(string(raw), ",") {
				if value = strings.TrimSpace(value); value != "" {
					out = append(out, value)
				}
			}
		}
		return out
	}
	filter := configstore.AgentOauthConnectionsFilter{
		AgentNames:    values("agent"),
		AuthModes:     values("auth_mode"),
		UserIDs:       values("user_id"),
		VirtualKeyIDs: values("virtual_key_id"),
		Statuses:      values("status"),
	}
	for _, mode := range filter.AuthModes {
		if mode != string(schemas.MCPAuthModeUser) && mode != string(schemas.MCPAuthModeVK) {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Unknown auth_mode %q: agent connections belong to a user or a virtual key", mode))
			return
		}
	}
	limit, offset, ok := agentConnectionsPage(ctx)
	if !ok {
		return
	}
	tokens, flows, err := h.config.ConfigStore.ListAgentOauthConnections(ctx, filter)
	if err != nil {
		logger.Error("[agents/connections] list failed: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to list agent connections")
		return
	}
	callerUserID := callerUserIDFromCtx(ctx)
	othersAllowed := h.access.IsAgentConnectionActionAllowedOnOthers(ctx)
	rows := make([]agentConnectionRow, 0, len(tokens)+len(flows))
	for _, token := range tokens {
		rows = append(rows, agentTokenRow(token, callerUserID, othersAllowed))
	}
	for _, flow := range flows {
		rows = append(rows, agentFlowRow(flow, callerUserID, othersAllowed))
	}
	// Both lists are newest first; merge them into one order.
	slices.SortStableFunc(rows, func(a, b agentConnectionRow) int { return b.created.Compare(a.created) })
	total := len(rows)
	end := min(offset+limit, total)
	page := []agentConnectionRow{}
	if offset < total {
		page = rows[offset:end]
	}
	SendJSON(ctx, agentConnectionsListResponse{Connections: page, Total: total, Limit: limit, Offset: offset})
}

// agentConnectionsPage reads limit and offset, answering 400 when either is invalid.
func agentConnectionsPage(ctx *fasthttp.RequestCtx) (int, int, bool) {
	limit, offset := agentConnectionsDefaultLimit, 0
	if raw := string(ctx.QueryArgs().Peek("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > agentConnectionsMaxLimit {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", agentConnectionsMaxLimit))
			return 0, 0, false
		}
		limit = value
	}
	if raw := string(ctx.QueryArgs().Peek("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "offset must be zero or more")
			return 0, 0, false
		}
		offset = value
	}
	return limit, offset, true
}

// agentTokenRow is a connection's row. A user reconnects only their own
// connection; a virtual key's is reconnected by whoever can see it, as an MCP
// virtual key's credential is.
func agentTokenRow(token tables.TableMCPOauthToken, callerUserID string, othersAllowed bool) agentConnectionRow {
	row := agentConnectionRow{
		ID:           token.ID,
		Kind:         "connection",
		AgentName:    token.AgentName,
		AuthMode:     token.AuthMode,
		UserID:       token.UserID,
		Status:       token.Status,
		StatusReason: token.StatusReason,
		Scopes:       parseOauthScopesJSON(token.Scopes),
		CreatedAt:    token.CreatedAt.UTC().Format(rfc3339Nano),
		created:      token.CreatedAt,
		CanReconnect: canAccessUserFlow(token.AuthMode, token.UserID, callerUserID),
		CanRevoke:    othersAllowed || ownedByCaller(token.AuthMode, token.UserID, callerUserID),
	}
	row.VirtualKey = virtualKeySummaryOf(token.VirtualKey, token.VirtualKeyID)
	if token.User != nil {
		row.User = &userSummary{ID: token.User.ID, Name: token.User.Name}
	}
	if token.ExpiresAt != nil {
		value := token.ExpiresAt.UTC().Format(rfc3339Nano)
		row.ExpiresAt = &value
	}
	if token.LastRefreshedAt != nil {
		value := token.LastRefreshedAt.UTC().Format(rfc3339Nano)
		row.LastRefreshedAt = &value
	}
	return row
}

// agentFlowRow is the row of a sign-in in progress; finishing it is the way
// to reconnect, so it is never reconnected itself.
func agentFlowRow(flow tables.TableMCPOauthFlow, callerUserID string, othersAllowed bool) agentConnectionRow {
	row := agentConnectionRow{
		ID:        flow.ID,
		Kind:      "sign_in",
		AgentName: flow.AgentName,
		AuthMode:  flow.FlowMode,
		UserID:    flow.UserID,
		Status:    "pending",
		CreatedAt: flow.CreatedAt.UTC().Format(rfc3339Nano),
		created:   flow.CreatedAt,
		CanRevoke: othersAllowed || ownedByCaller(flow.FlowMode, flow.UserID, callerUserID),
	}
	row.VirtualKey = virtualKeySummaryOf(flow.VirtualKey, flow.VirtualKeyID)
	if flow.User != nil {
		row.User = &userSummary{ID: flow.User.ID, Name: flow.User.Name}
	}
	expires := flow.ExpiresAt.UTC().Format(rfc3339Nano)
	row.ExpiresAt = &expires
	return row
}

// virtualKeySummaryOf names the virtual key a row belongs to, when it has one.
func virtualKeySummaryOf(key *tables.TableVirtualKey, id *string) *virtualKeySummary {
	switch {
	case key != nil:
		return &virtualKeySummary{ID: key.ID, Name: key.Name}
	case id != nil:
		return &virtualKeySummary{ID: *id}
	}
	return nil
}

// agentConnectRequest is the POST /api/agents/connections/connect body.
type agentConnectRequest struct {
	AgentName string `json:"agent_name"`
	Origin    string `json:"origin,omitempty"`
}

// connect starts the calling user's own sign-in to an agent, or reuses their
// pending one, and answers the authorization server's URL for the browser to
// open. It needs a signed-in user allowed to call the agent
// (AgentConnectionAccess.IsAgentAllowedForUser); an agent they may not call
// answers 404 as if it did not exist. An origin of "home" makes the callback
// return the caller to Home.
func (h *AgentConnectionsHandler) connect(ctx *fasthttp.RequestCtx) {
	var req agentConnectRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || req.AgentName == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "agent_name is required")
		return
	}
	if req.Origin != "" && req.Origin != tables.MCPOauthFlowOriginHome {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Unknown origin %q", req.Origin))
		return
	}
	userID := callerUserIDFromCtx(ctx)
	if userID == "" {
		SendError(ctx, fasthttp.StatusForbidden, "Connecting to an agent needs a signed-in user.")
		return
	}
	if !h.access.IsAgentAllowedForUser(ctx, req.AgentName, userID) {
		SendError(ctx, fasthttp.StatusNotFound, "Agent not found")
		return
	}
	h.startSignIn(ctx, req.AgentName, schemas.BifrostContextKeyUserID, userID, req.Origin, "agent_connection.connect_started", "")
}

// reauth starts a fresh sign-in for an existing connection, replacing its
// credential when it completes. A user's connection is reconnected only by
// that user (the callback stores the credential under whoever signs in); a
// virtual key's by anyone who can see it.
func (h *AgentConnectionsHandler) reauth(ctx *fasthttp.RequestCtx) {
	token, ok := h.loadConnection(ctx)
	if !ok {
		return
	}
	if !canAccessUserFlow(token.AuthMode, token.UserID, callerUserIDFromCtx(ctx)) {
		SendError(ctx, fasthttp.StatusForbidden, "Only the user a connection belongs to can reconnect it.")
		return
	}
	mode, identity := token.Owner()
	key := schemas.BifrostContextKeyUserID
	if mode == schemas.MCPAuthModeVK {
		key = schemas.BifrostContextKeyGovernanceVirtualKeyID
	}
	h.startSignIn(ctx, token.AgentName, key, identity, "", "agent_connection.reauth_started", token.ID)
}

// startSignIn starts the sign-in of the owner named by key and identity at
// the agent and answers the authorization server's URL. The audit event names
// the connection being reconnected, or the new flow when there is none.
func (h *AgentConnectionsHandler) startSignIn(ctx *fasthttp.RequestCtx, agentName string, key schemas.BifrostContextKey, identity, origin, auditEvent, connectionID string) {
	provider := h.config.OAuthProvider
	if provider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
		return
	}
	// Only the owner's identity is on the context, so the sign-in belongs to
	// it whatever else the request carries.
	bfCtx := schemas.NewBifrostContext(context.Background(), time.Now().Add(time.Minute))
	defer bfCtx.Cancel()
	bfCtx.SetValue(key, identity)
	flowID, err := h.runtime.StartUserSignIn(bfCtx, agentName, origin)
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrNotFound):
			SendError(ctx, fasthttp.StatusNotFound, "Agent not found, or it does not use per-user OAuth")
		default:
			// Only the agent package's A2A errors are written for callers;
			// anything else is logged and answered with a fixed message.
			var a2aErr *a2a.Error
			if !errors.As(err, &a2aErr) {
				logger.Error("[agents/connections] sign-in start failed: agent=%s err=%v", agentName, err)
				SendError(ctx, fasthttp.StatusInternalServerError, "Failed to start signing in")
				return
			}
			status := fasthttp.StatusInternalServerError
			if errors.Is(err, a2a.ErrUnauthenticated) {
				status = fasthttp.StatusForbidden
			}
			SendError(ctx, status, a2aErr.Message)
		}
		return
	}
	// The sign-in is stored once started, so it is recorded before building
	// the link, which can still fail.
	mode, userID, virtualKeyID := string(schemas.MCPAuthModeUser), &identity, (*string)(nil)
	if key != schemas.BifrostContextKeyUserID {
		mode, userID, virtualKeyID = string(schemas.MCPAuthModeVK), nil, &identity
	}
	snapshot := auditAgentConnection("sign_in", agentName, mode, userID, virtualKeyID)
	snapshot["flow_id"] = flowID
	targetID := connectionID
	if targetID == "" {
		targetID = flowID
	}
	lib.RecordAuditChange(ctx, auditEvent, "agent_connection", targetID, agentName, nil, snapshot)
	authorizeURL, err := provider.BuildUpstreamAuthorizeURL(ctx, flowID)
	if err != nil {
		switch {
		case errors.Is(err, schemas.ErrOAuth2FlowExpired),
			errors.Is(err, schemas.ErrOAuth2FlowNotPending),
			errors.Is(err, schemas.ErrOAuth2NotPerUserSession):
			SendError(ctx, fasthttp.StatusConflict, "Signing in was started again elsewhere; try again")
			return
		}
		logger.Error("[agents/connections] authorize URL failed: flow=%s err=%v", flowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to build upstream authorize URL")
		return
	}
	if err := bindOAuthFlowToBrowser(ctx, h.config.ConfigStore, flowID, authorizeURL); err != nil {
		if errors.Is(err, schemas.ErrOAuth2FlowNotPending) {
			SendError(ctx, fasthttp.StatusConflict, "Signing in was started again elsewhere; try again")
			return
		}
		// Without the binding the callback would refuse this browser, so no URL is handed out.
		logger.Error("[agents/connections] sign-in start failed, the browser could not be bound: flow=%s err=%v", flowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to start signing in")
		return
	}
	SendJSON(ctx, map[string]any{"flow_id": flowID, "authorize_url": authorizeURL})
}

// revokeAgentConnectionRefused answers a revoke of a row the caller may not act on.
const revokeAgentConnectionRefused = "You can only revoke your own agent connections."

// revoke deletes a connection (with its pending sign-ins) or a sign-in in
// progress. A row the caller cannot see answers 404; of those they can see,
// they revoke their own, and anyone else's when the server allows it.
func (h *AgentConnectionsHandler) revoke(ctx *fasthttp.RequestCtx) {
	rowID, _ := ctx.UserValue("id").(string)
	store := h.config.ConfigStore
	flow, err := store.GetOauthUserSessionByID(ctx, rowID)
	if err != nil {
		logger.Error("[agents/connections] load sign-in failed: id=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to revoke agent connection")
		return
	}
	if flow != nil && flow.UpstreamKind == schemas.UpstreamKindAgent {
		if !h.mayActOn(ctx, flow.FlowMode, flow.UserID) {
			SendError(ctx, fasthttp.StatusForbidden, revokeAgentConnectionRefused)
			return
		}
		if err := store.DeleteOauthUserSession(ctx, flow.ID); err != nil {
			logger.Error("[agents/connections] delete sign-in failed: id=%s err=%v", rowID, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to revoke agent connection")
			return
		}
		lib.RecordAuditChange(ctx, "agent_connection.revoked", "agent_connection", flow.ID, flow.AgentName, auditAgentConnection("sign_in", flow.AgentName, flow.FlowMode, flow.UserID, flow.VirtualKeyID), nil)
		ctx.SetStatusCode(fasthttp.StatusNoContent)
		return
	}
	token, ok := h.loadConnection(ctx)
	if !ok {
		return
	}
	if !h.mayActOn(ctx, token.AuthMode, token.UserID) {
		SendError(ctx, fasthttp.StatusForbidden, revokeAgentConnectionRefused)
		return
	}
	if err := revokeOAuthToken(ctx, store, h.cache, token); err != nil {
		logger.Error("[agents/connections] revoke failed: id=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to revoke agent connection")
		return
	}
	lib.RecordAuditChange(ctx, "agent_connection.revoked", "agent_connection", token.ID, token.AgentName, auditAgentConnection("connection", token.AgentName, token.AuthMode, token.UserID, token.VirtualKeyID), nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// mayActOn reports whether the caller may revoke a row of authMode bound to
// rowUserID: their own always, anyone else's when the server allows it.
func (h *AgentConnectionsHandler) mayActOn(ctx *fasthttp.RequestCtx, authMode string, rowUserID *string) bool {
	if ownedByCaller(authMode, rowUserID, callerUserIDFromCtx(ctx)) {
		return true
	}
	return h.access.IsAgentConnectionActionAllowedOnOthers(ctx)
}

// loadConnection loads the agent connection named by the id path value,
// answering 404 for a row the caller cannot see or that belongs to an MCP
// server, and 500 when the store fails.
func (h *AgentConnectionsHandler) loadConnection(ctx *fasthttp.RequestCtx) (*tables.TableMCPOauthToken, bool) {
	rowID, _ := ctx.UserValue("id").(string)
	token, err := h.config.ConfigStore.GetOauthUserTokenByID(ctx, rowID)
	if err != nil {
		logger.Error("[agents/connections] load connection failed: id=%s err=%v", rowID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to load agent connection")
		return nil, false
	}
	if token == nil || token.UpstreamKind != schemas.UpstreamKindAgent {
		SendError(ctx, fasthttp.StatusNotFound, "Agent connection not found")
		return nil, false
	}
	return token, true
}

// reregister deletes a per_user_oauth agent's prepared OAuth client and
// pending sign-ins and asks every caller to sign in again, so the next
// sign-in prepares a client for the gateway's current URL.
func (h *AgentConnectionsHandler) reregister(ctx *fasthttp.RequestCtx) {
	name, _ := ctx.UserValue("name").(string)
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	err := h.manager.ResetAgentOAuthClient(workCtx, name)
	if err != nil && !lib.IsSavedNotApplied(err) {
		if errors.Is(err, agent.ErrNotFound) || errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Agent not found, or it does not use per-user OAuth")
			return
		}
		logger.Error("[agents/connections] re-register failed: agent=%s err=%v", name, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to re-register the agent's OAuth client")
		return
	}
	lib.RecordAuditChange(ctx, "agent.oauth_reregistered", "agent", name, name, nil, map[string]any{"name": name})
	if err != nil {
		logger.Error("[agents/connections] re-register saved but not applied: agent=%s err=%v", name, err)
		SendReloadFailure(ctx, "The agent's OAuth client was reset")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// auditAgentConnection is the audit snapshot of an agent connection row; it
// never carries a credential.
func auditAgentConnection(kind, agentName, authMode string, userID, virtualKeyID *string) map[string]any {
	snapshot := map[string]any{"kind": kind, "agent_name": agentName, "auth_mode": authMode}
	if userID != nil {
		snapshot["user_id"] = *userID
	}
	if virtualKeyID != nil {
		snapshot["virtual_key_id"] = *virtualKeyID
	}
	return snapshot
}
