package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

// agentAuthenticationResult is the authentication decision established by the
// Agent Gateway HTTP middleware and propagated through generic request context.
type agentAuthenticationResult struct {
	credentialSource     lib.VirtualKeyHeaderSource
	userID               string
	rawVirtualKey        string
	acceptedCredential   *schemas.AcceptedBifrostCredential
	callingAgentClientID string // identity-provider client of the accepted token; "" when none is verified
	callingAgentName     string // registered agent linked to callingAgentClientID; "" when none is
}

type agentGatewayContextKey string

type agentBinding int

func (b agentBinding) String() string {
	switch b {
	case agentBindingJSONRPC:
		return string(a2a.TransportProtocolJSONRPC)
	case agentBindingREST:
		return string(a2a.TransportProtocolHTTPJSON)
	case agentBindingCard:
		return "http"
	default:
		return ""
	}
}

const (
	agentBindingJSONRPC agentBinding = iota
	agentBindingREST
	agentBindingCard

	agentGatewayAuthenticationContextKey agentGatewayContextKey = "bifrost-agent-gateway-authentication"
	agentGatewayBifrostContextKey        agentGatewayContextKey = "bifrost-agent-gateway-context"
)

// AgentGatewayIdentity is who an Authorization credential belongs to.
type AgentGatewayIdentity struct {
	UserID          string
	UserName        string
	CallingClientID string // the identity-provider client the credential was issued to; "" when none is verified
}

// AgentGatewayIdentityResolver validates an Authorization credential and returns the identity it
// represents. When nil, no credential identity is resolved.
type AgentGatewayIdentityResolver func(context.Context, string) (AgentGatewayIdentity, bool)

// callingAgentName returns the name of the registered agent linked to the identity-provider client
// clientID, enabled or not, or "" when clientID is empty, there is no live store or no agent links it.
func callingAgentName(store *livestore.Store, clientID string) string {
	if clientID == "" || store == nil {
		return ""
	}
	if linked, ok := store.Collections.Agents.GetBy(registry.AgentsByIdPClientID, clientID); ok {
		return linked.Name
	}
	return ""
}

// AgentGatewayVirtualKeyValidator is the narrow governance-cache contract used
// by Agent Gateway authentication middleware. Authentication remains DB-free.
type AgentGatewayVirtualKeyValidator interface {
	GetVirtualKey(ctx context.Context, value string) (*registry.VirtualKey, bool)
}

// AgentManager owns registration mutations and the local runtime
// updates they require. Deployments may wrap these callbacks with additional
// coordination without exposing that concern to the HTTP handler.
type AgentManager interface {
	CreateAgentRegistration(ctx context.Context, req agent.CreateRequest) (schemas.AgentRegistrationView, error)
	UpdateAgentRegistration(ctx context.Context, name string, req agent.UpdateRequest) (schemas.AgentRegistrationView, error)
	// DeleteAgentRegistration deletes a registration, then drops the agent's record; the records
	// that held a grant of the agent are re-read with it. When the delete is saved but memory cannot
	// follow, it returns a *lib.SavedNotAppliedError, which the handler answers as a saved delete
	// whose memory is stale.
	DeleteAgentRegistration(ctx context.Context, name string) error
	// ResetAgentOAuthClient deletes a per_user_oauth agent's prepared OAuth
	// client and asks every caller to sign in again (a not-found error when the
	// agent does not use per_user_oauth). When the reset is saved but a
	// follow-up fails, it returns a *lib.SavedNotAppliedError.
	ResetAgentOAuthClient(ctx context.Context, name string) error
}

// AgentGatewayHandler exposes the Agent Gateway over HTTP in two deliberately
// separate security domains: administrative registration APIs behind the existing
// dashboard middleware, and A2A protocol routes behind their own virtual-key
// authentication. A virtual key can therefore never reach the management APIs.
type AgentGatewayHandler struct {
	runtime *agent.Manager
	manager AgentManager
	config  *lib.Config
	// governanceManager reloads every virtual key an agent mutation granted or revoked, as the MCP
	// client APIs do after changing VK assignments: the agent-side virtual_key_ids field writes the
	// same grant rows the virtual-key-side agent_grants field writes, and the governance decision
	// reads them from the cached key.
	governanceManager GovernanceManager
}

// NewAgentGatewayHandler builds the handler. runtime, manager, config (with its live store) and
// governanceManager are required. The handler owns protocol dispatch and management only; request authentication is
// supplied independently when protocol routes are registered.
func NewAgentGatewayHandler(runtime *agent.Manager, manager AgentManager, config *lib.Config, governanceManager GovernanceManager) (*AgentGatewayHandler, error) {
	if runtime == nil {
		return nil, MissingDependency("agent gateway", "runtime")
	}
	if config == nil {
		return nil, MissingDependency("agent gateway", "config")
	}
	if config.LiveStore == nil {
		return nil, MissingDependency("agent gateway", "config.LiveStore")
	}
	if governanceManager == nil {
		return nil, MissingDependency("agent gateway", "governanceManager")
	}
	if manager == nil {
		return nil, MissingDependency("agent gateway", "manager")
	}
	return &AgentGatewayHandler{runtime: runtime, manager: manager, config: config, governanceManager: governanceManager}, nil
}

// ResyncFromStore rebuilds every agent runtime from persisted registrations and re-reads every
// registration into the live store, which governance reads the enabled agents from.
func (h *AgentGatewayHandler) ResyncFromStore(ctx context.Context) error {
	if err := h.runtime.Reload(ctx); err != nil {
		return err
	}
	return h.config.LiveStore.RefreshKind(ctx, livestore.KindAgent)
}

// ReloadRegistration replaces one runtime and its enabled-agent policy from the persisted
// registration, for a write made outside this handler. Its row may not be readable yet, so the
// refresh waits for it; an error is returned and the record keeps its previous state.
func (h *AgentGatewayHandler) ReloadRegistration(ctx context.Context, name string) error {
	view, err := h.runtime.ReloadRegistration(ctx, name)
	if err != nil {
		return err
	}
	return h.config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindAgent, ID: view.Name}}, lib.RefreshRetry()...)
}

// RemoveRegistration unpublishes one runtime and removes its enabled-agent policy, for a delete
// made outside this handler. An error dropping the record is returned for the caller to report.
func (h *AgentGatewayHandler) RemoveRegistration(ctx context.Context, name string) error {
	h.runtime.RemoveRuntime(name)
	return h.refreshAgent(ctx, name, true)
}

// refreshAgent brings one registration's row into the live store after this handler wrote it, or
// drops its record after a delete. A row gone by the time it is read was deleted meanwhile, so its
// record is dropped. It goes through lib.RefreshLiveStore: when the retries run out the previous
// record stays and the error is returned, for the caller to report.
func (h *AgentGatewayHandler) refreshAgent(ctx context.Context, name string, removed bool) error {
	return lib.RefreshLiveStore(ctx, h.config.LiveStore, []livestore.Ref{{Kind: livestore.KindAgent, ID: name, Remove: removed}})
}

// AgentGatewayAuthPolicy adapts live server configuration into the policy the core
// manager uses when generating gateway cards. Enforcement is a closure rather than
// a snapshot so a runtime change to enforce_auth_on_inference is reflected in the
// next card without rebuilding the manager, and the read takes the config lock.
func AgentGatewayAuthPolicy(config *lib.Config) schemas.AgentGatewayAuthPolicy {
	return schemas.AgentGatewayAuthPolicy{
		EnforceAuthentication: func() bool {
			return config != nil && config.ClientSettings().EnforceAuthOnInference
		},
	}
}

// RegisterManagementRoutes mounts registration CRUD under the administrative API
// surface, wrapped in the caller-supplied dashboard middleware so these routes
// require administrative authentication rather than a virtual key.
func (h *AgentGatewayHandler) RegisterManagementRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/agents/push-configs", lib.ChainMiddlewares(h.listPushConfigs, middlewares...))
	r.DELETE("/api/agents/push-configs/{agent}/{task}/{config}", lib.ChainMiddlewares(h.deletePushConfig, middlewares...))
	r.POST("/api/agents", lib.ChainMiddlewares(h.create, middlewares...))
	r.POST("/api/agents/inspect", lib.ChainMiddlewares(h.inspect, middlewares...))
	r.POST("/api/agents/{name}/inspect", lib.ChainMiddlewares(h.inspect, middlewares...))
	r.GET("/api/agents", lib.ChainMiddlewares(h.list, middlewares...))
	r.GET("/api/agents/{name}", lib.ChainMiddlewares(h.get, middlewares...))
	r.PUT("/api/agents/{name}", lib.ChainMiddlewares(h.update, middlewares...))
	r.DELETE("/api/agents/{name}", lib.ChainMiddlewares(h.delete, middlewares...))
	r.GET("/api/agents/history", lib.ChainMiddlewares(h.listHistory, middlewares...))
	r.DELETE("/api/agents/history", lib.ChainMiddlewares(h.deleteHistory, middlewares...))
	// The static "stats" and "histogram" segments are registered alongside the
	// pre-existing "{id}" wildcard. The fasthttp radix router prefers the static
	// sibling, so both resolve; TestAgentGatewayHistoryRoutesResolve pins that
	// behaviour so the aggregates cannot silently start hitting the entry
	// lookup.
	r.GET("/api/agents/history/filterdata", lib.ChainMiddlewares(h.historyFilterData, middlewares...))
	r.GET("/api/agents/history/stats", lib.ChainMiddlewares(h.historyStats, middlewares...))
	r.GET("/api/agents/history/histogram", lib.ChainMiddlewares(h.historyHistogram, middlewares...))
	r.GET("/api/agents/history/top-agents", lib.ChainMiddlewares(h.historyTopAgents, middlewares...))
	r.GET("/api/agents/history/{id}", lib.ChainMiddlewares(h.getHistoryEntry, middlewares...))
}

// RegisterProtocolRoutes mounts all A2A endpoints through the supplied transport
// middleware and the Agent Gateway authentication boundary.
func (h *AgentGatewayHandler) RegisterProtocolRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	middlewares = append([]schemas.BifrostHTTPMiddleware{h.requireAgentGatewayURL}, middlewares...)
	r.GET("/agents/a2a/{name}/.well-known/agent-card.json", lib.ChainMiddlewares(h.card, middlewares...))
	r.POST("/agents/a2a/{name}"+agent.GatewayJSONRPCPathSuffix, lib.ChainMiddlewares(h.protocol, middlewares...))
	for _, method := range []string{fasthttp.MethodGet, fasthttp.MethodPost, fasthttp.MethodDelete} {
		r.Handle(method, "/agents/a2a/{name}"+agent.GatewayRESTPathSuffix+"/{restpath:*}", lib.ChainMiddlewares(h.rest, middlewares...))
	}
}

// RegisterPushIngressRoute mounts the push callback ingress. It is registered
// outside the Agent Gateway authentication boundary on purpose: the upstream
// agent authenticates with the per-config token Bifrost minted at push-config
// registration, never with a downstream virtual key.
func (h *AgentGatewayHandler) RegisterPushIngressRoute(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	middlewares = append([]schemas.BifrostHTTPMiddleware{h.requireAgentGatewayURL}, middlewares...)
	r.POST("/agents/a2a/{name}"+agent.GatewayPushCallbackPathSuffix, lib.ChainMiddlewares(h.pushCallback, middlewares...))
}

// requireAgentGatewayURL rejects disabled protocol endpoints before authentication or plugin short-circuits.
func (h *AgentGatewayHandler) requireAgentGatewayURL(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if h.config.GetA2AExternalClientURL() == "" {
			sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "agent gateway disabled: configure a2a_external_client_url")
			return
		}
		next(ctx)
	}
}

// pushCallback accepts one upstream push event. Authentication, task
// verification, and durable enqueueing are the manager's responsibility; the
// transport only carries the token header and body across.
func (h *AgentGatewayHandler) pushCallback(ctx *fasthttp.RequestCtx) {
	if h.config.GetA2AExternalClientURL() == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "agent gateway disabled: configure a2a_external_client_url")
		return
	}
	token := string(ctx.Request.Header.Peek(agent.PushNotificationTokenHeader))
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	status, err := h.runtime.AcceptPushCallback(workCtx, pathName(ctx), token, ctx.PostBody())
	if err != nil {
		if status >= fasthttp.StatusInternalServerError {
			sendAgentGatewayError(ctx, status, "failed to accept push notification")
			return
		}
		sendAgentGatewayError(ctx, status, err.Error())
		return
	}
	ctx.SetStatusCode(status)
}

func pushConfigAgentNames(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	names := strings.Split(string(raw), ",")
	result := names[:0]
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			result = append(result, name)
		}
	}
	return result
}

func (h *AgentGatewayHandler) listPushConfigs(ctx *fasthttp.RequestCtx) {
	limit, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	limit, offset = ClampPaginationParams(limit, offset)
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	configs, total, err := h.runtime.ListStoredPushConfigs(workCtx, schemas.AgentPushConfigQuery{
		AgentNames: pushConfigAgentNames(ctx.QueryArgs().Peek("agent_names")),
		TaskID:     string(ctx.QueryArgs().Peek("task_id")),
		ConfigID:   string(ctx.QueryArgs().Peek("config_id")),
		URL:        string(ctx.QueryArgs().Peek("url")),
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent push configurations")
		return
	}
	names, err := h.runtime.ListStoredPushConfigAgentNames(workCtx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent push configuration filters")
		return
	}
	SendJSON(ctx, map[string]any{
		"push_configs": configs,
		"agent_names":  names,
		"count":        len(configs),
		"total_count":  total,
		"limit":        limit,
		"offset":       offset,
	})
}

func (h *AgentGatewayHandler) deletePushConfig(ctx *fasthttp.RequestCtx) {
	agentName, _ := ctx.UserValue("agent").(string)
	taskID, _ := ctx.UserValue("task").(string)
	configID, _ := ctx.UserValue("config").(string)
	if agentName == "" || taskID == "" || configID == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "agent, task, and config are required")
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	deleted, err := h.runtime.DeleteStoredPushConfig(workCtx, agentName, taskID, configID)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to delete agent push configuration")
		return
	}
	if !deleted {
		sendAgentGatewayError(ctx, fasthttp.StatusNotFound, "agent push configuration not found")
		return
	}
	lib.RecordAuditChange(ctx, "agent_push_config.deleted", "agent_push_config", configID, agentName, map[string]any{"agent": agentName, "task_id": taskID, "config_id": configID}, nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// create registers an agent. Request validation and upstream reachability failures
// are client errors; persistence and runtime failures remain internal.
func (h *AgentGatewayHandler) create(ctx *fasthttp.RequestCtx) {
	var req agent.CreateRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "invalid agent registration")
		return
	}
	if rejectAgentSecretReferencesIfAuthBypassed(ctx, req.DiscoveryAuth, req.RuntimeAuth) {
		return
	}
	if bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool); bypassed && len(req.CredentialOrigins) > 0 {
		sendAgentGatewayError(ctx, fasthttp.StatusForbidden, "Changing credential origins requires dashboard authentication")
		return
	}
	if h.refuseAgentTokenExchange(ctx, req.DiscoveryAuth, req.RuntimeAuth, req.ForwardAcceptedCredentialOverridesAuth, true) {
		return
	}
	if refuseAgentIdPClientID(ctx, &req.IdPClientID) {
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	workCtx = agent.WithPublicTargetsOnly(workCtx, bypassed)
	view, err := h.manager.CreateAgentRegistration(workCtx, req)
	if err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "agent.created", "agent", view.Name, view.Name, nil, auditAgentRegistration(&view))
	refreshErr := h.refreshAgent(workCtx, view.Name, false)
	// The keys are reloaded even when the agent's own refresh failed: a retried create is refused
	// as a duplicate, so it would never reload them.
	reloadErr := reloadGrantingVirtualKeys(workCtx, h.governanceManager, view.VirtualKeyIDs)
	if err := errors.Join(refreshErr, reloadErr); err != nil {
		logger.Error("failed to reload in-memory state after creating agent %s: %v", view.Name, err)
		SendReloadFailure(ctx, "Agent created")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusCreated)
	SendJSON(ctx, view)
}

// inspect fetches an agent card without registering it. On
// /api/agents/{name}/inspect it refetches that saved agent's card with its stored
// credentials in place of the masked placeholders the management API returns.
func (h *AgentGatewayHandler) inspect(ctx *fasthttp.RequestCtx) {
	var req agent.InspectRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "invalid agent inspection request")
		return
	}
	if rejectAgentSecretReferencesIfAuthBypassed(ctx, req.DiscoveryAuth) {
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	workCtx = agent.WithPublicTargetsOnly(workCtx, bypassed)
	result, err := h.runtime.Inspect(workCtx, pathName(ctx), req)
	if err != nil {
		// A missing agent is a 404, and a failed agent lookup is a generic 500
		// that carries no store details.
		if errors.Is(err, configstore.ErrNotFound) || errors.Is(err, agent.ErrNotFound) || errors.Is(err, agent.ErrRegistrationLookup) {
			h.managementError(ctx, err)
			return
		}
		var blocked *network.PrivateTargetNotAllowedError
		if errors.As(err, &blocked) || errors.Is(err, agent.ErrInvalidRegistration) {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	SendJSON(ctx, result)
}

// update replaces a registration. A missing agent is distinguished from a rejected
// body so callers get 404 rather than 400 when the target does not exist.
func (h *AgentGatewayHandler) update(ctx *fasthttp.RequestCtx) {
	var req agent.UpdateRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "invalid agent replacement")
		return
	}
	if rejectAgentSecretReferencesIfAuthBypassed(ctx, req.DiscoveryAuth, req.RuntimeAuth) {
		return
	}
	name := pathName(ctx)
	if bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool); bypassed && len(req.CredentialOrigins) > 0 {
		sendAgentGatewayError(ctx, fasthttp.StatusForbidden, "Changing credential origins requires dashboard authentication")
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	workCtx = agent.WithPublicTargetsOnly(workCtx, bypassed)
	// The grants being replaced are read before the write so the virtual keys that
	// lose access are refreshed too, not just the ones that gain it.
	previous, err := h.runtime.Get(workCtx, name)
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	if bypassed {
		req.CredentialOrigins = previous.CredentialOrigins
	}
	if h.refuseAgentTokenExchange(ctx, req.DiscoveryAuth, req.RuntimeAuth, req.ForwardAcceptedCredentialOverridesAuth, !usesTokenExchange(previous.RuntimeAuth)) {
		return
	}
	if req.IdPClientID != nil && strings.TrimSpace(*req.IdPClientID) != previous.IdPClientID && refuseAgentIdPClientID(ctx, req.IdPClientID) {
		return
	}
	view, err := h.manager.UpdateAgentRegistration(workCtx, name, req)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) || errors.Is(err, agent.ErrNotFound) {
			h.managementError(ctx, configstore.ErrNotFound)
			return
		}
		h.registrationMutationError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "agent.updated", "agent", view.Name, view.Name, auditAgentRegistration(&previous), auditAgentRegistration(&view))
	refreshErr := h.refreshAgent(workCtx, view.Name, false)
	// The keys are reloaded even when the agent's own refresh failed: a retry reads the registration
	// already written, which no longer names a key this update dropped.
	reloadErr := reloadGrantingVirtualKeys(workCtx, h.governanceManager, previous.VirtualKeyIDs, view.VirtualKeyIDs)
	if err := errors.Join(refreshErr, reloadErr); err != nil {
		logger.Error("failed to reload in-memory state after updating agent %s: %v", view.Name, err)
		SendReloadFailure(ctx, "Agent updated")
		return
	}
	SendJSON(ctx, view)
}

// list returns redacted registration summaries with a count, including disabled
// agents so administrators can see everything they have configured.
func (h *AgentGatewayHandler) list(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	views, err := h.runtime.List(workCtx)
	if err != nil {
		sendAgentGatewayError(ctx, 500, "failed to list agents")
		return
	}
	SendJSON(ctx, map[string]any{"agents": views, "count": len(views)})
}

// get returns one redacted registration; secrets are never included.
func (h *AgentGatewayHandler) get(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	view, err := h.runtime.Get(workCtx, pathName(ctx))
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	SendJSON(ctx, view)
}

// delete removes a registration and its grants, responding 204 because there is no
// remaining representation to return.
func (h *AgentGatewayHandler) delete(ctx *fasthttp.RequestCtx) {
	name := pathName(ctx)
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	// The registration is read for the audit snapshot.
	previous, err := h.runtime.Get(workCtx, name)
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	saveErr := h.manager.DeleteAgentRegistration(workCtx, name)
	if saveErr != nil && !lib.IsSavedNotApplied(saveErr) {
		h.managementError(ctx, saveErr)
		return
	}
	lib.RecordAuditChange(ctx, "agent.deleted", "agent", name, name, auditAgentRegistration(&previous), nil)
	if saveErr != nil {
		logger.Error("failed to reload in-memory state after deleting agent %s: %v", name, saveErr)
		SendReloadFailure(ctx, "Agent deleted")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

const agentHistoryDefaultLimit = 50

func (h *AgentGatewayHandler) listHistory(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	filter, pagination, err := parseAgentHistorySearch(ctx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	if ctx.QueryArgs().GetBool("hydrate") {
		result, err := h.config.LogsStore.ListAgentLogOperations(logCtx, filter, pagination)
		if err != nil {
			sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent operations")
			return
		}
		sanitizeAgentLogOperations(result.Logs)
		SendJSON(ctx, result)
		return
	}
	result, err := h.config.LogsStore.ListAgentLogHistory(logCtx, filter, pagination)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent history")
		return
	}
	for i := range result.Logs {
		result.Logs[i].Input = sanitizeAgentHistoryPayload(result.Logs[i].Input)
	}
	SendJSON(ctx, result)
}

// deleteHistory serves DELETE /api/agents/history. The store also removes the
// correlated stream-event rows sharing the deleted entries' request IDs.
func (h *AgentGatewayHandler) deleteHistory(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}
	if len(req.IDs) == 0 {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "No log IDs provided")
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	if err := h.config.LogsStore.DeleteAgentLogs(logCtx, req.IDs); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "Failed to delete agent logs")
		return
	}
	lib.RecordAuditChange(ctx, "agent_logs.deleted", "agent_logs", "agent_logs", "Agent logs", auditDeletedIDs(req.IDs), nil)
	SendJSON(ctx, map[string]any{"message": "Agent logs deleted successfully"})
}

func (h *AgentGatewayHandler) historyFilterData(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	dimensions := strings.Split(strings.TrimSpace(string(ctx.QueryArgs().Peek("dimensions"))), ",")
	if len(dimensions) == 1 && dimensions[0] == "" {
		dimensions = nil
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := h.config.LogsStore.GetAgentFilterData(logCtx, dimensions, 100, strings.TrimSpace(string(ctx.QueryArgs().Peek("q"))))
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get agent history filter data")
		return
	}
	SendJSON(ctx, result)
}

// historyStats serves GET /api/agents/history/stats. It reuses the list
// endpoint's filter parsing so every sidebar filter narrows the totals too.
func (h *AgentGatewayHandler) historyStats(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	filter, _, err := parseAgentHistorySearch(ctx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	stats, err := h.config.LogsStore.GetAgentLogStats(logCtx, filter)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get agent history stats")
		return
	}
	SendJSON(ctx, stats)
}

// historyTopAgents serves GET /api/agents/history/top-agents: the ten Agents
// with the most operations under the same filters as the list endpoint.
func (h *AgentGatewayHandler) historyTopAgents(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	filter, _, err := parseAgentHistorySearch(ctx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := h.config.LogsStore.GetAgentTopAgents(logCtx, filter, 10)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get top agents")
		return
	}
	SendJSON(ctx, result)
}

// historyHistogram serves GET /api/agents/history/histogram, the volume chart's
// source. Bucket size follows the same time-range ladder as the LLM histogram.
func (h *AgentGatewayHandler) historyHistogram(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	filter, _, err := parseAgentHistorySearch(ctx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := h.config.LogsStore.GetAgentHistogram(logCtx, filter, calculateBucketSize(filter.StartTime, filter.EndTime))
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get agent history histogram")
		return
	}
	SendJSON(ctx, result)
}

func (h *AgentGatewayHandler) getHistoryEntry(ctx *fasthttp.RequestCtx) {
	if h.config.LogsStore == nil {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return
	}
	id, _ := ctx.UserValue("id").(string)
	if id == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "history entry id is required")
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	if ctx.QueryArgs().GetBool("hydrate") {
		operation, err := h.config.LogsStore.FindAgentLogOperation(logCtx, id)
		if err != nil {
			if errors.Is(err, logstore.ErrNotFound) {
				sendAgentGatewayError(ctx, fasthttp.StatusNotFound, "agent history entry not found")
				return
			}
			sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get agent history entry")
			return
		}
		sanitizeAgentLogOperation(operation)
		SendJSON(ctx, operation)
		return
	}
	entry, err := h.config.LogsStore.FindAgentLog(logCtx, id)
	if err != nil {
		if errors.Is(err, logstore.ErrNotFound) {
			sendAgentGatewayError(ctx, fasthttp.StatusNotFound, "agent history entry not found")
			return
		}
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to get agent history entry")
		return
	}
	detail := newSanitizedAgentLogDetail(entry)
	SendJSON(ctx, detail)
}

func newSanitizedAgentLogDetail(entry *logstore.AgentLog) logstore.AgentLogDetail {
	detail := logstore.NewAgentLogDetail(entry)
	sanitizeAgentLogDetail(&detail)
	return detail
}

// sanitizeAgentLogOperations redacts every request and event payload in a page.
func sanitizeAgentLogOperations(operations []logstore.AgentLogOperation) {
	for i := range operations {
		sanitizeAgentLogOperation(&operations[i])
	}
}

// sanitizeAgentLogOperation redacts one request operation and its child events.
func sanitizeAgentLogOperation(operation *logstore.AgentLogOperation) {
	sanitizeAgentLogDetail(&operation.AgentLogDetail)
	for i := range operation.Events {
		sanitizeAgentLogDetail(&operation.Events[i])
	}
}

// sanitizeAgentLogDetail redacts protocol payloads before they leave the handler.
func sanitizeAgentLogDetail(detail *logstore.AgentLogDetail) {
	detail.RequestBody = sanitizeAgentHistoryPayload(detail.RequestBody)
	detail.ResponseBody = sanitizeAgentHistoryPayload(detail.ResponseBody)
	detail.EventBody = sanitizeAgentHistoryPayload(detail.EventBody)
}

func agentGatewayLogContext(ctx *fasthttp.RequestCtx) *schemas.BifrostContext {
	logCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.VisitUserValuesAll(func(key, value any) {
		logCtx.SetValue(key, value)
	})
	return logCtx
}

func parseAgentHistorySearch(ctx *fasthttp.RequestCtx) (logstore.AgentLogHistoryFilter, logstore.PaginationOptions, error) {
	args := ctx.QueryArgs()
	value := func(name string) string { return strings.TrimSpace(string(args.Peek(name))) }
	values := func(name string) []string { return parseAgentHistoryMultiValue(args, name) }
	filter := logstore.AgentLogHistoryFilter{
		AgentName: values("agent_name"), Operation: values("operation"), UserID: values("user_id"),
		VirtualKeyID: values("virtual_key_id"), TeamID: values("team_id"), CustomerID: values("customer_id"),
		BusinessUnitID: values("business_unit_id"), ProjectID: values("project_id"), RequestID: value("request_id"), TraceID: value("trace_id"),
		TaskID: value("task_id"), ContextID: value("context_id"), PushConfigID: value("push_config_id"),
		DeliveryID: value("delivery_id"), AttemptID: value("attempt_id"), CallerCorrelationID: value("caller_correlation_id"), EventType: values("event_type"), TaskState: values("task_state"), Status: values("status"), RecordKind: values("record_kind"),
		Search: value("search"), GroupSessions: args.GetBool("group_sessions"), CallingAgentClientID: parseAgentHistoryRepeatedValue(args, "calling_agent_client_id"),
	}
	for name, target := range map[string]**time.Time{"start_time": &filter.StartTime, "end_time": &filter.EndTime} {
		if raw := value(name); raw != "" {
			parsed, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return filter, logstore.PaginationOptions{}, fmt.Errorf("invalid %s: must be RFC3339", name)
			}
			*target = &parsed
		}
	}
	limit, offset, err := parseAgentHistoryPagination(ctx)
	// Only timestamp and latency are sortable; anything else falls back to
	// newest-first so an unknown param can never produce an unbounded scan.
	sortBy := "timestamp"
	if value("sort_by") == "latency" {
		sortBy = "latency"
	}
	order := "desc"
	if value("order") == "asc" {
		order = "asc"
	}
	return filter, logstore.PaginationOptions{
		Limit: limit, Offset: offset, SortBy: sortBy, Order: order,
		SelectedID: value("selected_id"),
	}, err
}

// parseAgentHistoryMultiValue reads a filter that may appear as repeated query
// params, as a single comma-separated value, or any mix of the two. Blanks are
// dropped and duplicates collapsed so the resulting IN clause stays minimal.
func parseAgentHistoryMultiValue(args *fasthttp.Args, name string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range args.PeekMulti(name) {
		for _, part := range strings.Split(string(raw), ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, ok := seen[part]; ok {
				continue
			}
			seen[part] = struct{}{}
			out = append(out, part)
		}
	}
	return out
}

// parseAgentHistoryRepeatedValue reads a parameter repeated once per value, taking
// each value whole, commas included, for values such as client IDs that may hold one.
func parseAgentHistoryRepeatedValue(args *fasthttp.Args, name string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range args.PeekMulti(name) {
		value := strings.TrimSpace(string(raw))
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func parseAgentHistoryPagination(ctx *fasthttp.RequestCtx) (int, int, error) {
	limit, offset := agentHistoryDefaultLimit, 0
	if value := string(ctx.QueryArgs().Peek("limit")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 || parsed > logstore.AgentLogHistoryMaxLimit {
			return 0, 0, fmt.Errorf("invalid limit parameter: must be between 1 and %d", logstore.AgentLogHistoryMaxLimit)
		}
		limit = parsed
	}
	if value := string(ctx.QueryArgs().Peek("offset")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return 0, 0, fmt.Errorf("invalid offset parameter: must be a non-negative number")
		}
		offset = parsed
	}
	return limit, offset, nil
}

func sanitizeAgentHistoryPayload(payload *string) *string {
	if payload == nil || *payload == "" {
		return payload
	}
	var value any
	if err := json.Unmarshal([]byte(*payload), &value); err != nil {
		return payload
	}
	redactAgentHistorySecrets(value)
	data, err := json.Marshal(value)
	if err != nil {
		return payload
	}
	result := string(data)
	return &result
}

// redactAgentHistorySecrets removes credentials while preserving public OAuth definitions.
func redactAgentHistorySecrets(value any) {
	redactAgentHistoryValue(value, false)
}

// redactAgentHistoryValue tracks OAuth scheme definitions to distinguish public authorization fields from credentials.
func redactAgentHistoryValue(value any, oauthDefinition bool) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			normalized := strings.ToLower(strings.TrimSpace(key))
			_, flowDefinition := child.(map[string]any)
			publicOAuthField := oauthDefinition && (key == "authorizationCode" && flowDefinition || key == "authorizationUrl")
			if !publicOAuthField && (schemas.IsSensitiveHeader(normalized) || normalized == "password" || normalized == "client_secret" || normalized == "access_token" || normalized == "refresh_token") {
				typed[key] = schemas.RedactedAttrValue
				continue
			}
			redactAgentHistoryValue(child, oauthDefinition || key == "oauth2SecurityScheme")
		}
	case []any:
		for _, child := range typed {
			redactAgentHistoryValue(child, oauthDefinition)
		}
	}
}

// usesTokenExchange reports whether an agent's runtime auth exchanges each
// caller's identity-provider token.
func usesTokenExchange(auth *schemas.UpstreamAuth) bool {
	return auth != nil && auth.Type == schemas.MCPAuthTypeTokenExchange
}

// refuseAgentTokenExchange answers a request whose token_exchange runtime auth
// cannot be saved, with the checks MCP clients get in the same order, and
// reports whether it did. switching is set on create and on an update that turns
// token_exchange on; an agent already on it only has its settings checked,
// since its masked secrets and resend rule are resolved by the manager.
func (h *AgentGatewayHandler) refuseAgentTokenExchange(ctx *fasthttp.RequestCtx, discoveryAuth, runtimeAuth *schemas.UpstreamAuth, overridesAuth, switching bool) bool {
	if !usesTokenExchange(runtimeAuth) {
		return false
	}
	provider := h.config.OAuthProvider
	if switching {
		if isEnterprise, _ := ctx.UserValue(schemas.BifrostContextKeyIsEnterprise).(bool); !isEnterprise {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "auth_type 'token_exchange' is not supported")
			return true
		}
		if provider == nil || !provider.TokenExchangeAvailable() {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "auth_type 'token_exchange' requires user-identity authentication with an exchange client to be configured")
			return true
		}
	}
	if err := runtimeAuth.TokenExchange.Validate(); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return true
	}
	if provider != nil {
		// On update the secrets are still the masked values the editor sent back:
		// the manager restores them later. Validators check the non-secret
		// settings only.
		if err := provider.ValidateTokenExchangeConfig(ctx, runtimeAuth.TokenExchange); err != nil {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
			return true
		}
	}
	if switching {
		// Requests carrying both an identity token and a virtual key are refused
		// under 'error', so the two settings are kept apart in both directions.
		if h.config.ClientSettings().DualCredentialConflictBehavior == configstoreTables.DualCredentialConflictBehaviorError {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "auth_type 'token_exchange' cannot be used while dual_credential_conflict_behavior is 'error': change it to 'prefer_idp' or 'prefer_vk' first")
			return true
		}
	}
	if err := agent.ValidateCallerBoundAuth(discoveryAuth, runtimeAuth, overridesAuth); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return true
	}
	return false
}

// refuseAgentIdPClientID answers a request that links an identity-provider
// client ID on a build other than Enterprise, and reports whether it did. A nil
// or blank value links nothing and is left to the manager. An update that sends
// back the client ID the agent already links is not passed here.
func refuseAgentIdPClientID(ctx *fasthttp.RequestCtx, clientID *string) bool {
	if clientID == nil || strings.TrimSpace(*clientID) == "" {
		return false
	}
	if isEnterprise, _ := ctx.UserValue(schemas.BifrostContextKeyIsEnterprise).(bool); isEnterprise {
		return false
	}
	sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "idp_client_id is not supported")
	return true
}

// registrationMutationError exposes only errors that the caller can correct.
func (h *AgentGatewayHandler) registrationMutationError(ctx *fasthttp.RequestCtx, err error) {
	var inUse *configstore.ErrAgentIdPClientIDInUse
	if errors.As(err, &inUse) {
		sendAgentGatewayError(ctx, fasthttp.StatusConflict, inUse.Error())
		return
	}
	if errors.Is(err, agent.ErrInvalidRegistration) {
		var upstream *agent.UpstreamError
		if errors.As(err, &upstream) {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "agent operation failed")
}

// managementError maps store errors to responses, reporting 404 only for a genuine
// missing record and otherwise a generic 500 so internal failure details are not
// leaked to API clients.
func (h *AgentGatewayHandler) managementError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrNotFound) || errors.Is(err, agent.ErrNotFound) {
		sendAgentGatewayError(ctx, 404, "agent not found")
		return
	}
	sendAgentGatewayError(ctx, 500, "agent operation failed")
}

// card serves the gateway agent card. It goes through the same authenticated path
// as protocol traffic so card content is governed rather than freely enumerable.
func (h *AgentGatewayHandler) card(ctx *fasthttp.RequestCtx) {
	h.serveProtocol(ctx, agentBindingCard)
}

// protocol serves A2A JSON-RPC calls for one agent.
func (h *AgentGatewayHandler) protocol(ctx *fasthttp.RequestCtx) {
	h.serveProtocol(ctx, agentBindingJSONRPC)
}

// rest serves A2A HTTP+JSON calls for one agent, through the identical security
// path as JSON-RPC.
func (h *AgentGatewayHandler) rest(ctx *fasthttp.RequestCtx) {
	h.serveProtocol(ctx, agentBindingREST)
}

// serveProtocol performs protocol dispatch after HTTP middleware has established
// authentication. Authorization remains in PreA2A after SDK decoding.
func (h *AgentGatewayHandler) serveProtocol(ctx *fasthttp.RequestCtx, binding agentBinding) {
	baseURL := strings.TrimRight(h.config.GetA2AExternalClientURL(), "/")
	if baseURL == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "agent gateway disabled: configure a2a_external_client_url")
		return
	}
	authentication, _ := ctx.UserValue(agentGatewayAuthenticationContextKey).(agentAuthenticationResult)
	name := pathName(ctx)
	var handler http.Handler
	var found bool
	switch binding {
	case agentBindingCard:
		handler, found = h.runtime.CardHandler(name, baseURL)
	case agentBindingREST:
		handler, found = h.runtime.RESTHandler(name)
		if found {
			// The SDK's REST routes are declared relative to the binding's mount
			// point, so the explicit agent-scoped REST prefix is removed before dispatch.
			handler = http.StripPrefix("/agents/a2a/"+name+agent.GatewayRESTPathSuffix, handler)
		}
	default:
		handler, found = h.runtime.ProtocolHandler(name)
		if found {
			// Keep the SDK JSON-RPC handler mounted at its transport root after
			// matching the explicit agent-scoped JSON-RPC suffix.
			handler = http.StripPrefix("/agents/a2a/"+name+agent.GatewayJSONRPCPathSuffix, handler)
		}
	}
	if !found {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	if binding != agentBindingCard {
		// a2a.normalize is the protocol-version check plus the JSON-RPC params-key
		// normalization (an unmarshal/re-marshal of the request body), surfaced as
		// its own overhead bucket instead of hiding in the residual.
		t, h := startTransportSpan(ctx, "a2a.normalize")
		supported := supportedA2AVersion(string(ctx.Request.Header.Peek("A2A-Version")))
		if supported && binding == agentBindingJSONRPC {
			normalizeJSONRPCParamKeys(ctx)
		}
		if t != nil {
			t.EndSpan(h, schemas.SpanStatusOk, "")
		}
		if !supported {
			writeVersionNotSupported(ctx, binding)
			return
		}
	}
	downstreamTransport := binding.String()
	requestOrigin := baseURL
	ctx.SetUserValue(schemas.BifrostContextKeyA2ADownstreamTransport, downstreamTransport)
	ctx.SetUserValue(schemas.BifrostContextKeyA2ARequestOrigin, requestOrigin)
	if bifrostCtx, ok := ctx.UserValue(agentGatewayBifrostContextKey).(*schemas.BifrostContext); ok {
		bifrostCtx.SetValue(schemas.BifrostContextKeyA2ADownstreamTransport, downstreamTransport)
		bifrostCtx.SetValue(schemas.BifrostContextKeyA2ARequestOrigin, requestOrigin)
	}
	isStreaming := streamingA2ARequest(ctx, binding)
	if isStreaming {
		ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)
	}
	// Streaming handlers hold ServeHTTP open for the entire stream, so the
	// dispatch phase span (whose self-time would then be dominated by upstream
	// wait) is only opened for unary operations.
	serveNetHTTP(ctx, handler, authentication, !isStreaming, isStreaming)
	if binding == agentBindingCard {
		h.setCardCachingHeaders(ctx, name)
	}
}

// setCardCachingHeaders makes Agent Cards privately cacheable but requires clients
// to revalidate before reuse. Revalidation is necessary because authentication policy
// can change independently of the card body; the authentication middleware must see
// every request before a cached anonymous response can be reused.
func (h *AgentGatewayHandler) setCardCachingHeaders(ctx *fasthttp.RequestCtx, name string) {
	if ctx.Response.StatusCode() != fasthttp.StatusOK || ctx.Response.IsBodyStream() {
		return
	}
	ctx.Response.Header.Set(fasthttp.HeaderCacheControl, "private, no-cache")
	ctx.Response.Header.Set(fasthttp.HeaderVary, "Authorization, x-bf-vk, api-key, x-api-key, x-goog-api-key, xi-api-key")
	sum := sha256.Sum256(ctx.Response.Body())
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	ctx.Response.Header.Set(fasthttp.HeaderETag, etag)
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	if view, err := h.runtime.Get(workCtx, name); err == nil && !view.UpdatedAt.IsZero() {
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, view.UpdatedAt.UTC().Format(http.TimeFormat))
	}
	if etagMatches(string(ctx.Request.Header.Peek(fasthttp.HeaderIfNoneMatch)), etag) {
		ctx.Response.ResetBody()
		ctx.Response.SetStatusCode(fasthttp.StatusNotModified)
	}
}

func etagMatches(ifNoneMatch, etag string) bool {
	for value := range strings.SplitSeq(ifNoneMatch, ",") {
		value = strings.TrimSpace(value)
		if value == "*" || value == etag || strings.TrimPrefix(value, "W/") == etag {
			return true
		}
	}
	return false
}

// normalizeJSONRPCParamKeys rewrites snake_case top-level params keys to their
// lowerCamelCase JSON names when the camelCase key is absent. A2A v1 mandates
// ProtoJSON serialization, whose parsers must accept both the proto field name
// and the JSON name; the a2a-go JSON-RPC server only decodes the camelCase
// form, so without this compensation spec-valid requests silently lose fields.
// Only top-level params keys are proto fields; nested user-controlled maps
// (such as metadata) are left untouched.
func normalizeJSONRPCParamKeys(ctx *fasthttp.RequestCtx) {
	var request map[string]json.RawMessage
	if json.Unmarshal(ctx.PostBody(), &request) != nil {
		return
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(request["params"], &params) != nil {
		return
	}
	changed := false
	for key, value := range params {
		if !strings.Contains(key, "_") {
			continue
		}
		camel := snakeToCamel(key)
		if _, exists := params[camel]; exists {
			continue
		}
		delete(params, key)
		params[camel] = value
		changed = true
	}
	if !changed {
		return
	}
	rewritten, err := json.Marshal(params)
	if err != nil {
		return
	}
	request["params"] = rewritten
	body, err := json.Marshal(request)
	if err != nil {
		return
	}
	ctx.Request.SetBody(body)
}

// snakeToCamel converts a proto field name to its ProtoJSON lowerCamelCase name.
func snakeToCamel(name string) string {
	parts := strings.Split(name, "_")
	var b strings.Builder
	for i, part := range parts {
		if i == 0 || part == "" {
			b.WriteString(part)
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(part[1:])
	}
	return b.String()
}

// supportedA2AVersion accepts an absent or empty version (the SDK applies its
// own default) and any 1.x version, matching the gateway's strict-v1 contract.
func supportedA2AVersion(version string) bool {
	if version == "" {
		return true
	}
	major, _, _ := strings.Cut(version, ".")
	return major == "1"
}

// writeVersionNotSupported rejects a request whose declared A2A-Version the
// gateway does not speak, using the SDK's wire mapping for
// a2a.ErrVersionNotSupported: JSON-RPC code -32009, REST 400 FAILED_PRECONDITION.
func writeVersionNotSupported(ctx *fasthttp.RequestCtx, binding agentBinding) {
	const message = "this version is not supported"
	ctx.Response.Header.SetContentType("application/json")
	if binding == agentBindingJSONRPC {
		ctx.SetStatusCode(fasthttp.StatusOK)
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": jsonRPCRequestID(ctx.PostBody()), "error": map[string]any{"code": -32009, "message": message}})
		ctx.SetBody(body)
		return
	}
	ctx.SetStatusCode(fasthttp.StatusBadRequest)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": fasthttp.StatusBadRequest, "status": "FAILED_PRECONDITION", "message": message}})
	ctx.SetBody(body)
}

// AgentGatewayAuthenticationMiddleware authenticates A2A protocol requests at
// the HTTP boundary. Enterprise middleware may first stamp a user onto generic
// fasthttp context; the injected generic resolver maps that principal to an
// effective governance scope without exposing enterprise types to OSS.
func AgentGatewayAuthenticationMiddleware(config *lib.Config, validator AgentGatewayVirtualKeyValidator, identityResolver AgentGatewayIdentityResolver) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			// a2a.auth measures only the gateway's own auth work (VK lookup and
			// validation, identity resolution, grant settling); it ends before the
			// next handler runs so downstream time is excluded.
			markAuthenticationStepReached(ctx)
			spanTracer, spanHandle := startTransportSpan(ctx, "a2a.auth")
			authSpanEnded := false
			endAuthSpan := func() {
				if spanTracer != nil && !authSpanEnded {
					authSpanEnded = true
					spanTracer.EndSpan(spanHandle, schemas.SpanStatusOk, "")
				}
			}
			defer endAuthSpan()
			binding := agentProtocolBinding(ctx)
			// refuse answers the request as unauthenticated and records why, so the
			// refusal observer can log it and the auth span reports the failure.
			refuse := func(reason schemas.AuthenticationRefusalReason) {
				SetAuthenticationRefusalReason(ctx, reason)
				if spanTracer != nil && !authSpanEnded {
					authSpanEnded = true
					spanTracer.SetAttribute(spanHandle, schemas.AttrBifrostAuthenticationRefusalReason, string(reason))
					spanTracer.EndSpan(spanHandle, schemas.SpanStatusError, "authentication required")
				}
				writeProtocolDenial(ctx, binding)
			}
			admit := func(authentication agentAuthenticationResult) {
				settleAgentGatewayGrant(ctx, authentication)
				ctx.SetUserValue(agentGatewayAuthenticationContextKey, authentication)
				markAuthenticationAdmitted(ctx)
				endAuthSpan()
				next(ctx)
			}

			enforceAuth := config.ClientSettings().EnforceAuthOnInference

			rawVirtualKey, source := lib.ResolveVirtualKeyFromHeaders(ctx)
			userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)

			// An explicitly selected credential always wins. It must be validated
			// before considering a pre-authenticated principal, and an invalid value
			// never falls back to that principal.
			if rawVirtualKey != "" {
				if validator == nil {
					refuse(schemas.AuthenticationRefusalAuthenticationUnavailable)
					return
				}
				vk, ok := validator.GetVirtualKey(ctx, rawVirtualKey)
				if !ok || vk == nil || !vk.Active {
					refuse(schemas.AuthenticationRefusalCredentialInvalid)
					return
				}
				authentication := agentAuthenticationResult{credentialSource: source, rawVirtualKey: vk.Value}
				if header := source.HeaderName(); header != "" {
					authentication.acceptedCredential = &schemas.AcceptedBifrostCredential{
						Header: header,
						Value:  strings.TrimSpace(string(ctx.Request.Header.Peek(header))),
					}
				}
				removeBifrostIdentityHeader(ctx, authentication)
				admit(authentication)
				return
			}

			if userID != "" {
				authentication := agentAuthenticationResult{userID: userID}
				if identityResolver != nil {
					authorization := strings.TrimSpace(string(ctx.Request.Header.Peek(fasthttp.HeaderAuthorization)))
					if identity, ok := identityResolver(ctx, authorization); ok && identity.UserID == userID {
						authentication.acceptedCredential = &schemas.AcceptedBifrostCredential{Header: fasthttp.HeaderAuthorization, Value: authorization}
						authentication.callingAgentClientID = identity.CallingClientID
						authentication.callingAgentName = callingAgentName(config.LiveStore, identity.CallingClientID)
					}
				}
				removeBifrostIdentityHeader(ctx, authentication)
				admit(authentication)
				return
			}

			if enforceAuth {
				refuse(schemas.AuthenticationRefusalCredentialRequired)
				return
			}
			admit(agentAuthenticationResult{})
		}
	}
}

func settleAgentGatewayGrant(ctx *fasthttp.RequestCtx, authentication agentAuthenticationResult) {
	bifrostCtx := bifrostIdentityContext(ctx, context.Background(), authentication)
	ctx.SetUserValue(agentGatewayBifrostContextKey, bifrostCtx)
}

// removeBifrostIdentityHeader prevents the gateway's own credential from crossing
// into the upstream trust domain, where it would be meaningless and a leak. It
// removes only the credential source the shared resolver actually selected, so
// all other headers remain available to the upstream agent.
//
// This is deliberately narrower than the core's sanitizeUpstreamHeaders, which
// always drops x-bf-vk but forwards Authorization/x-api-key/x-goog-api-key
// because those may legitimately be the caller's upstream credentials. Only the
// gateway knows which one of them was consumed as Bifrost identity.
func removeBifrostIdentityHeader(ctx *fasthttp.RequestCtx, authentication agentAuthenticationResult) {
	if header := authentication.credentialSource.HeaderName(); header != "" {
		ctx.Request.Header.Del(header)
		return
	}
	if authentication.acceptedCredential != nil {
		ctx.Request.Header.Del(authentication.acceptedCredential.Header)
	}
}

// agentProtocolBinding returns the A2A binding of a protocol route, read from the path after the
// agent's name so that a name such as "restaurant" or "json-rpc-proxy" cannot select a binding.
func agentProtocolBinding(ctx *fasthttp.RequestCtx) agentBinding {
	const prefix = "/agents/a2a/"
	route := ctx.Path()
	if name := pathName(ctx); bytes.HasPrefix(route, []byte(prefix)) && string(route[len(prefix):min(len(route), len(prefix)+len(name))]) == name {
		route = route[len(prefix)+len(name):]
	}
	switch {
	case string(route) == agent.GatewayJSONRPCPathSuffix:
		return agentBindingJSONRPC
	case len(route) > len(agent.GatewayRESTPathSuffix) && string(route[:len(agent.GatewayRESTPathSuffix)+1]) == agent.GatewayRESTPathSuffix+"/":
		return agentBindingREST
	default:
		return agentBindingCard
	}
}

// AuthenticationRefusalMiddleware records A2A protocol requests refused for
// their credentials, by the Agent Gateway or by any authentication before it,
// as Agent Logs rows with operation spans and metrics. It belongs at the point
// in the chain where authentication starts. Only operations the gateway serves
// are recorded, and only for registered, enabled agents.
func (h *AgentGatewayHandler) AuthenticationRefusalMiddleware() schemas.BifrostHTTPMiddleware {
	return authenticationRefusalObserver(func(ctx *fasthttp.RequestCtx, refusal schemas.AuthenticationRefusal) {
		binding := agentProtocolBinding(ctx)
		requestType, ok := refusedA2AOperation(ctx, binding)
		if !ok {
			return
		}
		refusalCtx := httpAuthenticationRefusalContext(ctx)
		refusalCtx.SetValue(schemas.BifrostContextKeyA2ADownstreamTransport, binding.String())
		h.runtime.RecordAuthenticationRefusal(refusalCtx, pathName(ctx), requestType, refusal)
	})
}

// refusedA2AOperation names the operation a refused protocol request asked for,
// from the routes the gateway serves: the public card, a JSON-RPC method, or a
// REST route as the A2A SDK maps them. Anything else is not an A2A operation
// and is not recorded.
func refusedA2AOperation(ctx *fasthttp.RequestCtx, binding agentBinding) (schemas.A2ARequestType, bool) {
	switch binding {
	case agentBindingCard:
		return schemas.A2ARequestTypeGetAgentCard, true
	case agentBindingJSONRPC:
		return a2aRequestTypeForOperation(gjson.GetBytes(refusalBody(ctx), "method").Str)
	}
	restPath, _ := ctx.UserValue("restpath").(string)
	// The SDK serves no REST route with a trailing slash.
	if strings.HasSuffix(restPath, "/") {
		return "", false
	}
	segments := strings.Split(strings.Trim(restPath, "/"), "/")
	method := string(ctx.Method())
	switch {
	case len(segments) == 1 && segments[0] == "message:send" && method == fasthttp.MethodPost:
		return schemas.A2ARequestTypeSendMessage, true
	case len(segments) == 1 && segments[0] == "message:stream" && method == fasthttp.MethodPost:
		return schemas.A2ARequestTypeSendStreamingMessage, true
	case len(segments) == 1 && segments[0] == "extendedAgentCard" && method == fasthttp.MethodGet:
		return schemas.A2ARequestTypeGetExtendedAgentCard, true
	case len(segments) == 1 && segments[0] == "tasks" && method == fasthttp.MethodGet:
		return schemas.A2ARequestTypeListTasks, true
	case len(segments) == 2 && segments[0] == "tasks" && !strings.HasPrefix(segments[1], ":"):
		switch {
		case strings.HasSuffix(segments[1], ":subscribe") && (method == fasthttp.MethodGet || method == fasthttp.MethodPost):
			return schemas.A2ARequestTypeSubscribeToTask, true
		case strings.HasSuffix(segments[1], ":cancel") && method == fasthttp.MethodPost:
			return schemas.A2ARequestTypeCancelTask, true
		case method == fasthttp.MethodGet:
			return schemas.A2ARequestTypeGetTask, true
		}
	case len(segments) == 3 && segments[0] == "tasks" && segments[2] == "pushNotificationConfigs":
		switch method {
		case fasthttp.MethodPost:
			return schemas.A2ARequestTypeCreateTaskPushConfig, true
		case fasthttp.MethodGet:
			return schemas.A2ARequestTypeListTaskPushConfigs, true
		}
	case len(segments) == 4 && segments[0] == "tasks" && segments[2] == "pushNotificationConfigs":
		switch method {
		case fasthttp.MethodGet:
			return schemas.A2ARequestTypeGetTaskPushConfig, true
		case fasthttp.MethodDelete:
			return schemas.A2ARequestTypeDeleteTaskPushConfig, true
		}
	}
	return "", false
}

// a2aOperationRequestTypes lists the operations a caller can invoke by name, on
// JSON-RPC and gRPC.
var a2aOperationRequestTypes = []schemas.A2ARequestType{
	schemas.A2ARequestTypeGetExtendedAgentCard,
	schemas.A2ARequestTypeSendMessage,
	schemas.A2ARequestTypeSendStreamingMessage,
	schemas.A2ARequestTypeGetTask,
	schemas.A2ARequestTypeListTasks,
	schemas.A2ARequestTypeCancelTask,
	schemas.A2ARequestTypeSubscribeToTask,
	schemas.A2ARequestTypeCreateTaskPushConfig,
	schemas.A2ARequestTypeGetTaskPushConfig,
	schemas.A2ARequestTypeListTaskPushConfigs,
	schemas.A2ARequestTypeDeleteTaskPushConfig,
}

// a2aRequestTypeForOperation maps an A2A operation name (a JSON-RPC method or a
// gRPC method) to its request type.
func a2aRequestTypeForOperation(name string) (schemas.A2ARequestType, bool) {
	for _, requestType := range a2aOperationRequestTypes {
		if requestType.OperationName() == name {
			return requestType, true
		}
	}
	return "", false
}

// writeProtocolDenial rejects an unauthenticated request with a 401, preserving
// normal HTTP behavior for the public card while making pre-SDK protocol
// denials native to the selected A2A binding.
func writeProtocolDenial(ctx *fasthttp.RequestCtx, binding agentBinding) {
	const message = "authentication required"
	ctx.Response.Header.Set("WWW-Authenticate", `ApiKey name="x-bf-vk", in="header"`)
	if binding == agentBindingCard {
		ctx.SetStatusCode(fasthttp.StatusUnauthorized)
		return
	}
	metadata := map[string]string{}
	if requestID := safeRequestID(ctx); requestID != "" {
		metadata["requestId"] = requestID
	}
	detail := map[string]any{
		"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
		"reason": "UNAUTHENTICATED",
		"domain": a2a.ProtocolDomain,
	}
	if len(metadata) > 0 {
		detail["metadata"] = metadata
	}
	ctx.Response.Header.SetContentType("application/json")
	ctx.SetStatusCode(fasthttp.StatusUnauthorized)
	if binding == agentBindingJSONRPC {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": jsonRPCRequestID(ctx.PostBody()), "error": map[string]any{"code": -31401, "message": message, "data": []any{detail}}})
		ctx.SetBody(body)
		return
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": fasthttp.StatusUnauthorized, "status": "UNAUTHENTICATED", "message": message, "details": []any{detail}}})
	ctx.SetBody(body)
}

// streamingA2ARequest reports whether the inbound protocol request selects a
// streaming operation: the JSON-RPC streaming methods, or the REST custom verbs
// message:stream and tasks/{id}:subscribe.
func streamingA2ARequest(ctx *fasthttp.RequestCtx, binding agentBinding) bool {
	switch binding {
	case agentBindingJSONRPC:
		var request struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(ctx.PostBody(), &request) != nil {
			return false
		}
		return request.Method == "SendStreamingMessage" || request.Method == "SubscribeToTask"
	case agentBindingREST:
		path := string(ctx.Path())
		return strings.HasSuffix(path, ":stream") || strings.HasSuffix(path, ":subscribe")
	default:
		return false
	}
}

// dispatchSpan carries the a2a.dispatch span handle plus the span ID that was
// active when it opened, so endDispatchSpan can restore the prior parent. The
// zero value is a valid no-op (no tracer on the context).
type dispatchSpan struct {
	tracer schemas.Tracer
	h      schemas.SpanHandle
	ctx    *schemas.BifrostContext
	prev   any
}

// startDispatchSpan opens the a2a.dispatch overhead phase span and installs it
// as the active parent on the Bifrost context, mirroring the manager's phase
// spans so child spans subtract from its self-time in the overhead breakdown.
func startDispatchSpan(ctx *schemas.BifrostContext) dispatchSpan {
	if ctx == nil {
		return dispatchSpan{}
	}
	tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if tracer == nil {
		return dispatchSpan{}
	}
	prev := ctx.Value(schemas.BifrostContextKeySpanID)
	id, h := tracer.StartSpanID(ctx, "a2a.dispatch", schemas.SpanKindInternal)
	if h == nil {
		return dispatchSpan{}
	}
	ctx.SetValue(schemas.BifrostContextKeySpanID, id)
	return dispatchSpan{tracer: tracer, h: h, ctx: ctx, prev: prev}
}

// endDispatchSpan restores the parent that was active before dispatch and
// closes the span. Zero-value safe.
func endDispatchSpan(ds dispatchSpan) {
	if ds.h == nil {
		return
	}
	ds.ctx.SetValue(schemas.BifrostContextKeySpanID, ds.prev)
	ds.tracer.EndSpan(ds.h, schemas.SpanStatusOk, "")
}

// jsonRPCRequestID extracts the request id from a JSON-RPC request body for
// echoing in error responses, defaulting to null when absent or invalid.
func jsonRPCRequestID(body []byte) json.RawMessage {
	var request struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &request) == nil && validJSONRPCID(request.ID) {
		return request.ID
	}
	return json.RawMessage("null")
}

func validJSONRPCID(id json.RawMessage) bool {
	if len(id) == 0 || string(id) == "null" {
		return false
	}
	var value any
	if json.Unmarshal(id, &value) != nil {
		return false
	}
	switch value.(type) {
	case string, float64:
		return true
	default:
		return false
	}
}

func safeRequestID(ctx *fasthttp.RequestCtx) string {
	if requestID, ok := ctx.UserValue(schemas.BifrostContextKeyRequestID).(string); ok {
		return requestID
	}
	return ""
}

// pathName extracts the agent name from the route.
func pathName(ctx *fasthttp.RequestCtx) string { v, _ := ctx.UserValue("name").(string); return v }

// serveNetHTTP bridges fasthttp to the SDK's net/http handlers and re-attaches the
// authenticated identity as a Bifrost context, so downstream governance and logging
// see the same principal even though the credential header was removed from the
// proxied request. Cancelling the context when the handler returns is what stops
// its cancellation watcher, so the goroutine does not outlive the request.
//
// The response writer is wrapped so a failed write also cancels the context. On
// this bridge the request context is the fasthttp RequestCtx, which — unlike a
// net/http server's request context — is not ended when the client disconnects,
// so a vanished SSE consumer would otherwise leave the upstream stream running
// forever. The failing write is the disconnect signal.
func serveNetHTTP(ctx *fasthttp.RequestCtx, handler http.Handler, authentication agentAuthenticationResult, spanDispatch, completeTrace bool) {
	traceCompleter, _ := ctx.UserValue(schemas.BifrostContextKeyTraceCompleter).(func([]schemas.PluginLogEntry))
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		bifrostCtx, _ := ctx.UserValue(agentGatewayBifrostContextKey).(*schemas.BifrostContext)
		if bifrostCtx == nil {
			bifrostCtx = bifrostIdentityContext(ctx, req.Context(), authentication)
		}
		defer bifrostCtx.Cancel()
		if completeTrace && traceCompleter != nil {
			defer traceCompleter(nil)
		}
		if spanDispatch {
			// a2a.dispatch covers the SDK handler machinery (JSON-RPC/REST
			// decode, routing, response marshal and write). It is installed as
			// the active parent so the manager and plugin phase spans nest under
			// it and subtract from its self-time, leaving only the SDK slice.
			defer endDispatchSpan(startDispatchSpan(bifrostCtx))
		}
		handler.ServeHTTP(&disconnectAwareWriter{ResponseWriter: w, onWriteError: bifrostCtx.Cancel}, req.WithContext(bifrostCtx))
	})
	fasthttpadaptor.NewFastHTTPHandler(wrapped)(ctx)
}

// disconnectAwareWriter reports a downstream disconnect by invoking onWriteError
// the first time a body write fails. Flush is forwarded explicitly because the
// fasthttp bridge only switches from buffering the whole response to streaming it
// when the handler flushes; losing that method would turn every SSE stream into a
// single flush at the end.
type disconnectAwareWriter struct {
	http.ResponseWriter
	onWriteError func()
}

func (w *disconnectAwareWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.onWriteError()
	}
	return n, err
}

// WriteHeader flushes SSE headers through the fasthttp bridge immediately. The
// SDK's SSE writer sets headers without flushing, and the bridge only starts
// streaming on the first flush; a subscription whose first upstream event is not
// immediate would otherwise leave the downstream client waiting for response
// headers until it times out.
func (w *disconnectAwareWriter) WriteHeader(statusCode int) {
	w.ResponseWriter.WriteHeader(statusCode)
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		w.Flush()
	}
}

func (w *disconnectAwareWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying writer to net/http's ResponseController, so any
// capability this wrapper does not forward explicitly remains reachable.
func (w *disconnectAwareWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// bifrostIdentityContext publishes the authenticated principal onto a Bifrost
// context in exactly the form plugins expect. It is shared by the admission check
// and the proxied request so the governance plugin decides against the same
// identity it later bills, and only the raw virtual key is published: the resolved
// VK row ID is owned by the governance plugin
// (BifrostContextKeyGovernanceVirtualKeyID is explicitly documented as never being
// set manually).
func bifrostIdentityContext(fastCtx *fasthttp.RequestCtx, parent context.Context, authentication agentAuthenticationResult) *schemas.BifrostContext {
	bifrostCtx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	fastCtx.VisitUserValuesAll(func(key, value any) {
		bifrostCtx.SetValue(key, value)
	})
	requestHeaders := make(map[string]string)
	fastCtx.Request.Header.All()(func(key, value []byte) bool {
		requestHeaders[strings.ToLower(string(key))] = string(value)
		return true
	})
	bifrostCtx.SetValue(schemas.BifrostContextKeyRequestHeaders, requestHeaders)
	if authentication.acceptedCredential != nil {
		bifrostCtx.SetValue(schemas.BifrostContextKeyAcceptedCredential, *authentication.acceptedCredential)
	}
	if authentication.rawVirtualKey != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, authentication.rawVirtualKey)
	}
	if authentication.userID != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, authentication.userID)
	}
	if authentication.callingAgentClientID != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyCallingAgentClientID, authentication.callingAgentClientID)
	}
	if authentication.callingAgentName != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyCallingAgentName, authentication.callingAgentName)
	}
	lib.SettleIdentity(bifrostCtx)
	return bifrostCtx
}

// sendAgentGatewayError reports a gateway-generated failure without changing other transports' attribution.
func sendAgentGatewayError(ctx *fasthttp.RequestCtx, statusCode int, message string) {
	SendBifrostError(ctx, &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: message},
	})
}

// auditAgentRegistration snapshots an already-redacted agent registration, also masking credentials embedded in its card URL.
func auditAgentRegistration(view *schemas.AgentRegistrationView) json.RawMessage {
	if view == nil {
		return nil
	}
	c := *view
	c.AgentCardURL = lib.RedactURLCredentials(c.AgentCardURL)
	c.DiscoveryAuth = c.DiscoveryAuth.Redacted()
	c.RuntimeAuth = c.RuntimeAuth.Redacted()
	return lib.AuditSnapshot(c)
}
