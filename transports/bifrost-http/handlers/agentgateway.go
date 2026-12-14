package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

// agentAuthenticationResult is the authentication decision established by the
// Agent Gateway HTTP middleware and propagated through generic request context.
type agentAuthenticationResult struct {
	credentialSource   lib.VirtualKeyHeaderSource
	userID             string
	rawVirtualKey      string
	acceptedCredential *schemas.AcceptedBifrostCredential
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

// AgentGatewayIdentityResolver validates an Authorization credential and returns
// the local user identity it represents. When nil, no credential identity is resolved.
type AgentGatewayIdentityResolver func(context.Context, string) (string, bool)

// AgentGatewayVirtualKeyValidator is the narrow governance-cache contract used
// by Agent Gateway authentication middleware. Authentication remains DB-free.
type AgentGatewayVirtualKeyValidator interface {
	GetVirtualKey(ctx context.Context, value string) (*registry.VirtualKey, bool)
}

// AgentManager makes memory follow the registration writes the handler makes: the live-store
// record, the agent's runtime, and any coordination a deployment adds. Every reload or removal
// returns its error once the write is committed; the handler answers it with SendReloadFailure. It
// also reaches the agent runtime for the agent gateway handler and the gRPC binding, which hold no
// runtime of their own: validation before a write, the bindings each agent serves, and the stored
// push configurations. Every method names an agent by its ID; the handler resolves the name a
// gateway URL carries.
type AgentManager interface {
	// ReloadAgentRegistration brings the row of the registration with ID id, just written, into the
	// live store, retried with lib.RefreshRetry unless opts are given, then rebuilds the agent's
	// runtime from the account. When the re-read fails, the record and the runtime keep their previous state and the
	// error is a *lib.SavedNotAppliedError. A registration the runtime's validator refuses is a
	// *lib.NotAppliedError, with the previous runtime still serving; both are saved but not applied
	// (lib.IsSavedNotApplied).
	ReloadAgentRegistration(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	// RemoveAgentRegistration retires the runtime of the deleted registration with ID id and drops
	// its record; the records that held a grant of the agent are re-read. The removal stands
	// whatever the re-read returns; a failed re-read is a *lib.SavedNotAppliedError.
	RemoveAgentRegistration(ctx context.Context, id string) error
	// ValidateAgent checks a registration a create or update is about to write with the one
	// registration validator the runtime runs again when it builds the agent, and proves an enabled
	// one's upstream reachable; a refused registration wraps agent.ErrInvalidRegistration.
	ValidateAgent(ctx context.Context, reg *schemas.AgentRegistration) error
	// InspectAgent fetches and validates the agent card at agentCardURL without registering it, with
	// discoveryAuth as given (stored credentials already put back in place of masked ones).
	InspectAgent(ctx context.Context, agentCardURL string, discoveryAuth *schemas.UpstreamAuth) (agent.InspectResponse, error)
	// AgentCardHandler, AgentRESTHandler and AgentProtocolHandler return the card, HTTP+JSON and
	// JSON-RPC bindings of the agent with ID id, and AgentRequestHandler the request handler they
	// share; each reports false for an agent not served.
	AgentCardHandler(id, requestOrigin string) (http.Handler, bool)
	AgentRESTHandler(id string) (http.Handler, bool)
	AgentProtocolHandler(id string) (http.Handler, bool)
	AgentRequestHandler(id string) (a2asrv.RequestHandler, bool)
	// AcceptAgentPushCallback authenticates and queues one upstream push to the agent with ID
	// agentID, returning the status to answer.
	AcceptAgentPushCallback(ctx context.Context, agentID, token string, body []byte) (int, error)
	// ListAgentPushConfigs, ListAgentPushConfigAgents and DeleteAgentPushConfig read and delete
	// the stored push configurations.
	ListAgentPushConfigs(ctx context.Context, query schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfigView, int64, error)
	ListAgentPushConfigAgents(ctx context.Context) ([]schemas.AgentPushConfigAgent, error)
	DeleteAgentPushConfig(ctx context.Context, agentID, taskID, configID string) (bool, error)
}

// AgentGatewayHandler exposes the Agent Gateway over HTTP in two deliberately
// separate security domains: administrative registration APIs behind the existing
// dashboard middleware, and A2A protocol routes behind their own virtual-key
// authentication. A virtual key can therefore never reach the management APIs.
type AgentGatewayHandler struct {
	manager AgentManager
	config  *lib.Config
	// governanceManager reloads every virtual key an agent mutation granted or revoked, as the MCP
	// client APIs do after changing VK assignments: the agent-side virtual_key_ids field writes the
	// same grant rows the virtual-key-side agent_grants field writes, and the governance decision
	// reads them from the cached key.
	governanceManager GovernanceManager
}

// NewAgentGatewayHandler builds the handler. manager, config with its config store and live store,
// and governanceManager are required: the management routes write registrations
// through the config store, and the card route reads them from the live store. The handler owns
// protocol dispatch and management only; request authentication is supplied independently when
// protocol routes are registered.
func NewAgentGatewayHandler(manager AgentManager, config *lib.Config, governanceManager GovernanceManager) (*AgentGatewayHandler, error) {
	if manager == nil {
		return nil, MissingDependency("agent gateway", "manager")
	}
	if config == nil {
		return nil, MissingDependency("agent gateway", "config")
	}
	if config.ConfigStore == nil {
		return nil, MissingDependency("agent gateway", "config.ConfigStore")
	}
	if config.LiveStore == nil {
		return nil, MissingDependency("agent gateway", "config.LiveStore")
	}
	if governanceManager == nil {
		return nil, MissingDependency("agent gateway", "governanceManager")
	}
	return &AgentGatewayHandler{manager: manager, config: config, governanceManager: governanceManager}, nil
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
	r.POST("/api/agents/{id}/inspect", lib.ChainMiddlewares(h.inspect, middlewares...))
	r.GET("/api/agents", lib.ChainMiddlewares(h.list, middlewares...))
	r.GET("/api/agents/{id}", lib.ChainMiddlewares(h.get, middlewares...))
	r.PUT("/api/agents/{id}", lib.ChainMiddlewares(h.update, middlewares...))
	r.DELETE("/api/agents/{id}", lib.ChainMiddlewares(h.delete, middlewares...))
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
// middleware and the Agent Gateway authentication boundary. The routes name the
// agent by its current name, which each request resolves to the agent's ID.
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
// registration, never with a downstream virtual key. The path names the agent by
// the ID Bifrost builds callback URLs with, or by a name a callback URL built
// before agents had IDs carries.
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
// transport only resolves the agent the path names, by ID or by name, and carries
// the token header and body across.
func (h *AgentGatewayHandler) pushCallback(ctx *fasthttp.RequestCtx) {
	if h.config.GetA2AExternalClientURL() == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusServiceUnavailable, "agent gateway disabled: configure a2a_external_client_url")
		return
	}
	agentID := h.pushCallbackAgentID(pathName(ctx))
	token := string(ctx.Request.Header.Peek(agent.PushNotificationTokenHeader))
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	status, err := h.manager.AcceptAgentPushCallback(workCtx, agentID, token, ctx.PostBody())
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

// pushConfigAgentIDs parses the comma-separated agent_ids filter of the push configuration list,
// skipping blanks; nil when it is absent.
func pushConfigAgentIDs(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	ids := strings.Split(string(raw), ",")
	result := ids[:0]
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			result = append(result, id)
		}
	}
	return result
}

// listPushConfigs handles GET /api/agents/push-configs: one filtered page of stored push
// configurations, each with its agent's ID and current name, and every agent holding one, for the
// agent filter.
func (h *AgentGatewayHandler) listPushConfigs(ctx *fasthttp.RequestCtx) {
	limit, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	limit, offset = ClampPaginationParams(limit, offset)
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	configs, total, err := h.manager.ListAgentPushConfigs(workCtx, schemas.AgentPushConfigQuery{
		AgentIDs: pushConfigAgentIDs(ctx.QueryArgs().Peek("agent_ids")),
		TaskID:   string(ctx.QueryArgs().Peek("task_id")),
		ConfigID: string(ctx.QueryArgs().Peek("config_id")),
		URL:      string(ctx.QueryArgs().Peek("url")),
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent push configurations")
		return
	}
	agents, err := h.manager.ListAgentPushConfigAgents(workCtx)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to list agent push configuration filters")
		return
	}
	SendJSON(ctx, map[string]any{
		"push_configs": configs,
		"agents":       agents,
		"count":        len(configs),
		"total_count":  total,
		"limit":        limit,
		"offset":       offset,
	})
}

// deletePushConfig handles DELETE /api/agents/push-configs/{agent}/{task}/{config}, where {agent}
// is the agent's ID. The audit event records the agent's current name.
func (h *AgentGatewayHandler) deletePushConfig(ctx *fasthttp.RequestCtx) {
	agentID, _ := ctx.UserValue("agent").(string)
	taskID, _ := ctx.UserValue("task").(string)
	configID, _ := ctx.UserValue("config").(string)
	if agentID == "" || taskID == "" || configID == "" {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "agent, task, and config are required")
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	agentName := agentID
	if record, ok := h.config.LiveStore.Collections.Agents.Get(agentID); ok {
		agentName = record.Name
	}
	deleted, err := h.manager.DeleteAgentPushConfig(workCtx, agentID, taskID, configID)
	if err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusInternalServerError, "failed to delete agent push configuration")
		return
	}
	if !deleted {
		sendAgentGatewayError(ctx, fasthttp.StatusNotFound, "agent push configuration not found")
		return
	}
	lib.RecordAuditChange(ctx, "agent_push_config.deleted", "agent_push_config", configID, agentName, map[string]any{"agent": agentName, "agent_id": agentID, "task_id": taskID, "config_id": configID}, nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// agentRegistrationFields are the fields a create and an update both send. Credentials are
// write-only, and virtual_key_ids grants access from the agent side of the same join table the
// virtual key APIs write from the other side.
type agentRegistrationFields struct {
	AllowByDefault                         bool                  `json:"allow_by_default"`
	ForwardAcceptedCredential              bool                  `json:"forward_accepted_credential"`
	ForwardAcceptedCredentialOverridesAuth bool                  `json:"forward_accepted_credential_overrides_auth"`
	DiscoveryAuth                          *schemas.UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *schemas.UpstreamAuth `json:"runtime_auth,omitempty"`
	VirtualKeyIDs                          []string              `json:"virtual_key_ids,omitempty"`
	CredentialOrigins                      []string              `json:"credential_origins,omitempty"`
}

// agentCreateRequest is the body of an agent create; enabled defaults to true when omitted.
type agentCreateRequest struct {
	Name         string `json:"name"`
	AgentCardURL string `json:"agent_card_url"`
	Enabled      *bool  `json:"enabled,omitempty"`
	agentRegistrationFields
}

// agentUpdateRequest is the body of an agent replacement of the agent the path names by ID. A name
// other than the stored one renames the agent; an empty or omitted name keeps it. agent_card_url
// and enabled are pointers so a partial body is refused rather than clearing them.
type agentUpdateRequest struct {
	Name         string  `json:"name"`
	AgentCardURL *string `json:"agent_card_url"`
	Enabled      *bool   `json:"enabled"`
	agentRegistrationFields
}

// agentInspectRequest is the body of an agent card inspection.
type agentInspectRequest struct {
	AgentCardURL  string                `json:"agent_card_url"`
	DiscoveryAuth *schemas.UpstreamAuth `json:"discovery_auth,omitempty"`
}

// newAgentRegistration builds the registration a write stores from what its request sent: the grant
// IDs sorted, the credential origins in canonical form when they are valid (agent.ValidateRegistration
// refuses them otherwise, so they are kept as sent), both timestamps now and the public-target
// policy the request's authentication sets. It checks nothing; ValidateAgent does.
func newAgentRegistration(name, agentCardURL string, enabled, requirePublicTarget bool, fields agentRegistrationFields) *schemas.AgentRegistration {
	ids := slices.Clone(fields.VirtualKeyIDs)
	sort.Strings(ids)
	origins := fields.CredentialOrigins
	if canonical, err := agent.ValidateCredentialOrigins(fields.CredentialOrigins); err == nil {
		origins = canonical
	}
	now := time.Now().UTC()
	return &schemas.AgentRegistration{
		Name:                                   name,
		AgentCardURL:                           agentCardURL,
		Enabled:                                enabled,
		AllowByDefault:                         fields.AllowByDefault,
		ForwardAcceptedCredential:              fields.ForwardAcceptedCredential,
		ForwardAcceptedCredentialOverridesAuth: fields.ForwardAcceptedCredentialOverridesAuth,
		DiscoveryAuth:                          fields.DiscoveryAuth,
		RuntimeAuth:                            fields.RuntimeAuth,
		CredentialOrigins:                      origins,
		VirtualKeyIDs:                          ids,
		RequirePublicTarget:                    requirePublicTarget,
		CreatedAt:                              now,
		UpdatedAt:                              now,
	}
}

// invalidAgentRegistration marks err as a refused registration, answered 400 as
// agent.ErrInvalidRegistration is.
func invalidAgentRegistration(err error) error {
	return fmt.Errorf("%w: %w", agent.ErrInvalidRegistration, err)
}

// create registers an agent: the registration is checked with the one registration validator the
// runtime runs again when it builds the agent, and an enabled agent's upstream is proved reachable,
// before the handler writes the row; then the manager brings it into memory. Validation and
// upstream reachability failures are client errors; persistence failures remain internal, and a row
// saved whose reload failed is answered with SendReloadFailure.
func (h *AgentGatewayHandler) create(ctx *fasthttp.RequestCtx) {
	var req agentCreateRequest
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
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	workCtx = agent.WithPublicTargetsOnly(workCtx, bypassed)
	reg := newAgentRegistration(strings.TrimSpace(req.Name), req.AgentCardURL, req.Enabled == nil || *req.Enabled, bypassed, req.agentRegistrationFields)
	if err := h.refuseTakenName(workCtx, reg.Name, ""); err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	if err := h.manager.ValidateAgent(workCtx, reg); err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	if err := h.config.ConfigStore.CreateAgentRegistration(workCtx, reg); err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	view := reg.Redacted()
	lib.RecordAuditChange(ctx, "agent.created", "agent", view.ID, view.Name, nil, auditAgentRegistration(&view))
	reloadErr := h.manager.ReloadAgentRegistration(workCtx, view.ID)
	// The keys are reloaded even when the agent's own reload failed: a retried create is refused
	// as a duplicate, so it would never reload them.
	keysErr := reloadGrantingVirtualKeys(workCtx, h.governanceManager, view.VirtualKeyIDs)
	if err := errors.Join(reloadErr, keysErr); err != nil {
		logger.Error("failed to reload in-memory state after creating agent %s: %v", view.Name, err)
		SendReloadFailure(ctx, "Agent created")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusCreated)
	SendJSON(ctx, view)
}

// inspect fetches an agent card without registering it. On
// /api/agents/{id}/inspect it refetches that saved agent's card with its stored
// credentials in place of the masked placeholders the management API returns.
func (h *AgentGatewayHandler) inspect(ctx *fasthttp.RequestCtx) {
	var req agentInspectRequest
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
	// The stored row is the merge base for masked secrets, as for an update; the route without an
	// ID, used before an agent exists, has none and restores nothing.
	if id := pathID(ctx, "id"); id != "" {
		// The card URL is checked before the read, so a bad URL answers 400 whether the agent is
		// missing or its read fails.
		if err := agent.ValidateAgentCardURL(req.AgentCardURL); err != nil {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		stored, err := h.config.ConfigStore.GetAgentRegistration(workCtx, id)
		if err != nil {
			h.managementError(ctx, err)
			return
		}
		if err := req.DiscoveryAuth.MergeRedacted(stored.DiscoveryAuth); err != nil {
			sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, invalidAgentRegistration(err).Error())
			return
		}
	}
	result, err := h.manager.InspectAgent(workCtx, req.AgentCardURL, req.DiscoveryAuth)
	if err != nil {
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

// update replaces the registration the path names by ID: the replacement keeps the stored row's ID
// and creation time, takes the body's name, which renames the agent (the stored name when the body
// sends none; one another agent holds answers 409), takes its stored credentials wherever the body
// echoes a masked placeholder (MergeRedacted), and is checked as a create is, before the handler
// writes it; then the manager brings it into memory. A missing agent is distinguished from a
// rejected body so callers get 404 rather than 400 when the target does not exist, and a row saved
// whose reload failed is answered with SendReloadFailure.
func (h *AgentGatewayHandler) update(ctx *fasthttp.RequestCtx) {
	var req agentUpdateRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		sendAgentGatewayError(ctx, fasthttp.StatusBadRequest, "invalid agent replacement")
		return
	}
	if rejectAgentSecretReferencesIfAuthBypassed(ctx, req.DiscoveryAuth, req.RuntimeAuth) {
		return
	}
	id := pathID(ctx, "id")
	if bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool); bypassed && len(req.CredentialOrigins) > 0 {
		sendAgentGatewayError(ctx, fasthttp.StatusForbidden, "Changing credential origins requires dashboard authentication")
		return
	}
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	workCtx = agent.WithPublicTargetsOnly(workCtx, bypassed)
	// The stored row is the merge base for masked secrets, and its grants are read before the write
	// so the virtual keys that lose access are refreshed too, not just the ones that gain it.
	stored, err := h.config.ConfigStore.GetAgentRegistration(workCtx, id)
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	previous := stored.Redacted()
	if bypassed {
		req.CredentialOrigins = previous.CredentialOrigins
	}
	if req.AgentCardURL == nil || req.Enabled == nil {
		h.registrationMutationError(ctx, invalidAgentRegistration(errors.New("agent_card_url and enabled are required")))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = stored.Name
	}
	reg := newAgentRegistration(name, *req.AgentCardURL, *req.Enabled, bypassed, req.agentRegistrationFields)
	if err := reg.MergeRedacted(stored); err != nil {
		h.registrationMutationError(ctx, invalidAgentRegistration(err))
		return
	}
	reg.ID = stored.ID
	reg.CreatedAt = stored.CreatedAt
	if err := h.refuseTakenName(workCtx, reg.Name, reg.ID); err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	if err := h.manager.ValidateAgent(workCtx, reg); err != nil {
		h.registrationMutationError(ctx, err)
		return
	}
	if err := h.config.ConfigStore.UpdateAgentRegistration(workCtx, reg); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			h.managementError(ctx, err)
			return
		}
		h.registrationMutationError(ctx, err)
		return
	}
	view := reg.Redacted()
	lib.RecordAuditChange(ctx, "agent.updated", "agent", view.ID, view.Name, auditAgentRegistration(&previous), auditAgentRegistration(&view))
	reloadErr := h.manager.ReloadAgentRegistration(workCtx, view.ID)
	// The keys are reloaded even when the agent's own reload failed: a retry reads the registration
	// already written, which no longer names a key this update dropped.
	keysErr := reloadGrantingVirtualKeys(workCtx, h.governanceManager, previous.VirtualKeyIDs, view.VirtualKeyIDs)
	if err := errors.Join(reloadErr, keysErr); err != nil {
		logger.Error("failed to reload in-memory state after updating agent %s: %v", view.Name, err)
		SendReloadFailure(ctx, "Agent updated")
		return
	}
	SendJSON(ctx, view)
}

// list returns redacted registration summaries with a count, read from the config store in
// creation order with their grants, including disabled agents so administrators can see everything
// they have configured.
func (h *AgentGatewayHandler) list(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	regs, err := h.config.ConfigStore.ListAgentRegistrations(workCtx)
	if err != nil {
		sendAgentGatewayError(ctx, 500, "failed to list agents")
		return
	}
	views := make([]schemas.AgentRegistrationView, 0, len(regs))
	for _, reg := range regs {
		views = append(views, reg.Redacted())
	}
	SendJSON(ctx, map[string]any{"agents": views, "count": len(views)})
}

// get returns the redacted registration the path names by ID, read from the config store with its
// grants; secrets are never included.
func (h *AgentGatewayHandler) get(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	reg, err := h.config.ConfigStore.GetAgentRegistration(workCtx, pathID(ctx, "id"))
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	SendJSON(ctx, reg.Redacted())
}

// delete removes the registration the path names by ID and its grants, then has the manager retire
// the agent and drop its record, the virtual keys that granted it being re-read, responding 204
// because there is no remaining representation to return. A missing agent answers 404 and changes
// nothing.
func (h *AgentGatewayHandler) delete(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "id")
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	// The registration is read for the audit snapshot.
	stored, err := h.config.ConfigStore.GetAgentRegistration(workCtx, id)
	if err != nil {
		h.managementError(ctx, err)
		return
	}
	if err := h.config.ConfigStore.DeleteAgentRegistration(workCtx, id); err != nil {
		h.managementError(ctx, err)
		return
	}
	previous := stored.Redacted()
	lib.RecordAuditChange(ctx, "agent.deleted", "agent", id, stored.Name, auditAgentRegistration(&previous), nil)
	if err := h.manager.RemoveAgentRegistration(workCtx, id); err != nil {
		logger.Error("failed to reload in-memory state after deleting agent %s: %v", stored.Name, err)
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
		Search: value("search"), GroupSessions: args.GetBool("group_sessions"),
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

// refuseTakenName returns configstore.ErrAgentExists when an agent other than the one with ID self
// ("" for none, on a create) has name, so the conflict is reported before the registration is
// checked whether or not the agent's card is reachable; the write still refuses a name another write
// takes meanwhile.
func (h *AgentGatewayHandler) refuseTakenName(ctx context.Context, name, self string) error {
	ids, err := h.config.ConfigStore.GetAgentIDsByName(ctx, []string{name})
	if err != nil {
		return err
	}
	if id, ok := ids[name]; ok && id != self {
		return fmt.Errorf("%w: %s", configstore.ErrAgentExists, name)
	}
	return nil
}

// pushCallbackAgentID resolves the agent a push callback path names to its ID: the segment itself
// when it is an agent ID, as every callback URL Bifrost builds carries, or else the ID of the agent
// with that current name, as a callback URL built before agents had IDs carries. A segment the live
// store holds neither way is returned as it is, for the manager to refuse as it refuses any agent it
// does not serve.
func (h *AgentGatewayHandler) pushCallbackAgentID(segment string) string {
	if _, ok := h.config.LiveStore.Collections.Agents.Get(segment); ok {
		return segment
	}
	if id, ok := h.agentIDByName(segment); ok {
		return id
	}
	return segment
}

// agentIDByName resolves the name a gateway URL carries to the ID of the agent the live store holds
// under that name; false when it holds none. After a rename only the new name resolves.
func (h *AgentGatewayHandler) agentIDByName(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	record, ok := h.config.LiveStore.Collections.Agents.GetBy(registry.AgentByName, name)
	if !ok {
		return "", false
	}
	return record.ID, true
}

// registrationMutationError exposes only errors that the caller can correct.
func (h *AgentGatewayHandler) registrationMutationError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrAgentExists) {
		sendAgentGatewayError(ctx, fasthttp.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, configstore.ErrAlreadyExists) {
		sendAgentGatewayError(ctx, fasthttp.StatusConflict, "An agent with this name already exists")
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
	if errors.Is(err, configstore.ErrNotFound) {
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
	// The URL names the agent; everything after this works by its ID.
	id, resolved := h.agentIDByName(name)
	var handler http.Handler
	var found bool
	switch {
	case !resolved:
	case binding == agentBindingCard:
		handler, found = h.manager.AgentCardHandler(id, baseURL)
	case binding == agentBindingREST:
		handler, found = h.manager.AgentRESTHandler(id)
		if found {
			// The SDK's REST routes are declared relative to the binding's mount
			// point, so the explicit agent-scoped REST prefix is removed before dispatch.
			handler = http.StripPrefix("/agents/a2a/"+name+agent.GatewayRESTPathSuffix, handler)
		}
	default:
		handler, found = h.manager.AgentProtocolHandler(id)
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
		h.setCardCachingHeaders(ctx, id)
	}
}

// setCardCachingHeaders makes Agent Cards privately cacheable but requires clients
// to revalidate before reuse. Revalidation is necessary because authentication policy
// can change independently of the card body; the authentication middleware must see
// every request before a cached anonymous response can be reused. The agent is named
// by its ID.
func (h *AgentGatewayHandler) setCardCachingHeaders(ctx *fasthttp.RequestCtx, id string) {
	if ctx.Response.StatusCode() != fasthttp.StatusOK || ctx.Response.IsBodyStream() {
		return
	}
	ctx.Response.Header.Set(fasthttp.HeaderCacheControl, "private, no-cache")
	ctx.Response.Header.Set(fasthttp.HeaderVary, "Authorization, x-bf-vk, api-key, x-api-key, x-goog-api-key, xi-api-key")
	sum := sha256.Sum256(ctx.Response.Body())
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	ctx.Response.Header.Set(fasthttp.HeaderETag, etag)
	if record, ok := h.config.LiveStore.Collections.Agents.Get(id); ok && !record.UpdatedAt.IsZero() {
		ctx.Response.Header.Set(fasthttp.HeaderLastModified, record.UpdatedAt.UTC().Format(http.TimeFormat))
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
			spanTracer, spanHandle := startTransportSpan(ctx, "a2a.auth")
			authSpanEnded := false
			endAuthSpan := func() {
				if spanTracer != nil && !authSpanEnded {
					authSpanEnded = true
					spanTracer.EndSpan(spanHandle, schemas.SpanStatusOk, "")
				}
			}
			defer endAuthSpan()
			binding := agentBindingCard
			path := string(ctx.Path())
			if strings.Contains(path, agent.GatewayJSONRPCPathSuffix) {
				binding = agentBindingJSONRPC
			} else if strings.Contains(path, agent.GatewayRESTPathSuffix) {
				binding = agentBindingREST
			}

			enforceAuth := config.ClientSettings().EnforceAuthOnInference

			rawVirtualKey, source := lib.ResolveVirtualKeyFromHeaders(ctx)
			userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)

			// An explicitly selected credential always wins. It must be validated
			// before considering a pre-authenticated principal, and an invalid value
			// never falls back to that principal.
			if rawVirtualKey != "" {
				if validator == nil {
					writeProtocolDenial(ctx, binding)
					return
				}
				vk, ok := validator.GetVirtualKey(ctx, rawVirtualKey)
				if !ok || vk == nil || !vk.Active {
					writeProtocolDenial(ctx, binding)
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
				settleAgentGatewayGrant(ctx, authentication)
				ctx.SetUserValue(agentGatewayAuthenticationContextKey, authentication)
				endAuthSpan()
				next(ctx)
				return
			}

			if userID != "" {
				authentication := agentAuthenticationResult{userID: userID}
				if identityResolver != nil {
					authorization := strings.TrimSpace(string(ctx.Request.Header.Peek(fasthttp.HeaderAuthorization)))
					if resolvedUserID, ok := identityResolver(ctx, authorization); ok && resolvedUserID == userID {
						authentication.acceptedCredential = &schemas.AcceptedBifrostCredential{Header: fasthttp.HeaderAuthorization, Value: authorization}
					}
				}
				removeBifrostIdentityHeader(ctx, authentication)
				settleAgentGatewayGrant(ctx, authentication)
				ctx.SetUserValue(agentGatewayAuthenticationContextKey, authentication)
				endAuthSpan()
				next(ctx)
				return
			}

			if enforceAuth {
				writeProtocolDenial(ctx, binding)
				return
			}
			authentication := agentAuthenticationResult{}
			settleAgentGatewayGrant(ctx, authentication)
			ctx.SetUserValue(agentGatewayAuthenticationContextKey, authentication)
			endAuthSpan()
			next(ctx)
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

// pathName extracts the agent name a protocol route carries.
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
