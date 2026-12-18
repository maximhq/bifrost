package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/google/uuid"
	mcputils "github.com/maximhq/bifrost/core/mcp/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// MCPPerUserHeadersHandler exposes the per-user-headers flow-detail,
// flow-submit, and credential-revoke endpoints. It is the storage-side
// companion to the inline-401 MCPAuthRequiredError surfaced by the
// credstore resolver.
//
// Identity scoping: the flow-bound endpoints read (mode, identity) from
// the flow row itself (created server-side by the resolver), so per-user
// submissions are tied to the same identity that triggered the
// inline-401. Admin-side verification + tool discovery during MCP client
// creation happens in the unified POST /api/mcp/client handler — mirrors
// the per-user OAuth shape.
type MCPPerUserHeadersHandler struct {
	store        *lib.Config
	mcpManager   MCPManager
	cacheManager MCPCredentialCacheManager // drops caches on every node after revoke; nil skips that
	tempTokens   *temptoken.Service        // optional — set when a temp-token service is wired; flowSubmit uses it to revoke the bound token on completion
}

// NewMCPPerUserHeadersHandler constructs the handler. tempTokens is optional —
// pass nil if the deployment does not run the temp-token service (the
// auth-page URL will then only be usable from a dashboard-authenticated
// browser session).
func NewMCPPerUserHeadersHandler(mcpManager MCPManager, cacheManager MCPCredentialCacheManager, store *lib.Config, tempTokens *temptoken.Service) *MCPPerUserHeadersHandler {
	return &MCPPerUserHeadersHandler{
		store:        store,
		mcpManager:   mcpManager,
		cacheManager: cacheManager,
		tempTokens:   tempTokens,
	}
}

// RegisterRoutes mounts the per-user-headers routes.
//
// Flow-id-bound endpoints mirror the per-user OAuth surface
// (/api/oauth/per-user/flows/{id}): a pending flow row is created when the
// resolver surfaces the inline-401, its ID rides in the auth-page URL as
// ?flow=<id>, and a temp-token (mcp_headers_auth scope) bound to that
// flow ID is appended as a #t=<token> fragment so anonymous browser
// visitors can complete the submission without a dashboard session.
//
// The DELETE-by-credential-ID route lives under /credential/{id} to
// disambiguate from the flow-ID-keyed routes. It is deprecated: DELETE
// /api/mcp/sessions/{id} revokes a header credential the same way, along with
// every other row kind the sessions list shows.
func (h *MCPPerUserHeadersHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/mcp/per-user-headers/flows/{id}", lib.ChainMiddlewares(h.flowDetail, middlewares...))
	r.PUT("/api/mcp/per-user-headers/flows/{id}", lib.ChainMiddlewares(h.flowSubmit, middlewares...))
	r.DELETE("/api/mcp/per-user-headers/credential/{id}", lib.ChainMiddlewares(h.revoke, middlewares...))
}

// mcpHeadersFlowDetailResponse is the wire shape for
// GET /api/mcp/per-user-headers/flows/{id}. Mirrors mcpFlowDetailResponse on
// the OAuth side: identity columns + MCP client summary + the schema
// (required keys, admin key names) the submission UI needs to render.
type mcpHeadersFlowDetailResponse struct {
	ID                  string             `json:"id"`
	FlowMode            string             `json:"flow_mode"`
	Status              string             `json:"status"`
	MCPClient           *mcpClientSummary  `json:"mcp_client,omitempty"`
	Relay               *relaySummary      `json:"relay,omitempty"` // Set on a flow for a relay instead of an MCP client
	UserID              *string            `json:"user_id,omitempty"`
	User                *userSummary       `json:"user,omitempty"`
	VirtualKey          *virtualKeySummary `json:"virtual_key,omitempty"`
	SessionID           *string            `json:"session_id,omitempty"`
	ExpiresAt           string             `json:"expires_at"`
	CreatedAt           string             `json:"created_at"`
	RequiredHeaderKeys  []string           `json:"required_header_keys"`
	AdminHeaderKeys     []string           `json:"admin_header_keys,omitempty"`
	SubmittedKeys       []string           `json:"submitted_keys,omitempty"` // Names of keys already on the active credential (no values)
	HasActiveCredential bool               `json:"has_active_credential"`
}

// flowDetail returns the pending headers-submission flow row's metadata so
// the auth landing page can render the form. Authorization is via either a
// dashboard session (caller is signed in and DAC-scoped) OR the
// mcp_headers_auth temp token bound to {id} (anonymous browser visitor that
// followed the auth-page URL from a Bifrost API error response).
func (h *MCPPerUserHeadersHandler) flowDetail(ctx *fasthttp.RequestCtx) {
	flowID, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(flowID) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flow id")
		return
	}
	flow, err := h.store.ConfigStore.GetMCPPerUserHeaderFlowByID(ctx, flowID)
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
	resp := mcpHeadersFlowDetailResponse{
		ID:        flow.ID,
		FlowMode:  flow.FlowMode,
		Status:    flow.Status,
		UserID:    flow.UserID,
		ExpiresAt: flow.ExpiresAt.UTC().Format(rfc3339Nano),
		CreatedAt: flow.CreatedAt.UTC().Format(rfc3339Nano),
	}
	switch flow.Target().Kind {
	case schemas.CredentialTargetMCPClient:
		config, cfgErr := h.loadMCPClientConfig(ctx, flow.TargetID)
		if cfgErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, cfgErr.Error())
			return
		}
		resp.RequiredHeaderKeys = append([]string(nil), config.PerUserHeaderKeys...)
		resp.AdminHeaderKeys = headerNamesFromConfig(config)
		if flow.MCPClient != nil {
			resp.MCPClient = &mcpClientSummary{ClientID: flow.MCPClient.ClientID, Name: flow.MCPClient.Name}
		} else {
			resp.MCPClient = &mcpClientSummary{ClientID: flow.TargetID}
		}
	case schemas.CredentialTargetRelay:
		relayTarget, found, relayErr := h.loadRelayTarget(ctx, flow.TargetID)
		if relayErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, relayErr.Error())
			return
		}
		if !found {
			SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
			return
		}
		resp.RequiredHeaderKeys = relayTarget.PerUserHeaderKeys
		resp.Relay = &relaySummary{Name: flow.TargetID}
	default:
		SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
		return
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

	// Surface a "this credential already exists" hint so the UI can render an
	// edit affordance instead of a fresh form. Identity is the flow row's own
	// identity column — same convention as OAuth's flowDetail.
	if h.store.MCPHeadersProvider != nil {
		if mode, identity, ok := headersFlowIdentity(flow); ok {
			// GetCredentialByMode returns 'active' and 'needs_update' rows
			// (orphaned is filtered at the store). SubmittedKeys carries the
			// previously-submitted key NAMES — useful regardless of status
			// so the auth-page can render a "Previously submitted" hint even
			// after an admin schema change has flipped the row. HasActive-
			// Credential gates strictly on the row's lifecycle Status: a
			// needs_update row is NOT an active credential and the UI
			// shouldn't show "you're editing your existing credential"
			// copy for it (the user must resubmit, not edit-in-place).
			if cred, lookupErr := h.store.MCPHeadersProvider.GetCredentialByMode(ctx, mode, identity, flow.Target()); lookupErr == nil && cred != nil {
				resp.HasActiveCredential = cred.Status == schemas.MCPHeadersUserCredentialStatusActive
				resp.SubmittedKeys = sortedKeys(cred.Headers)
			}
		}
	}

	SendJSON(ctx, resp)
}

// flowSubmitRequest is the user-supplied set of header values to persist.
type flowSubmitRequest struct {
	Headers map[string]string `json:"headers"`
}

// flowSubmit consumes a pending headers-submission flow row: verifies the
// caller's values against the upstream, then deletes the flow row and upserts
// the credential keyed by its (mode, identity) in one write, and deletes the
// temp token bound to it. A flow deleted meanwhile (revoked or expired) gets
// a 404 and stores nothing. Mirrors the OAuth callback's "complete the flow"
// semantics.
func (h *MCPPerUserHeadersHandler) flowSubmit(ctx *fasthttp.RequestCtx) {
	if h.store.MCPHeadersProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "per-user headers credential provider is not configured")
		return
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.store)
	defer cancel()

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

	flow, err := h.store.ConfigStore.GetMCPPerUserHeaderFlowByID(ctx, flowID)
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
	if !flow.ExpiresAt.IsZero() && flow.ExpiresAt.Before(time.Now()) {
		SendError(ctx, fasthttp.StatusGone, "Headers submission flow has expired; restart from the API error link")
		return
	}

	var config *schemas.MCPClientConfig
	var requiredKeys []string
	switch flow.Target().Kind {
	case schemas.CredentialTargetMCPClient:
		var cfgErr error
		config, cfgErr = h.loadMCPClientConfig(ctx, flow.TargetID)
		if cfgErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, cfgErr.Error())
			return
		}
		requiredKeys = config.PerUserHeaderKeys
	case schemas.CredentialTargetRelay:
		relayTarget, found, relayErr := h.loadRelayTarget(ctx, flow.TargetID)
		if relayErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, relayErr.Error())
			return
		}
		if !found {
			SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
			return
		}
		requiredKeys = relayTarget.PerUserHeaderKeys
	default:
		SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow not found")
		return
	}
	// Canonicalize incoming header keys (lowercase + trim) before comparing
	// against the schema. The schema is already canon by the write-time
	// invariant (see mcputils.CanonicalizeHeaderKey doc), so once we
	// normalize the request side the exact map lookups below "just work"
	// regardless of whether the client UI sent "Authorization" or
	// "authorization". A pre-normalization mismatch would otherwise force
	// users into unnecessary re-submission loops.
	canonHeaders := mcputils.CanonicalizeHeaderMap(req.Headers)
	mergedHeaders := canonHeaders
	if mode, identity, ok := headersFlowIdentity(flow); ok {
		mergedHeaders = mergeExistingPerUserHeaders(ctx, h.store.MCPHeadersProvider, mode, identity, flow.Target(), canonHeaders)
	}
	if missing := missingPerUserHeaderValues(requiredKeys, mergedHeaders); len(missing) > 0 {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("missing values for required keys: %s", strings.Join(missing, ", ")))
		return
	}

	// Filter to declared keys only — extras get dropped on purpose so a stale
	// UI cannot persist values that would never be sent on the wire. Both
	// the schema and the lookup map are canon at this point, so exact-key
	// lookup is correct.
	filtered := make(map[string]string, len(requiredKeys))
	for _, key := range requiredKeys {
		if v, ok := mergedHeaders[key]; ok {
			filtered[key] = v
		}
	}

	// Verification dials the client's remote MCP server with these values. An
	// openapi client has none (its server is synthesized in-process), so the
	// required-key check above is the whole validation; the upstream API sees
	// the values on the first tool call. What verification discovered becomes
	// the caller's discovery below, for a client that keeps one per caller.
	var discovery *schemas.MCPDiscovery
	if config != nil && config.ConnectionType != schemas.MCPConnectionTypeOpenAPI {
		verified, verifyErr := h.mcpManager.VerifyHeadersConnection(bifrostCtx, config, filtered)
		if verifyErr != nil {
			SendError(ctx, fasthttp.StatusUnprocessableEntity, fmt.Sprintf("Verification failed: %v", verifyErr))
			return
		}
		discovery = verified
		discovery.DiscoveredAt = time.Now()
	}

	mode := schemas.MCPAuthMode(flow.FlowMode)
	cred := &schemas.MCPHeadersUserCredential{
		ID:       uuid.New().String(),
		Target:   flow.Target(),
		AuthMode: mode,
		Headers:  filtered,
		Status:   schemas.MCPHeadersUserCredentialStatusActive,
	}
	switch mode {
	case schemas.MCPAuthModeUser:
		cred.UserID = flow.UserID
	case schemas.MCPAuthModeVK:
		cred.VirtualKeyID = flow.VirtualKeyID
	case schemas.MCPAuthModeSession:
		if flow.SessionID != "" {
			s := flow.SessionID
			cred.SessionID = &s
		}
	default:
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Flow has unknown auth mode: %s", flow.FlowMode))
		return
	}

	// The credential is stored in the same write that consumes the flow row,
	// and only while that row still exists: a revoke that ran while the values
	// were being verified has deleted it, and must not be undone by this submit.
	if completeErr := h.store.MCPHeadersProvider.CompleteFlow(ctx, flow.ID, cred); completeErr != nil {
		if errors.Is(completeErr, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Headers submission flow was revoked or expired before it completed; restart from the API error link")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to store credential: %v", completeErr))
		return
	}
	var discoveryErr error
	if discovery != nil {
		discoveryErr = h.storeSubmittedDiscovery(ctx, config, flow, discovery)
	}

	// Best-effort: delete the temp token bound to the consumed flow's ID.
	// Failure to clean up is not fatal — the sweep worker will collect it on
	// the next pass. We log but don't surface to the caller.
	if h.tempTokens != nil {
		if _, delErr := h.tempTokens.DeleteByResourceID(ctx, temptoken.MCPHeadersAuthScopeName, flow.ID); delErr != nil {
			logger.Warn("[mcp/per-user-headers] failed to delete temp token for flow %s: %v", flow.ID, delErr)
		}
	}

	clientName := flow.TargetID
	if config != nil && config.Name != "" {
		clientName = config.Name
	}
	snapshot := auditMCPHeaderCredential(cred.Target.ID, string(cred.AuthMode), cred.UserID, cred.VirtualKeyID, cred.Headers)
	if cred.Target.Kind == schemas.CredentialTargetRelay {
		delete(snapshot, "mcp_client_id")
		snapshot["relay_name"] = cred.Target.ID
	}
	lib.RecordAuditChange(ctx, "mcp_header_credential.submitted", "mcp_header_credential", cred.ID, clientName, nil, snapshot)
	response := map[string]any{
		"status":        "success",
		"credential_id": cred.ID,
		"updated_at":    cred.UpdatedAt,
	}
	if discoveryErr != nil {
		response["discovery_error"] = discoveryErr.Error()
	}
	SendJSON(ctx, response)
}

// storeSubmittedDiscovery keeps what verifying a caller's submitted headers
// discovered as their discovery of config, under the flow's identity. The
// credential is already stored, so submit still succeeds when this fails: the
// discovery an earlier submit left is dropped, the error is returned for the
// response to report, and connecting to the client again discovers with the
// stored credential. A credential revoked meanwhile gets no discovery and no
// error, since connecting again would not help. Nor does a client awaiting its
// admin verification, which serves no caller: the earlier discovery is dropped,
// and connecting once the client is verified discovers with the stored
// credential.
func (h *MCPPerUserHeadersHandler) storeSubmittedDiscovery(ctx context.Context, config *schemas.MCPClientConfig, flow *configstoreTables.TableMCPPerUserHeaderFlow, discovery *schemas.MCPDiscovery) error {
	mode, identity, ok := headersFlowIdentity(flow)
	if !ok || !keepsSignInDiscovery(config, mode, identity) {
		return nil
	}
	store := perUserDiscoveryStore(h.store)
	if config.PendingVerification {
		dropSignInDiscovery(ctx, store, config, mode, identity)
		return nil
	}
	cred, err := h.store.MCPHeadersProvider.GetCredentialByMode(ctx, mode, identity, config.CredentialTarget())
	if err != nil {
		logger.Warn("[mcp/per-user-headers] failed to re-read the submitted credential of MCP client %s to store its discovery: %v", config.Name, err)
		dropSignInDiscovery(ctx, store, config, mode, identity)
		return fmt.Errorf("failed to read the stored credential: %w", err)
	}
	if cred == nil || cred.Status != schemas.MCPHeadersUserCredentialStatusActive {
		return nil
	}
	if err := storeSignInDiscovery(ctx, store, config, mode, identity, discovery); err != nil {
		logger.Warn("[mcp/per-user-headers] failed to store the discovery of MCP client %s for a submitted credential: %v", config.Name, err)
		dropSignInDiscovery(ctx, store, config, mode, identity)
		return err
	}
	return nil
}

// revoke deletes a credential row by its primary key. Authorization is
// gated by a scoped GetCredentialByID lookup first: in enterprise the DAC
// scope filters the row out for callers that don't own it (returns nil →
// 404 here), so the unscoped delete that follows can never touch a row the
// caller couldn't see. Of the rows they can see, a caller revokes their own,
// and anyone else's only when the server lets them act on others' credentials
// (403 otherwise). Mirrors the sessions handler's revoke pattern.
//
// Deprecated: DELETE /api/mcp/sessions/{id} (MCPSessionsHandler.revoke) revokes
// a header credential the same way and is what the dashboard calls. This route
// stays for API clients until a following major release removes it.
func (h *MCPPerUserHeadersHandler) revoke(ctx *fasthttp.RequestCtx) {
	if h.store.MCPHeadersProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "per-user headers credential provider is not configured")
		return
	}
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "config store is not configured")
		return
	}
	id, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(id) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "id is required")
		return
	}
	cred, err := h.store.ConfigStore.GetMCPPerUserHeaderCredentialByID(ctx, id)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to load credential: %v", err))
		return
	}
	if cred == nil {
		SendError(ctx, fasthttp.StatusNotFound, "credential not found")
		return
	}
	if !isCredentialActionAllowed(ctx, h.mcpManager, MCPCredentialActionRevoke, cred.AuthMode, cred.UserID) {
		SendError(ctx, fasthttp.StatusForbidden, "You can only revoke your own credentials.")
		return
	}
	// Drop pending submission flow rows for the same binding BEFORE the
	// credential. A holder of the 15-min temp-token who has the auth-page
	// URL open in another tab can still PUT /flows/{id}; if the submit
	// lands after the credential is gone, the upsert would mint a fresh
	// credential and silently undo the revoke. Mirrors mcp_sessions.go.
	credMode := schemas.MCPAuthMode(cred.AuthMode)
	credIdentity := ""
	switch credMode {
	case schemas.MCPAuthModeUser:
		if cred.UserID != nil {
			credIdentity = *cred.UserID
		}
	case schemas.MCPAuthModeVK:
		if cred.VirtualKeyID != nil {
			credIdentity = *cred.VirtualKeyID
		}
	case schemas.MCPAuthModeSession:
		credIdentity = cred.SessionID
	}
	if credIdentity != "" {
		if err := h.store.ConfigStore.DeleteMCPPerUserHeaderFlowsByModeIdentityAndTarget(ctx, credMode, credIdentity, cred.Target()); err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to clear pending submission flows: %v", err))
			return
		}
	}
	if err := h.store.MCPHeadersProvider.DeleteCredential(ctx, cred.ID); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to revoke credential: %v", err))
		return
	}
	evictRevokedCredentialDiscovery(ctx, h.cacheManager, credMode, credIdentity, mcpClientIDOf(cred.Target()))
	credClientName := cred.TargetID
	if cred.MCPClient != nil && cred.MCPClient.Name != "" {
		credClientName = cred.MCPClient.Name
	}
	lib.RecordAuditChange(ctx, "mcp_header_credential.revoked", "mcp_header_credential", cred.ID, credClientName, auditMCPHeaderCredential(cred.TargetID, cred.AuthMode, cred.UserID, cred.VirtualKeyID, nil), nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

func headersFlowIdentity(flow *configstoreTables.TableMCPPerUserHeaderFlow) (schemas.MCPAuthMode, string, bool) {
	if flow == nil {
		return "", "", false
	}
	mode := schemas.MCPAuthMode(flow.FlowMode)
	switch mode {
	case schemas.MCPAuthModeUser:
		if flow.UserID != nil && *flow.UserID != "" {
			return mode, *flow.UserID, true
		}
	case schemas.MCPAuthModeVK:
		if flow.VirtualKeyID != nil && *flow.VirtualKeyID != "" {
			return mode, *flow.VirtualKeyID, true
		}
	case schemas.MCPAuthModeSession:
		if flow.SessionID != "" {
			return mode, flow.SessionID, true
		}
	}
	return mode, "", false
}

func mergeExistingPerUserHeaders(
	ctx context.Context,
	provider schemas.MCPHeadersProvider,
	mode schemas.MCPAuthMode,
	identity string,
	target schemas.CredentialTarget,
	submitted map[string]string,
) map[string]string {
	merged := make(map[string]string, len(submitted))
	if provider != nil && identity != "" {
		if cred, err := provider.GetCredentialByMode(ctx, mode, identity, target); err == nil && cred != nil {
			for key, value := range cred.Headers {
				if strings.TrimSpace(value) != "" {
					merged[key] = value
				}
			}
		}
	}
	for key, value := range submitted {
		if strings.TrimSpace(value) != "" {
			merged[key] = value
		}
	}
	return merged
}

// loadMCPClientConfig fetches the MCP client config and verifies it is a
// per-user-headers client. Returns a typed error so the handler can pick the
// right HTTP status.
func (h *MCPPerUserHeadersHandler) loadMCPClientConfig(ctx context.Context, mcpClientID string) (*schemas.MCPClientConfig, error) {
	if h.store.ConfigStore == nil {
		return nil, fmt.Errorf("config store is not configured")
	}
	row, err := h.store.ConfigStore.GetMCPClientConfigByID(ctx, mcpClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to load mcp client: %w", err)
	}
	if row == nil {
		return nil, fmt.Errorf("mcp client %s not found", mcpClientID)
	}
	if row.AuthType != schemas.MCPAuthTypePerUserHeaders {
		return nil, fmt.Errorf("mcp client %s is not configured for per-user headers auth", mcpClientID)
	}
	return row, nil
}

// loadRelayTarget returns the credential target of the per_user_headers relay named, with the
// header names it declares; found is false when no such relay is stored or it takes per-user
// headers no more.
func (h *MCPPerUserHeadersHandler) loadRelayTarget(ctx context.Context, name string) (schemas.CredentialTarget, bool, error) {
	if h.store.ConfigStore == nil {
		return schemas.CredentialTarget{}, false, fmt.Errorf("config store is not configured")
	}
	cfg, err := h.store.ConfigStore.GetRelay(ctx, name)
	if errors.Is(err, configstore.ErrNotFound) {
		return schemas.CredentialTarget{}, false, nil
	}
	if err != nil {
		return schemas.CredentialTarget{}, false, fmt.Errorf("failed to load relay: %w", err)
	}
	if cfg.AuthType() != schemas.RelayAuthPerUserHeaders {
		return schemas.CredentialTarget{}, false, nil
	}
	return cfg.CredentialTarget(), true, nil
}

// missingPerUserHeaderValues returns the names of any required key whose
// value is missing or empty in the supplied map.
func missingPerUserHeaderValues(required []string, values map[string]string) []string {
	var missing []string
	for _, key := range required {
		if v, ok := values[key]; !ok || strings.TrimSpace(v) == "" {
			missing = append(missing, key)
		}
	}
	return missing
}

// headerNamesFromConfig returns just the names (no values) of static admin
// headers on the MCP client config. Used by the submission UI to display
// context the user can't edit.
func headerNamesFromConfig(config *schemas.MCPClientConfig) []string {
	if config == nil || len(config.Headers) == 0 {
		return nil
	}
	names := make([]string, 0, len(config.Headers))
	for name := range config.Headers {
		names = append(names, name)
	}
	return names
}

// sortedKeys returns the keys of m in deterministic order (helpful for stable
// UI rendering — Go map iteration order is random).
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// auditMCPHeaderCredential snapshots a per-user header credential's binding and header names; header values are secrets and never included.
func auditMCPHeaderCredential(mcpClientID, authMode string, userID, virtualKeyID *string, headers map[string]string) map[string]any {
	snap := map[string]any{
		"mcp_client_id": mcpClientID,
		"auth_mode":     authMode,
	}
	if userID != nil {
		snap["user_id"] = *userID
	}
	if virtualKeyID != nil {
		snap["virtual_key_id"] = *virtualKeyID
	}
	if len(headers) > 0 {
		snap["header_keys"] = sortedKeys(headers)
	}
	return snap
}
