package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// RelaysHandler serves the Relays management API, the usage preview and the Relay Logs API. Every
// write goes through the relay manager, which stores the row first (so the vault and encryption
// hooks see the credential) and then updates the runtime, the way the Agent Gateway handler
// delegates registration writes to its manager.
type RelaysHandler struct {
	manager      *relay.Manager
	relayManager RelayManager
	config       *lib.Config
	// vkReloader refreshes the governance in-memory copy of every virtual key a relay delete
	// took a grant from, as the Agent Gateway handler does for agent grants. Optional.
	vkReloader VirtualKeyReloader
	// redactedKeys resolves the virtual keys the filter data names, so a deleted key is dropped or
	// labelled as the LLM logs filter data does; nil leaves the stored names as they are.
	redactedKeys RedactedKeysManager
	// credentialCache drops cached per-user credentials of a relay after an edit marks them for
	// sign-in or resubmission; nil leaves the caches to expire.
	credentialCache MCPCredentialCacheManager
}

// SetCredentialCacheManager gives the handler the manager that drops cached per-user credentials on
// every node after an edit changes which of a relay's credentials are usable.
func (h *RelaysHandler) SetCredentialCacheManager(manager MCPCredentialCacheManager) {
	if h != nil {
		h.credentialCache = manager
	}
}

// SetRedactedKeysManager gives the Relay Logs filter data the same virtual-key resolution the LLM
// logs filter data has (deleted keys hidden or labelled per hide_deleted_virtual_keys_in_filters).
func (h *RelaysHandler) SetRedactedKeysManager(manager RedactedKeysManager) {
	if h != nil {
		h.redactedKeys = manager
	}
}

// RelayManager owns relay mutations and the local runtime updates they require. Deployments may
// wrap these with additional coordination (a cluster broadcast) without exposing that concern to
// the HTTP handler, as AgentRegistrationManager does for agents.
type RelayManager interface {
	CreateRelay(ctx context.Context, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error)
	UpdateRelay(ctx context.Context, name string, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error)
	// DeleteRelay returns the ids of the virtual keys whose grants the delete took away.
	DeleteRelay(ctx context.Context, name string) ([]string, error)
}

type localRelayManager struct {
	manager *relay.Manager
}

func (m localRelayManager) CreateRelay(ctx context.Context, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	return m.manager.Create(ctx, cfg)
}

func (m localRelayManager) UpdateRelay(ctx context.Context, name string, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	return m.manager.Update(ctx, name, cfg)
}

func (m localRelayManager) DeleteRelay(ctx context.Context, name string) ([]string, error) {
	return m.manager.Delete(ctx, name)
}

// NewRelaysHandler builds the handler. A nil relayManager mutates the manager directly.
func NewRelaysHandler(manager *relay.Manager, relayManager RelayManager, config *lib.Config, vkReloader VirtualKeyReloader) *RelaysHandler {
	if manager == nil {
		return nil
	}
	if relayManager == nil {
		relayManager = localRelayManager{manager: manager}
	}
	return &RelaysHandler{manager: manager, relayManager: relayManager, config: config, vkReloader: vkReloader}
}

// ReloadRelay brings the live relay named in line with its stored row. It is what another node
// calls when told the relay was created or updated here.
func (h *RelaysHandler) ReloadRelay(ctx context.Context, name string) error {
	_, err := h.manager.ReloadRelay(ctx, name)
	return err
}

// RemoveRelay takes the relay named out of service after its row was deleted on another node.
func (h *RelaysHandler) RemoveRelay(name string) {
	h.manager.RemoveRuntime(name)
}

// ReloadFromStore recompiles every relay from the store. It runs after the global proxy changes,
// since a relay without its own proxy resolved the inherited one when built.
func (h *RelaysHandler) ReloadFromStore(ctx context.Context) error {
	return h.manager.Reload(ctx)
}

// RegisterRoutes mounts the management routes behind the dashboard middleware. The Relay Logs
// routes are mounted separately (RegisterLogRoutes), only when request logging is on.
func (h *RelaysHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/relays", lib.ChainMiddlewares(h.list, middlewares...))
	r.POST("/api/relays", lib.ChainMiddlewares(h.create, middlewares...))
	r.POST("/api/relays/usage-preview", lib.ChainMiddlewares(h.preview, middlewares...))
	r.POST("/api/relays/openapi-spec", lib.ChainMiddlewares(h.fetchOpenAPISpec, middlewares...))
	r.GET("/api/relays/{name}", lib.ChainMiddlewares(h.get, middlewares...))
	r.PUT("/api/relays/{name}", lib.ChainMiddlewares(h.update, middlewares...))
	r.DELETE("/api/relays/{name}", lib.ChainMiddlewares(h.delete, middlewares...))
}

// RegisterLogRoutes mounts the Relay Logs API. The server calls it exactly when it mounts
// /api/logs (the logging plugin is loaded), so with logging off both answer 404 rather than one
// of them serving rows from a store nothing writes to any more.
func (h *RelaysHandler) RegisterLogRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/relay-logs", lib.ChainMiddlewares(h.searchLogs, middlewares...))
	r.DELETE("/api/relay-logs", lib.ChainMiddlewares(h.deleteLogs, middlewares...))
	r.GET("/api/relay-logs/stats", lib.ChainMiddlewares(h.logStats, middlewares...))
	r.GET("/api/relay-logs/filterdata", lib.ChainMiddlewares(h.logFilterData, middlewares...))
	r.GET("/api/relay-logs/histogram", lib.ChainMiddlewares(h.logHistogram, middlewares...))
	r.GET("/api/relay-logs/histogram/latency", lib.ChainMiddlewares(h.logLatencyHistogram, middlewares...))
	r.GET("/api/relay-logs/top-endpoints", lib.ChainMiddlewares(h.topEndpoints, middlewares...))
	r.GET("/api/relay-logs/{id}", lib.ChainMiddlewares(h.getLog, middlewares...))
}

// relayView is what the API returns for an endpoint: the config with every secret
// redacted.
type relayView struct {
	*schemas.RelayConfig
	URL        string `json:"url"`                   // the path callers use, /relay/{name}
	MatchOrder []int  `json:"match_order,omitempty"` // route indices in the order the gateway tries them
}

func endpointView(cfg *schemas.RelayConfig) relayView {
	return relayView{RelayConfig: cfg.Redacted(), URL: "/relay/" + cfg.Name}
}

// view is endpointView with the order the gateway tries the relay's routes in, ranked from this
// config the way the gateway ranks it when it builds the relay.
func (h *RelaysHandler) view(cfg *schemas.RelayConfig) relayView {
	v := endpointView(cfg)
	// Ranked from the config being returned, the same way the gateway ranks it when it builds the
	// relay, so routes and order always describe one version, even mid-update.
	if len(cfg.Routes) > 0 {
		v.MatchOrder = relay.RouteMatchOrder(cfg.Routes)
	}
	return v
}

func (h *RelaysHandler) list(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	// search matches the name or description case-insensitively; limit and offset page the matches,
	// so a picker never fetches the whole list to filter it. Without limit every match is returned.
	args := ctx.QueryArgs()
	search := strings.ToLower(strings.TrimSpace(string(args.Peek("search"))))
	limit, offset := 0, 0
	if raw := string(args.Peek("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > relaysMaxPageSize {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid limit: must be between 1 and %d", relaysMaxPageSize))
			return
		}
		limit = n
	}
	if raw := string(args.Peek("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid offset: must be zero or more")
			return
		}
		offset = n
	}
	cfgs, err := h.manager.List(workCtx)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	matches := make([]*schemas.RelayConfig, 0, len(cfgs))
	for _, cfg := range cfgs {
		if search != "" && !strings.Contains(strings.ToLower(cfg.Name), search) && !strings.Contains(strings.ToLower(cfg.Description), search) {
			continue
		}
		matches = append(matches, cfg)
	}
	page := matches[min(offset, len(matches)):]
	if limit > 0 && len(page) > limit {
		page = page[:limit]
	}
	// Each relay's view (its route order) is built only for the page returned; the order depends on
	// that relay's own routes alone, so paging first changes nothing in the response.
	views := make([]relayView, 0, len(page))
	for _, cfg := range page {
		views = append(views, h.view(cfg))
	}
	SendJSON(ctx, map[string]any{"relays": views, "count": len(views), "total_count": len(matches)})
}

// relaysMaxPageSize bounds one page of the relay list.
const relaysMaxPageSize = 1000

func (h *RelaysHandler) get(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	cfg, err := h.manager.Get(workCtx, pathName(ctx))
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	SendJSON(ctx, h.view(cfg))
}

func (h *RelaysHandler) create(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	var cfg schemas.RelayConfig
	if err := json.Unmarshal(ctx.PostBody(), &cfg); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid relay: "+err.Error())
		return
	}
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.Auth.OauthConfigID = ""
	if requireGenuineAuthForRelayChange(ctx, nil, &cfg) {
		return
	}
	if !h.registerOAuthClient(ctx, workCtx, &cfg) {
		return
	}
	stored, err := h.relayManager.CreateRelay(workCtx, &cfg)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, "relay.created", "relay", cfg.Name, cfg.Name, nil, endpointView(stored))
	SendJSONWithStatus(ctx, h.view(stored), fasthttp.StatusCreated)
}

func (h *RelaysHandler) update(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	name := pathName(ctx)
	previous, err := h.manager.Get(workCtx, name)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	var cfg schemas.RelayConfig
	if err := json.Unmarshal(ctx.PostBody(), &cfg); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid relay: "+err.Error())
		return
	}
	cfg.Auth.OauthConfigID = ""
	// Compared after the merge the manager applies, so a redacted secret sent back unchanged
	// stands for the stored value it keeps and is not mistaken for a new one.
	cfg.MergeRedacted(previous)
	if requireGenuineAuthForRelayChange(ctx, previous, &cfg) {
		return
	}
	if !h.registerOAuthClient(ctx, workCtx, &cfg) {
		return
	}
	// Removing a route prunes its ID from stored grants, so the keys granted the relay are read
	// first and reloaded after, as a delete does. A route sent back with its ID is kept.
	var granted []string
	if removesRoutes(previous, &cfg) {
		if granted, err = h.manager.GrantedVirtualKeyIDs(workCtx, name); err != nil {
			h.storeError(ctx, err)
			return
		}
	}
	updated, err := h.relayManager.UpdateRelay(workCtx, name, &cfg)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	if removesRoutes(previous, updated) {
		h.reloadGrantedVirtualKeys(workCtx, granted)
	}
	lib.RecordAuditChange(ctx, "relay.updated", "relay", name, name, endpointView(previous), endpointView(updated))
	if err := h.retirePerUserCredentials(workCtx, previous, updated); err != nil {
		logger.Error("relay %s was updated but marking its per-user credentials for renewal failed: %v", name, err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("relay updated but marking its per-user credentials for renewal failed: %v", err))
		return
	}
	SendJSON(ctx, h.view(updated))
}

func (h *RelaysHandler) delete(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	name := pathName(ctx)
	previous, err := h.manager.Get(workCtx, name)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	// The keys whose cascade-deleted grants just disappeared stop carrying them in memory.
	granted, err := h.relayManager.DeleteRelay(workCtx, name)
	if err != nil {
		h.storeError(ctx, err)
		return
	}
	h.reloadGrantedVirtualKeys(workCtx, granted)
	lib.RecordAuditChange(ctx, "relay.deleted", "relay", name, name, endpointView(previous), nil)
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// registerOAuthClient registers the OAuth client a per_user_oauth relay's auth.oauth_config
// describes and records its ID on cfg, dropping the block, which carries a client secret and is
// never stored. The relay is validated first, so a relay that would be refused registers nothing.
// Discovery defaults to the relay's base URL, and the client's redirect URI is this gateway's
// OAuth callback. A registered row the save then fails to link is swept as abandoned. On refusal
// it sends the response and returns false.
func (h *RelaysHandler) registerOAuthClient(ctx *fasthttp.RequestCtx, workCtx context.Context, cfg *schemas.RelayConfig) bool {
	if err := cfg.CheckOAuthClient(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid relay: "+err.Error())
		return false
	}
	if cfg.AuthType() != schemas.RelayAuthPerUserOAuth || cfg.Auth.OauthConfig == nil {
		return true
	}
	if err := cfg.ValidateEndpoint(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid relay: "+err.Error())
		return false
	}
	if h.config == nil || h.config.OAuthProvider == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "OAuth provider not configured")
		return false
	}
	provider := h.config.OAuthProvider
	oauth := *cfg.Auth.OauthConfig
	if strings.TrimSpace(oauth.ServerURL) == "" {
		oauth.ServerURL = cfg.BaseURL
	}
	oauth.RedirectURI = lib.BuildBaseURL(ctx, h.config.GetMCPExternalClientURL()) + oauthCallbackPath
	oauth.ClientMetadataURL = provider.ClientMetadataDocumentURL(oauth.RedirectURI)
	oauth.RequirePublicTarget = false
	id, err := provider.RegisterOAuthClient(workCtx, &oauth)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid relay: auth.oauth_config: "+err.Error())
		return false
	}
	cfg.Auth.OauthConfigID, cfg.Auth.OauthConfig = id, nil
	return true
}

// retirePerUserCredentials marks the per-user credentials an edit leaves unusable: every token of
// an OAuth client the relay no longer signs in with needs sign-in again, and every set of header
// values needs resubmitting when the relay now declares a header they lack or takes them no more.
// Cached copies are dropped after each write.
func (h *RelaysHandler) retirePerUserCredentials(ctx context.Context, previous, updated *schemas.RelayConfig) error {
	if h.config == nil || h.config.ConfigStore == nil {
		return nil
	}
	store := h.config.ConfigStore
	target := schemas.RelayCredentialTarget(updated.Name)
	if previous.AuthType() == schemas.RelayAuthPerUserOAuth && previous.Auth.OauthConfigID != "" &&
		(updated.AuthType() != schemas.RelayAuthPerUserOAuth || updated.Auth.OauthConfigID != previous.Auth.OauthConfigID) {
		if err := store.MarkTokensNeedsReauthByConfigID(ctx, previous.Auth.OauthConfigID, "The relay's OAuth client was replaced; tokens issued to the previous client must be re-authorized"); err != nil {
			return err
		}
		if h.credentialCache != nil {
			h.credentialCache.EvictOauthTokenCacheByTarget(ctx, target)
		}
	}
	if previous.AuthType() == schemas.RelayAuthPerUserHeaders &&
		(updated.AuthType() != schemas.RelayAuthPerUserHeaders || perUserHeaderKeysAdded(previous.CredentialTarget().PerUserHeaderKeys, updated.CredentialTarget().PerUserHeaderKeys)) {
		if err := store.MarkPerUserHeaderCredentialsNeedsUpdateByTarget(ctx, target); err != nil {
			return err
		}
		if h.credentialCache != nil {
			h.credentialCache.EvictHeaderCredentialCacheByTarget(ctx, target)
		}
	}
	return nil
}

// removesRoutes reports whether next leaves out a route ID previous has.
func removesRoutes(previous, next *schemas.RelayConfig) bool {
	for _, route := range previous.Routes {
		if !slices.ContainsFunc(next.Routes, func(r schemas.RelayRouteConfig) bool { return r.ID == route.ID }) {
			return true
		}
	}
	return false
}

// reloadGrantedVirtualKeys refreshes the in-memory copy of each key whose grant a relay delete or
// route removal changed, as the Agent Gateway handler does after an agent grant change. A failed
// reload is logged; the key is refreshed on its next reload.
func (h *RelaysHandler) reloadGrantedVirtualKeys(ctx context.Context, ids []string) {
	if h.vkReloader == nil {
		return
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := h.vkReloader.ReloadVirtualKey(ctx, id); err != nil {
			logger.Error("failed to reload virtual key %s after relay change: %v", id, err)
		}
	}
}

func (h *RelaysHandler) storeError(ctx *fasthttp.RequestCtx, err error) {
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		SendError(ctx, fasthttp.StatusNotFound, "relay not found")
	case errors.Is(err, configstore.ErrRelayExists):
		SendError(ctx, fasthttp.StatusConflict, err.Error())
	case errors.Is(err, relay.ErrInvalidConfig):
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
	case errors.Is(err, relay.ErrStoreDisabled):
		SendError(ctx, fasthttp.StatusServiceUnavailable, err.Error())
	default:
		logger.Error("relay store error: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to save relay")
	}
}

// relayDialChanges returns the sorted JSON paths of the settings next adds or changes relative to
// old (nil on create) that decide where the relay's credential goes or which gateway secret it
// sends: the base URL, the TLS trust and proxy the upstream is reached through, and every env. or
// vault. reference among its secrets, and an OAuth client to register. A reference resolves from the gateway's own environment or
// vault and is sent upstream on every call, so naming a new one discloses it as surely as a new
// base URL does. Narrowing changes (clearing a value, turning insecure_skip_verify off) pass. Equality
// is SecretVar.Equals, so swapping one reference for another counts even when the values match.
func relayDialChanges(old, next *schemas.RelayConfig) []string {
	if old == nil {
		old = &schemas.RelayConfig{}
	}
	var changed []string
	if next.BaseURL != "" && next.BaseURL != old.BaseURL {
		changed = append(changed, "base_url")
	}
	var oldNetwork, nextNetwork schemas.RelayNetworkConfig
	if old.Network != nil {
		oldNetwork = *old.Network
	}
	if next.Network != nil {
		nextNetwork = *next.Network
	}
	if nextNetwork.InsecureSkipVerify && !oldNetwork.InsecureSkipVerify {
		changed = append(changed, "network.insecure_skip_verify")
	}
	if nextNetwork.CACertPEM != "" && nextNetwork.CACertPEM != oldNetwork.CACertPEM {
		changed = append(changed, "network.ca_cert_pem")
	}
	var oldProxy, nextProxy schemas.ProxyConfig
	if old.ProxyConfig != nil {
		oldProxy = *old.ProxyConfig
	}
	if next.ProxyConfig != nil {
		nextProxy = *next.ProxyConfig
	}
	widened := func(oldV, nextV *schemas.SecretVar) bool {
		return nextV.IsSet() && !nextV.Equals(oldV)
	}
	if widened(oldProxy.URL, nextProxy.URL) {
		changed = append(changed, "proxy_config.url")
	}
	if widened(oldProxy.CACertPEM, nextProxy.CACertPEM) {
		changed = append(changed, "proxy_config.ca_cert_pem")
	}
	reference := func(path string, oldV, nextV *schemas.SecretVar) {
		if nextV.IsFromSecret() && !nextV.Equals(oldV) {
			changed = append(changed, path)
		}
	}
	if next.Auth.OauthConfig != nil {
		changed = append(changed, "auth.oauth_config")
	}
	reference("proxy_config.username", oldProxy.Username, nextProxy.Username)
	reference("proxy_config.password", oldProxy.Password, nextProxy.Password)
	var oldCred, nextCred schemas.RelayCredential
	if old.Credential != nil {
		oldCred = *old.Credential
	}
	if next.Credential != nil {
		nextCred = *next.Credential
	}
	reference("credential.value", oldCred.Value, nextCred.Value)
	var oldAWS, nextAWS schemas.RelayAWSCredential
	if oldCred.AWS != nil {
		oldAWS = *oldCred.AWS
	}
	if nextCred.AWS != nil {
		nextAWS = *nextCred.AWS
	}
	reference("credential.aws.access_key", oldAWS.AccessKey, nextAWS.AccessKey)
	reference("credential.aws.secret_key", oldAWS.SecretKey, nextAWS.SecretKey)
	reference("credential.aws.session_token", oldAWS.SessionToken, nextAWS.SessionToken)
	reference("credential.aws.region", oldAWS.Region, nextAWS.Region)
	reference("credential.aws.role_arn", oldAWS.RoleARN, nextAWS.RoleARN)
	reference("credential.aws.external_id", oldAWS.ExternalID, nextAWS.ExternalID)
	reference("credential.aws.session_name", oldAWS.SessionName, nextAWS.SessionName)
	for name, value := range next.ExtraHeaders {
		var oldValue *schemas.SecretVar
		if stored, ok := old.ExtraHeaders[name]; ok {
			oldValue = &stored
		}
		reference("extra_headers."+name, oldValue, &value)
	}
	slices.Sort(changed)
	return changed
}

// requireGenuineAuthForRelayChange rejects a relay create/update under the fail-open bypass
// (dashboard auth disabled or unconfigured) that would let the caller choose where the relay's
// credential is sent or which gateway secret it sends (see relayDialChanges): repointing base_url
// while sending back the redacted credential would hand the stored secret to the new host. It is
// the relay counterpart of the provider, provider-key, plugin and webhook gates. old is the stored
// relay on update, merged with the incoming config's redacted secrets, and nil on create; an update
// that keeps every such setting passes, so bypassed callers can still edit routes and pricing. On
// rejection this sends the response and returns true; callers should return immediately.
func requireGenuineAuthForRelayChange(ctx *fasthttp.RequestCtx, old, next *schemas.RelayConfig) bool {
	if !isAuthBypassed(ctx) {
		return false
	}
	changed := relayDialChanges(old, next)
	if len(changed) == 0 {
		return false
	}
	SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Changing where a relay sends its credential or which secrets it references (%s) requires an authenticated admin session; dashboard auth is currently disabled or unconfigured. Enable dashboard authentication first.", strings.Join(changed, ", ")))
	return true
}

// usagePreviewRequest checks a mapping against a sample call. Config is an unsaved endpoint; Name
// previews a saved one instead.
type usagePreviewRequest struct {
	Name   string                  `json:"name,omitempty"`
	Config *schemas.RelayConfig    `json:"config,omitempty"`
	Sample relay.UsagePreviewInput `json:"sample"`
}

func (h *RelaysHandler) preview(ctx *fasthttp.RequestCtx) {
	workCtx, cancel := RequestWorkContext(ctx, RequestWorkTimeout)
	defer cancel()
	var req usagePreviewRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid preview request: "+err.Error())
		return
	}
	cfg := req.Config
	if cfg == nil {
		if req.Name == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "config or the name of a saved endpoint is required")
			return
		}
		stored, err := h.manager.Get(workCtx, req.Name)
		if err != nil {
			h.storeError(ctx, err)
			return
		}
		cfg = stored
	}
	out, err := relay.PreviewUsage(cfg, req.Sample)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	SendJSON(ctx, out)
}

// relayOpenAPISpecRequest names the OpenAPI document to fetch for a route import.
type relayOpenAPISpecRequest struct {
	SpecURL string `json:"spec_url"`
}

// relayOpenAPISpecResponse is the fetched document and the URL it was read from after redirects.
type relayOpenAPISpecResponse struct {
	Spec    string `json:"spec"`
	SpecURL string `json:"spec_url"`
}

// fetchOpenAPISpec handles POST /api/relays/openapi-spec. The route import reads the document in
// the browser, which cannot fetch most spec URLs itself (CORS), so the gateway fetches it with the
// same timeout, size cap and private-network guard as the MCP OpenAPI preview and returns the text
// unparsed. Nothing is stored.
func (h *RelaysHandler) fetchOpenAPISpec(ctx *fasthttp.RequestCtx) {
	var req relayOpenAPISpecRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	specURL := strings.TrimSpace(req.SpecURL)
	if parsed, err := url.Parse(specURL); specURL == "" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "spec_url must be an absolute http(s) URL")
		return
	}
	data, finalURL, status, err := fetchOpenAPISpecForCaller(ctx, specURL, h.config.MCPOpenAPIMaxSpecBytes())
	if err != nil {
		SendError(ctx, status, err.Error())
		return
	}
	SendJSON(ctx, relayOpenAPISpecResponse{Spec: string(data), SpecURL: finalURL})
}

// --- Relay Logs ---

func (h *RelaysHandler) logsStore(ctx *fasthttp.RequestCtx) logstore.LogStore {
	if h.config == nil || h.config.LogsStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "logs store is not available")
		return nil
	}
	return h.config.LogsStore
}

const relayLogsMaxLimit = 1000

// relayAppsParam reads the apps filter as the LLM logs read theirs (parseStringArrayParam): a
// JSON array, so an app name holding a comma stays one value, or a comma-separated list. Each
// repeated apps param is read the same way.
func relayAppsParam(args *fasthttp.Args) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range args.PeekMulti("apps") {
		for _, app := range parseStringArrayParam(string(raw)) {
			if _, ok := seen[app]; !ok {
				seen[app] = struct{}{}
				out = append(out, app)
			}
		}
	}
	return out
}

// parseRelayLogFilters reads the Relay Logs query. Only an unknown period is an error.
func parseRelayLogFilters(ctx *fasthttp.RequestCtx) (logstore.RelayLogFilters, error) {
	args := ctx.QueryArgs()
	value := func(name string) string { return strings.TrimSpace(string(args.Peek(name))) }
	values := func(name string) []string { return parseAgentHistoryMultiValue(args, name) }
	f := logstore.RelayLogFilters{
		EndpointNames: values("relay_names"), Methods: values("methods"), Statuses: values("status"), Kinds: values("kinds"),
		VirtualKeyIDs: values("virtual_key_ids"), UserIDs: values("user_ids"), TeamIDs: values("team_ids"),
		CustomerIDs: values("customer_ids"), BusinessUnitIDs: values("business_unit_ids"), ProjectIDs: values("project_ids"),
		Apps: relayAppsParam(args), RequestID: value("request_id"), JobID: value("job_id"), SessionID: value("session_id"), ParentRequestID: value("parent_request_id"), AgentCorrelationID: value("agent_correlation_id"), Search: value("search"), ContentSearch: value("content_search"),
	}
	// A value that does not parse is ignored, as /api/logs ignores one, rather than refusing the
	// whole query. period is the exception (below).
	if b, err := strconv.ParseBool(value("unpriced")); err == nil {
		f.Unpriced = b
	}
	if b, err := strconv.ParseBool(value("billable")); err == nil {
		f.Billable = &b
	}
	for name, target := range map[string]**time.Time{"start_time": &f.StartTime, "end_time": &f.EndTime} {
		if raw := value(name); raw != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				*target = &parsed
			}
		}
	}
	// period wins over an explicit window, as on /api/logs. An unknown one is refused: ignoring it
	// would read the call as one with no window at all.
	if period := value("period"); period != "" {
		start, end := ResolvePeriod(period, value("timezone"))
		if start == nil {
			return f, fmt.Errorf("invalid period: must be one of 1h, 6h, 24h, 7d, 30d, today, this_week, this_month")
		}
		f.StartTime, f.EndTime = start, end
	}
	for name, target := range map[string]**float64{"min_cost": &f.MinCost, "max_cost": &f.MaxCost, "min_latency": &f.MinLatency, "max_latency": &f.MaxLatency} {
		if raw := value(name); raw != "" {
			if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
				*target = &parsed
			}
		}
	}
	return f, nil
}

func (h *RelaysHandler) searchLogs(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	filters, err := parseRelayLogFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	pagination := logstore.PaginationOptions{Limit: 50, SortBy: string(ctx.QueryArgs().Peek("sort_by")), Order: string(ctx.QueryArgs().Peek("order"))}
	// As on /api/logs: a number out of range is refused, anything that is not a number is ignored.
	if limit, err := strconv.Atoi(string(ctx.QueryArgs().Peek("limit"))); err == nil {
		if limit <= 0 || limit > relayLogsMaxLimit {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid limit: must be between 1 and %d", relayLogsMaxLimit))
			return
		}
		pagination.Limit = limit
	}
	if offset, err := strconv.Atoi(string(ctx.QueryArgs().Peek("offset"))); err == nil {
		if offset < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid offset: must be a non-negative number")
			return
		}
		pagination.Offset = offset
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := store.SearchRelayLogs(logCtx, filters, pagination)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to search relay logs")
		return
	}
	SendJSON(ctx, result)
}

func (h *RelaysHandler) getLog(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	id, _ := ctx.UserValue("id").(string)
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	entry, err := store.FindRelayLog(logCtx, id)
	if err != nil {
		if errors.Is(err, logstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "relay log not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read relay log")
		return
	}
	SendJSON(ctx, entry)
}

func (h *RelaysHandler) deleteLogs(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || len(req.IDs) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "ids are required")
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	if err := store.DeleteRelayLogs(logCtx, req.IDs); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to delete relay logs")
		return
	}
	// Audited and answered as the LLM, MCP and Agent log deletes are. The reply names no count:
	// ids the caller may not see, or that are already gone, are skipped, so len(ids) would overstate it.
	lib.RecordAuditChange(ctx, "relay_logs.deleted", "relay_logs", "relay_logs", "Relay logs", auditDeletedIDs(req.IDs), nil)
	SendJSON(ctx, map[string]any{"message": "Relay logs deleted successfully"})
}

func (h *RelaysHandler) logStats(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	filters, err := parseRelayLogFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	stats, err := store.GetRelayLogStats(logCtx, filters)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to get relay log stats")
		return
	}
	response := &relayLogStatsResponse{RelayLogStats: *stats}
	// compare_to_previous adds the same stats for the preceding window of equal length, as
	// /api/logs/stats does, so the metric strip can show the change against it. A window with
	// no start and end has nothing to compare against, and a failed comparison degrades to none.
	if compare := string(ctx.QueryArgs().Peek("compare_to_previous")); compare != "" {
		// An exact request-id lookup has no window to compare, as hasComparableWindow rules for /api/logs.
		if enabled, parseErr := strconv.ParseBool(compare); parseErr == nil && enabled && filters.RequestID == "" && filters.StartTime != nil && filters.EndTime != nil && filters.EndTime.After(*filters.StartTime) {
			previous, prevErr := store.GetRelayLogStats(logCtx, previousRelayPeriodFilters(filters))
			switch {
			case prevErr != nil:
				logger.Warn("failed to get previous period relay log stats: %v", prevErr)
			case previous != nil:
				response.Previous = previous
				response.HasPreviousPeriod = true
			}
		}
	}
	SendJSON(ctx, response)
}

// relayLogStatsResponse is the GET /api/relay-logs/stats payload: the current period's stats at
// the top level, with the preceding period's beside them when compare_to_previous was asked for.
type relayLogStatsResponse struct {
	logstore.RelayLogStats
	Previous          *logstore.RelayLogStats `json:"previous,omitempty"`
	HasPreviousPeriod bool                    `json:"has_previous_period"`
}

// previousRelayPeriodFilters is the same filter over the window of equal length that ends where
// this one starts.
func previousRelayPeriodFilters(filters logstore.RelayLogFilters) logstore.RelayLogFilters {
	duration := filters.EndTime.Sub(*filters.StartTime)
	prevStart := filters.StartTime.Add(-duration)
	prevEnd := filters.StartTime.Add(-time.Nanosecond)
	filters.StartTime, filters.EndTime = &prevStart, &prevEnd
	return filters
}

func (h *RelaysHandler) logHistogram(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	filters, err := parseRelayLogFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bucket, err := relayHistogramBucket(ctx, filters)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := store.GetRelayHistogram(logCtx, filters, bucket)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to get relay log histogram")
		return
	}
	SendJSON(ctx, result)
}

// logLatencyHistogram serves GET /api/relay-logs/histogram/latency: per-bucket avg, p90, p95 and
// p99 latency and overhead, the shape /api/logs/histogram/latency returns.
func (h *RelaysHandler) logLatencyHistogram(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	filters, err := parseRelayLogFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bucket, err := relayHistogramBucket(ctx, filters)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := store.GetRelayLatencyHistogram(logCtx, filters, bucket)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to get relay log latency histogram")
		return
	}
	SendJSON(ctx, result)
}

// relayHistogramBucket is the bucket a histogram is drawn in: it follows the window, as on
// /api/logs/histogram, and an explicit size (bucket_size, or bucket_size_seconds as the relay
// histogram first named it) is validated the same way.
func relayHistogramBucket(ctx *fasthttp.RequestCtx, filters logstore.RelayLogFilters) (int64, error) {
	if err := setHistogramTimezone(ctx); err != nil {
		return 0, err
	}
	raw := string(ctx.QueryArgs().Peek("bucket_size"))
	if raw == "" {
		raw = string(ctx.QueryArgs().Peek("bucket_size_seconds"))
	}
	if raw == "" {
		return calculateBucketSize(filters.StartTime, filters.EndTime), nil
	}
	return parseBucketSizeOverride(raw, filters.StartTime, filters.EndTime)
}

func (h *RelaysHandler) topEndpoints(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	filters, err := parseRelayLogFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	limit := 10
	if raw := string(ctx.QueryArgs().Peek("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > relayLogsMaxLimit {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid limit: must be between 1 and %d", relayLogsMaxLimit))
			return
		}
		limit = parsed
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := store.GetRelayTopEndpoints(logCtx, filters, limit)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to rank relays")
		return
	}
	SendJSON(ctx, result)
}

func (h *RelaysHandler) logFilterData(ctx *fasthttp.RequestCtx) {
	store := h.logsStore(ctx)
	if store == nil {
		return
	}
	dimensions := strings.Split(strings.TrimSpace(string(ctx.QueryArgs().Peek("dimensions"))), ",")
	if len(dimensions) == 1 && dimensions[0] == "" {
		dimensions = nil
	}
	logCtx := agentGatewayLogContext(ctx)
	defer logCtx.Cancel()
	result, err := store.GetRelayFilterData(logCtx, dimensions, 100, strings.TrimSpace(string(ctx.QueryArgs().Peek("q"))))
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load relay log filters")
		return
	}
	result.VirtualKeys = h.resolveRelayVirtualKeyOptions(ctx, result.VirtualKeys)
	SendJSON(ctx, result)
}

// resolveRelayVirtualKeyOptions treats the virtual keys the rows name as the LLM logs filter data
// does: a key that no longer exists is dropped under hide_deleted_virtual_keys_in_filters, and
// labelled "(deleted)" otherwise. Keys are resolved only when the rows named some, since an empty
// id list would read every key in the deployment.
func (h *RelaysHandler) resolveRelayVirtualKeyOptions(ctx *fasthttp.RequestCtx, options []logstore.RelayFilterOption) []logstore.RelayFilterOption {
	if h.redactedKeys == nil || len(options) == 0 {
		return options
	}
	ids := make([]string, len(options))
	for i, option := range options {
		ids[i] = option.ID
	}
	existing := make(map[string]struct{}, len(ids))
	for _, key := range h.redactedKeys.GetAllRedactedVirtualKeys(ctx, ids) {
		existing[key.ID] = struct{}{}
	}
	hideDeleted := h.config != nil && h.config.ClientConfig != nil && h.config.ClientConfig.HideDeletedVirtualKeysInFilters
	resolved := make([]logstore.RelayFilterOption, 0, len(options))
	for _, option := range options {
		if _, ok := existing[option.ID]; ok {
			resolved = append(resolved, option)
			continue
		}
		if hideDeleted {
			continue
		}
		option.Name += " (deleted)"
		resolved = append(resolved, option)
	}
	return resolved
}
