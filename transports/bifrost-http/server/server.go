// Package server provides the HTTP server for Bifrost.
package server

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/evals"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/openapimcp"
	dynamicPlugins "github.com/maximhq/bifrost/framework/plugins"
	"github.com/maximhq/bifrost/framework/rssfeed"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/maximhq/bifrost/framework/webhooks"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/plugins/otel"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

// Constants
const (
	DefaultHost           = "localhost"
	DefaultPort           = "8080"
	DefaultAppDir         = "" // Empty string means use OS-specific config directory
	DefaultLogLevel       = string(schemas.LogLevelInfo)
	DefaultLogOutputStyle = string(schemas.LoggerOutputTypeJSON)
)

var enterprisePlugins = []string{
	"datadog",
	"bigquery",
	"pubsub",
	"kafka",
}

// Managers is every manager the server hands its handlers, one per handler domain. Each
// applies a saved change of its domain to memory and the runtime. A deployment may pass its
// own implementation to wrap any method, for example to reach other nodes.
type Managers interface {
	handlers.AgentManager
	handlers.ConfigManager
	handlers.GovernanceManager
	handlers.MCPManager
	handlers.PluginManager
	handlers.PromptManager
	handlers.ProviderManager
	handlers.RelayManager
	handlers.RoutingManager
	handlers.UserAgentMappingReloader
	handlers.WebhookEndpointManager
}

// GovernanceRouteOverridesProvider lets downstream editions replace selected OSS governance route families.
type GovernanceRouteOverridesProvider interface {
	GetGovernanceRouteOverrides(ctx context.Context) handlers.GovernanceRouteOverrides
}

// LogRedactionMappingResolverProvider is implemented by servers that can attach reveal data to log-detail responses.
type LogRedactionMappingResolverProvider interface {
	// GetLogRedactionMappingResolver returns the resolver used by the logging handler.
	GetLogRedactionMappingResolver() handlers.LogRedactionMappingResolver
}

// MCPLogRedactionMappingResolverProvider is implemented by servers that can attach reveal data to MCP log-detail responses.
type MCPLogRedactionMappingResolverProvider interface {
	// GetMCPLogRedactionMappingResolver returns the resolver used by the logging handler.
	GetMCPLogRedactionMappingResolver() handlers.MCPLogRedactionMappingResolver
}

// BifrostHTTPServer represents a HTTP server instance.
type BifrostHTTPServer struct {
	Ctx    *schemas.BifrostContext
	cancel context.CancelFunc

	Version   string
	UIContent embed.FS

	Port     string
	Host     string
	AppDir   string
	BasePath string // from -base-path / BIFROST_BASE_PATH; resolved against server.base_path in Bootstrap

	LogLevel        string
	LogOutputStyle  string
	LogsCleaner     *logstore.LogsCleaner
	AsyncJobCleaner *logstore.AsyncJobCleaner

	Client *bifrost.Bifrost
	Config *lib.Config

	// HTTPClientFactory hands out clients for outbound traffic other than provider
	// inference (webhooks, skills, plugin downloads, MCP, catalog sync) that honour
	// the global proxy for their purpose and follow proxy changes live.
	HTTPClientFactory *network.HTTPClientFactory

	Server *fasthttp.Server
	Router *router.Router

	// ShellRewriter lets a build rewrite the pre-hydration HTML shell before it
	// is served — the enterprise build uses it to swap in a custom logo.
	// nil on OSS, where the embedded document is served exactly as bundled. It
	// must be assigned before RegisterUIRoutes, which builds the UI handler
	// from it.
	ShellRewriter handlers.ShellRewriter

	// unsubscribeCaptureDeletes releases the log-delete subscription that
	// drops complexity request capture's vectors with their logs.
	unsubscribeCaptureDeletes func()

	WebSocketHandler     *handlers.WebSocketHandler
	NotificationService  *handlers.NotificationService
	RSSFeedsHandler      *handlers.RSSFeedsHandler
	WarpHandler          *handlers.WarpHandler
	evals                *evalsRuntime // evaluation queue and runner; nil until RegisterAPIRoutes builds them
	MCPServerHandler     *handlers.MCPServerHandler
	BifrostMCP           *handlers.BifrostMCP          // the gateway's API as MCP tools on /v1/mcp; its server loads after boot
	BifrostMCPToolAccess handlers.BifrostMCPToolAccess // set before StartBifrostMCP to shape tools/list per caller
	bifrostMCPExec       *handlers.BifrostMCPExecutor
	defaultOpenAPIURL    string // the build's default spec, used while the framework config's openapi_url is unset
	AgentGatewayHandler  *handlers.AgentGatewayHandler
	devPprofHandler      *handlers.DevPprofHandler
	skillsServingHandler *handlers.SkillsServingHandler
	IntegrationHandler   *handlers.IntegrationHandler
	wsLiveHandler        *handlers.WSLiveHandler
	wsSpeechHandler      *handlers.WSSpeechSessionHandler
	webrtcLiveHandler    *handlers.WebRTCLiveHandler

	AuthMiddleware       *handlers.AuthMiddleware
	setupLockInstalled   bool // OSS setup-lock gate guards /api (see AuthMiddleware.SetupLockMiddleware); never set on enterprise
	CORSMiddleware       *handlers.CorsMiddleware
	TracingMiddleware    *handlers.TracingMiddleware
	WSTicketStore        *handlers.WSTicketStore
	TempTokens           *temptoken.Service
	TempTokenSweepWorker *temptoken.SweepWorker
	OAuth2SweepWorker    *oauth2SweepWorker
	ClientGatewayHandler *handlers.ClientGatewayHandler // set in RegisterInferenceRoutes
	InferenceAuthStart   int                            // index in the inference chain where auth starts; the gateway bearer check is inserted there
	// OAuth2IdentityResolver scopes a user-mode /mcp request to the user's own
	// tools. Optional; wired at server init when user-mode identity resolution
	// is available, otherwise left nil (user-mode requests fall back to the
	// global server).
	OAuth2IdentityResolver handlers.OAuth2IdentityResolver
	// OAuth2Extensions adds grant types and discovery metadata to Bifrost's OAuth2
	// authorization server. Nil means none; set before RegisterAPIRoutes.
	OAuth2Extensions handlers.OAuth2Extensions
	// AgentGatewayIdentityResolver validates pre-authenticated Authorization
	// credentials for A2A HTTP and gRPC ingress. Optional; OSS leaves it nil.
	AgentGatewayIdentityResolver handlers.AgentGatewayIdentityResolver
	// ExternalQuotaBudgetResolver supplies budgets/usage for VKs whose
	// authoritative usage is tracked outside their own budget rows (enterprise
	// access-profile-managed VKs). Optional; wired at server init when available,
	// otherwise left nil so the quota endpoint reads the VK's own budget rows.
	ExternalQuotaBudgetResolver handlers.ExternalQuotaBudgetResolver
	// ExternalGovernanceBatchResolver answers ExternalQuotaBudgetResolver for many keys at once,
	// for the key list's usage sorts. Optional; nil on OSS builds.
	ExternalGovernanceBatchResolver handlers.ExternalGovernanceBatchResolver
	// ExternalEntityGovernanceResolver supplies the entity access profile limits the team and
	// customer usage sorts order by. Optional; nil on OSS builds.
	ExternalEntityGovernanceResolver handlers.ExternalEntityGovernanceResolver
	// VirtualKeyAssigneeResolver supplies the user each VK is assigned to, batched
	// per page. Optional; wired at server init when available, otherwise left nil
	// so the VK read paths report no assignee (OSS has no user directory).
	VirtualKeyAssigneeResolver handlers.VirtualKeyAssigneeResolver
	// VirtualKeyBusinessUnitResolver names each VK's owning business unit on the
	// governance read paths. Nil on OSS builds; set by the enterprise wrapper.
	VirtualKeyBusinessUnitResolver handlers.VirtualKeyBusinessUnitResolver
	// WarpUserGovernanceReader answers Warp's describe_user_limits: what an
	// access profile lets one person spend. Nil on OSS builds, which have no
	// per-user governance, so Warp does not offer the tool; set by the
	// enterprise wrapper before RegisterAPIRoutes, like the resolvers above.
	WarpUserGovernanceReader warp.UserGovernanceReader
	// WarpCallerRestrictionResolver tells Warp whether row-level access control
	// narrows the caller's reads, so a restricted caller's totals are not
	// described as the whole deployment's. Nil on OSS builds, where the
	// request's own query scope is the only one; set by the enterprise wrapper
	// before RegisterAPIRoutes, like the reader above.
	WarpCallerRestrictionResolver warp.CallerRestrictionResolver

	SidekiqRunner *sidekiq.Runner
	// GovernanceHandler is kept so the expired-key cleanup scheduler can be started and stopped.
	GovernanceHandler     *handlers.GovernanceHandler
	SidekiqDispatcherStop func()

	// Background live model catalog refresher. Guarded because the framework
	// config handler can restart it from a request goroutine while the boot
	// path or shutdown is touching it.
	liveModelRefresherMu   sync.Mutex
	liveModelRefresherStop func()

	// refreshInFlight coordinates on-demand model refreshes. Distinct keys for
	// the same provider may refresh concurrently, while an all-keys refresh is
	// exclusive with every key refresh for that provider.
	refreshInFlightMu sync.Mutex
	refreshInFlight   map[schemas.ModelProvider]*providerRefreshState

	WebhookDispatcher *webhooks.Dispatcher

	wsPool                *bfws.Pool
	agentGatewayCloseOnce sync.Once
	// TraceIngest receives traces pushed by observability SDKs. Nil without a logs store and a config store.
	TraceIngest        *traceingest.Service
	TraceIngestHandler *handlers.TraceIngestHandler
	traceGRPCServer    *handlers.TraceIngestGRPCServer
	// EvalsService runs evaluators. Nil until the evals runner starts. The enterprise build scores
	// tracing projects' traces with it.
	EvalsService           *evals.Service
	endpointSweeperCancel  context.CancelFunc
	endpointSweeperMu      sync.Mutex // serializes sweeper restarts from concurrent plugin reloads
	agentGatewayGRPCServer *handlers.AgentGatewayGRPCServer
	// shutdownHooks run first in the shutdown drain, while the client and the stores are open.
	shutdownHooks []func()
}

var logger schemas.Logger

// SetLogger sets the logger for the server.
func SetLogger(l schemas.Logger) {
	logger = l
}

// NewBifrostHTTPServer creates a new instance of BifrostHTTPServer.
func NewBifrostHTTPServer(version string, uiContent embed.FS) *BifrostHTTPServer {
	return &BifrostHTTPServer{
		Version:        version,
		UIContent:      uiContent,
		Port:           DefaultPort,
		Host:           DefaultHost,
		AppDir:         DefaultAppDir,
		LogLevel:       DefaultLogLevel,
		LogOutputStyle: DefaultLogOutputStyle,
	}
}

// GovernanceLogTimestampPrecision reports the precision ClickHouse uses for request log
// timestamps. Hybrid mode keeps those timestamps in the same database. Governance compares a
// charge with a usage reset at this precision, so live counters and the logs agree on which side
// of the reset a request falls.
func GovernanceLogTimestampPrecision(config *lib.Config) time.Duration {
	if cfg := config.LogsStoreConfig; config.LogsStore != nil && cfg != nil && cfg.Type == logstore.LogStoreTypeClickHouse {
		return time.Millisecond
	}
	return 0
}

// ReconnectMCPClient reconnects an MCP client to the in-memory store
func (s *BifrostHTTPServer) ReconnectMCPClient(ctx context.Context, id string) error {
	// Check if client is registered in Bifrost (can be not registered if client initialization failed)
	if clients, err := s.Client.GetMCPClients(); err == nil && len(clients) > 0 {
		for _, client := range clients {
			if client.Config.ID == id {
				if err := s.Client.ReconnectMCPClient(id); err != nil {
					return err
				}
				return nil
			}
		}
	}
	// Config exists in store, but not in Bifrost (can happen if client initialization failed).
	// The runtime reads it through the account.
	if _, ok := s.Config.LiveStore.Collections.MCPClients.Get(id); !ok {
		return fmt.Errorf("MCP client '%s' not found", id)
	}
	if err := s.Client.ReloadMCPClient(ctx, id); err != nil {
		return err
	}
	if err := s.MCPServerHandler.SyncMCPServer(ctx); err != nil {
		logger.Warn("failed to sync MCP servers after adding client: %v", err)
	}
	return nil
}

// RefreshMCPClientTools re-discovers an MCP client's tools from its upstream
// server on demand, so an operator who has just changed that server does not
// have to wait out the connection checker's tool-sync interval (10 minutes by
// default) or restart the gateway. Applies to every client type, including
// the per-call ones ReconnectMCPClient rejects.
//
// The discovery itself persists the new tool set and re-syncs the hosted
// /mcp surface through the tools-change callback, exactly like every other
// discovery path, so there is nothing to sync here.
func (s *BifrostHTTPServer) RefreshMCPClientTools(ctx context.Context, id string) (int, error) {
	return s.Client.RefreshMCPClientTools(ctx, id)
}

// SyncMCPServersAfterToolsChange re-syncs the hosted /mcp server after a discovery change, so
// checker refreshes and reconnects show up there like handler-driven updates. Writing the
// discovery to the client's row is the shared discovery store's job. Best-effort: a failure is
// logged, since the callback has no caller to return it to.
func (s *BifrostHTTPServer) SyncMCPServersAfterToolsChange(ctx context.Context, clientID string) {
	if s.MCPServerHandler == nil {
		return
	}
	if err := s.MCPServerHandler.SyncMCPServer(ctx); err != nil {
		logger.Warn(fmt.Sprintf("Failed to sync MCP servers after tools change for client %s: %v", clientID, err))
	}
}

// UpdateMCPClientCredentials reconnects an MCP client with the credentials the handler wrote (see
// lib.Config.UpdateMCPClientCredentials): a failed re-read is a *lib.SavedNotAppliedError and a
// reconnect that fails a *lib.NotAppliedError, the previous connection serving meanwhile. The hosted
// MCP server is synced whatever that returned.
func (s *BifrostHTTPServer) UpdateMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	err := s.Config.UpdateMCPClientCredentials(ctx, id, opts...)
	if syncErr := s.MCPServerHandler.SyncMCPServer(ctx); syncErr != nil {
		logger.Warn("failed to sync MCP servers after updating client connection: %v", syncErr)
	}
	return err
}

// RemoveMCPClient makes memory and the runtime follow an MCP client delete the caller committed: the
// runtime stops serving it and its record is dropped, and the records that named it follow their
// links (see lib.Config.RemoveMCPClient). The hosted MCP server is synced whatever that returned, so
// it lists what the runtime serves even when a re-read failed. The OAuth tokens and header
// credentials bound to the client are evicted on every exit; its callers' per-user discoveries go
// with its record.
func (s *BifrostHTTPServer) RemoveMCPClient(ctx context.Context, id string) error {
	defer func() {
		s.Config.OAuthProvider.EvictUserTokensByMCPClient(id)
		s.Config.MCPHeadersProvider.EvictCredentialsByMCPClient(id)
	}()
	err := s.Config.RemoveMCPClient(ctx, id)
	if syncErr := s.MCPServerHandler.SyncMCPServer(ctx); syncErr != nil {
		logger.Warn("failed to sync MCP servers after removing client: %v", syncErr)
	}
	return err
}

// CloseAndMarkNeedsReauth closes a shared MCP client's live upstream
// connection and flips it to needs_reauth, without attempting a new dial.
// Used after OAuth credential rotation.
func (s *BifrostHTTPServer) CloseAndMarkNeedsReauth(_ context.Context, id string) error {
	return s.Client.CloseAndMarkNeedsReauth(id)
}

// ReloadMCPClient makes memory and the runtime follow an MCP client row a handler wrote (see
// lib.Config.ReloadMCPClient): the record is re-read with RefreshRetry unless opts are given, then
// the runtime connects, edits, enables or disables the client from it. A failed re-read is a
// *lib.SavedNotAppliedError, and memory and the runtime stay as they were; a runtime that does not
// take the record is a *lib.NotAppliedError, and memory holds the change. The hosted MCP server is
// synced whatever that returned, so it lists what the runtime serves.
func (s *BifrostHTTPServer) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	err := s.Config.ReloadMCPClient(ctx, id, opts...)
	if syncErr := s.MCPServerHandler.SyncMCPServer(ctx); syncErr != nil {
		logger.Warn("failed to sync MCP servers after reloading client: %v", syncErr)
	}
	return err
}

// VerifyMCPClient checks that an MCP client configuration connects, as a build of it would, without
// keeping the client or a connection (see bifrost.VerifyMCPClient); it answers nil for a client it
// cannot check without building it (a stdio client) or that a build would not dial.
func (s *BifrostHTTPServer) VerifyMCPClient(ctx context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	return s.Client.VerifyMCPClient(ctx, config)
}

// VerifyHeadersConnection delegates to the Bifrost client to verify an MCP
// server with caller-supplied header values and discover its tools.
func (s *BifrostHTTPServer) VerifyHeadersConnection(ctx context.Context, config *schemas.MCPClientConfig, userHeaders map[string]string) (*schemas.MCPDiscovery, error) {
	return s.Client.VerifyHeadersConnection(ctx, config, userHeaders)
}

// VerifyPerUserOAuthConnection delegates to the Bifrost client to verify an MCP
// server using a temporary access token and discover available tools.
func (s *BifrostHTTPServer) VerifyPerUserOAuthConnection(ctx context.Context, config *schemas.MCPClientConfig, accessToken string) (*schemas.MCPDiscovery, error) {
	return s.Client.VerifyPerUserOAuthConnection(ctx, config, accessToken)
}

// SetClientDiscovery installs discovery on an existing MCP client and re-syncs /mcp.
func (s *BifrostHTTPServer) SetClientDiscovery(clientID string, discovery *schemas.MCPDiscovery) {
	s.Client.SetClientDiscovery(clientID, discovery)
	if err := s.MCPServerHandler.SyncMCPServer(context.Background()); err != nil {
		logger.Warn("failed to sync MCP servers after setting client tools: %v", err)
	}
}

// RequiresPerCallConnection delegates to the Bifrost client to report
// whether config resolves to a per-call connection or a persistent shared
// one, taking auth type, connection type, and needs_session_stickiness into
// account together.
func (s *BifrostHTTPServer) RequiresPerCallConnection(config *schemas.MCPClientConfig) bool {
	return s.Client.MCPClientRequiresPerCallConnection(config)
}

// ExecuteChatMCPTool executes an MCP tool call and returns the result as a chat message.
func (s *BifrostHTTPServer) ExecuteChatMCPTool(ctx context.Context, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	bifrostCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	return s.Client.ExecuteChatMCPTool(bifrostCtx, toolCall)
}

// ExecuteResponsesMCPTool executes an MCP tool call and returns the result as a responses message.
func (s *BifrostHTTPServer) ExecuteResponsesMCPTool(ctx context.Context, toolCall *schemas.ResponsesToolMessage) (*schemas.ResponsesMessage, *schemas.BifrostError) {
	bifrostCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	return s.Client.ExecuteResponsesMCPTool(bifrostCtx, toolCall)
}

// GetAvailableMCPTools returns the tools currently available to the Bifrost client.
func (s *BifrostHTTPServer) GetAvailableMCPTools(ctx context.Context) []schemas.ChatTool {
	bifrostCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	return s.Client.GetAvailableMCPTools(bifrostCtx)
}

// GetMCPServerInstructions returns the aggregated upstream instructions visible to ctx,
// which carries whatever narrowing admission stamped on the request.
func (s *BifrostHTTPServer) GetMCPServerInstructions(ctx context.Context) string {
	bifrostCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	return s.Client.GetMCPServerInstructions(bifrostCtx)
}

var _ handlers.MCPResourcesAndPromptsServer = (*BifrostHTTPServer)(nil)

// GetAvailableMCPPrompts lists the upstream prompts visible to ctx.
func (s *BifrostHTTPServer) GetAvailableMCPPrompts(ctx context.Context) []mcp.Prompt {
	return s.Client.GetAvailableMCPPrompts(schemas.NewBifrostContext(ctx, schemas.NoDeadline))
}

// GetAvailableMCPResources lists the upstream resources visible to ctx.
func (s *BifrostHTTPServer) GetAvailableMCPResources(ctx context.Context) []mcp.Resource {
	return s.Client.GetAvailableMCPResources(schemas.NewBifrostContext(ctx, schemas.NoDeadline))
}

// GetAvailableMCPResourceTemplates lists the upstream resource templates visible to ctx.
func (s *BifrostHTTPServer) GetAvailableMCPResourceTemplates(ctx context.Context) []mcp.ResourceTemplate {
	return s.Client.GetAvailableMCPResourceTemplates(schemas.NewBifrostContext(ctx, schemas.NoDeadline))
}

// GetMCPPrompt fetches a prompt from the upstream that owns it.
func (s *BifrostHTTPServer) GetMCPPrompt(ctx context.Context, name string, arguments map[string]string) (*mcp.GetPromptResult, *schemas.BifrostError) {
	return s.Client.GetMCPPrompt(schemas.NewBifrostContext(ctx, schemas.NoDeadline), name, arguments)
}

// ReadMCPResource reads a resource from the upstream that owns it.
func (s *BifrostHTTPServer) ReadMCPResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, *schemas.BifrostError) {
	return s.Client.ReadMCPResource(schemas.NewBifrostContext(ctx, schemas.NoDeadline), uri)
}

// CompleteMCPArgument completes an argument from the upstream that owns the reference.
func (s *BifrostHTTPServer) CompleteMCPArgument(ctx context.Context, params mcp.CompleteParams) (*mcp.CompleteResult, *schemas.BifrostError) {
	return s.Client.CompleteMCPArgument(schemas.NewBifrostContext(ctx, schemas.NoDeadline), params)
}

// markPluginDisabled marks a plugin as disabled in the plugin status
func (s *BifrostHTTPServer) markPluginDisabled(name string) error {
	return s.Config.UpdatePluginStatus(name, schemas.PluginStatusDisabled)
}

// getGovernancePluginName returns the governance plugin name from context or default
func (s *BifrostHTTPServer) getGovernancePluginName() string {
	return governancePluginNameFromContext(s.Ctx)
}

// governancePluginNameFromContext returns the governance plugin name carried on ctx, falling
// back to the built-in name. Used where only a context is available, such as built-in plugin
// instantiation.
func governancePluginNameFromContext(ctx context.Context) string {
	if ctx != nil {
		if name, ok := ctx.Value(schemas.BifrostContextKeyGovernancePluginName).(string); ok && name != "" {
			return name
		}
	}
	return governance.PluginName
}

type userAgentMappingReloadable interface {
	ReloadUserAgentMappings(ctx context.Context) error
}

// ReloadUserAgentMappings re-reads custom User-Agent mappings into the logging plugin's matcher; no-op without the plugin.
func (s *BifrostHTTPServer) ReloadUserAgentMappings(ctx context.Context) error {
	plugin, err := lib.FindPluginAs[schemas.BasePlugin](s.Config, logging.PluginName)
	if err != nil || plugin == nil {
		return nil
	}
	reloader, ok := plugin.(userAgentMappingReloadable)
	if !ok {
		logger.Warn("plugin %s does not support user agent mapping reload", logging.PluginName)
		return nil
	}
	return reloader.ReloadUserAgentMappings(ctx)
}

// RefreshPrompts brings the named prompts, with their versions, into memory after a write, or drops
// them when removed is set. The live store holds prompts whether or not the prompts plugin is
// loaded, so memory follows the database either way. With no IDs there is nothing to refresh.
func (s *BifrostHTTPServer) RefreshPrompts(ctx context.Context, promptIDs []string, removed bool, opts ...livestore.RefreshOption) error {
	if len(promptIDs) == 0 {
		return nil
	}
	refs := make([]livestore.Ref, 0, len(promptIDs))
	for _, id := range promptIDs {
		refs = append(refs, livestore.Ref{Kind: livestore.KindPrompt, ID: id, Remove: removed})
	}
	return s.refreshRows(ctx, refs, opts...)
}

// RefreshFolder brings a created folder into memory, or drops a deleted one when removed is set:
// the folder's prompts, with their versions, go with it, since the live store follows the folder's
// links.
func (s *BifrostHTTPServer) RefreshFolder(ctx context.Context, id string, removed bool, opts ...livestore.RefreshOption) error {
	return s.refreshRows(ctx, []livestore.Ref{{Kind: livestore.KindFolder, ID: id, Remove: removed}}, opts...)
}

// getGovernancePlugin safely retrieves the governance plugin with proper locking.
// It acquires a read lock, finds the plugin, releases the lock, performs type assertion,
// and returns the BaseGovernancePlugin implementation or an error.
func (s *BifrostHTTPServer) getGovernancePlugin() (governance.BaseGovernancePlugin, error) {
	// Use type-safe finder from Config
	return lib.FindPluginAs[governance.BaseGovernancePlugin](s.Config, s.getGovernancePluginName())
}

// IsMCPAllowedForUser reports whether userID may call the named MCP client,
// delegating to the governance plugin (which may impose per-user allow-lists).
func (s *BifrostHTTPServer) IsMCPAllowedForUser(ctx context.Context, mcpClientName, userID string) bool {
	plugin, err := s.getGovernancePlugin()
	if err != nil || plugin == nil {
		return false
	}
	return plugin.IsMCPAllowedForUser(ctx, mcpClientName, userID)
}

// IsMCPCredentialActionAllowedOnOthers reports whether the caller may act on
// another user's MCP credential. OSS base returns true: without user authentication,
// ownedByCaller is never true, so returning false would block every action.
// Enterprise overrides this to enforce per-user ownership.
func (s *BifrostHTTPServer) IsMCPCredentialActionAllowedOnOthers(_ *fasthttp.RequestCtx, _ handlers.MCPCredentialAction) bool {
	return true
}

// liveStore returns the config's loaded live store, or an error before one is loaded.
func (s *BifrostHTTPServer) liveStore() (*livestore.Store, error) {
	if s.Config == nil || s.Config.LiveStore == nil {
		return nil, livestore.ErrNoLiveStore
	}
	return s.Config.LiveStore, nil
}

// refreshRow brings one row a write changed into the live store, and with it its children: a key's
// budgets, rate limit and key-scoped model configs, a team's keys, and the limits of a team,
// customer, model config or provider. Its callers have just read the row, so one that is gone by
// now was deleted meanwhile and its record is removed.
func (s *BifrostHTTPServer) refreshRow(ctx context.Context, kind livestore.Kind, id string, opts ...livestore.RefreshOption) error {
	return s.refreshRows(ctx, []livestore.Ref{{Kind: kind, ID: id}}, opts...)
}

// removeRecord drops a deleted row's record from the live store without reading the database, and
// the live store follows its links in the same refresh: the records it owns go with it (a key's or
// model config's limits and key-scoped model configs) and the records that named it are re-read
// (the keys and teams under a removed team or customer, with the reference cleared; the keys a
// removed provider, MCP client or agent was granted to). The removal stands whatever the re-read
// returns; a failed re-read is a *lib.SavedNotAppliedError.
func (s *BifrostHTTPServer) removeRecord(ctx context.Context, kind livestore.Kind, id string) error {
	return s.refreshRows(ctx, []livestore.Ref{{Kind: kind, ID: id, Remove: true}})
}

// removeGoverned drops a deleted governance row's record from the live store without reading the
// row, and the live store follows its links (see removeRecord). Without the governance plugin the
// record is still dropped, so the live store follows the database either way, and the plugin's
// error is returned.
func (s *BifrostHTTPServer) removeGoverned(ctx context.Context, kind livestore.Kind, id string) error {
	_, pluginErr := s.getGovernancePlugin()
	err := s.removeRecord(ctx, kind, id)
	if pluginErr != nil {
		return pluginErr
	}
	return err
}

// OverlayLiveUsage gives the budgets and rate limits a response shows the usage the governance
// plugin's store counts for them, through the store's OverlayLiveUsage, and reports whether that
// store was loaded; without the plugin or its store nothing changes and it reports false.
func (s *BifrostHTTPServer) OverlayLiveUsage(ctx context.Context, budgets [][]tables.TableBudget, rateLimits []*tables.TableRateLimit) bool {
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return false
	}
	store := governancePlugin.GetGovernanceStore()
	if store == nil {
		return false
	}
	store.OverlayLiveUsage(ctx, budgets, rateLimits)
	return true
}

// heldUnaligned reports whether the live store holds the owner of this kind and ID with calendar
// alignment off, so a row of it read with alignment on is the owner switching it on.
func (s *BifrostHTTPServer) heldUnaligned(kind livestore.Kind, id string) bool {
	live, err := s.liveStore()
	if err != nil {
		return false
	}
	switch kind {
	case livestore.KindVirtualKey:
		rec, ok := live.Collections.VirtualKeys.Get(id)
		return ok && !rec.CalendarAligned
	case livestore.KindTeam:
		rec, ok := live.Collections.Teams.Get(id)
		return ok && !rec.CalendarAligned
	case livestore.KindCustomer:
		rec, ok := live.Collections.Customers.Get(id)
		return ok && !rec.CalendarAligned
	case livestore.KindModelConfig:
		rec, ok := live.Collections.ModelConfigs.Get(id)
		return ok && !rec.CalendarAligned
	}
	return false
}

// adoptCalendarBeforeRefresh moves onto the calendar grid the open windows of the limits a written
// owner's row names that memory still holds unaligned, when switchedOn: the row has calendar
// alignment on and memory holds the owner with it off (see heldUnaligned). It runs before the
// refresh brings the limits in with the owner's flag, since brought in first an open window would
// read as overdue and a sweep or charge would clear its usage. A limit memory does not hold, or an
// owner it does not hold yet, has nothing to move. Memory holds each limit's previous settings
// until the refresh, so a window whose duration the same write changes is moved here on the
// previous duration's grid, and by governance onto the new duration's once the refresh brings it in
// when that boundary is later. A window never moves back, so its next reset is the new duration's
// next boundary either way.
func adoptCalendarBeforeRefresh(ctx context.Context, store governance.GovernanceStore, switchedOn bool, budgets []tables.TableBudget, rateLimitID *string) {
	if !switchedOn {
		return
	}
	now := time.Now()
	for i := range budgets {
		if live := store.LoadBudget(ctx, budgets[i].ID); live != nil && !live.IsCalendarAligned {
			store.AdoptCalendarAlignmentInMemory(ctx, budgets[i].ID, now)
		}
	}
	if rateLimitID == nil || *rateLimitID == "" {
		return
	}
	if live := store.LoadRateLimit(ctx, *rateLimitID); live != nil && !live.IsCalendarAligned {
		store.AdoptRateLimitCalendarAlignmentInMemory(ctx, *rateLimitID, now)
	}
}

// refreshRows runs one live store refresh of refs through lib.RefreshLiveStore: its callers answer
// for a write they just made, so when the retries run out, or there is no live store, it returns a
// saved-but-not-loaded error for the caller to report, the refresh keeping the previous records.
// opts, when given, replace lib.RefreshRetry.
func (s *BifrostHTTPServer) refreshRows(ctx context.Context, refs []livestore.Ref, opts ...livestore.RefreshOption) error {
	live, err := s.liveStore()
	if err != nil {
		return &lib.SavedNotAppliedError{Err: err}
	}
	return lib.RefreshLiveStore(ctx, live, refs, opts...)
}

// ReloadVirtualKey brings a written virtual key into memory. A handler that answers with the key
// reads its row itself after the reload. The row is read first, for the calendar adoption below,
// through lib.ReadDBRowWithRetries with opts (lib.RefreshRetry when none are given), which waits
// while the row is not visible yet, since the read can run before the write it follows is visible
// to it. With the governance plugin so are the key's
// tiers, its key-scoped model configs; the key is then refreshed in the live store, which re-reads
// its budgets, rate limit and key-scoped model configs with it, so a model config the write
// removed stops enforcing too. The caches bound to the key are dropped on every exit, a failed
// read or refresh included, since the write it follows committed (see dropCallerCaches), and its
// per-user discoveries, which are records, are read again once the key was. The live store is
// refreshed even without the governance plugin, whose absence is still the error returned.
// A write switching calendar alignment on, for the key or for any of its tiers, has their limits'
// open windows moved first; see adoptCalendarBeforeRefresh.
func (s *BifrostHTTPServer) ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	defer s.dropCallerCaches(schemas.MCPAuthModeVK, id)
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	virtualKey, err := lib.ReadDBRowWithRetries(ctx, func(ctx context.Context) (*tables.TableVirtualKey, error) {
		return s.Config.ConfigStore.GetVirtualKey(ctx, id)
	}, opts...)
	if err != nil {
		logger.Error("failed to load virtual key: %v", err)
		return err
	}
	governancePlugin, pluginErr := s.getGovernancePlugin()
	if pluginErr == nil {
		tiers, err := lib.ReadDBRowWithRetries(ctx, func(ctx context.Context) ([]tables.TableModelConfig, error) {
			return s.Config.ConfigStore.GetModelConfigsByScopeAndScopeIDs(ctx, tables.ModelConfigScopeVirtualKey, []string{id})
		}, opts...)
		if err != nil {
			logger.Error("failed to load the model configs of virtual key %s: %v", id, err)
			return err
		}
		store := governancePlugin.GetGovernanceStore()
		switchedOn := virtualKey.CalendarAligned && s.heldUnaligned(livestore.KindVirtualKey, id)
		adoptCalendarBeforeRefresh(ctx, store, switchedOn, virtualKey.Budgets, virtualKey.RateLimitID)
		for i := range virtualKey.ProviderConfigs {
			pc := &virtualKey.ProviderConfigs[i]
			adoptCalendarBeforeRefresh(ctx, store, switchedOn, pc.Budgets, pc.RateLimitID)
		}
		// Each tier holds its limits with its own flag.
		for i := range tiers {
			tier := &tiers[i]
			adoptCalendarBeforeRefresh(ctx, store, tier.CalendarAligned && s.heldUnaligned(livestore.KindModelConfig, tier.ID), tier.Budgets, tier.RateLimitID)
		}
	}
	refreshErr := s.refreshRow(ctx, livestore.KindVirtualKey, id, opts...)
	if refreshErr == nil {
		s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByVirtualKey(id)
	}
	if pluginErr != nil {
		return pluginErr
	}
	if refreshErr != nil {
		return fmt.Errorf("failed to reload VK-scoped model configs for VK %s: %w", id, refreshErr)
	}
	return nil
}

// ReloadVirtualKeys reloads many virtual keys the way ReloadVirtualKey reloads one, in a single
// live store refresh that reads the keys, and what follows them, once for all ids. Its callers
// list keys whose rows they have just read, so a key memory holds whose row is gone was deleted
// meanwhile, and its record is dropped at once; a key memory does not hold is read again as the
// options say (lib.RefreshRetry when none are given). It returns an error, having changed nothing, only
// when a read fails, so the caller can fall back to ReloadVirtualKey per key, and, after
// refreshing, the governance plugin's error when it is not loaded. The caches bound to every key
// are dropped, and their discoveries read again, as ReloadVirtualKey does.
func (s *BifrostHTTPServer) ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error {
	seen := make(map[string]struct{}, len(ids))
	refs := make([]livestore.Ref, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup || id == "" {
			continue
		}
		seen[id] = struct{}{}
		refs = append(refs, livestore.Ref{Kind: livestore.KindVirtualKey, ID: id})
	}
	if len(refs) == 0 {
		return nil
	}
	defer func() {
		for _, ref := range refs {
			s.dropCallerCaches(schemas.MCPAuthModeVK, ref.ID)
		}
	}()
	_, pluginErr := s.getGovernancePlugin()
	err := s.refreshRows(ctx, refs, opts...)
	if err == nil {
		for _, ref := range refs {
			s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByVirtualKey(ref.ID)
		}
	}
	if pluginErr != nil {
		return pluginErr
	}
	if err != nil {
		return fmt.Errorf("failed to reload virtual keys: %w", err)
	}
	return nil
}

// ReloadVirtualMCP brings a written Virtual MCP definition into memory.
func (s *BifrostHTTPServer) ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error {
	return s.refreshRow(ctx, livestore.KindVirtualMCP, registry.VirtualMCPKey(id), opts...)
}

// RemoveVirtualMCP drops a deleted Virtual MCP definition from memory, and the keys that were
// assigned it are re-read in the same refresh, so their records drop its ID (see removeRecord).
// Until a failed re-read is repaired, resolution skips an ID whose definition is gone.
func (s *BifrostHTTPServer) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return s.removeRecord(ctx, livestore.KindVirtualMCP, registry.VirtualMCPKey(id))
}

// ReloadVirtualMCPAssignment brings a VK -> Virtual MCP assignment the caller wrote (attached) or
// removed into memory. Assignments live on the key's record, so the key is refreshed either way,
// and, as for any change to what the key may reach, its caller-keyed caches are dropped on every
// exit and its per-user discoveries once the refresh succeeded. id and attached let an
// implementation that propagates the change tell which one it was.
func (s *BifrostHTTPServer) ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error {
	defer s.dropCallerCaches(schemas.MCPAuthModeVK, vkID)
	if err := s.refreshRow(ctx, livestore.KindVirtualKey, vkID, opts...); err != nil {
		return err
	}
	s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByVirtualKey(vkID)
	return nil
}

// ResetBudgetUsageInMemory clears usage for the given budgets in the governance
// store that enforces spend, leaving each reset boundary untouched.
//
// The database write happens inside the update transaction through
// UpdateBudgetUsage, but the in-memory store is what enforcement actually reads,
// and ReloadVirtualKey deliberately carries the cached usage forward on a config
// reload. Without this step the reset would be visible in the database and
// nowhere else, and the next dump tick would write the cached value back over it.
//
// Missing budgets are not an error: a budget can legitimately have been deleted
// in the same request that asked for the reset.
func (s *BifrostHTTPServer) ResetBudgetUsageInMemory(ctx context.Context, owner handlers.BudgetUsageResetOwner, budgetIDs []string) error {
	if len(budgetIDs) == 0 {
		return nil
	}
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return err
	}
	store := governancePlugin.GetGovernanceStore()
	for _, budgetID := range budgetIDs {
		if _, ok := store.ResetBudgetUsageInMemory(ctx, budgetID); !ok {
			logger.Debug("budget %s not present in the governance store; skipping usage reset", budgetID)
		}
	}
	return nil
}

// AdoptCalendarAlignmentInMemory re-anchors an owner's budgets and rate limits
// onto their calendar boundaries after alignment was switched on.
//
// Only meaningful on the false-to-true transition. The in-memory store is what
// the reset sweep reads, and a window that opened before the current boundary
// reads as already due the moment the flag flips, so without this the operator
// loses the usage they were still accumulating. Adoption moves the boundary
// forward instead, which every persistence path allows, and the next dump tick
// carries the new boundary to the database the same way an ordinary reset does.
//
// Missing entries are not an error: a budget or rate limit can legitimately have
// been deleted in the same request that turned alignment on.
func (s *BifrostHTTPServer) AdoptCalendarAlignmentInMemory(ctx context.Context, owner handlers.BudgetUsageResetOwner, budgetIDs []string, rateLimitIDs []string) error {
	if len(budgetIDs) == 0 && len(rateLimitIDs) == 0 {
		return nil
	}
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return err
	}
	store := governancePlugin.GetGovernanceStore()
	now := time.Now()
	for _, budgetID := range budgetIDs {
		if !store.AdoptCalendarAlignmentInMemory(ctx, budgetID, now) {
			logger.Debug("budget %s needed no calendar adoption (absent, unalignable, or already current)", budgetID)
		}
	}
	for _, rateLimitID := range rateLimitIDs {
		if !store.AdoptRateLimitCalendarAlignmentInMemory(ctx, rateLimitID, now) {
			logger.Debug("rate limit %s needed no calendar adoption (absent, unalignable, or already current)", rateLimitID)
		}
	}
	return nil
}

// RemoveVirtualKey drops a deleted virtual key from memory without reading its row, with its
// budgets, rate limit, key-scoped model configs and vk-mode per-user discoveries, which the live
// store removes with it, and evicts the caches bound to the key on every exit; see
// dropCallerCaches and removeGoverned.
func (s *BifrostHTTPServer) RemoveVirtualKey(ctx context.Context, id string) error {
	defer s.dropCallerCaches(schemas.MCPAuthModeVK, id)
	return s.removeGoverned(ctx, livestore.KindVirtualKey, id)
}

// ReloadTeam brings a written team into memory, as ReloadVirtualKey brings a key; a handler that
// answers with the team reads its row itself after the reload. The row is read first, for the
// calendar adoption below, through lib.ReadDBRowWithRetries with opts, so a caller whose refresh
// waits for a row not readable yet waits for it there too. The team is then refreshed in the live
// store, which re-reads its budgets, rate limit and the keys under it with it. The live store is
// refreshed even without the governance plugin, whose absence is still the error returned.
// A write switching calendar alignment on has its limits' open windows moved first; see
// adoptCalendarBeforeRefresh.
func (s *BifrostHTTPServer) ReloadTeam(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	team, err := lib.ReadDBRowWithRetries(ctx, func(ctx context.Context) (*tables.TableTeam, error) {
		return s.Config.ConfigStore.GetTeam(ctx, id)
	}, opts...)
	if err != nil {
		logger.Error("failed to load team %s: %v", id, err)
		return err
	}
	governancePlugin, pluginErr := s.getGovernancePlugin()
	if pluginErr == nil && team != nil {
		adoptCalendarBeforeRefresh(ctx, governancePlugin.GetGovernanceStore(), team.CalendarAligned && s.heldUnaligned(livestore.KindTeam, id), team.Budgets, team.RateLimitID)
	}
	refreshErr := s.refreshRow(ctx, livestore.KindTeam, id, opts...)
	if pluginErr != nil {
		return pluginErr
	}
	if refreshErr != nil {
		logger.Error("failed to reload team %s: %v", id, refreshErr)
		return refreshErr
	}
	return nil
}

// RemoveTeam drops a deleted team from memory, without reading its row, with its budgets and rate
// limit; the keys under it are re-read with the team cleared; see removeGoverned.
func (s *BifrostHTTPServer) RemoveTeam(ctx context.Context, id string) error {
	return s.removeGoverned(ctx, livestore.KindTeam, id)
}

// ReloadCustomer brings a written customer into memory, as ReloadTeam brings a team; a handler that
// answers with the customer reads its row itself after the reload. The row is read first, for the
// calendar adoption below, through lib.ReadDBRowWithRetries with opts, as ReloadTeam reads its own.
// The customer is then refreshed in the live store, which re-reads its budgets and rate limit with
// it. The live store is refreshed even without the governance plugin, whose absence is still the
// error returned.
// A write switching calendar alignment on has its limits' open windows moved first; see
// adoptCalendarBeforeRefresh.
func (s *BifrostHTTPServer) ReloadCustomer(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	customer, err := lib.ReadDBRowWithRetries(ctx, func(ctx context.Context) (*tables.TableCustomer, error) {
		return s.Config.ConfigStore.GetCustomer(ctx, id)
	}, opts...)
	if err != nil {
		return err
	}
	governancePlugin, pluginErr := s.getGovernancePlugin()
	if pluginErr == nil && customer != nil {
		adoptCalendarBeforeRefresh(ctx, governancePlugin.GetGovernanceStore(), customer.CalendarAligned && s.heldUnaligned(livestore.KindCustomer, id), customer.Budgets, customer.RateLimitID)
	}
	refreshErr := s.refreshRow(ctx, livestore.KindCustomer, id, opts...)
	if pluginErr != nil {
		return pluginErr
	}
	if refreshErr != nil {
		logger.Error("failed to reload customer %s: %v", id, refreshErr)
		return refreshErr
	}
	return nil
}

// RemoveCustomer drops a deleted customer from memory, without reading its row, with its budgets
// and rate limit; the teams and keys under it are re-read with the customer cleared; see
// removeGoverned.
func (s *BifrostHTTPServer) RemoveCustomer(ctx context.Context, id string) error {
	return s.removeGoverned(ctx, livestore.KindCustomer, id)
}

// ModelConfigIndexKey reports the spelling the governance store indexes a model config
// under (see LocalGovernanceStore.ModelConfigIndexKey); without the governance plugin it
// falls back to the catalog-independent canonical name.
func (s *BifrostHTTPServer) ModelConfigIndexKey(model string, provider *string) string {
	if governancePlugin, err := s.getGovernancePlugin(); err == nil && governancePlugin != nil {
		return governancePlugin.GetGovernanceStore().ModelConfigIndexKey(model, provider)
	}
	return governance.CanonicalModelConfigName(model, provider)
}

// modelConfigReloadReadTimeout bounds each store read a model config reload makes on the server's
// own context, since it does not inherit the caller's context.
const modelConfigReloadReadTimeout = 30 * time.Second

// ReloadModelConfig brings a written model config into memory, with its budgets and rate limit, as
// ReloadTeam brings a team; a handler that answers with the config reads its row itself after the
// reload. The row is read first, for the calendar adoption below, through lib.ReadDBRowWithRetries
// with opts, as ReloadTeam reads its own. The live store is refreshed even without the governance
// plugin, whose absence is still the error returned.
// A write switching calendar alignment on has its limits' open windows moved first; see
// adoptCalendarBeforeRefresh.
func (s *BifrostHTTPServer) ReloadModelConfig(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	// The reload loads the row it was told to load, whoever triggered it, so it reads on the
	// server's own context: the caller's row-visibility scope must not stop a config the caller
	// just wrote (for a target it cannot see) from reaching memory and peers. It keeps the caller's
	// deadline, so a failed read retries within it, or within the write budget when there is none.
	readCtx := s.backgroundCtx()
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithDeadline(readCtx, deadline)
		defer cancel()
	}
	modelConfig, err := lib.ReadDBRowWithRetries(readCtx, func(ctx context.Context) (*tables.TableModelConfig, error) {
		// Each read is bounded on its own, so one that stalls ends even without a caller deadline.
		ctx, cancel := context.WithTimeout(ctx, modelConfigReloadReadTimeout)
		defer cancel()
		return s.Config.ConfigStore.GetModelConfigByID(ctx, id)
	}, opts...)
	if err != nil {
		logger.Error("failed to load model config: %v", err)
		return err
	}
	governancePlugin, pluginErr := s.getGovernancePlugin()
	if pluginErr == nil && modelConfig != nil {
		adoptCalendarBeforeRefresh(ctx, governancePlugin.GetGovernanceStore(), modelConfig.CalendarAligned && s.heldUnaligned(livestore.KindModelConfig, id), modelConfig.Budgets, modelConfig.RateLimitID)
	}
	refreshErr := s.refreshRow(readCtx, livestore.KindModelConfig, id, opts...)
	if pluginErr != nil {
		return pluginErr
	}
	if refreshErr != nil {
		logger.Error("failed to reload model config %s: %v", id, refreshErr)
		return refreshErr
	}
	return nil
}

// RemoveModelConfig drops a deleted model config from memory, without reading its row, with its
// budgets and rate limit; see removeGoverned.
func (s *BifrostHTTPServer) RemoveModelConfig(ctx context.Context, id string) error {
	return s.removeGoverned(ctx, livestore.KindModelConfig, id)
}

// ReloadProvider makes memory and the runtime follow a provider write the caller committed, an add
// as an edit. The provider's record, with its keys, budget and rate limit, is re-read through
// lib.RefreshLiveStore (RefreshRetry unless opts are given), keeping the usage and last resets
// counted in memory; a read that still fails keeps the previous record and returns a
// *lib.SavedNotAppliedError. Then the provider's instance is built from the record: an instance that cannot be built is a *lib.NotAppliedError, with the instance
// built before, if any, still serving. A provider whose row the refresh found gone leaves memory, its
// instance is stopped with it, and lib.ErrNotFound is returned. Once memory and the instance follow, the
// complexity router's semantic classifier is re-armed for the provider and the catalog's key configs
// and live models follow the record, whether the build succeeded or not; the provider's cost
// setting is pushed into the catalog on every exit. A server that wraps this one can tell an
// operator's edit apart from an add by isNew.
func (s *BifrostHTTPServer) ReloadProvider(ctx context.Context, provider schemas.ModelProvider, isNew bool, opts ...livestore.RefreshOption) error {
	if s.Config == nil {
		return fmt.Errorf("config store not found")
	}
	defer s.syncIgnoreProviderCost(provider)
	if err := s.refreshRow(ctx, livestore.KindProvider, string(provider), opts...); err != nil {
		logger.Error("failed to reload provider %s: %v", provider, err)
		return err
	}
	stored, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider))
	if s.Client == nil {
		if !ok {
			return fmt.Errorf("failed to read provider keys for %s: %w", provider, lib.ErrNotFound)
		}
		return fmt.Errorf("bifrost client not found")
	}
	buildErr := lib.NotApplied(livestore.KindProvider, string(provider), s.Client.ReloadProvider(provider))
	if !ok {
		// The refresh dropped a provider whose row is gone, and the build stopped its instance.
		return errors.Join(fmt.Errorf("failed to read provider keys for %s: %w", provider, lib.ErrNotFound), buildErr)
	}
	// A base URL, proxy, or credential fixed here is just as likely to be what broke the
	// complexity classifier's warmup as a disabled key was.
	defer s.rearmComplexitySemanticClassifier(provider)
	if s.Config.ModelCatalog == nil {
		return errors.Join(buildErr, fmt.Errorf("pricing manager not found"))
	}
	inMemoryKeys := s.Config.GetProviderKeys(provider)
	isKeylessProvider := stored.Config.CustomProviderConfig != nil && stored.Config.CustomProviderConfig.IsKeyLess
	hasNoKeys := len(inMemoryKeys) == 0 && !isKeylessProvider

	// Refresh keyconfig from the current key list, then reconcile the live
	// entries against it before refetching per-key.
	setKeyConfig(s.Config.ModelCatalog, provider, inMemoryKeys, isKeylessProvider)
	if hasNoKeys {
		// Nothing left to route through, and nothing will ever refresh these
		// entries, so no cached response is still meaningful.
		s.Config.ModelCatalog.InvalidateLiveProvider(provider)
		logger.Warn("model discovery skipped for provider %s: no keys configured", provider)
	} else {
		// Prune only the keys that are gone or disabled and leave the
		// survivors' entries in place for the refetch below to overwrite.
		// FetchAndStoreLiveForKey writes nothing when the upstream call fails,
		// so wiping the provider up front turned any transient list-models
		// failure (5xx, rate limit, timeout, a restarting gateway) into an
		// empty catalog for a provider that was perfectly healthy a moment
		// earlier, with no background refresher to heal it.
		//
		// The trade is deliberate: entries survive a failed refetch even when
		// this reload changed base_url or the custom provider config, so they
		// can briefly describe the previous upstream. That is strictly the
		// smaller blast radius, since an emptied catalog makes every model
		// unroutable rather than just the ones that moved.
		keep := make(map[string]struct{}, len(inMemoryKeys)+1)
		if isKeylessProvider {
			// Keyless providers cache only under the empty-string sentinel,
			// which is also what the OnKey* helpers write under. Entries under
			// a residual key's ID are never refetched, so they are pruned.
			keep[""] = struct{}{}
		} else {
			for _, key := range inMemoryKeys {
				// Mirror RefreshLiveModelsForProvider's skip rule: a disabled key
				// is never refetched, so retaining its entries would serve models
				// for a key core rejects at routing time.
				if keyEnabled(key) {
					keep[key.ID] = struct{}{}
				}
			}
		}
		s.Config.ModelCatalog.RetainLiveKeys(provider, keep)
		s.RefreshLiveModelsForProvider(ctx, provider, inMemoryKeys)
	}
	return buildErr
}

// syncIgnoreProviderCost pushes the provider's ignore_provider_cost setting into the model catalog.
func (s *BifrostHTTPServer) syncIgnoreProviderCost(provider schemas.ModelProvider) {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return
	}
	stored, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider))
	s.Config.ModelCatalog.SetIgnoreProviderCost(provider, ok && stored.Config.IgnoreProviderCost)
}

// RemoveProvider makes memory and the runtime follow a provider delete the caller committed. The
// provider's record is dropped without reading the database, and the live store follows its links
// in the same refresh: its keys, limits and the model configs naming it go with it, and the virtual
// keys granted it are re-read (see removeRecord). Then the runtime stops serving the provider
// whatever the refresh returned; a failure there is returned as a
// *lib.SavedNotAppliedError, joined with the refresh's. The catalog's live models, key configs and cost
// setting for the provider are evicted on every exit. Without the governance plugin the removal
// stands and its absence is returned.
func (s *BifrostHTTPServer) RemoveProvider(ctx context.Context, provider schemas.ModelProvider) error {
	defer func() {
		if s.Config.ModelCatalog == nil {
			return // no catalog means no cached pricing or live models to drop
		}
		s.Config.ModelCatalog.InvalidateLiveProvider(provider)
		s.Config.ModelCatalog.RemoveKeyConfigForProvider(provider)
		s.Config.ModelCatalog.SetIgnoreProviderCost(provider, false)
	}()
	err := s.removeRecord(ctx, livestore.KindProvider, string(provider))
	if stopErr := s.Client.RemoveProvider(provider); stopErr != nil {
		err = errors.Join(err, &lib.SavedNotAppliedError{Err: fmt.Errorf("failed to remove provider %s from client: %w", provider, stopErr)})
	}
	if err != nil {
		return err
	}
	if s.Config.IsPluginLoaded(s.getGovernancePluginName()) {
		if _, err := s.getGovernancePlugin(); err != nil {
			return &lib.SavedNotAppliedError{Err: err}
		}
	}
	logger.Info("Removed provider: %s", provider)
	return nil
}

// complexitySemanticRearmer is the hook the complexity router's plugin exposes for a provider whose
// configuration changed.
type complexitySemanticRearmer interface {
	RearmComplexitySemanticClassifier(provider schemas.ModelProvider)
}

// rearmComplexitySemanticClassifier tells the complexity router that this provider's configuration
// changed. Its semantic classifier only ever starts warmup on a write to the complexity
// configuration, so without this a classifier that failed because the provider could not serve
// (every key disabled, say) stays failed after the provider is fixed, and the operator has no way
// to restart it that does not involve editing a configuration that was already correct.
//
// Deliberately unconditional and cheap on this side: the classifier ignores providers it does not
// embed through, and ignores changes while it is healthy.
func (s *BifrostHTTPServer) rearmComplexitySemanticClassifier(provider schemas.ModelProvider) {
	if s.Config == nil {
		return
	}
	basePlugins := s.Config.BasePlugins.Load()
	if basePlugins == nil {
		return
	}
	for _, plugin := range *basePlugins {
		if rearmer, ok := plugin.(complexitySemanticRearmer); ok {
			rearmer.RearmComplexitySemanticClassifier(provider)
			return
		}
	}
}

// refreshProviderKey re-reads one key a write committed into the live store through
// lib.RefreshLiveStore (RefreshRetry unless opts are given), then rebuilds the provider's instance
// from the account. A read that still fails keeps the previous record and is a
// *lib.SavedNotAppliedError; a rebuild that fails is a *lib.NotAppliedError, with the instance built
// before still serving. The record is taken as
// stored, so a vault deployment holds the vault reference rather than the plaintext the write was
// given.
func (s *BifrostHTTPServer) refreshProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string, opts ...livestore.RefreshOption) error {
	if s.Config == nil {
		return fmt.Errorf("config store not found")
	}
	if err := s.refreshRow(ctx, livestore.KindProviderKey, keyID, opts...); err != nil {
		return fmt.Errorf("failed to refresh provider key %s: %w", keyID, err)
	}
	if s.Client == nil {
		return fmt.Errorf("bifrost client not found")
	}
	return lib.NotApplied(livestore.KindProvider, string(provider), s.Client.ReloadProvider(provider))
}

// OnKeyAdded makes memory and the runtime follow a key the caller added: the key is re-read and
// the provider's instance rebuilt (see refreshProviderKey). A failed re-read stops the call; a
// rebuild that fails does not, since memory holds the key, and its *lib.NotAppliedError is
// returned with the catalog's. Then the keyconfig snapshot is refreshed and list-models fetched for
// the new key only (2 calls instead of ReloadProvider's 2xN), and the complexity router's semantic
// classifier re-armed; a catalog failure is returned as is.
func (s *BifrostHTTPServer) OnKeyAdded(ctx context.Context, provider schemas.ModelProvider, key schemas.Key, opts ...livestore.RefreshOption) error {
	buildErr := s.refreshProviderKey(ctx, provider, key.ID, opts...)
	if buildErr != nil && !lib.IsNotApplied(buildErr) {
		return buildErr
	}
	defer s.rearmComplexitySemanticClassifier(provider)
	if s.Config.ModelCatalog == nil {
		return errors.Join(buildErr, fmt.Errorf("model catalog not found"))
	}
	if _, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		return errors.Join(buildErr, fmt.Errorf("failed to read provider keys for %s: %w", provider, lib.ErrNotFound))
	}
	keys := s.Config.GetProviderKeys(provider)
	keyless := isKeylessProvider(provider, s.Config)
	setKeyConfig(s.Config.ModelCatalog, provider, keys, keyless)
	// Keyless providers: empty keyID sentinel.
	keyID := key.ID
	if keyless {
		keyID = ""
	}
	// Skip the fetch for a disabled key — core rejects list-models calls
	// scoped to a disabled key's ID, so it would just fail and fall back
	// onto the (usually empty, for custom providers) static datasheet.
	if !keyEnabled(key) {
		return buildErr
	}
	s.FetchAndStoreLiveForKey(ctx, provider, keyID)
	return buildErr
}

// OnKeyUpdated makes memory and the runtime follow a key the caller updated: the key is re-read
// and the provider's instance rebuilt (see refreshProviderKey), with a failed re-read stopping the
// call and a failed rebuild returned with the catalog's errors, as for OnKeyAdded. Then the
// affected key's live entries are invalidated (the gate may have changed even when Value didn't),
// the keyconfig refreshed and list-models refetched for just that key, 2 calls regardless of N
// keys on the provider, and the complexity router's semantic classifier re-armed; a catalog
// failure is returned as is.
func (s *BifrostHTTPServer) OnKeyUpdated(ctx context.Context, provider schemas.ModelProvider, key schemas.Key, opts ...livestore.RefreshOption) error {
	buildErr := s.refreshProviderKey(ctx, provider, key.ID, opts...)
	if buildErr != nil && !lib.IsNotApplied(buildErr) {
		return buildErr
	}
	defer s.rearmComplexitySemanticClassifier(provider)
	if s.Config.ModelCatalog == nil {
		return errors.Join(buildErr, fmt.Errorf("model catalog not found"))
	}
	if _, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		return errors.Join(buildErr, fmt.Errorf("failed to read provider keys for %s: %w", provider, lib.ErrNotFound))
	}
	keys := s.Config.GetProviderKeys(provider)
	keyless := isKeylessProvider(provider, s.Config)
	setKeyConfig(s.Config.ModelCatalog, provider, keys, keyless)
	keyID := key.ID
	if keyless {
		keyID = ""
	}
	s.Config.ModelCatalog.InvalidateLive(provider, keyID)
	// Skip the fetch for a disabled key — the invalidate above still clears
	// its stale cached entries, but re-fetching would just fail against core.
	if !keyEnabled(key) {
		return buildErr
	}
	s.FetchAndStoreLiveForKey(ctx, provider, keyID)
	return buildErr
}

// OnKeyDeleted makes memory and the runtime follow a key delete the caller committed: the key's
// record is dropped without reading the database, and the live store follows its links, re-reading
// the virtual keys that granted it, so the removal stands whatever the re-read returns (see
// removeRecord). The provider's instance is then rebuilt without the key, when memory still holds
// the provider. A failed re-read is a *lib.SavedNotAppliedError, and a failed rebuild a
// *lib.NotAppliedError. The deleted key's live
// entries are invalidated and the keyconfig refreshed whatever those returned, with no list-models
// call (the remaining keys' entries stay valid), and the complexity router's semantic classifier
// re-armed; a catalog failure is joined to the error.
func (s *BifrostHTTPServer) OnKeyDeleted(ctx context.Context, provider schemas.ModelProvider, keyID string) error {
	if s.Config == nil {
		return fmt.Errorf("config store not found")
	}
	var followErr error
	if err := s.removeRecord(ctx, livestore.KindProviderKey, keyID); err != nil {
		followErr = fmt.Errorf("failed to refresh provider key %s: %w", keyID, err)
	}
	if _, held := s.Config.LiveStore.Collections.Providers.Get(string(provider)); held && s.Client != nil {
		followErr = errors.Join(followErr, lib.NotApplied(livestore.KindProvider, string(provider), s.Client.ReloadProvider(provider)))
	}
	defer s.rearmComplexitySemanticClassifier(provider)
	if s.Config.ModelCatalog == nil {
		return errors.Join(followErr, fmt.Errorf("model catalog not found"))
	}
	if _, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		return errors.Join(followErr, fmt.Errorf("failed to read provider keys for %s: %w", provider, lib.ErrNotFound))
	}
	keys := s.Config.GetProviderKeys(provider)
	setKeyConfig(s.Config.ModelCatalog, provider, keys, isKeylessProvider(provider, s.Config))
	s.Config.ModelCatalog.InvalidateLive(provider, keyID)
	return followErr
}

// keyEnabled reports whether a key should be treated as active for
// scheduling model-discovery fetches. Enabled defaults to true when nil,
// matching the convention core.getAllSupportedKeys uses to filter keys for
// ListModels requests — a key discovery schedules a fetch for must be one
// core will actually accept, or the call is a guaranteed
// "no key found with id..." failure.
func keyEnabled(key schemas.Key) bool {
	return key.Enabled == nil || *key.Enabled
}

// isKeylessProvider returns true when the provider's config marks it
// keyless. Used to pick the live-cache key for OnKey* helpers: keyless
// providers cache under the empty-string sentinel.
func isKeylessProvider(provider schemas.ModelProvider, cfg *lib.Config) bool {
	if cfg == nil {
		return false
	}
	stored, ok := cfg.LiveStore.Collections.Providers.Get(string(provider))
	if !ok || stored.Config.CustomProviderConfig == nil {
		return false
	}
	return stored.Config.CustomProviderConfig.IsKeyLess
}

// SeedModelCatalog pushes every provider the live store holds into the catalog, as boot does before
// fetching live models: its keys, whether it is a keyless custom provider, and whether its
// self-reported cost is ignored. It returns each provider's keys, a copy the caller may keep.
func SeedModelCatalog(catalog *modelcatalog.ModelCatalog, live *livestore.Store) map[schemas.ModelProvider][]schemas.Key {
	snapshot := make(map[schemas.ModelProvider][]schemas.Key)
	var ignoreProviderCost, keyless []schemas.ModelProvider
	live.Collections.Providers.Range(func(p *registry.Provider) bool {
		var keys []schemas.Key
		if list, ok := live.Views.ProviderKeyLists.Get(string(p.Name)); ok {
			keys = append(keys, (*list)...)
		}
		snapshot[p.Name] = keys
		if p.Config.IgnoreProviderCost {
			ignoreProviderCost = append(ignoreProviderCost, p.Name)
		}
		if p.Config.CustomProviderConfig != nil && p.Config.CustomProviderConfig.IsKeyLess {
			keyless = append(keyless, p.Name)
		}
		return true
	})
	catalog.ReplaceKeyConfig(snapshot, keyless...)
	catalog.ReplaceIgnoreProviderCost(ignoreProviderCost)
	return snapshot
}

// setKeyConfig pushes the provider's keys into the catalog's keyconfig. Only a
// keyless custom provider stays routable with zero keys; any other provider
// left without a key must stop claiming models, or a bare model name can be
// routed to it and fail with no_key_supports_model.
func setKeyConfig(catalog *modelcatalog.ModelCatalog, provider schemas.ModelProvider, keys []schemas.Key, keyless bool) {
	if keyless {
		catalog.SetKeyConfigForKeylessProvider(provider, keys)
		return
	}
	catalog.SetKeyConfigForProvider(provider, keys)
}

// GetGovernanceData returns the governance snapshot the from_memory admin reads serve: every key,
// team, customer and model config row as the config store holds it, with the live budget and
// rate-limit usage the governance store holds. It is nil, which those reads answer with 500, when
// the governance plugin is not loaded, there is no config store or a row read fails: a listing
// served from memory shows the database's rows or nothing, never the governance store's records,
// which lack columns the rows carry.
func (s *BifrostHTTPServer) GetGovernanceData(ctx context.Context) *governance.GovernanceData {
	governancePlugin, err := lib.FindPluginAs[governance.BaseGovernancePlugin](s.Config, s.getGovernancePluginName())
	if err != nil || s.Config.ConfigStore == nil {
		return nil
	}
	snapshot := governancePlugin.GetGovernanceStore().GetGovernanceData(ctx)
	if snapshot == nil {
		return nil
	}
	rows, err := governance.GovernanceDataFromRows(ctx, s.Config.ConfigStore, snapshot.Budgets, snapshot.RateLimits)
	if err != nil {
		logger.Error("failed to read governance rows for the governance snapshot: %v", err)
		return nil
	}
	return rows
}

// VirtualKeyID answers the async job executor's key lookups: it returns the ID of the loaded key
// whose value, or previous value during a rotation's grace period, is value, resolving it the way
// governance resolves a key presented on a request. It reports false when the governance plugin is
// not loaded, no loaded key has the value, or the key is inactive or expired: job reads run no
// governance hook, so this lookup is the only place a deactivated key is refused a stored result.
func (s *BifrostHTTPServer) VirtualKeyID(ctx context.Context, value string) (string, bool) {
	governancePlugin, err := lib.FindPluginAs[governance.BaseGovernancePlugin](s.Config, s.getGovernancePluginName())
	if err != nil || governancePlugin == nil {
		return "", false
	}
	vk, ok := governancePlugin.GetGovernanceStore().GetVirtualKey(ctx, value)
	if !ok || vk == nil || !vk.Active || vk.IsExpiredAt(time.Now()) {
		return "", false
	}
	return vk.ID, true
}

// getRoutingPlugin safely retrieves the routing plugin, or an error.
//
// The lookup must name *RoutingPlugin: Init registers a pointer, and FindPluginAs
// type-asserts against its type parameter, which the compiler cannot check when that
// parameter is generic. Asserting against the value type builds fine and fails at runtime.
// Every lookup failure — the plugin missing, or registered under a different type — is a
// server-side misconfiguration, so all of them are wrapped in ErrRoutingPluginUnavailable
// and answered as such by the handlers, rather than as a rejection of the caller's payload.
func (s *BifrostHTTPServer) getRoutingPlugin() (*routing.RoutingPlugin, error) {
	plugin, err := lib.FindPluginAs[*routing.RoutingPlugin](s.Config, routing.PluginName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", handlers.ErrRoutingPluginUnavailable, err)
	}
	return plugin, nil
}

// ValidateComplexityAnalyzerConfig checks runtime-only semantic dependencies
// before a handler persists a complexity configuration.
func (s *BifrostHTTPServer) ValidateComplexityAnalyzerConfig(_ context.Context, config *complexity.AnalyzerConfig) error {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return fmt.Errorf("routing plugin not found: %w", err)
	}
	return routingPlugin.ValidateComplexityAnalyzerConfig(config)
}

// ListComplexityGenerations reports the exemplar generations held in the
// configured vector store.
func (s *BifrostHTTPServer) ListComplexityGenerations(ctx context.Context) ([]complexity.GenerationInfo, error) {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return nil, fmt.Errorf("routing plugin not found: %w", err)
	}
	return routingPlugin.ListComplexityGenerations(ctx)
}

// DeleteComplexityGeneration removes one retired exemplar generation.
func (s *BifrostHTTPServer) DeleteComplexityGeneration(ctx context.Context, namespace string) error {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return fmt.Errorf("routing plugin not found: %w", err)
	}
	return routingPlugin.DeleteComplexityGeneration(ctx, namespace)
}

// ReloadWebhookEndpoint re-reads a single webhook endpoint into the live store
// after a mutation. A row that is gone answers configstore.ErrNotFound, as
// reading it from the config store did. A server that embeds this one may
// override it to act after the refresh.
func (s *BifrostHTTPServer) ReloadWebhookEndpoint(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := s.refreshRows(ctx, []livestore.Ref{{Kind: livestore.KindWebhookEndpoint, ID: id}}, opts...); err != nil {
		return err
	}
	if _, ok := s.Config.LiveStore.Collections.WebhookEndpoints.Get(id); !ok {
		return configstore.ErrNotFound
	}
	return nil
}

// RemoveWebhookEndpoint drops a webhook endpoint from the live store after a
// database delete. A server that embeds this one may override it to act after
// the removal.
func (s *BifrostHTTPServer) RemoveWebhookEndpoint(ctx context.Context, id string) error {
	return s.removeRecord(ctx, livestore.KindWebhookEndpoint, id)
}

// EvictOauthTokenCacheByID drops the cached per-user MCP OAuth access token
// backed by the given token row ID from the in-memory cache after a database
// write. A clustered deployment overrides this to also notify peers.
func (s *BifrostHTTPServer) EvictOauthTokenCacheByID(ctx context.Context, tokenID string) {
	if s.Config == nil || s.Config.OAuthProvider == nil {
		return
	}
	s.Config.OAuthProvider.EvictUserTokenByID(tokenID)
}

// EvictOauthTokenCacheByMCPClient drops every cached per-user MCP OAuth
// access token bound to the given MCP client from the in-memory cache. A
// clustered deployment overrides this to also notify peers.
func (s *BifrostHTTPServer) EvictOauthTokenCacheByMCPClient(ctx context.Context, mcpClientID string) {
	if s.Config == nil || s.Config.OAuthProvider == nil {
		return
	}
	s.Config.OAuthProvider.EvictUserTokensByMCPClient(mcpClientID)
}

// EvictMCPHeaderCredentialCacheByID drops the cached per-user MCP header
// credential backed by the given credential row ID from the in-memory cache
// after a database write. A clustered deployment overrides this to also
// notify peers.
func (s *BifrostHTTPServer) EvictMCPHeaderCredentialCacheByID(ctx context.Context, credentialID string) {
	if s.Config == nil || s.Config.MCPHeadersProvider == nil {
		return
	}
	s.Config.MCPHeadersProvider.EvictCredentialByID(credentialID)
}

// EvictMCPHeaderCredentialCacheByMCPClient drops every cached per-user MCP
// header credential bound to the given MCP client from the in-memory cache.
// A clustered deployment overrides this to also notify peers.
func (s *BifrostHTTPServer) EvictMCPHeaderCredentialCacheByMCPClient(ctx context.Context, mcpClientID string) {
	if s.Config == nil || s.Config.MCPHeadersProvider == nil {
		return
	}
	s.Config.MCPHeadersProvider.EvictCredentialsByMCPClient(mcpClientID)
}

// EvictMCPPerUserDiscoveryCache drops one caller's cached per-user discovery
// of one MCP client from the in-memory cache after a write, and brings the
// MCP gateway's per-caller entries up to date. A clustered deployment
// overrides this to also notify peers.
func (s *BifrostHTTPServer) EvictMCPPerUserDiscoveryCache(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) {
	if s.Config == nil || s.Config.MCPPerUserDiscoveryStore == nil {
		return
	}
	s.Config.MCPPerUserDiscoveryStore.EvictDiscovery(mode, identity, mcpClientID)
	s.resyncMCPGatewayPerCallerEntries()
}

// EvictMCPPerUserDiscoveryCacheByMCPClient drops every caller's cached per-user
// discovery of one MCP client from the in-memory cache after a client-level
// write, and brings the MCP gateway's per-caller entries up to date. A
// clustered deployment overrides this to also notify peers.
func (s *BifrostHTTPServer) EvictMCPPerUserDiscoveryCacheByMCPClient(ctx context.Context, mcpClientID string) {
	if s.Config == nil || s.Config.MCPPerUserDiscoveryStore == nil {
		return
	}
	s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByMCPClient(mcpClientID)
	s.resyncMCPGatewayPerCallerEntries()
}

// EvictCallerCaches drops everything held in memory for one caller, a user or a virtual key, after a
// write removed it or changed what it may reach: what dropCallerCaches drops, and its per-user
// discoveries, which are read again. Other modes hold nothing per caller.
func (s *BifrostHTTPServer) EvictCallerCaches(ctx context.Context, mode schemas.MCPAuthMode, identity string) {
	s.dropCallerCaches(mode, identity)
	if s.Config == nil {
		return
	}
	switch mode {
	case schemas.MCPAuthModeVK:
		s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByVirtualKey(identity)
	case schemas.MCPAuthModeUser:
		s.Config.MCPPerUserDiscoveryStore.EvictDiscoveriesByUser(identity)
	}
}

// dropCallerCaches drops what memory holds for one caller without reading anything: every table and
// cache labeled with the caller (registry.CallerLabel: its MCP OAuth tokens and, for a user, its Cross
// App Access grants, its header credentials, the gateway tokens verified for it, the logs filter data
// built for it). A caller whose record a link re-reads keeps them: they hold what was read or verified
// for it, which a change to another record leaves as it was, and each request checks access against
// the record. Other modes hold nothing per caller.
func (s *BifrostHTTPServer) dropCallerCaches(mode schemas.MCPAuthMode, identity string) {
	if identity == "" || (mode != schemas.MCPAuthModeVK && mode != schemas.MCPAuthModeUser) {
		return
	}
	if live, err := s.liveStore(); err == nil {
		live.DeleteByLabel(registry.CallerLabel(mode, identity))
	}
}

// resyncMCPGatewayPerCallerEntries registers on the MCP gateway the names a
// changed per-user discovery added, and drops those no discovery holds any
// more, off the caller's path: it reads the config store.
func (s *BifrostHTTPServer) resyncMCPGatewayPerCallerEntries() {
	if s.MCPServerHandler == nil {
		return
	}
	go func() {
		if err := s.MCPServerHandler.ResyncPerCallerEntries(context.Background()); err != nil {
			logger.Warn("failed to update the MCP gateway after a per-user discovery changed: %v", err)
		}
	}()
}

// ReloadClientConfigFromConfigStore re-reads the client settings record after its row was written,
// through lib.RefreshLiveStore (RefreshRetry unless opts are given), and
// applies the record to everything that holds a copy: the logs cleaner, the compat plugin, the Bifrost
// MCP and /mcp, the OAuth allowlist, the auth and CORS middleware, the core client (drop_excess_requests and the
// usage tokenizers) and its MCP tool manager. The compiled header matcher follows the record by
// itself. A read that still fails keeps the previous record, applies nothing and returns a
// *lib.SavedNotAppliedError.
func (s *BifrostHTTPServer) ReloadClientConfigFromConfigStore(ctx context.Context, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	if err := s.Config.RefreshClientSettings(ctx, opts...); err != nil {
		return err
	}
	config := s.Config.ClientSettings()
	// The auth middleware's copy of allowed_origins gates browser requests (cookie-session
	// writes, the open management API), so it follows the record before the slower steps below.
	if s.AuthMiddleware != nil {
		s.AuthMiddleware.UpdateAllowedOrigins(config.AllowedOrigins)
	}
	if s.LogsCleaner != nil {
		s.LogsCleaner.UpdateRetentionDays(config.LogRetentionDays)
	}
	if plugin, err := lib.FindPluginAs[*compat.CompatPlugin](s.Config, compat.PluginName); err == nil {
		plugin.UpdateConfig(compat.Config(config.Compat))
	}
	s.reloadBifrostMCP(ctx)
	// Cluster peers reload here too, so every node's /mcp follows the cap.
	if s.MCPServerHandler != nil {
		s.MCPServerHandler.UpdateServerMaxProtocolVersion(config.MCPServerMaxProtocolVersion)
	}
	// This path also serves cluster peers, so one node's allowlist edit
	// reaches every node's OAuth client.
	if err := lib.ApplyMCPOAuthPrivateAllowlist(config.MCPOAuthPrivateAllowlist); err != nil {
		logger.Warn("ignoring invalid mcp_oauth_private_allowlist during client config reload: %v", err)
	}
	// Cluster peers reload here too, so a tag edit on one node reaches every node's uploads.
	if err := logstore.ApplyObjectStorageTags(config.ObjectStorageTags, logger); err != nil {
		logger.Warn("ignoring invalid object_storage_tags during client config reload: %v", err)
	}
	// Reloading whitelisted routes from the client config
	if s.AuthMiddleware != nil {
		s.AuthMiddleware.UpdateWhitelistedRoutes(config.WhitelistedRoutes)
		s.AuthMiddleware.UpdateTempTokenAuthEnabled(config.MCPEnableTempTokenAuth)
	}
	// Refresh the CORS middleware's immutable snapshot so its requests pick up the
	// new AllowedOrigins/AllowedHeaders/DumpErrorsInConsoleLogs.
	if s.CORSMiddleware != nil {
		s.CORSMiddleware.UpdateConfig(s.Config)
	}
	// Reloading config in bifrost client. The MCP settings reach the running tool manager below;
	// the boot MCPConfig carries only the handles and boot-time fields core was started with.
	if s.Client != nil {
		account := lib.NewBaseAccount(s.Config)
		s.Client.ReloadConfig(schemas.BifrostConfig{
			Account:            account,
			InitialPoolSize:    config.InitialPoolSize,
			DropExcessRequests: config.DropExcessRequests,
			LLMPlugins:         s.Config.GetLoadedLLMPlugins(),
			MCPPlugins:         s.Config.GetLoadedMCPPlugins(),
			A2APlugins:         s.Config.GetLoadedA2APlugins(),
			RelayPlugins:       s.Config.GetLoadedRelayPlugins(),
			MCPConfig:          s.Config.MCPConfig,
			Logger:             logger,

			UsageEstimationTokenizers: config.UsageEstimationTokenizers,
		})
		if err := s.Client.UpdateToolManagerConfig(
			config.MCPAgentDepth,
			config.MCPToolExecutionTimeout,
			config.MCPCodeModeBindingLevel,
			config.MCPDisableAutoToolInject,
			config.MCPMaxInstructionsPerClient,
			config.MCPMaxInstructionsTotal,
		); err != nil {
			logger.Warn("failed to sync MCP tool manager config during client config reload: %v", err)
		}
		if err := s.Client.UpdateCodeModeLimits(config.MCPCodeModeLimits); err != nil {
			logger.Warn("failed to sync code mode limits during client config reload: %v", err)
		}
		// The global tool sync interval is client-config-backed too (minutes).
		// Re-time the checkers of every client that follows it. This path also
		// serves cluster peers reloading the client config, so one node's edit
		// re-times every node.
		syncInterval := time.Duration(config.MCPToolSyncInterval) * time.Minute
		if err := s.Client.UpdateMCPToolSyncInterval(syncInterval); err != nil {
			logger.Warn("failed to sync MCP tool sync interval during client config reload: %v", err)
		}
		if err := s.Client.UpdateMCPMaxProtocolVersion(config.MCPMaxProtocolVersion); err != nil {
			logger.Warn("failed to sync MCP max protocol version during client config reload: %v", err)
		}
	}
	return nil
}

// ReloadAuthConfig re-reads the auth settings record after its rows were written, through
// lib.RefreshLiveStore (RefreshRetry unless opts are given), and hands the
// record to the auth middleware, which then permanently clears the one-time bootstrap setup token: an
// admin account exists from here on. A read that still fails keeps the previous record and middleware
// and returns a *lib.SavedNotAppliedError.
func (s *BifrostHTTPServer) ReloadAuthConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return fmt.Errorf("config store not found")
	}
	if err := s.Config.RefreshAuthSettings(ctx, opts...); err != nil {
		return err
	}
	if s.AuthMiddleware != nil {
		s.AuthMiddleware.UpdateAuthConfig(s.Config.AuthSettings())
		s.AuthMiddleware.ClearBootstrapToken()
	}
	return nil
}

// ValidateSetupToken reports whether token is a valid one-time bootstrap setup token,
// as required to create the very first admin account (see AuthMiddleware.bootstrapToken).
// Once an admin account exists, this always returns true — the gate closes permanently.
func (s *BifrostHTTPServer) ValidateSetupToken(token string) bool {
	if s.AuthMiddleware == nil {
		return true
	}
	return s.AuthMiddleware.CheckBootstrapToken(token)
}

// ValidateConfiguredSetupToken reports whether token matches the operator-configured setup
// token (see AuthMiddleware.CheckConfiguredSetupToken). Unlike ValidateSetupToken it does not
// open up once an admin account exists, and it is false when no token is configured or no
// auth middleware is installed.
func (s *BifrostHTTPServer) ValidateConfiguredSetupToken(token string) bool {
	if s.AuthMiddleware == nil {
		return false
	}
	return s.AuthMiddleware.CheckConfiguredSetupToken(token)
}

// reloadObservabilityPlugins reloads all observability plugins in the tracing middleware
func (s *BifrostHTTPServer) reloadObservabilityPlugins() {
	observabilityPlugins := s.CollectObservabilityPlugins()
	// Always update the tracing middleware, even with empty slice, to clear stale plugins
	s.TracingMiddleware.SetObservabilityPlugins(observabilityPlugins, s.CollectObservabilityLimits())
}

// UpdateSyncConfig re-reads the framework settings record after its row was written, through
// lib.RefreshLiveStore (RefreshRetry unless opts are given), then
// rebuilds /v1/mcp and restarts the pricing and live model refreshers from the record, on the node
// that saved the settings and on every node that re-reads them. A read that still fails keeps the
// previous record, restarts nothing and returns a *lib.SavedNotAppliedError. The sync the pricing
// refresher starts with is not part of the save: a sync that fails is logged, and the next one
// retries it.
func (s *BifrostHTTPServer) UpdateSyncConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if s.Config == nil {
		return fmt.Errorf("config not found")
	}
	if err := s.Config.RefreshFrameworkSettings(ctx, opts...); err != nil {
		return err
	}
	// openapi_url lives in the framework config, so a save that changed it
	// rebuilds /v1/mcp here; the rebuild is a no-op when nothing it reads changed.
	s.reloadBifrostMCP(ctx)
	if s.Config.ModelCatalog == nil {
		return fmt.Errorf("pricing manager not found")
	}
	pricing := s.Config.FrameworkSettings().Pricing
	// The live model refresher reads its interval from the same framework
	// config block, so pick up a changed (or newly disabled) value here rather
	// than waiting for a restart.
	s.RestartLiveModelRefresher(s.backgroundCtx())
	if err := s.Config.ModelCatalog.UpdateSyncConfig(ctx, pricing); err != nil {
		logger.Warn("framework settings applied, but the model catalog sync failed and will be retried: %v", err)
	}
	return nil
}

// ResolveAccess answers what the request may reach, so a route that never enters the request
// pipeline decides from the same answer the pipeline would have used: resolved once, onto the
// request's grant.
//
// Without governance there is nothing to resolve and nothing to restrict, which is why a
// missing plugin returns nil rather than access permitting nothing.
func (s *BifrostHTTPServer) ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error) {
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		logger.Warn("governance plugin not found: %v", err)
		return nil, nil
	}
	return governancePlugin.ResolveAccess(ctx)
}

// NarrowListModelsProviders implements AccessResolver, so the native models route and the
// integration ones narrow their fan-out by one rule rather than each carrying a copy of it.
//
// A request with nothing resolved keeps the fan-out it already had rather than being narrowed to
// nothing, and so does a request nothing settled who it is: publishing an empty list here would
// mean "no provider may serve this", turning an unrestricted listing into one that lists nothing.
func (s *BifrostHTTPServer) NarrowListModelsProviders(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	access, err := s.ResolveAccess(ctx)
	if err != nil || access == nil {
		return
	}
	granted := access.GrantedProvidersForModel("")
	providers := make([]schemas.ModelProvider, 0, len(granted))
	for _, provider := range granted {
		providers = append(providers, schemas.ModelProvider(provider))
	}
	ctx.SetValue(schemas.BifrostContextKeyAvailableProviders, providers)
}

// AdmitMCPGatewayRequest runs a /mcp request through the governance funnel before any tool is listed
// or called, as an MCP tool execution with no tool named yet. Evaluating is what resolves and records
// the request's access, so what tools/list shows and what tools/call permits come from one answer.
//
// Without governance there is nothing to evaluate against and nothing to restrict, which is why a
// missing plugin answers with no access rather than with access permitting nothing.
func (s *BifrostHTTPServer) AdmitMCPGatewayRequest(ctx *schemas.BifrostContext) (schemas.Access, *schemas.BifrostError) {
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return nil, nil
	}
	if _, refused := governancePlugin.Evaluate(ctx, &governance.EvaluationRequest{RequestType: schemas.MCPToolExecutionRequest}); refused != nil {
		return nil, refused
	}
	// Evaluating refuses a request that carries no grant, so one that was admitted carries the
	// access it was admitted with.
	return ctx.Grant().Access(), nil
}

// VirtualMCPToolAccess resolves what a /mcp/<slug> request may see, delegating to the governance store
// (which reads the addressable-vMCP set recorded on ctx during resolution). No governance store → the
// endpoint is refused.
func (s *BifrostHTTPServer) VirtualMCPToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) (served []string, assigned bool) {
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return nil, false
	}
	resolver, ok := governancePlugin.GetGovernanceStore().(interface {
		VirtualMCPToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) ([]string, bool)
	})
	if !ok {
		return nil, false
	}
	return resolver.VirtualMCPToolAccess(ctx, slug, access)
}

// MCPClientToolAccess resolves the tools a /mcp/<slug> request may see for a single MCP client, gated
// on the caller's grant (ok=false → the endpoint is refused). Sibling of VirtualMCPToolAccess.
func (s *BifrostHTTPServer) MCPClientToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) (served []string, ok bool) {
	governancePlugin, err := s.getGovernancePlugin()
	if err != nil {
		return nil, false
	}
	resolver, ok := governancePlugin.GetGovernanceStore().(interface {
		MCPClientToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) ([]string, bool)
	})
	if !ok {
		return nil, false
	}
	return resolver.MCPClientToolAccess(ctx, slug, access)
}

// backgroundCtx returns the server-lifetime context background workers should
// hang off. Falls back to context.Background() before Bootstrap has set s.Ctx.
func (s *BifrostHTTPServer) backgroundCtx() context.Context {
	if s.Ctx != nil {
		return s.Ctx
	}
	return context.Background()
}

// liveRefreshProviderConcurrency bounds how many providers a single
// RefreshAllLiveModels pass fetches at once. The bootstrap seed could fan out
// across every provider unbounded because nothing else was in flight yet; the
// background pass runs alongside live inference traffic, and each provider it
// picks up itself fans out to (enabled keys x 2) upstream calls.
const liveRefreshProviderConcurrency = 4

// RefreshAllLiveModels runs a full per-provider live model refresh.
//
// Safe to call while providers are being edited, unlike the bootstrap seed it
// replaced: the provider set and each provider's keys are read through the
// Config accessors, which read the live store and hand back copies.
//
// Deliberately does not invalidate anything first. Key and provider removals
// already prune the cache through the CRUD handlers, and
// FetchAndStoreLiveForKey writes nothing when a fetch fails, so leaving
// entries in place keeps last-known-good models routable across a transient
// upstream error instead of emptying a catalog that was healthy a moment ago.
func (s *BifrostHTTPServer) RefreshAllLiveModels(ctx context.Context) {
	if s.Config == nil || s.Config.ModelCatalog == nil || s.Client == nil {
		return
	}

	var providers []*registry.Provider
	s.Config.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
		providers = append(providers, p)
		return true
	})

	sem := make(chan struct{}, liveRefreshProviderConcurrency)
	var wg sync.WaitGroup
	for _, stored := range providers {
		provider := stored.Name
		keys := s.Config.GetProviderKeys(provider)
		wg.Add(1)
		go func(p schemas.ModelProvider, k []schemas.Key) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.RefreshLiveModelsForProvider(ctx, p, k)
		}(provider, keys)
	}
	wg.Wait()
}

// liveRefreshJitterFraction spreads each refresh cycle over
// interval * [1-f, 1+f]. Pods in a deployment start within seconds of each
// other, so an exact interval would have every replica fan out to every
// upstream at the same instant, on every cycle, forever.
const liveRefreshJitterFraction = 0.1

// jitteredInterval scales d by a uniform random factor around 1.
func jitteredInterval(d time.Duration) time.Duration {
	factor := 1 - liveRefreshJitterFraction + 2*liveRefreshJitterFraction*rand.Float64()
	return time.Duration(float64(d) * factor)
}

// LiveModelsSyncInterval returns the configured background refresh interval.
// A non-positive result means the refresher is disabled.
func (s *BifrostHTTPServer) LiveModelsSyncInterval() time.Duration {
	if s.Config == nil {
		return modelcatalog.DefaultLiveModelsSyncInterval
	}
	configured := s.Config.FrameworkSettings().Pricing.LiveModelsSyncInterval
	if configured == nil {
		return modelcatalog.DefaultLiveModelsSyncInterval
	}
	return time.Duration(*configured) * time.Second
}

// startLiveModelRefresher runs RefreshAllLiveModels on a jittered interval and
// returns a func that stops it. A non-positive interval disables the refresher
// and returns a no-op, which is the documented opt-out.
//
// Deliberately takes no distributed lock, unlike the pricing sync worker: the
// live model cache is per-process in-memory, so every node has to refresh its
// own copy. Electing a single refresher would leave every other node serving
// its boot-time snapshot indefinitely.
func (s *BifrostHTTPServer) startLiveModelRefresher(ctx context.Context, interval time.Duration) func() {
	if interval <= 0 {
		logger.Info("background live model refresh is disabled")
		return func() {}
	}
	logger.Info("background live model refresh every %v (jittered +/-%d%%)", interval, int(liveRefreshJitterFraction*100))

	ctx, cancel := context.WithCancel(ctx)
	go func() {
		// A timer rather than a ticker: the delay is resampled every cycle, so
		// replicas that happen to align on one cycle drift apart on the next.
		timer := time.NewTimer(jitteredInterval(interval))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.RefreshAllLiveModels(ctx)
				timer.Reset(jitteredInterval(interval))
			}
		}
	}()
	return cancel
}

// RestartLiveModelRefresher stops any running refresher and starts a new one
// at the currently configured interval. Called at boot and again whenever the
// framework config changes, so a disabled-to-enabled edit (or vice versa)
// takes effect without a restart. Exported so servers that replace the boot
// path can start the refresher with its stop handle registered for the shared
// cleanup and config-change restarts.
func (s *BifrostHTTPServer) RestartLiveModelRefresher(ctx context.Context) {
	s.liveModelRefresherMu.Lock()
	defer s.liveModelRefresherMu.Unlock()
	if s.liveModelRefresherStop != nil {
		s.liveModelRefresherStop()
	}
	s.liveModelRefresherStop = s.startLiveModelRefresher(ctx, s.LiveModelsSyncInterval())
}

// stopLiveModelRefresher halts the background refresher if one is running.
func (s *BifrostHTTPServer) stopLiveModelRefresher() {
	s.liveModelRefresherMu.Lock()
	defer s.liveModelRefresherMu.Unlock()
	if s.liveModelRefresherStop != nil {
		s.liveModelRefresherStop()
		s.liveModelRefresherStop = nil
	}
}

type providerRefreshState struct {
	allKeys bool
	keys    map[string]struct{}
}

// beginKeyRefresh claims an on-demand refresh slot for one provider key.
// Refreshes for distinct keys may run concurrently, but the same key is
// deduplicated and no key refresh may overlap an all-keys refresh.
func (s *BifrostHTTPServer) beginKeyRefresh(provider schemas.ModelProvider, keyID string) (release func(), ok bool) {
	s.refreshInFlightMu.Lock()
	defer s.refreshInFlightMu.Unlock()

	if s.refreshInFlight == nil {
		s.refreshInFlight = make(map[schemas.ModelProvider]*providerRefreshState)
	}
	state := s.refreshInFlight[provider]
	if state == nil {
		state = &providerRefreshState{keys: make(map[string]struct{})}
		s.refreshInFlight[provider] = state
	}
	if state.allKeys {
		return nil, false
	}
	if _, exists := state.keys[keyID]; exists {
		return nil, false
	}
	state.keys[keyID] = struct{}{}

	return func() {
		s.refreshInFlightMu.Lock()
		defer s.refreshInFlightMu.Unlock()
		current := s.refreshInFlight[provider]
		if current != state {
			return
		}
		delete(state.keys, keyID)
		if len(state.keys) == 0 {
			delete(s.refreshInFlight, provider)
		}
	}, true
}

// beginAllKeysRefresh claims an exclusive on-demand refresh slot for a
// provider. It conflicts with both another all-keys refresh and any active
// per-key refresh for that provider.
func (s *BifrostHTTPServer) beginAllKeysRefresh(provider schemas.ModelProvider) (release func(), ok bool) {
	s.refreshInFlightMu.Lock()
	defer s.refreshInFlightMu.Unlock()

	if s.refreshInFlight == nil {
		s.refreshInFlight = make(map[schemas.ModelProvider]*providerRefreshState)
	}
	if _, exists := s.refreshInFlight[provider]; exists {
		return nil, false
	}
	state := &providerRefreshState{allKeys: true}
	s.refreshInFlight[provider] = state

	return func() {
		s.refreshInFlightMu.Lock()
		defer s.refreshInFlightMu.Unlock()
		if s.refreshInFlight[provider] == state {
			delete(s.refreshInFlight, provider)
		}
	}, true
}

// RefreshLiveModelsForKey re-fetches list-models for one key on demand. It is
// the ProviderManager entrypoint behind the per-key refresh button.
func (s *BifrostHTTPServer) RefreshLiveModelsForKey(ctx context.Context, provider schemas.ModelProvider, keyID string) error {
	if s.Config == nil || s.Config.ModelCatalog == nil || s.Client == nil {
		return fmt.Errorf("model catalog is not initialized")
	}
	release, ok := s.beginKeyRefresh(provider, keyID)
	if !ok {
		return handlers.ErrRefreshInProgress
	}
	defer release()

	s.FetchAndStoreLiveForKey(ctx, provider, keyID)
	return nil
}

// RefreshLiveModelsForAllKeys re-fetches list-models across every enabled key
// of the provider on demand. It is the ProviderManager entrypoint behind the
// provider-level refresh button.
func (s *BifrostHTTPServer) RefreshLiveModelsForAllKeys(ctx context.Context, provider schemas.ModelProvider) error {
	if s.Config == nil || s.Config.ModelCatalog == nil || s.Client == nil {
		return fmt.Errorf("model catalog is not initialized")
	}
	if _, found := s.Config.LiveStore.Collections.Providers.Get(string(provider)); !found {
		return lib.ErrNotFound
	}
	keys := s.Config.GetProviderKeys(provider)
	release, ok := s.beginAllKeysRefresh(provider)
	if !ok {
		return handlers.ErrRefreshInProgress
	}
	defer release()

	s.RefreshLiveModelsForProvider(ctx, provider, keys)
	return nil
}

// RefreshLiveModelsForProvider runs filtered + unfiltered list-models for the
// provider, fanning out per key in parallel so the live cache ends up with
// per-(provider, keyID) entries. Keyless providers cache under the "" sentinel.
//
// Callers are responsible for invalidating stale entries first when keys
// have been removed from the provider's set.
func (s *BifrostHTTPServer) RefreshLiveModelsForProvider(ctx context.Context, provider schemas.ModelProvider, keys []schemas.Key) {
	// Keyless providers fetch once under the "" sentinel whatever keys are
	// still stored: core skips key selection for them entirely, and a provider
	// switched from keyed to keyless keeps its old (often disabled) keys, which
	// must not decide whether discovery runs.
	if isKeylessProvider(provider, s.Config) {
		s.FetchAndStoreLiveForKey(ctx, provider, "")
		return
	}
	if len(keys) == 0 {
		// Empty key slice + non-keyless provider would write under the "" sentinel
		// reserved for keyless providers — colliding with the keyless namespace and
		// triggering an unauthenticated fetch for a provider that requires a key.
		logger.Warn("model discovery skipped for provider %s: no keys configured", provider)
		return
	}
	var wg sync.WaitGroup
	enabledCount := 0
	for _, key := range keys {
		// Skip disabled keys — core rejects list-models calls scoped to a
		// disabled key's ID ("no key found with id..."), so fetching for one
		// is guaranteed to fail and only adds "falling back onto the static
		// datasheet" log noise per disabled key.
		if !keyEnabled(key) {
			continue
		}
		enabledCount++
		wg.Add(1)
		go func(keyID string) {
			defer wg.Done()
			s.FetchAndStoreLiveForKey(ctx, provider, keyID)
		}(key.ID)
	}
	if enabledCount == 0 {
		logger.Warn("model discovery skipped for provider %s: no enabled keys configured", provider)
		return
	}
	wg.Wait()
}

// FetchAndStoreLiveForKey issues the filtered and unfiltered list-models
// calls for one (provider, keyID) in parallel and writes the results into
// the catalog. Errors are logged and surfaced via updateKeyStatus when the
// provider returns per-key statuses, but they do not abort the other call.
// keyID="" scopes to "no specific key" — used for keyless providers and as
// the legacy sentinel. Always validates keys for the providers that opt into
// the check (today: OpenRouter, whose /v1/models is unauthenticated) so the
// routing graph is the same at boot, after a key add, and after a reload —
// stale-but-routable behavior would diverge otherwise.
func (s *BifrostHTTPServer) FetchAndStoreLiveForKey(ctx context.Context, provider schemas.ModelProvider, keyID string) {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return
	}
	// Skip the fetch entirely when the provider has disabled list_models via
	// allowed_requests — every per-(provider,keyID) call would just bounce with
	// "operation not allowed", wasting two goroutines and one bfCtx per attempt.
	if stored, ok := s.Config.LiveStore.Collections.Providers.Get(string(provider)); ok &&
		stored.Config.CustomProviderConfig != nil &&
		!stored.Config.CustomProviderConfig.IsOperationAllowed(schemas.ListModelsRequest) {
		return
	}
	// Captured before the upstream calls go out, and checked again by the
	// catalog when each response commits. list-models can take seconds; a key
	// deleted or disabled in that window has already had its entries dropped by
	// the CRUD handler, and no later refresh pass fetches or prunes a key that
	// is no longer configured — so an unguarded commit here would re-add that
	// key's models and advertise them until the process restarted.
	gen := s.Config.ModelCatalog.LiveGeneration(provider)
	// One BifrostContext per goroutine. BifrostContext.SetValue mutates state
	// in place, so the request-scoped metadata core sets during a routing pass
	// (RequestID, FallbackIndex, span IDs, ...) would otherwise bleed between
	// the filtered and unfiltered calls and conflate them in logs/billing.
	newListModelsCtx := func() *schemas.BifrostContext {
		c := schemas.NewBifrostContext(ctx, time.Now().Add(15*time.Second))
		c.SetValue(schemas.BifrostContextKeySkipPluginPipeline, true)
		c.SetValue(schemas.BifrostContextKeyValidateKeys, true)
		return c
	}

	var keyIDPtr *string
	if keyID != "" {
		keyIDPtr = &keyID
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		bfCtx := newListModelsCtx()
		defer bfCtx.Cancel()
		resp, bfErr := s.Client.ListModelsRequest(bfCtx, &schemas.BifrostListModelsRequest{
			Provider: provider,
			KeyID:    keyIDPtr,
		})
		if bfErr != nil {
			logger.Warn("filtered list-models failed for provider %s key %s: %v: falling back onto the static datasheet", provider, keyID, bifrost.GetErrorMessage(bfErr))
			if len(bfErr.ExtraFields.KeyStatuses) > 0 && s.Config.ConfigStore != nil {
				s.updateKeyStatus(ctx, bfErr.ExtraFields.KeyStatuses)
			}
			return
		}
		if resp == nil {
			return
		}
		if !s.Config.ModelCatalog.UpsertLiveFromResponseIfCurrent(provider, keyID, false, resp, gen) {
			// The key or provider changed while this call was in flight, so the
			// result describes a configuration that no longer exists. Dropping
			// the key statuses with it is deliberate: they are keyed by the same
			// key ID and would write validity back onto a row that was just
			// deleted or replaced.
			logger.Debug("discarding stale filtered list-models result for provider %s key %s: the provider's keys changed while the fetch was in flight", provider, keyID)
			return
		}
		if len(resp.KeyStatuses) > 0 && s.Config.ConfigStore != nil {
			s.updateKeyStatus(ctx, resp.KeyStatuses)
		}
	}()
	go func() {
		defer wg.Done()
		bfCtx := newListModelsCtx()
		defer bfCtx.Cancel()
		resp, bfErr := s.Client.ListModelsRequest(bfCtx, &schemas.BifrostListModelsRequest{
			Provider:   provider,
			KeyID:      keyIDPtr,
			Unfiltered: true,
		})
		if bfErr != nil {
			logger.Warn("unfiltered list-models failed for provider %s key %s: %v: falling back onto the static datasheet", provider, keyID, bifrost.GetErrorMessage(bfErr))
			return
		}
		if resp == nil {
			return
		}
		if !s.Config.ModelCatalog.UpsertLiveFromResponseIfCurrent(provider, keyID, true, resp, gen) {
			logger.Debug("discarding stale unfiltered list-models result for provider %s key %s: the provider's keys changed while the fetch was in flight", provider, keyID)
		}
	}()
	wg.Wait()
}

// ForceReloadPricing triggers an immediate pricing sync and resets the sync
// timer. No longer triggers a list-models refresh — pricing reload is now
// pricing-only.
func (s *BifrostHTTPServer) ForceReloadPricing(ctx context.Context) error {
	if s.Config == nil {
		return fmt.Errorf("server config not initialized")
	}
	if s.Config.ModelCatalog != nil {
		if err := s.Config.ModelCatalog.ForceReloadPricing(ctx); err != nil {
			return fmt.Errorf("failed to force reload pricing: %w", err)
		}
	}
	return nil
}

// ReloadPricingFromDBAndPopulateModelPool reloads the pricing from DB. The
// list-models refresh that used to follow is gone — pricing reload is now
// pricing-only.
func (s *BifrostHTTPServer) ReloadPricingFromDBAndPopulateModelPool(ctx context.Context) error {
	if s.Config == nil {
		return fmt.Errorf("server config not initialized")
	}
	if s.Config.ModelCatalog != nil {
		if err := s.Config.ModelCatalog.ReloadFromDB(ctx); err != nil {
			return fmt.Errorf("failed to reload pricing from DB: %w", err)
		}
	}
	return nil
}

// UpsertPricingOverride brings a written pricing override into memory; the model catalog prices
// with it once the live store holds it. A row gone by the time it is read was deleted meanwhile:
// its record is dropped and configstore.ErrNotFound returned.
func (s *BifrostHTTPServer) UpsertPricingOverride(ctx context.Context, override *tables.TablePricingOverride, opts ...livestore.RefreshOption) error {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return fmt.Errorf("pricing manager not found")
	}
	if err := s.refreshRows(ctx, []livestore.Ref{{Kind: livestore.KindPricingOverride, ID: override.ID}}, opts...); err != nil {
		return err
	}
	if _, held := s.Config.LiveStore.Collections.PricingOverrides.Get(override.ID); !held {
		return configstore.ErrNotFound
	}
	return nil
}

// DeletePricingOverride drops a deleted pricing override from memory, with or without a model
// catalog, which prices from the live store and so stops pricing with it.
func (s *BifrostHTTPServer) DeletePricingOverride(ctx context.Context, id string) error {
	return s.removeRecord(ctx, livestore.KindPricingOverride, id)
}

// ReloadPricing re-reads the pricing rows into the model catalog after a handler wrote them, so
// the attributes it wrote are served at once.
func (s *BifrostHTTPServer) ReloadPricing(ctx context.Context) error {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return fmt.Errorf("model catalog not initialized")
	}
	if err := s.Config.ModelCatalog.ReloadPricing(ctx); err != nil {
		return fmt.Errorf("failed to reload pricing cache after attribute write: %w", err)
	}
	return nil
}

// ReloadProxyConfig re-reads the global proxy settings record after its row was written, through
// lib.RefreshLiveStore (RefreshRetry unless opts are given), points every outbound client factory
// at the record, and rebuilds the providers and relays that inherit the proxy, the relays after
// reading their rows again (rebuildRelays). A read that still fails keeps the previous record,
// changes nothing and returns a *lib.SavedNotAppliedError. A provider or relay that cannot be built
// with the new proxy keeps the one built before, and its failure is returned once every other one is
// rebuilt as a *lib.NotAppliedError, as is a failed read of the relays' rows, since memory holds the
// proxy by then.
func (s *BifrostHTTPServer) ReloadProxyConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if s.Config == nil {
		return fmt.Errorf("config not found")
	}
	// The record first, so a failed read leaves the factories on the proxy the record holds. The
	// providers that inherit the proxy are rebuilt from it once the factories follow.
	if err := s.Config.RefreshGlobalProxySettings(ctx, opts...); err != nil {
		return err
	}
	config := s.Config.GlobalProxyConfig()
	// The config's factory is the one registered as the process default; a server that runs its
	// own bootstrap may never set s.HTTPClientFactory, so update both.
	if s.Config.HTTPClientFactory != nil {
		s.Config.HTTPClientFactory.UpdateProxyConfig(config.ToNetwork())
	}
	if s.HTTPClientFactory != nil && s.HTTPClientFactory != s.Config.HTTPClientFactory {
		s.HTTPClientFactory.UpdateProxyConfig(config.ToNetwork())
	}
	rebuildErr := errors.Join(s.rebuildProxyInheritingProviders(), s.rebuildRelays(ctx))
	if config == nil {
		logger.Info("proxy configuration removed")
		return rebuildErr
	}
	logger.Info("proxy configuration reloaded: enabled=%t, type=%s", config.Enabled, config.Type)
	return rebuildErr
}

// GetModelsForProvider returns all models for a specific provider from the model catalog
func (s *BifrostHTTPServer) GetModelsForProvider(provider schemas.ModelProvider) []string {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return []string{}
	}
	return s.Config.ModelCatalog.GetModelsForProvider(provider)
}

// GetUnfilteredModelsForProvider returns all unfiltered models for a specific provider from the model catalog
func (s *BifrostHTTPServer) GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string {
	if s.Config == nil || s.Config.ModelCatalog == nil {
		return []string{}
	}
	return s.Config.ModelCatalog.GetUnfilteredModelsForProvider(provider)
}

// GetPluginStatus returns the status of all plugins
// Delegates to Config for centralized plugin status management
func (s *BifrostHTTPServer) GetPluginStatus(ctx context.Context) map[string]schemas.PluginStatus {
	return s.Config.GetPluginStatus()
}

// GetLoadedPluginNames returns the sanitized names of all currently loaded plugins,
// matching the names embedded in their trace span names.
func (s *BifrostHTTPServer) GetLoadedPluginNames() []string {
	if s.Config == nil {
		return []string{}
	}
	return s.Config.GetLoadedPluginNames()
}

// NormalizePluginConfig implements handlers.PluginManager. It looks up the plugin
// by name in the ConfigMarshallers cache and calls MarshalConfigForStorage if found.
// Returns nil, nil when the plugin is not loaded or does not implement ConfigMarshallerPlugin.
func (s *BifrostHTTPServer) NormalizePluginConfig(name string, config map[string]any) (map[string]any, error) {
	if m := s.Config.ConfigMarshallers.Load(); m != nil {
		if cm, ok := (*m)[name]; ok {
			return cm.MarshalConfigForStorage(config)
		}
	}
	return nil, nil
}

// ExpandPluginConfigForAPI implements handlers.PluginManager. It looks up the plugin
// by name in the ConfigMarshallers cache and calls RedactConfig if found.
// Returns nil, nil when the plugin is not loaded or does not implement ConfigMarshallerPlugin.
func (s *BifrostHTTPServer) ExpandPluginConfigForAPI(name string, config map[string]any) (map[string]any, error) {
	if m := s.Config.ConfigMarshallers.Load(); m != nil {
		if cm, ok := (*m)[name]; ok {
			return cm.RedactConfig(config)
		}
	}
	return nil, nil
}

// Helper to update error status
// Uses UpdatePluginOverallStatus to create the status entry if it doesn't exist,
// ensuring plugins that were never loaded can still have their error status tracked.
// Always returns the original error so the actual failure reason is surfaced to the user.
func (s *BifrostHTTPServer) updatePluginErrorStatus(name, step string, originalErr error) error {
	logs := []string{fmt.Sprintf("error %s plugin %s: %v", step, name, originalErr)}
	s.Config.UpdatePluginOverallStatus(name, name, schemas.PluginStatusError, logs, []schemas.PluginType{})
	return originalErr
}

// SyncLoadedPlugin syncs a loaded plugin to the Bifrost client and updates the plugin status
func (s *BifrostHTTPServer) SyncLoadedPlugin(ctx context.Context, name string, plugin schemas.BasePlugin, placement *schemas.PluginPlacement, order *int) error {
	// 2. Register (replaces old version atomically)
	if err := s.Config.ReloadPlugin(plugin); err != nil {
		return s.updatePluginErrorStatus(plugin.GetName(), "registering", err)
	}
	// 2b. Set order info and re-sort
	s.Config.SetPluginOrderInfo(plugin.GetName(), placement, order)
	s.Config.SortAndRebuildPlugins()
	// 3. Update Bifrost client
	if err := s.Client.ReloadPlugin(plugin, InferPluginTypes(plugin)); err != nil {
		return s.updatePluginErrorStatus(plugin.GetName(), "reloading bifrost config for", err)
	}
	// 3b. Sync plugin execution order from config to core
	s.Client.ReorderPlugins(s.Config.GetPluginOrder())
	// 4. Special handling for observability plugins
	if _, ok := plugin.(schemas.ObservabilityPlugin); ok {
		s.reloadObservabilityPlugins()
	}
	// 4b. Batch accounting is wired at bootstrap against the live logging and
	// governance plugins. Reloading either swaps the instance — which cancels the
	// old sweeper and leaves the sweeper holding a torn-down usage reporter — so
	// it must be rewired here or batch accounting silently stops until restart.
	// Safe to re-run: StartBatchAccountingSweeper cancels any prior sweeper.
	if plugin.GetName() == logging.PluginName || plugin.GetName() == s.getGovernancePluginName() {
		s.WireBatchAccountingSweeper()
	}
	// 5. Update plugin status
	s.Config.UpdatePluginOverallStatus(plugin.GetName(), name, schemas.PluginStatusActive,
		[]string{fmt.Sprintf("plugin %s reloaded successfully", name)}, InferPluginTypes(plugin))
	return nil
}

// PluginInitContext returns the context to hand to a plugin constructor. A plugin outlives
// the request that loaded it and derives long-lived contexts from this one, so it must be the
// server-lifetime context, never the pooled *fasthttp.RequestCtx an admin reload arrives on.
// Carries the bootstrap plugin-name values, which Ctx inherits.
func (s *BifrostHTTPServer) PluginInitContext() context.Context {
	if s.Ctx == nil {
		return context.Background()
	}
	return s.Ctx
}

// ReloadPlugin brings the saved plugin called name into memory, then makes this node's plugins
// match its record (see buildPlugin): an enabled plugin is loaded with the
// record's config and swapped in for the instance it replaces, a disabled one is stopped, and one
// whose row is gone is stopped and forgotten. A failed re-read keeps the previous record and the
// plugins as they were, and is a *lib.SavedNotAppliedError; a plugin that fails to load leaves the
// instance that was running serving, and is a *lib.NotAppliedError. opts, when given, replace
// lib.RefreshRetry for the read.
func (s *BifrostHTTPServer) ReloadPlugin(ctx context.Context, name string, opts ...livestore.RefreshOption) error {
	if err := s.refreshRows(ctx, []livestore.Ref{{Kind: livestore.KindPlugin, ID: name}}, opts...); err != nil {
		return err
	}
	return lib.NotApplied(livestore.KindPlugin, name, s.buildPlugin(ctx, name))
}

// RemovePlugin drops a deleted plugin's record from memory, then stops the plugin and forgets its
// status and config marshaller (see buildPlugin). A stop that fails is a
// *lib.NotAppliedError, joined with a failed re-read's *lib.SavedNotAppliedError.
func (s *BifrostHTTPServer) RemovePlugin(ctx context.Context, name string) error {
	err := s.removeRecord(ctx, livestore.KindPlugin, name)
	return errors.Join(err, lib.NotApplied(livestore.KindPlugin, name, s.buildPlugin(ctx, name)))
}

// buildPlugin makes the plugin called name match the record memory holds for it: loaded when the
// record is enabled (see loadPlugin), stopped when it is disabled or memory holds none (see
// StopPlugin).
func (s *BifrostHTTPServer) buildPlugin(ctx context.Context, name string) error {
	live, err := s.liveStore()
	if err != nil {
		return err
	}
	record, held := live.Collections.Plugins.Get(name)
	if !held || !record.Enabled {
		return s.stopPlugin(ctx, name, held)
	}
	return s.loadPlugin(ctx, record)
}

// loadPlugin builds the plugin record describes and swaps it in for the instance it replaces. A
// semantic_cache config gets the same validation config.json does (see semanticCacheConfig); a
// refused one changes nothing, plugin status included. When the
// build fails the running instance, if any, is left in place, so the status keeps describing that
// instance; only a plugin with nothing running is marked as errored.
func (s *BifrostHTTPServer) loadPlugin(ctx context.Context, record *registry.Plugin) error {
	name := record.Name
	logger.Debug("loading plugin %s", name)
	config := record.Config
	if name == semanticcache.PluginName {
		normalized, err := s.semanticCacheConfig(config)
		if err != nil {
			return err
		}
		config = normalized
	}
	plugin, err := InstantiatePlugin(s.PluginInitContext(), name, record.Path, config, s.Config)
	if err != nil {
		return s.pluginLoadFailed(name, err)
	}
	// Wire the embedding executor on the new instance before syncing.
	if semanticCachePlugin, ok := plugin.(*semanticcache.Plugin); ok {
		semanticCachePlugin.SetEmbeddingRequestExecutor(s.Client.EmbeddingRequest)
	}
	// Both at once: applied separately, the classifier spends the gap between
	// them configured for a store it has not been given, and warms a throwaway
	// generation into the embedded one.
	if routingComplexityPlugin, ok := plugin.(routing.ComplexityWarmupDependencySetter); ok {
		routingComplexityPlugin.SetComplexityWarmupDependencies(s.Config.VectorStore, s.Client.EmbeddingRequest)
	}
	if routingWarmupObserverPlugin, ok := plugin.(routing.WarmupEmbedUsageObserverSetter); ok {
		routingWarmupObserverPlugin.SetWarmupEmbedUsageObserver(s.ObserveWarmupRoutingEmbedding)
	}
	if routingChatPlugin, ok := plugin.(interface {
		SetChatRequestExecutor(routing.ChatRequestExecutor)
	}); ok {
		routingChatPlugin.SetChatRequestExecutor(s.Client.ChatCompletionRequest)
	}
	if routingResponsesPlugin, ok := plugin.(routing.ResponsesExecutorSetter); ok {
		routingResponsesPlugin.SetResponsesRequestExecutor(s.Client.ResponsesRequest)
	}
	if routingDecisionPlugin, ok := plugin.(routing.DecisionExecutorSetter); ok {
		routingDecisionPlugin.SetDecisionRequestExecutor(s.Client.DecisionRequest)
	}
	if routingPlugin, ok := plugin.(*routing.RoutingPlugin); ok {
		s.wireRoutingSuggestions(routingPlugin)
	}
	if err := s.SyncLoadedPlugin(ctx, name, plugin, record.Placement, record.Order); err != nil {
		return err
	}
	// Rebind Warp's reader onto the live service rather than rebuilding the
	// handler: routes were registered at startup and hold the original
	// handler's closures, so a fresh handler would never be reached. Without
	// this, enabling logging at runtime leaves the chat endpoint answering 503
	// until the process restarts.
	//
	// After the sync, not before: SyncLoadedPlugin replaces the configured
	// plugin and can then fail in Client.ReloadPlugin, which returns without
	// rolling back. Rebinding first left Warp researching through the new log
	// manager while the Bifrost client was still running the previous plugin.
	if loggerPlugin, ok := plugin.(*logging.LoggerPlugin); ok && s.WarpHandler != nil {
		s.WarpHandler.Service().SetLogReader(handlers.NewWarpLogReader(loggerPlugin.GetPluginLogManager(), s.Config.LiveStore))
	}
	return nil
}

// logRetentionSetter is a plugin that bounds what it keeps by the logs'
// retention; the routing plugin's request capture is one.
type logRetentionSetter interface {
	SetLogRetention(days func() int)
}

// applyRoutingLogRetention tells a plugin that keeps per-log data how long
// logs live, so captured request vectors never outlive their logs. It runs at
// bootstrap and on every reload, since a reload builds a fresh plugin. The
// retention is read at each sweep rather than once: LogsCleaner is built
// later in Bootstrap, may be absent (0 means logs are kept forever), and its
// retention can change at runtime.
func (s *BifrostHTTPServer) applyRoutingLogRetention(plugin any) {
	setter, ok := plugin.(logRetentionSetter)
	if !ok {
		return
	}
	setter.SetLogRetention(func() int {
		if s.LogsCleaner == nil {
			return 0
		}
		return s.LogsCleaner.RetentionDays()
	})
}

// captureDropTimeout bounds dropping complexity request capture's vectors
// once the routing plugin is gone.
const captureDropTimeout = 30 * time.Second

// subscribeCaptureDeletes makes deleted logs take their complexity captured
// vectors with them, as Warp's do. The previous subscription is released
// first, like Warp's, so a second registration cannot leak the first.
func (s *BifrostHTTPServer) subscribeCaptureDeletes(loggerPlugin *logging.LoggerPlugin) {
	if s.unsubscribeCaptureDeletes != nil {
		s.unsubscribeCaptureDeletes()
		s.unsubscribeCaptureDeletes = nil
	}
	if loggerPlugin != nil {
		s.unsubscribeCaptureDeletes = loggerPlugin.SubscribeLogDeleteCallback(s.forgetCapturedLogs)
	}
}

// forgetCapturedLogs is the log-delete subscription for complexity request
// capture: a deleted log takes its captured vector with it. The routing plugin
// is looked up per delete rather than held, because a reload replaces the
// instance and the subscription must follow it. With no routing plugin there
// is nothing to forget: its captures were dropped when it went (see
// dropCapturedRequests).
func (s *BifrostHTTPServer) forgetCapturedLogs(ctx context.Context, ids []string) {
	if routingPlugin, err := s.getRoutingPlugin(); err == nil {
		routingPlugin.ForgetComplexityCapturedRequests(ctx, ids)
	}
}

// dropCapturedRequests deletes every complexity capture namespace in the
// configured vector store. Captured vectors exist only to feed the routing
// plugin's phrase suggestions, and only that plugin forgets them with their
// logs and ages them out, so once it is removed or disabled they would be
// kept with no owner. Dropping them is the cleanup; a routing plugin added
// back later starts capturing afresh. A drop that fails is logged and retried
// at the next start without a routing plugin.
func (s *BifrostHTTPServer) dropCapturedRequests(ctx context.Context) {
	if s.Config == nil || s.Config.VectorStore == nil {
		return
	}
	store := s.Config.VectorStore
	dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captureDropTimeout)
	defer cancel()
	namespaces, err := store.ListNamespaces(dropCtx, complexity.CaptureNamespacePrefix+"_")
	if err != nil {
		logger.Warn("failed to list complexity capture namespaces to drop after the routing plugin went: %v", err)
		return
	}
	for _, ns := range namespaces {
		if err := store.DeleteNamespace(dropCtx, ns); err != nil && !errors.Is(err, vectorstore.ErrNotFound) {
			logger.Warn("failed to drop complexity capture namespace %s after the routing plugin went: %v", ns, err)
		}
	}
}

// dropCapturesOfDisabledRouting runs at startup when no routing plugin
// loaded. Only a plugin disabled by config (governance off) gives up its
// captures from an earlier run; one that failed to start keeps them for its
// next start.
func (s *BifrostHTTPServer) dropCapturesOfDisabledRouting(ctx context.Context) {
	if status, ok := s.Config.GetPluginStatusByName(routing.PluginName); ok && status.Status == schemas.PluginStatusDisabled {
		s.dropCapturedRequests(ctx)
	}
}

// pluginLoadFailed returns err, first marking the plugin called name as errored when no instance of
// it runs; a running instance keeps serving and keeps its status.
func (s *BifrostHTTPServer) pluginLoadFailed(name string, err error) error {
	if s.Config.IsPluginLoaded(name) {
		logger.Warn("plugin %s failed to load with its new config, the running instance stays in place: %v", name, err)
		return err
	}
	return s.updatePluginErrorStatus(name, "loading", err)
}

// StopPlugin stops the plugin saved as name, as a reload of a disabled or deleted record does (see
// buildPlugin), for a server that wraps this one and builds some plugins itself: a plugin memory
// holds a record of keeps its status, marked disabled, and one it holds none of loses it.
func (s *BifrostHTTPServer) StopPlugin(ctx context.Context, name string) error {
	live, err := s.liveStore()
	if err != nil {
		return err
	}
	_, held := live.Collections.Plugins.Get(name)
	return s.stopPlugin(ctx, name, held)
}

// stopPlugin stops the plugin saved as displayName, removing it from both LLM and MCP arrays
// independently if it is in them. A disabled plugin (held) keeps its status, marked disabled; a
// deleted one loses its status and config marshaller. A plugin that is not running has nothing to
// stop.
func (s *BifrostHTTPServer) stopPlugin(ctx context.Context, displayName string, held bool) error {
	name, ok := s.Config.GetPluginNameByDisplayName(displayName)
	if !ok {
		return nil
	}
	plugin, findErr := s.Config.FindPluginByName(name)
	if findErr == nil {
		_, isObservability := plugin.(schemas.ObservabilityPlugin)
		if err := s.Config.UnregisterPlugin(name); err != nil && !errors.Is(err, dynamicPlugins.ErrPluginNotFound) {
			return err
		}
		if err := s.Client.RemovePlugin(name, InferPluginTypes(plugin)); err != nil {
			logger.Warn("failed to reload bifrost config after plugin removal: %v", err)
		}
		// The relay sweeper holds the governance reporter, so it restarts without the removed plugin.
		if s.Ctx != nil && name == s.getGovernancePluginName() {
			s.startEndpointJobSweeper(s.endpointUsageReporter())
		}
		// Routing's captured request vectors have no owner without it. After the client removal,
		// whose Cleanup has drained the capture writer, so no queued write recreates a namespace once
		// it is dropped.
		if name == routing.PluginName {
			s.dropCapturedRequests(ctx)
		}
		if isObservability {
			s.reloadObservabilityPlugins()
		}
		// Warp's reader belongs to the plugin that was just removed. loadPlugin rebinds it on the way
		// in, and without the matching clear on the way out Warp kept researching through a log
		// manager nobody owns any more - and CanChat stayed true, because it only asks whether logs
		// is non-nil.
		if _, ok := plugin.(*logging.LoggerPlugin); ok && s.WarpHandler != nil {
			s.WarpHandler.Service().SetLogReader(nil)
		}
	}
	if held {
		s.markPluginDisabled(name)
	} else {
		s.Config.DeletePluginOverallStatus(name)
		// The plugin is deleted: its config marshaller goes too.
		s.Config.RemoveConfigMarshaller(name)
	}
	return nil
}

// RelaysConfig is the relay runtime the server has bifrost.Init build (BifrostConfig.RelayConfig)
// over the relays the live store holds. A relay with no proxy of its own inherits the global proxy
// the proxy settings record holds when it is built. Only a call naming a job Bifrost started is
// relayed free as a status check: the job lookup reads the config store alone, so it stays on with
// logging off, and a job started before logging was turned off still has free status checks, though
// it settles only once logs are back, as batch and video jobs do. A job the store does not have is no
// job; any other store error is a failed lookup, so the status check is retried rather than charged
// or refused. Without a config store there are no relays to serve, so it is nil and the client
// builds none.
func (s *BifrostHTTPServer) RelaysConfig() *schemas.RelaysConfig {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return nil
	}
	config := &schemas.RelaysConfig{
		GlobalProxy: func() (*schemas.ProxyConfig, error) { return lib.InheritedGlobalProxy(s.Config.GlobalProxyConfig()) },
	}
	if store, ok := s.Config.ConfigStore.(jobaccounting.SweepStore); ok {
		config.JobLookup = func(ctx context.Context, relayName, routeKey, jobID string) (bool, error) {
			known, err := jobaccounting.HasRelayJob(ctx, store, relayName, routeKey, jobID)
			if errors.Is(err, configstore.ErrNotFound) {
				return false, nil
			}
			return known, err
		}
	}
	return config
}

// startEndpointJobSweeper (re)starts the sweeper that settles async jobs relay
// routes started. It runs on every reload so the reporter tracks the live governance plugin.
// It ticks every 10s, so a job's interval_seconds below 30 is honoured; each tick is one indexed
// query for due relay jobs.
func (s *BifrostHTTPServer) startEndpointJobSweeper(reporter jobaccounting.RelayUsageReporter) {
	s.endpointSweeperMu.Lock()
	defer s.endpointSweeperMu.Unlock()
	if s.endpointSweeperCancel != nil {
		s.endpointSweeperCancel()
		s.endpointSweeperCancel = nil
	}
	if !s.hasClientAndConfigStore() {
		return
	}
	store, ok := s.Config.ConfigStore.(jobaccounting.SweepStore)
	if !ok {
		return
	}
	if s.Config.LogsStore == nil {
		return
	}
	// Named per node, as the batch and video sweepers are, so claims show the relay kind and survive reloads.
	nodeID := ""
	// The logging plugin also reports each settled job to the trace-fed connectors, as it does for
	// batch and video. Assigned only when found, so a missing plugin stays a nil interface.
	var emitter jobaccounting.RelaySettlementEmitter
	if loggerPlugin, err := lib.FindPluginAs[*logging.LoggerPlugin](s.Config, logging.PluginName); err == nil && loggerPlugin != nil {
		nodeID = loggerPlugin.ClusterNodeID()
		// A caller's finished status check is confirmed with Bifrost's own poll.
		loggerPlugin.SetRelayJobPoller(s.Client)
		emitter = loggerPlugin
		// A job settled with no tracer is marked done but its cost never reaches the metrics, and the
		// first sweep runs at once. Bootstrap builds the tracer before the client, so it is there at
		// boot; on a reload the rebuilt plugin gets the tracer before the first sweep.
		if s.TracingMiddleware == nil {
			return
		}
		s.setSettlementTracer()
	}
	var base context.Context = context.Background()
	if s.Ctx != nil {
		base = s.Ctx
	}
	sweepCtx, cancel := context.WithCancel(base)
	s.endpointSweeperCancel = cancel
	config := jobaccounting.SweeperConfig{Interval: 10 * time.Second, Logger: logger, ClaimedBy: jobaccounting.RunnerID("relay-sweeper", nodeID)}
	sweeper := jobaccounting.NewRelayJobSweeper(store, s.Client, s.Config.LogsStore, reporter, emitter, config)
	go sweeper.Run(sweepCtx)
}

// rebuildRelays recompiles every endpoint after the global proxy changes, since an endpoint without
// its own proxy resolved the inherited one when it was built. Every relay's row is read into the live
// store again first, so each secret a relay reads from the environment or a vault is resolved again,
// and the endpoints are then rebuilt from the account: a relay that does not compile keeps the
// endpoint built before and is returned in a *lib.NotAppliedError. A failed read leaves every
// endpoint as it was and is a *lib.NotAppliedError too: the proxy's own record was read, so memory
// holds the change and only the relays did not follow it.
func (s *BifrostHTTPServer) rebuildRelays(ctx context.Context) error {
	if !s.hasClientAndConfigStore() {
		return nil
	}
	live, err := s.liveStore()
	if err == nil {
		err = live.RefreshKind(ctx, livestore.KindRelay)
	}
	if err != nil {
		return lib.NotApplied(livestore.KindRelay, "", fmt.Errorf("failed to reload relays after a proxy change: %w", err))
	}
	return lib.NotApplied(livestore.KindRelay, "", s.Client.ReloadRelays())
}

// rebuildProxyInheritingProviders rebuilds every provider with no proxy of its own after the global
// proxy changes, since its instance resolved the inherited proxy when it was built. A provider that
// cannot be built keeps the instance built before, and its failure is returned, with the others', as
// a *lib.NotAppliedError.
func (s *BifrostHTTPServer) rebuildProxyInheritingProviders() error {
	if s.Client == nil || s.Config == nil {
		return nil
	}
	var errs []error
	for _, provider := range s.Config.ProxyInheritingProviders() {
		errs = append(errs, lib.NotApplied(livestore.KindProvider, string(provider), s.Client.ReloadProvider(provider)))
	}
	return errors.Join(errs...)
}

// endpointUsageReporter returns the live governance plugin as the job settlement reporter, nil when
// governance is not loaded.
func (s *BifrostHTTPServer) endpointUsageReporter() jobaccounting.RelayUsageReporter {
	plugin, err := lib.FindPluginAs[governance.BaseGovernancePlugin](s.Config, s.getGovernancePluginName())
	if err != nil || plugin == nil {
		return nil
	}
	reporter, _ := plugin.(jobaccounting.RelayUsageReporter)
	return reporter
}

var errRelaysNotInitialized = errors.New("relays are not initialized")

// ValidateRelay is the handlers.RelayManager check of a relay update before its write: the client
// compiles it as a reload would build it, without serving it. Without a relay runtime (before the
// client is built) it returns errRelaysNotInitialized.
func (s *BifrostHTTPServer) ValidateRelay(cfg *schemas.RelayConfig) error {
	if !s.hasClientAndConfigStore() {
		return errRelaysNotInitialized
	}
	return s.Client.ValidateRelay(cfg)
}

// ServeRelay is the handlers.RelayManager the relay gateway hands each caller request to: the client
// relays it, running the Relays hooks around it. Without a relay runtime (before the client is
// built) the call is refused with errRelaysNotInitialized.
func (s *BifrostHTTPServer) ServeRelay(ctx *schemas.BifrostContext, in relay.Request) (*relay.Result, *schemas.BifrostError) {
	if !s.hasClientAndConfigStore() {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: errRelaysNotInitialized.Error(), Error: errRelaysNotInitialized}}
	}
	return s.Client.ServeRelay(ctx, in)
}

// ReloadRelay is the handlers.RelayManager this server passes to its relays handler: it brings a
// relay the handler wrote into memory, then has this node's runtime build it. It re-reads the relay's
// row into the live store through lib.RefreshLiveStore, retried with lib.RefreshRetry unless opts are
// given, then the runtime rebuilds the relay's endpoint from the account.
// A row gone by the time it is read was deleted meanwhile, so its record and endpoint are dropped. A
// failed re-read is a *lib.SavedNotAppliedError, with memory and the endpoint as they were. An
// endpoint that does not compile is a *lib.NotAppliedError wrapping relay.ErrInvalidConfig: the write
// is in memory and the endpoint built before keeps serving. Without a relay runtime (before the
// client is built) the record still follows the row, since the runtime is built from the account, and
// errRelaysNotInitialized says no endpoint was rebuilt.
func (s *BifrostHTTPServer) ReloadRelay(ctx context.Context, name string, opts ...livestore.RefreshOption) error {
	if err := s.refreshRow(ctx, livestore.KindRelay, name, opts...); err != nil {
		return err
	}
	if !s.hasClientAndConfigStore() {
		return errRelaysNotInitialized
	}
	return lib.NotApplied(livestore.KindRelay, name, s.Client.ReloadRelay(name))
}

// RemoveRelay makes memory follow a relay delete the handler committed: the relay's record is
// dropped by name, reading nothing, and the keys that held a grant of it are re-read in the same
// refresh (see removeRecord); then the runtime follows the record, which stops serving the relay. The record goes first, so an endpoint a rebuild built from it before it
// went is removed too. Once the record is gone, a failed re-read is returned as a
// *lib.SavedNotAppliedError. Without a relay runtime (before the client is built) the record is
// dropped all the same, and errRelaysNotInitialized, joined to any re-read failure, says no endpoint
// followed.
func (s *BifrostHTTPServer) RemoveRelay(ctx context.Context, name string) error {
	err := s.removeRecord(ctx, livestore.KindRelay, name)
	if !s.hasClientAndConfigStore() {
		return errors.Join(err, errRelaysNotInitialized)
	}
	// With no record the relay is no longer served and this returns nil; it fails only for a relay of
	// the same name created meanwhile that does not compile, which that create's reload answers.
	_ = s.Client.RemoveRelay(name)
	return err
}

// StartOAuth2SweepWorker creates and starts the janitor for the OAuth2
// issuance tables (expired authorize requests, aged-out revoked refresh
// tokens, orphaned dynamically-registered clients). Call it once from
// single-threaded bootstrap wiring, like the other worker fields on this
// struct — the nil-check makes double-wiring a no-op, it is not a concurrency
// guard. It is also a no-op when no config store is configured. The Start()
// shutdown path stops the worker.
//
// shouldSweep, when non-nil, is consulted before each pass; returning false
// skips that pass. Deployments running several instances against one config
// store can use it to restrict sweeping to a single instance. nil means
// always sweep.
func (s *BifrostHTTPServer) StartOAuth2SweepWorker(ctx context.Context, shouldSweep func() bool) {
	if s.OAuth2SweepWorker != nil || s.Config == nil || s.Config.ConfigStore == nil {
		return
	}
	s.OAuth2SweepWorker = newOAuth2SweepWorker(s.Config.ConfigStore, shouldSweep)
	s.OAuth2SweepWorker.start(ctx)
}

// errAgentGatewayNotInitialized is returned by the agent manager methods of a server whose client
// serves no agents (no client yet, or no config store).
var errAgentGatewayNotInitialized = errors.New("agent gateway is not initialized")

// ReloadAgentRegistration is the handlers.AgentManager this server passes to its agent gateway
// handler: it re-reads a registration's row, just written, into the live store, retried with
// lib.RefreshRetry unless opts are given, on the node that took the write and on a peer, then
// rebuilds the agent's runtime from the account. A row gone by the time it
// is read was deleted meanwhile, so its record is dropped and its runtime retired. A registration the
// runtime's validator refuses is a *lib.NotAppliedError: the write is in memory and the previous
// runtime keeps serving. When the re-read fails, or there is no live store, the record and the
// runtime keep their previous state and the error is a *lib.SavedNotAppliedError. Before the client
// is built the record still follows the row, since the runtime the client builds reads the account,
// and errAgentGatewayNotInitialized says no runtime was rebuilt.
func (s *BifrostHTTPServer) ReloadAgentRegistration(ctx context.Context, name string, opts ...livestore.RefreshOption) error {
	if err := s.refreshRow(ctx, livestore.KindAgent, name, opts...); err != nil {
		return err
	}
	if !s.hasClientAndConfigStore() {
		return errAgentGatewayNotInitialized
	}
	return lib.NotApplied(livestore.KindAgent, name, s.Client.ReloadAgentRegistration(name))
}

// RemoveAgentRegistration drops a deleted registration's record by name, reading nothing, and the
// records that held a grant of the agent are re-read in the same refresh (see removeRecord); then
// the runtime follows the record, which retires it. The record goes
// first, so a rebuild that read it before it went is retired too. The removal stands whatever the
// re-read returns; a failed re-read is a *lib.SavedNotAppliedError. Before the client is built the
// record is dropped all the same, and errAgentGatewayNotInitialized, joined to any re-read failure,
// says no runtime followed.
func (s *BifrostHTTPServer) RemoveAgentRegistration(ctx context.Context, name string) error {
	err := s.removeRecord(ctx, livestore.KindAgent, name)
	if !s.hasClientAndConfigStore() {
		return errors.Join(err, errAgentGatewayNotInitialized)
	}
	return errors.Join(err, s.Client.RemoveAgentRegistration(name))
}

// ValidateAgent checks a registration a create or update is about to write against the agent
// runtime the client built, for the agent gateway handler, which holds no runtime;
// errAgentGatewayNotInitialized when the client serves no agents.
func (s *BifrostHTTPServer) ValidateAgent(ctx context.Context, reg *schemas.AgentRegistration) error {
	if !s.hasClientAndConfigStore() {
		return errAgentGatewayNotInitialized
	}
	return s.Client.ValidateAgent(ctx, reg)
}

// InspectAgent fetches and validates an agent card through the agent runtime the client built;
// errAgentGatewayNotInitialized when the client serves no agents.
func (s *BifrostHTTPServer) InspectAgent(ctx context.Context, agentCardURL string, discoveryAuth *schemas.UpstreamAuth) (agent.InspectResponse, error) {
	if !s.hasClientAndConfigStore() {
		return agent.InspectResponse{}, errAgentGatewayNotInitialized
	}
	return s.Client.InspectAgent(ctx, agentCardURL, discoveryAuth)
}

// AgentCardHandler returns the card binding of the agent named from the client's agent runtime;
// false when the agent is not served or the client serves no agents.
func (s *BifrostHTTPServer) AgentCardHandler(name, requestOrigin string) (http.Handler, bool) {
	if !s.hasClientAndConfigStore() {
		return nil, false
	}
	return s.Client.AgentCardHandler(name, requestOrigin)
}

// AgentRESTHandler returns the HTTP+JSON binding of the agent named from the client's agent
// runtime; false when the agent is not served or the client serves no agents.
func (s *BifrostHTTPServer) AgentRESTHandler(name string) (http.Handler, bool) {
	if !s.hasClientAndConfigStore() {
		return nil, false
	}
	return s.Client.AgentRESTHandler(name)
}

// AgentProtocolHandler returns the JSON-RPC binding of the agent named from the client's agent
// runtime; false when the agent is not served or the client serves no agents.
func (s *BifrostHTTPServer) AgentProtocolHandler(name string) (http.Handler, bool) {
	if !s.hasClientAndConfigStore() {
		return nil, false
	}
	return s.Client.AgentProtocolHandler(name)
}

// AgentRequestHandler returns the request handler the gRPC binding serves for the agent named;
// false when the agent is not served or the client serves no agents.
func (s *BifrostHTTPServer) AgentRequestHandler(name string) (a2asrv.RequestHandler, bool) {
	if !s.hasClientAndConfigStore() {
		return nil, false
	}
	return s.Client.AgentRequestHandler(name)
}

// AcceptAgentPushCallback authenticates and queues one upstream push through the client's agent
// runtime, returning the status to answer; errAgentGatewayNotInitialized when the client serves no
// agents.
func (s *BifrostHTTPServer) AcceptAgentPushCallback(ctx context.Context, agentName, token string, body []byte) (int, error) {
	if !s.hasClientAndConfigStore() {
		return http.StatusNotFound, errAgentGatewayNotInitialized
	}
	return s.Client.AcceptAgentPushCallback(ctx, agentName, token, body)
}

// ListAgentPushConfigs pages through the stored push configurations, redacted;
// errAgentGatewayNotInitialized when the client serves no agents.
func (s *BifrostHTTPServer) ListAgentPushConfigs(ctx context.Context, query schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfigView, int64, error) {
	if !s.hasClientAndConfigStore() {
		return nil, 0, errAgentGatewayNotInitialized
	}
	return s.Client.ListAgentPushConfigs(ctx, query)
}

// ListAgentPushConfigAgentNames lists the agents that hold a stored push configuration;
// errAgentGatewayNotInitialized when the client serves no agents.
func (s *BifrostHTTPServer) ListAgentPushConfigAgentNames(ctx context.Context) ([]string, error) {
	if !s.hasClientAndConfigStore() {
		return nil, errAgentGatewayNotInitialized
	}
	return s.Client.ListAgentPushConfigAgentNames(ctx)
}

// DeleteAgentPushConfig deletes one stored push configuration and reports whether it existed;
// errAgentGatewayNotInitialized when the client serves no agents.
func (s *BifrostHTTPServer) DeleteAgentPushConfig(ctx context.Context, agentName, taskID, configID string) (bool, error) {
	if !s.hasClientAndConfigStore() {
		return false, errAgentGatewayNotInitialized
	}
	return s.Client.DeleteAgentPushConfig(ctx, agentName, taskID, configID)
}

// AgentsConfig is the agent runtime Bootstrap has the client build (BifrostConfig.AgentConfig):
// each agent is built from the account, which serves the registrations the live store holds, and
// push configurations and deliveries are kept in the config store. The external URL, raw capture
// and private allowlist are read on every use, so a settings change applies without a restart.
// Without a config store there is nothing to serve, and it is nil.
func (s *BifrostHTTPServer) AgentsConfig() *schemas.AgentsConfig {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return nil
	}
	config := &schemas.AgentsConfig{
		PushStore:        s.Config.ConfigStore,
		AuthPolicy:       handlers.AgentGatewayAuthPolicy(s.Config),
		ExternalURL:      s.Config.GetA2AExternalClientURL,
		RawCapture:       s.Config.GetA2AStoreRawRequestResponse,
		PrivateAllowlist: s.Config.GetA2APrivateAllowlist,
	}
	if s.Config.ServerConfig != nil {
		config.GRPCBaseDomain = s.Config.ServerConfig.A2AGRPCBaseDomain
		config.GRPCPort = s.Config.ServerConfig.A2AGRPCPort
		config.AllowPrivatePushCallbacks = s.Config.ServerConfig.A2AAllowPrivatePushCallbacks
	}
	return config
}

// RegisterTraceIngestRoutes starts the trace ingest service and mounts the /tracing routes. It is a
// no-op without a logs store and a config store: there is nowhere to keep traces or tracing keys.
func (s *BifrostHTTPServer) RegisterTraceIngestRoutes(middlewares ...schemas.BifrostHTTPMiddleware) {
	if !s.ensureTraceIngest() {
		return
	}
	s.TraceIngestHandler.RegisterRoutes(s.Router, middlewares...)
	s.startTraceIngestGRPC()
}

// traceGRPCPortEnv names the port of the OTLP gRPC listener for trace ingest. The listener is off
// unless it is set: opening a second port is something an operator opts into. 4317 is the port
// OTLP exporters expect.
const traceGRPCPortEnv = "BIFROST_TRACING_GRPC_PORT"

// startTraceIngestGRPC starts the OTLP gRPC listener when its port is configured. A listener that
// cannot start is logged and skipped: HTTP ingest does not depend on it.
func (s *BifrostHTTPServer) startTraceIngestGRPC() {
	raw := strings.TrimSpace(os.Getenv(traceGRPCPortEnv))
	if raw == "" || s.traceGRPCServer != nil {
		return
	}
	port, reason := traceGRPCListenPort(raw, s.Port)
	if port == 0 {
		logger.Warn("%s=%q %s, the trace gRPC listener is off", traceGRPCPortEnv, raw, reason)
		return
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(s.Host, strconv.Itoa(port)))
	if err != nil {
		logger.Warn("failed to start the trace gRPC listener on port %d: %v", port, err)
		return
	}
	s.traceGRPCServer = handlers.NewTraceIngestGRPCServer(s.TraceIngestHandler, logger)
	go func() {
		logger.Info("trace ingest (OTLP gRPC) listening on %s", listener.Addr())
		if err := s.traceGRPCServer.Serve(listener); err != nil {
			logger.Warn("trace gRPC listener stopped: %v", err)
		}
	}()
}

// traceGRPCListenPort reads the trace gRPC port setting. It returns 0 and the reason when the value
// is not a port or is the HTTP server's own port, which the HTTP server binds after this listener.
func traceGRPCListenPort(raw, httpPort string) (int, string) {
	port, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || port < 1 || port > 65535 {
		return 0, "is not a port"
	}
	if listening, err := strconv.Atoi(strings.TrimSpace(httpPort)); err == nil && listening == port {
		return 0, "is the HTTP port"
	}
	return port, ""
}

// ensureTraceIngest builds the trace ingest service and its handler once. It reports false when
// tracing cannot run: there is no logs store or no config store.
func (s *BifrostHTTPServer) ensureTraceIngest() bool {
	if s.Config.LogsStore == nil || s.Config.ConfigStore == nil {
		return false
	}
	if s.TraceIngest != nil {
		return true
	}
	if s.Config.LiveStore == nil || s.Config.LiveStore.Singletons.ClientSettings.Get() == nil {
		logger.Error("trace ingest not started: %v", livestore.ErrNoClientSettings)
		return false
	}
	// Part ids are keyed, so a retried part keeps its id when part hooks rewrite it differently, and
	// the id is no plain hash of content the hooks removed. Every node reads the same key from the
	// config store. When it cannot be read at boot, trace ingest loads it on the first request that
	// runs part hooks and refuses those requests until it loads; requests without hooks need no key.
	var partIdentityKey []byte
	store := s.Config.ConfigStore
	key, err := loadTracePartIdentityKey(context.Background(), store)
	if err != nil {
		logger.Warn("tracing: the trace part identity key could not be loaded, it is loaded again on the first hooked request: %v", err)
	} else {
		partIdentityKey = key
	}
	ingestConfig := traceingest.Config{
		Live:            s.Config.LiveStore,
		PartIdentityKey: partIdentityKey,
		LoadPartIdentityKey: func(ctx context.Context) ([]byte, error) {
			return loadTracePartIdentityKey(ctx, store)
		},
	}
	if s.Config.ModelCatalog != nil {
		// Spans the gateway did not serve are priced from the catalog when the SDK sent no cost. A nil
		// catalog is left out rather than passed as a typed nil, which would not read as unpriced.
		ingestConfig.Pricer = s.Config.ModelCatalog
	}
	s.TraceIngest = traceingest.NewService(s.Config.LogsStore, s.Config.ConfigStore, ingestConfig, logger)
	h, ok := CreateHandler(handlers.NewTraceIngestHandler(s.TraceIngest, s.Config, logger))
	if !ok {
		// No route reaches the service, so its workers are stopped.
		s.TraceIngest.Close()
		s.TraceIngest = nil
		return false
	}
	s.TraceIngestHandler = h
	// SDKs authenticate with the dashboard's own credentials. With dashboard auth off, none is needed.
	if s.AuthMiddleware != nil {
		s.TraceIngestHandler.SetCredentials(s.AuthMiddleware)
	}
	// Completed SDK traces go to the observability connectors, as gateway traffic does.
	s.TraceIngest.SetExporter(sdkTraceExporter{server: s})
	warnUnappliedTraceMasking(context.Background(), store)
	// SDK prompt fetches are served from the prompt repository.
	s.TraceIngestHandler.SetPromptStore(s.Config.ConfigStore)
	// SDK dataset calls create and fill evals datasets.
	s.TraceIngestHandler.SetDatasetService(datasets.NewService(s.Config.ConfigStore, s.Config.LogsStore))
	return true
}

// stopTraceIngest stops the trace ingest service, after the batches it queued are written, and
// drops it with its handler. Every path that abandons a started server calls it, so the committer
// and rollup workers do not outlive a boot or serve that failed. It is safe to call with no service.
func (s *BifrostHTTPServer) stopTraceIngest() {
	if s.TraceIngest != nil {
		s.TraceIngest.Close()
		s.TraceIngest = nil
	}
	s.TraceIngestHandler = nil
}

// sdkTraceExporter hands completed SDK traces to the observability connectors through the tracer the
// server runs at the moment of the export. The tracer is created after trace ingest and is replaced
// when observability plugins change, so it is looked up each time rather than captured. Until it
// exists (an OTLP gRPC export or a pending rollup can complete a trace during boot) the export is
// refused, and trace ingest sends the trace again later.
type sdkTraceExporter struct {
	server *BifrostHTTPServer
}

// errTracingNotReady refuses an SDK trace export that comes before the tracer exists.
var errTracingNotReady = errors.New("the tracer is not running yet")

// ExportTrace hands trace to the running tracer's connectors, or refuses it while no tracer runs. It
// returns nil once the tracer took the trace, whatever each connector did with it: delivery is
// best-effort (see traceingest.TraceExporter).
func (e sdkTraceExporter) ExportTrace(ctx context.Context, trace *schemas.Trace) error {
	if e.server.TracingMiddleware == nil {
		return errTracingNotReady
	}
	tracer := e.server.TracingMiddleware.GetTracer()
	if tracer == nil {
		return errTracingNotReady
	}
	tracer.ExportTrace(ctx, trace)
	return nil
}

// RegisterAgentGatewayRoutes builds the Agent Gateway handler over managers, which reach the agent
// runtime the client built, registers all of its routes and starts the shared gRPC binding. Its management routes take
// the /api chain and its protocol and push routes the inference chain, so it runs once both chains
// exist. managers is the same object RegisterAPIRoutes receives: it owns registration mutations and
// reloads virtual keys after grant changes, as it does for the other governance handlers; nil uses
// this server. Without agents served (no client, or no config store) there is nothing to register.
func (s *BifrostHTTPServer) RegisterAgentGatewayRoutes(managers Managers, apiMiddlewares, inferenceMiddlewares []schemas.BifrostHTTPMiddleware) error {
	if !s.hasClientAndConfigStore() {
		return nil
	}
	if managers == nil {
		managers = s
	}
	if h, ok := CreateHandler(handlers.NewAgentGatewayHandler(managers, s.Config, managers)); ok {
		s.AgentGatewayHandler = h
		h.RegisterManagementRoutes(s.Router, apiMiddlewares...)
		protocolMiddlewares := append([]schemas.BifrostHTTPMiddleware{}, inferenceMiddlewares...)
		validator := s.virtualKeyValidator()
		protocolMiddlewares = append(protocolMiddlewares, handlers.AgentGatewayAuthenticationMiddleware(s.Config, validator, s.AgentGatewayIdentityResolver))
		h.RegisterProtocolRoutes(s.Router, protocolMiddlewares...)
		// The push ingress deliberately skips the Agent Gateway authentication
		// middleware: the upstream agent authenticates with the per-config
		// token Bifrost minted, not with a downstream virtual key.
		h.RegisterPushIngressRoute(s.Router, inferenceMiddlewares...)
		// The shared gRPC binding starts here, alongside the protocol routes,
		// because it uses the same virtual-key validator. Routing is by dialed
		// authority; see handlers.AgentGatewayGRPCServer.
		if s.agentGatewayGRPCServer == nil && s.Config.ServerConfig != nil &&
			s.Config.ServerConfig.A2AGRPCBaseDomain != "" && s.Config.ServerConfig.A2AGRPCPort > 0 {
			grpcServer := handlers.NewAgentGatewayGRPCServer(managers, s.Config, validator, s.Config.ServerConfig.A2AGRPCBaseDomain, s.AgentGatewayIdentityResolver, s.TracingMiddleware)
			if grpcServer != nil {
				// Cards always advertise A2AGRPCPort (the public endpoint). The
				// local bind port may differ when a load balancer or port mapping
				// fronts this process, e.g. multiple nodes on one host in the dev
				// cluster harness.
				listenPort := s.Config.ServerConfig.A2AGRPCPort
				if raw := os.Getenv("BIFROST_A2A_GRPC_LISTEN_PORT"); raw != "" {
					parsed, err := strconv.Atoi(raw)
					if err != nil || parsed <= 0 || parsed > 65535 {
						return fmt.Errorf("invalid BIFROST_A2A_GRPC_LISTEN_PORT %q", raw)
					}
					listenPort = parsed
				}
				if err := grpcServer.Start(listenPort); err != nil {
					return fmt.Errorf("failed to start agent gateway grpc listener: %v", err)
				}
				s.agentGatewayGRPCServer = grpcServer
				logger.Info("agent gateway grpc listener started on port %d (advertised port %d) for *.%s", listenPort, s.Config.ServerConfig.A2AGRPCPort, s.Config.ServerConfig.A2AGRPCBaseDomain)
			}
		}
	}
	return nil
}

// virtualKeyValidator resolves presented virtual keys by value for the agent gateway, from the
// governance store; nil without the governance plugin, or before Bootstrap runs.
func (s *BifrostHTTPServer) virtualKeyValidator() handlers.AgentGatewayVirtualKeyValidator {
	// s.Ctx is nil until Bootstrap runs; plugin lookup reads it.
	if s.Ctx == nil {
		return nil
	}
	if gp, gerr := s.getGovernancePlugin(); gerr == nil && gp != nil {
		return gp.GetGovernanceStore()
	}
	return nil
}

// RegisterInferenceRoutes initializes the routes for the inference handler
func (s *BifrostHTTPServer) RegisterInferenceRoutes(ctx context.Context, middlewares ...schemas.BifrostHTTPMiddleware) error {
	// Initialize WebSocket pool and handler before integrations so it can be wired through
	s.wsPool = bfws.NewPool(s.Config.WebSocketConfig.Pool)
	// Each handler is created and, when its constructor succeeds, registered in one place;
	// CreateHandler logs a failed constructor and boot goes on without its routes. The WebSocket and
	// realtime handlers below serve through the integration handler, which serves no route for one
	// that failed.
	wsResponsesHandler, _ := CreateHandler(handlers.NewWSResponsesHandler(s.Client, s.Config, s.wsPool))
	wsRealtimeHandler, _ := CreateHandler(handlers.NewWSRealtimeHandler(s.Client, s.Config, s.wsPool))
	webrtcRealtimeHandler, _ := CreateHandler(handlers.NewWebRTCRealtimeHandler(s.Client, s.Config))
	realtimeClientSecretsHandler, _ := CreateHandler(handlers.NewRealtimeClientSecretsHandler(s.Client, s.Config))
	if h, ok := CreateHandler(handlers.NewIntegrationHandler(s.Client, s.Config, s, wsResponsesHandler, wsRealtimeHandler, webrtcRealtimeHandler, realtimeClientSecretsHandler)); ok {
		s.IntegrationHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewWSLiveHandler(s.Client, s.Config, s.wsPool)); ok {
		s.wsLiveHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewWSSpeechSessionHandler(s.Client, s.Config, s.wsPool)); ok {
		s.wsSpeechHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewWebRTCLiveHandler(s.Client, s.Config)); ok {
		s.webrtcLiveHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewLiveControlHandler(s.Client, s.Config)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewInferenceHandler(s, s.Client, s.Config)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewAsyncHandler(s.Client, s.Config)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewMCPInferenceHandler(s.Client, s.Config)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	// Serve by-ID virtual key lookups on the /mcp JWT auth path from the
	// governance in-memory store (avoiding a per-request DB read). Best-effort:
	// any store that exposes GetVirtualKeyByID qualifies; otherwise the handler
	// falls back to the config store.
	if h, ok := CreateHandler(handlers.NewMCPServerHandler(ctx, s.Config, s, s, s.OAuth2IdentityResolver)); ok {
		s.MCPServerHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if s.hasClientAndConfigStore() {
		if h, ok := CreateHandler(handlers.NewRelayGatewayHandler(s, s.Config, logger)); ok {
			h.RegisterRoutes(s.Router, middlewares...)
		}
	}
	// One client gateway handler serves every client gateway (Claude Code, ...),
	// so the sign-in limiters, poll tracker and verified-token cache are shared,
	// and every bearer check resolves its virtual key from the live store. The sign-in,
	// settings and telemetry routes are public by protocol or bearer-authenticated
	// by the handler itself, so they take no middleware.
	if h, ok := CreateHandler(handlers.NewClientGatewayHandler(s.Config, s.TempTokens, s.OAuth2IdentityResolver)); ok {
		s.ClientGatewayHandler = h
		h.RegisterRoutes(s.Router)
		h.RegisterInferenceRoutes(s.Router, s.Client, s, s.InferenceAuthStart, middlewares...)
	}
	return nil
}

// notificationPublisher returns a publisher that reads s.Config.NotificationPublisher at
// call time, so a handler registered before the notification service exists (RegisterAPIRoutes
// without Bootstrap) still reaches it. Publishing is a no-op while none is set.
func (s *BifrostHTTPServer) notificationPublisher() schemas.NotificationPublisher {
	return func(ctx context.Context, input schemas.NotificationInput) (*schemas.Notification, error) {
		publish := s.Config.NotificationPublisher
		if publish == nil {
			return nil, nil
		}
		return publish(ctx, input)
	}
}

// staleMCPOAuthDropper is what dropStaleMCPOAuthState needs from the server.
type staleMCPOAuthDropper interface {
	EvictOauthTokenCacheByMCPClient(ctx context.Context, mcpClientID string)
	EvictMCPPerUserDiscoveryCacheByMCPClient(ctx context.Context, mcpClientID string)
	CloseAndMarkNeedsReauth(ctx context.Context, id string) error
}

// dropStaleMCPOAuthState drops an MCP client's cached tokens, its callers' cached discoveries (the
// rotation deleted them with the tokens) and its shared connection after the OAuth provider rotated
// its credentials. It goes through the manager so every node drops theirs too, and finishes before
// the sign-in it rotated for starts: a late drop would close that sign-in's connection.
func dropStaleMCPOAuthState(manager staleMCPOAuthDropper) func(ctx context.Context, mcpClientID string) {
	return func(ctx context.Context, mcpClientID string) {
		ctx = context.WithoutCancel(ctx)
		manager.EvictOauthTokenCacheByMCPClient(ctx, mcpClientID)
		manager.EvictMCPPerUserDiscoveryCacheByMCPClient(ctx, mcpClientID)
		if err := manager.CloseAndMarkNeedsReauth(ctx, mcpClientID); err != nil && !errors.Is(err, schemas.ErrMCPReconnectNotApplicable) {
			logger.Warn("failed to close MCP client %s's connection after its OAuth credentials rotated: %v", mcpClientID, err)
		}
	}
}

// RegisterAPIRoutes initializes the routes for the Bifrost HTTP server.
func (s *BifrostHTTPServer) RegisterAPIRoutes(ctx context.Context, managers Managers, middlewares ...schemas.BifrostHTTPMiddleware) error {
	// Configuration handlers register with configRoutes: middlewares plus
	// RequireConfigStoreMiddleware, so with the config store disabled their routes answer 503,
	// reads included. Health, session, logs, cache, websocket, metrics and dev routes stay open
	// and take middlewares alone. The config, logging and skill-serving handlers mix both kinds
	// and guard their configuration routes themselves. The agent gateway and relays are built only
	// with a config store, so their routes never exist without one.
	configRoutes := append(slices.Clip(middlewares), handlers.RequireConfigStoreMiddleware(s.Config.ConfigStore))
	// Each handler is created and, when its constructor succeeds, wired and registered in one
	// place; CreateHandler logs a failed constructor and boot goes on without its routes.
	// Initializing plugin specific handlers
	var loggingHandler *handlers.LoggingHandler
	loggerPlugin, _ := lib.FindPluginAs[*logging.LoggerPlugin](s.Config, logging.PluginName)
	var govLogManager logging.LogManager
	if loggerPlugin != nil {
		if h, ok := CreateHandler(handlers.NewLoggingHandler(loggerPlugin.GetPluginLogManager(), s, managers, s.Config)); ok {
			loggingHandler = h
			if resolverProvider, ok := managers.(LogRedactionMappingResolverProvider); ok {
				h.SetLogRedactionMappingResolver(resolverProvider.GetLogRedactionMappingResolver())
			}
			if resolverProvider, ok := managers.(MCPLogRedactionMappingResolverProvider); ok {
				h.SetMCPLogRedactionMappingResolver(resolverProvider.GetMCPLogRedactionMappingResolver())
			}
			// Wire the sidekiq runner so cost recalculation runs as a durable background
			// job. Registering the handler here (before RecoverIncomplete) lets a job
			// interrupted by a restart resume on boot.
			if s.SidekiqRunner != nil && s.Config != nil && s.Config.ConfigStore != nil {
				h.SetSidekiqBackend(s.SidekiqRunner, s.Config.ConfigStore)
			}
			h.RegisterRoutes(s.Router, middlewares...)
		}
		govLogManager = loggerPlugin.GetPluginLogManager()
	}
	governancePluginName := governance.PluginName
	if name, ok := ctx.Value(schemas.BifrostContextKeyGovernancePluginName).(string); ok && name != "" {
		governancePluginName = name
	}
	governancePlugin, _ := lib.FindPluginAs[schemas.LLMPlugin](s.Config, governancePluginName)
	if governancePlugin != nil {
		if h, ok := CreateHandler(handlers.NewGovernanceHandler(managers, s.Config.ConfigStore, s.Config.LiveStore, govLogManager, s.ExternalQuotaBudgetResolver, s.VirtualKeyAssigneeResolver, s.VirtualKeyBusinessUnitResolver)); ok {
			s.GovernanceHandler = h
			h.SetExternalGovernanceBatchResolver(s.ExternalGovernanceBatchResolver)
			h.SetExternalEntityGovernanceResolver(s.ExternalEntityGovernanceResolver)
			// Register the expired-key cleanup job before the dispatcher starts, since
			// any node may claim it.
			if s.SidekiqRunner != nil && s.Config != nil && s.Config.ConfigStore != nil {
				h.SetExpiryCleanupBackend(s.SidekiqRunner, s.notificationPublisher())
			}
			var overrides handlers.GovernanceRouteOverrides
			if provider, ok := managers.(GovernanceRouteOverridesProvider); ok {
				overrides = provider.GetGovernanceRouteOverrides(ctx)
			}
			h.RegisterRoutesWithOverrides(s.Router, overrides, configRoutes...)
		}
	}
	// Model routers live in the config store. With the store disabled the handler is still built,
	// and its routes answer 503 like every configuration route.
	if h, ok := CreateHandler(handlers.NewRoutingHandler(managers, s.Config.ConfigStore)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// Resolve the semantic_cache plugin per request so plugin reloads via
	// /api/plugins are honored — the previous boot-time capture left stale
	// references and (worse) skipped route registration entirely when the
	// plugin wasn't in config.json at startup, causing 405 on all cache-clear
	// endpoints for the process lifetime.
	if h, ok := CreateHandler(handlers.NewCacheHandler(func() handlers.CacheClearer {
		p, err := lib.FindPluginAs[*semanticcache.Plugin](s.Config, semanticcache.PluginName)
		if err != nil || p == nil {
			return nil
		}
		return p
	})); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	// Websocket handler needs to go below UI handler. It is the hub every broadcaster writes to, so
	// Bootstrap (or an embedding server) builds it before them; it is built here only when this runs
	// without one.
	logger.Debug("initializing websocket server")
	if s.WebSocketHandler == nil {
		s.WebSocketHandler, _ = CreateHandler(handlers.NewWebSocketHandler(s.Ctx, s.Config.ClientSettings().AllowedOrigins))
	}
	if s.WebSocketHandler != nil {
		s.WebSocketHandler.RegisterRoutes(s.Router, middlewares...)
		s.WebSocketHandler.StartHeartbeat()
	}
	if s.NotificationService == nil {
		s.NotificationService = handlers.NewNotificationService(s.Config.ConfigStore, s.WebSocketHandler)
		s.Config.NotificationPublisher = s.NotificationService.Publish
		s.Config.NotificationResolver = s.NotificationService.Resolve
		s.NotificationService.Start(s.Ctx)
	}
	s.NotificationService.RegisterRoutes(s.Router, configRoutes...)
	if s.RSSFeedsHandler == nil {
		feeds, err := rssfeed.NewManager(s.Config.LiveStore)
		if err != nil {
			return fmt.Errorf("failed to create the rss feed manager: %w", err)
		}
		if h, ok := CreateHandler(handlers.NewRSSFeedsHandler(s.Config.ConfigStore, feeds)); ok {
			s.RSSFeedsHandler = h
			h.Start(s.Ctx)
			h.RegisterRoutes(s.Router, configRoutes...)
		}
	}
	// This is the first point in Bootstrap where the logging plugin - and so
	// the log manager Warp's chat route needs - is known, which is why Warp is
	// built here rather than earlier.
	//
	// A nil log manager here is a supported deployment (logging disabled), not
	// a failure - Warp then serves only its config routes.
	//
	// The nil check stays even though nothing builds a prior instance today:
	// RegisterAPIRoutes has exactly one caller now, but if that ever changes -
	// a config or plugin reload re-running it - this must not leak the
	// previous instance's subscriptions and worker pool.
	if s.WarpHandler != nil {
		s.WarpHandler.Shutdown()
		s.WarpHandler = nil
	}
	// Deleted logs take their complexity captured vectors with them whether or not Warp is built:
	// the subscription calls the routing plugin, not Warp.
	s.subscribeCaptureDeletes(loggerPlugin)
	if h, ok := CreateHandler(handlers.NewWarpHandler(s.Config.ConfigStore, s.Config.LiveStore, loggerPlugin, s.Client, s.Config.LogsStore, s.Config.VectorStore, s.SidekiqRunner, s.Config.ModelCatalog, logger, func() bool {
		return s.Config.FeatureFlags != nil && s.Config.FeatureFlags.IsEnabled(lib.FeatureFlagWarp)
	}, handlers.WarpResolvers{
		ExternalQuotaBudgets: s.ExternalQuotaBudgetResolver,
		VirtualKeyAssignees:  s.VirtualKeyAssigneeResolver,
		UserGovernance:       s.WarpUserGovernanceReader,
		CallerRestriction:    s.WarpCallerRestrictionResolver,
	})); ok {
		s.WarpHandler = h
		if loggingHandler != nil {
			loggingHandler.SetTopicLister(h.Service())
		}
		// Read at each sweep rather than once: the cleaner is built in Bootstrap,
		// after this, and its retention can change at runtime.
		h.Service().SetLogRetention(func() int {
			if s.LogsCleaner == nil {
				return 0
			}
			return s.LogsCleaner.RetentionDays()
		})
		// config.json's warp section saves through the service, so it is validated and provisions its
		// vector namespace exactly like a save from the settings page.
		s.Config.ApplyWarpFileConfig(s.Ctx, h.Service())
		if s.BifrostMCP != nil {
			h.Service().SetManagementTools(handlers.NewWarpManagementTools(s.BifrostMCP))
		}
		if loggingHandler != nil {
			loggingHandler.SetLogSearch(h)
		}
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// Adding telemetry middleware
	// Chaining all middlewares
	// lib.ChainMiddlewares chains multiple middlewares together
	if h, ok := CreateHandler(handlers.NewHealthHandler(s.Config)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewProviderHandler(managers, s.Config, s.Client)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// Without the OAuth handler the MCP handler refuses to be built, so its routes go too.
	oauthHandler, ok := CreateHandler(handlers.NewOAuthHandler(s.Config.OAuthProvider, s.Config, managers))
	if ok {
		oauthHandler.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewMCPHandler(managers, managers, s.Client, s.Config, oauthHandler)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewVirtualMCPHandler(s.Config, s.Client, managers, logger)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewMCPPerUserHeadersHandler(managers, s.Config, s.TempTokens)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// The per-user discovery store evicts a discovery it writes only from this
	// process's cache. Forward those evictions to the managers so a deployment
	// that overrides EvictMCPPerUserDiscoveryCache reaches every process, off
	// the write path so a slow listener never delays the write.
	if s.Config.MCPPerUserDiscoveryStore != nil {
		s.Config.MCPPerUserDiscoveryStore.SetOnDiscoveryWritten(func(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) {
			go managers.EvictMCPPerUserDiscoveryCache(context.WithoutCancel(ctx), mode, identity, mcpClientID)
		})
	}
	if h, ok := CreateHandler(handlers.NewMCPSessionsHandler(s.Config, managers)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// The headers provider evicts a credential it writes only from this
	// process's cache. Forward those evictions to the managers so a deployment
	// that overrides EvictMCPHeaderCredentialCacheByID reaches every process,
	// off the write path so a slow listener never delays the write.
	if s.Config.MCPHeadersProvider != nil {
		s.Config.MCPHeadersProvider.SetOnCredentialWritten(func(ctx context.Context, credentialID string) {
			go managers.EvictMCPHeaderCredentialCacheByID(context.WithoutCancel(ctx), credentialID)
		})
	}
	// Same for token rows the OAuth provider writes. Off the write path
	// matters more here: the hook also fires inside refreshes that other
	// callers are waiting on.
	if s.Config.OAuthProvider != nil {
		s.Config.OAuthProvider.SetOnTokenWritten(func(ctx context.Context, tokenID string) {
			go managers.EvictOauthTokenCacheByID(context.WithoutCancel(ctx), tokenID)
		})
		// A rotation the provider makes itself drops what the update API drops after its own, inline as there.
		s.Config.OAuthProvider.SetCredentialsRotatedHook(dropStaleMCPOAuthState(managers))
	}
	if h, ok := CreateHandler(handlers.NewConfigHandler(managers, s.Config)); ok {
		if s.WebSocketHandler != nil {
			h.SetDashboardSockets(s.WebSocketHandler)
		}
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewPluginsHandler(managers, s.Config.ConfigStore)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewSessionHandler(s.Config.ConfigStore, s.WSTicketStore, s.Config.LiveStore)); ok {
		if s.setupLockInstalled && s.AuthMiddleware != nil {
			h.SetSetupLock(s.AuthMiddleware)
		}
		if s.WebSocketHandler != nil {
			h.SetDashboardSockets(s.WebSocketHandler)
		}
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewPromptsHandler(s.Config.ConfigStore, managers)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// Without a config store there is nowhere to keep evaluators, so there is no evals API.
	evalsService, evalRunService := s.setupEvals(s.Ctx)
	if evalsService != nil {
		if h, ok := CreateHandler(handlers.NewEvalsHandler(evalsService)); ok {
			h.RegisterRoutes(s.Router, configRoutes...)
		}
	}
	// Without a config store there is no run service and no test runs API.
	if evalRunService != nil {
		if h, ok := CreateHandler(handlers.NewEvalsRunsHandler(evalRunService)); ok {
			h.RegisterRoutes(s.Router, configRoutes...)
		}
	}
	// Datasets need a config store; without one the dataset API is not served.
	if service := s.evalDatasetsService(); service != nil {
		if h, ok := CreateHandler(handlers.NewEvalsDatasetsHandler(service)); ok {
			h.RegisterRoutes(s.Router, configRoutes...)
		}
	}
	if h, ok := CreateHandler(handlers.NewFeatureFlagsHandler(s.Config.FeatureFlags, s.Config.ConfigStore)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	// The client builds the relay runtime (RelaysConfig), only with a config store.
	if s.hasClientAndConfigStore() {
		if h, ok := CreateHandler(handlers.NewRelaysHandler(managers, s.Config)); ok {
			// The server resolves redacted keys for the LLM logs filter data; Relay Logs use the same.
			h.SetRedactedKeysResolver(s)
			h.RegisterRoutes(s.Router, middlewares...)
			if loggingHandler != nil {
				h.RegisterLogRoutes(s.Router, middlewares...)
			}
		}
	}
	if s.ensureTraceIngest() {
		// The Tracing dashboard API: trace list and detail, overview, projects and tracing keys.
		if h, ok := CreateHandler(handlers.NewTracesHandler(s.Config.LogsStore, s.Config.ConfigStore, s.TraceIngestHandler, logger)); ok {
			h.RegisterRoutes(s.Router, middlewares...)
		}
	}
	// Going ahead with API handlers
	if h, ok := CreateHandler(handlers.NewOAuth2DiscoveryHandler(s.Config)); ok {
		if s.OAuth2Extensions != nil {
			h.SetExtensions(s.OAuth2Extensions)
		}
		h.RegisterRoutes(s.Router, middlewares...)
	}
	// No middleware needed for mcp issuance routes, they should be open
	if h, ok := CreateHandler(handlers.NewOAuth2IssuanceHandler(s.Config, s.TempTokens, s.OAuth2IdentityResolver)); ok {
		// This is the handler that serves /oauth2/register, so it carries the registration limit.
		if err := h.LimitRegistrations(s.Config.LiveStore); err != nil {
			return err
		}
		if s.OAuth2Extensions != nil {
			h.SetExtensions(s.OAuth2Extensions)
		}
		h.RegisterRoutes(s.Router)
	}
	if h, ok := CreateHandler(handlers.NewOAuth2SessionsHandler(s.Config)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewOAuth2ConsentHandler(s.Config, s.TempTokens, s.OAuth2IdentityResolver)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewGithubCopilotSignInHandler()); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewSkillsHandler(s.Config.ConfigStore, s.Config.ObjectStore)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	if h, ok := CreateHandler(handlers.NewSkillsServingHandler(s.Config.ConfigStore, s.Config.ObjectStore, s.Config)); ok {
		s.skillsServingHandler = h
		h.RegisterRoutes(s.Router, middlewares...)
	}
	if h, ok := CreateHandler(handlers.NewWebhookHandler(managers, s.Config, s.WebhookDispatcher)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}
	s.registerUserLimitsRoutes(middlewares...)
	if h, ok := CreateHandler(handlers.NewCallerHandler(s.WarpCallerRestrictionResolver)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	// Without a runner the handler answers 503 itself. The runner is passed only when set, so a
	// nil *sidekiq.Runner never reaches the handler as a non-nil interface.
	var sidekiqRunner handlers.SidekiqJobsRunner
	if s.SidekiqRunner != nil {
		sidekiqRunner = s.SidekiqRunner
	}
	if h, ok := CreateHandler(handlers.NewSidekiqHandler(s.Config.ConfigStore, sidekiqRunner)); ok {
		h.RegisterRoutes(s.Router, configRoutes...)
	}

	// Register dev pprof handler only in dev mode
	if handlers.IsDevMode() {
		logger.Info("dev mode enabled, registering pprof endpoints")
		if h, ok := CreateHandler(handlers.NewDevPprofHandler()); ok {
			s.devPprofHandler = h
			h.RegisterRoutes(s.Router, middlewares...)
		}
	}

	metricsHandler := func(ctx *fasthttp.RequestCtx) {
		plugin, err := lib.FindPluginAs[*telemetry.PrometheusPlugin](s.Config, telemetry.PluginName)
		if err != nil || plugin == nil || !plugin.IsMetricsEnabled() {
			handlers.SendError(ctx, fasthttp.StatusNotFound, "Route not found: "+string(ctx.Path()))
			return
		}
		if s.ClientGatewayHandler != nil {
			plugin.ServeMetrics(ctx, s.ClientGatewayHandler.MetricsGatherer())
			return
		}
		plugin.ServeMetrics(ctx)
	}
	s.Router.GET("/metrics", lib.ChainMiddlewares(metricsHandler, middlewares...))
	// 404 handler
	s.Router.NotFound = func(ctx *fasthttp.RequestCtx) {
		handlers.SendError(ctx, fasthttp.StatusNotFound, "Route not found: "+string(ctx.Path()))
	}
	return nil
}

// registerUserLimitsRoutes registers the per-user limits routes behind
// middlewares. Per-user limits exist only where the deployment supplies a reader
// for them (Enterprise access profiles), so without one the routes are absent.
func (s *BifrostHTTPServer) registerUserLimitsRoutes(middlewares ...schemas.BifrostHTTPMiddleware) {
	if s.WarpUserGovernanceReader == nil {
		return
	}
	if h, ok := CreateHandler(handlers.NewUserLimitsHandler(s.WarpUserGovernanceReader)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
}

// CreateHandler takes a handler constructor's results, as in
// CreateHandler(handlers.NewXHandler(...)), and reports whether the handler can be used. A
// constructor error is logged as it happens; the caller then wires and registers nothing for the
// handler and boot goes on without its routes. Constructors return a nil handler with every error,
// so ok alone tells the caller whether to wire it. A server embedding this one builds its own
// handlers the same way.
func CreateHandler[T any](h T, err error) (T, bool) {
	if err != nil {
		logger.Error("handler not created, its routes are not registered: %v", err)
		return h, false
	}
	return h, true
}

// ObserveWarmupRoutingEmbedding forwards semantic-routing warmup embedding
// usage from the routing plugin to the telemetry plugin's routing overhead
// counters. The telemetry plugin is resolved per call (warmup is rare — boot
// and config changes only) so a reloaded telemetry instance, with its fresh
// registry, is picked up without re-wiring routing.
//
// Exported because embedders that reimplement Bootstrap rather than calling it
// must repeat this wiring themselves, and an unexported method is unreachable
// from their package even through the embedded server. Warmup embeds carry no
// request or response, so an embedder that misses this observer loses the usage
// entirely — it cannot be recovered from the routing metadata path.
func (s *BifrostHTTPServer) ObserveWarmupRoutingEmbedding(provider, model string, inputTokens int) {
	plugin, err := lib.FindPluginAs[*telemetry.PrometheusPlugin](s.Config, telemetry.PluginName)
	if err != nil || plugin == nil {
		return
	}
	plugin.ObserveWarmupRoutingEmbedding(provider, model, inputTokens)
}

// RegisterUIRoutes registers the UI handler with the specified router
func (s *BifrostHTTPServer) RegisterUIRoutes(middlewares ...schemas.BifrostHTTPMiddleware) {
	// WARNING: This UI handler needs to be registered after all the other handlers
	if h, ok := CreateHandler(handlers.NewUIHandler(s.UIContent, s.ShellRewriter, s.BasePath)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
}

// GetAllRedactedKeys gets all redacted keys from the config store
func (s *BifrostHTTPServer) GetAllRedactedKeys(ctx context.Context, ids []string) []schemas.Key {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return nil
	}
	redactedKeys, err := s.Config.ConfigStore.GetAllRedactedKeys(ctx, ids)
	if err != nil {
		logger.Error("failed to get all redacted keys: %v", err)
		return nil
	}
	return redactedKeys
}

// GetAllRedactedVirtualKeys gets all redacted virtual keys from the config store
func (s *BifrostHTTPServer) GetAllRedactedVirtualKeys(ctx context.Context, ids []string) []tables.TableVirtualKey {
	if s.Config == nil || s.Config.ConfigStore == nil {
		return nil
	}
	virtualKeys, err := s.Config.ConfigStore.GetRedactedVirtualKeys(ctx, ids)
	if err != nil {
		logger.Error("failed to get all redacted virtual keys: %v", err)
		return nil
	}
	return virtualKeys
}

// prometheusHTTPMiddleware records Prometheus HTTP metrics. The plugin is resolved per
// request rather than captured once, for the same reason as the otel middleware: a config
// reload swaps in a freshly constructed instance, and a pointer captured at startup kept
// recording into the orphaned one, so http_* series stopped appearing on /metrics after
// any reload. Requests still pass through when no telemetry plugin is loaded.
func (s *BifrostHTTPServer) prometheusHTTPMiddleware() schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			prometheusPlugin, err := lib.FindPluginAs[*telemetry.PrometheusPlugin](s.Config, telemetry.PluginName)
			if err != nil {
				next(ctx)
				return
			}
			prometheusPlugin.HTTPMiddleware(next)(ctx)
		}
	}
}

// PrepareCommonMiddlewares gets the common middlewares for the Bifrost HTTP server
func (s *BifrostHTTPServer) PrepareCommonMiddlewares() []schemas.BifrostHTTPMiddleware {
	commonMiddlewares := []schemas.BifrostHTTPMiddleware{}
	// Copy the matched route template saved by the router (SaveMatchedRoutePath) into a
	// stable, router-agnostic user value so metrics middlewares below can label by route
	// template instead of the raw URL path.
	commonMiddlewares = append(commonMiddlewares, func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if route, ok := ctx.UserValue(router.MatchedRoutePathParam).(string); ok && route != "" {
				ctx.SetUserValue(string(schemas.BifrostContextKeyHTTPRoute), route)
				// Drop the router's randomized key so it doesn't leak into request PathParams.
				ctx.RemoveUserValue(router.MatchedRoutePathParam)
			}
			next(ctx)
		}
	})
	// Preparing middlewares
	commonMiddlewares = append(commonMiddlewares, s.prometheusHTTPMiddleware())
	// OTel HTTP metrics (http_requests_total etc., pushed via OTLP). The otel plugin is
	// resolved per request rather than captured here: a config reload swaps in a freshly
	// constructed plugin instance, and a pointer captured at startup would keep recording
	// against exporters whose meter provider has been shut down.
	commonMiddlewares = append(commonMiddlewares, func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			start := time.Now()
			reqSize := float64(ctx.Request.Header.ContentLength())
			next(ctx)
			otelPlugin, err := lib.FindPluginAs[*otel.OtelPlugin](s.Config, otel.PluginName)
			if err != nil {
				return
			}
			// Label by the matched route template when available (set by the middleware
			// above) so path params (model names, batch/file IDs) don't explode cardinality.
			path := string(ctx.Path())
			if route, ok := ctx.UserValue(string(schemas.BifrostContextKeyHTTPRoute)).(string); ok && route != "" {
				path = route
			}
			otelPlugin.RecordHTTPMetrics(ctx,
				path,
				string(ctx.Method()),
				strconv.Itoa(ctx.Response.StatusCode()),
				time.Since(start).Seconds(),
				reqSize,
				float64(ctx.Response.Header.ContentLength()),
			)
		}
	})
	return commonMiddlewares
}

// shouldRun, when non-nil, is consulted once before the sweep starts;
// returning false skips it entirely. Deployments running several instances
// against one config store can use it to restrict the sweep to a single
// instance. nil means always run.
func startSkillsOrphanCleanupWorker(ctx context.Context, config *lib.Config, shouldRun func() bool) {
	if config == nil || config.ConfigStore == nil {
		return
	}
	if shouldRun != nil && !shouldRun() {
		return
	}

	// Run once on startup asynchronously with a 10-minute timeout so a stalled
	// DB or object-store call does not leave the goroutine hanging indefinitely.
	go func() {
		cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		result, err := handlers.CleanupOrphanSkillFiles(cleanupCtx, config.ConfigStore, config.ObjectStore, false)
		if err != nil {
			logger.Warn("skills orphan cleanup failed during startup: %v", err)
		} else {
			logger.Info("skills orphan cleanup completed during startup: deleted_db_blobs=%d deleted_storage_objects=%d", result.DeletedDBBlobs, result.DeletedStorageObjects)
		}
	}()
}

// ApplyBasePath resolves the base path from the -base-path flag value in
// s.BasePath and server.base_path in s.Config, then stores the normalized
// result on s.BasePath, on s.Config.ServerConfig (created when absent) and in
// lib.SetBasePath. Bootstrap calls it right after loading the config, before
// any handler is built; a build with its own bootstrap calls it at the same
// point.
func (s *BifrostHTTPServer) ApplyBasePath() error {
	basePath, err := lib.ResolveBasePath(s.BasePath, s.Config.ServerConfig)
	if err != nil {
		return fmt.Errorf("invalid base path: %w", err)
	}
	if s.Config.ServerConfig == nil {
		s.Config.ServerConfig = &lib.ServerConfig{ReadBufferSize: 1024 * 64}
	}
	s.BasePath = basePath
	s.Config.ServerConfig.BasePath = basePath
	lib.SetBasePath(basePath)
	webhooks.SetResultURLPrefix(basePath)
	return nil
}

// DialBootMCPClients dials the configured MCP clients, resyncing the served MCP
// server as each one finishes, then wires and starts the OAuth token refresh
// worker, which hands each proactively refreshed shared token's client to
// reconnect so its connection stops using the old bearer. Bootstrap runs it in
// the background with ReconnectMCPClient: the dial waits out each unreachable
// client's connect retries, about 30s, and the HTTP listener used to wait with
// it. Each client's tools reach the served server as soon as it is ready, and
// inference sees it from the moment it connects. Any refresh gate must be set on
// the worker before this is called, because it starts the worker.
func (s *BifrostHTTPServer) DialBootMCPClients(reconnect func(ctx context.Context, clientID string) error) {
	// Construction (bifrost.Init) no longer connects MCP, so connecting here ensures
	// each client's PreMCPConnectionHook runs against the full plugin set rather than
	// the point-in-time snapshot captured at Init (which would skip plugins registered
	// after that snapshot, causing the client to fail and only recover on a later
	// health-monitor reconnect).
	s.Client.ConnectConfiguredMCPClients(s.Ctx, func(clientID string) {
		// NewMCPServerHandler (inside RegisterInferenceRoutes) already synced the
		// served server once, before any client had dialed, so it served zero
		// tools. The discovery callback would ordinarily pick up what the boot dial
		// discovers, but it is gated on a genuine change in a client's tool hash,
		// and a client whose tools were persisted on a previous run boots with that
		// hash already recorded: rediscovering the same tools looks like no change,
		// so the callback never fires. This resync is not conditional on anything
		// changing, and runs as each client's attempt finishes, so one unreachable
		// client delays only its own tools.
		s.SyncMCPServersAfterToolsChange(s.Ctx, clientID)
	})
	if s.Ctx.Err() != nil {
		return
	}
	// A proactively refreshed shared OAuth token leaves the live MCP connection
	// still holding the old bearer (the credential is baked into the transport
	// at connect time), so recycle the connection as soon as the refresh worker
	// lands a fresh token instead of waiting for a call to fail. Installed only
	// after the boot dial above so the worker's first sweep cannot race client
	// construction. In-flight calls on the old connection may fail once during
	// the recycle; the reactive auth-failure retry covers them. Per-user
	// (non-shared) tokens have no persistent connection, so they are skipped.
	if s.Config.OAuthTokenRefreshWorker != nil {
		s.Config.OAuthTokenRefreshWorker.SetOnTokenRefreshed(func(mcpClientID, authMode string) {
			if authMode != "shared" {
				return
			}
			// Run in a goroutine: a reconnect can take minutes worst-case and
			// must not block the worker's sequential refresh loop. Expected
			// no-op outcomes (a reconnect already in progress, or a client
			// type reconnect does not apply to) surface here as errors and
			// are deliberately logged at Debug only.
			go func() {
				if err := reconnect(s.Ctx, mcpClientID); err != nil {
					logger.Debug("MCP client %s was not reconnected after a proactive token refresh: %v", mcpClientID, err)
					return
				}
				logger.Debug("recycled shared MCP connection for client %s after a proactive token refresh", mcpClientID)
			}()
		})
		// Started here, not at construction (lib/config.go): Start's first
		// refresh sweep runs immediately, synchronously with launching its
		// goroutine. Starting any earlier, before the callback above is wired
		// up and before the boot dial above has run, would let a refresh land
		// with nothing to trigger the affected client's reconnect, leaving a
		// live connection on the old bearer until the next scheduled sweep or
		// a call happens to fail.
		s.Config.OAuthTokenRefreshWorker.Start(s.Ctx)
	}
}

// applyBifrostUserAgent sets the Bifrost User-Agent from the client config at startup:
// "bifrost/<version>" unless disable_bifrost_user_agent is true.
func applyBifrostUserAgent(version string, disabled bool) {
	network.SetBifrostUserAgent(version, !disabled)
}

// Bootstrap initializes the Bifrost HTTP server with all necessary components.
// It:
// 1. Initializes Prometheus collectors for monitoring
// 2. Reads and parses configuration from the specified config file
// 3. Initializes the Bifrost client with the configuration
// 4. Sets up HTTP routes for text and chat completions
//
// The server exposes the following endpoints:
//   - POST /v1/text/completions: For text completion requests
//   - POST /v1/chat/completions: For chat completion requests
//   - GET /metrics: For Prometheus metrics
func (s *BifrostHTTPServer) Bootstrap(ctx context.Context) error {
	var err error
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyRuntimeVersion, s.Version)
	s.Ctx, s.cancel = schemas.NewBifrostContextWithCancel(ctx)
	handlers.SetVersion(s.Version)
	configDir := GetDefaultConfigDir(s.AppDir)
	// Ensure app directory exists
	if err := ensureConfigDir(configDir); err != nil {
		return fmt.Errorf("failed to create app directory %s: %v", configDir, err)
	}
	// Initialize high-performance configuration store with dedicated database
	s.Config, err = lib.LoadConfig(ctx, configDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	// Set once, before bifrost.Init builds the provider clients: fasthttp clients read the
	// User-Agent when they are built. Changing disable_bifrost_user_agent takes a restart.
	applyBifrostUserAgent(s.Version, s.Config.ClientSettings().DisableBifrostUserAgent)
	// The base path is resolved once, before any handler is built.
	if err := s.ApplyBasePath(); err != nil {
		return err
	}
	// Outbound clients for non-inference traffic, built by LoadConfig on the global
	// proxy it loaded.
	s.HTTPClientFactory = s.Config.HTTPClientFactory
	handlers.SetSkillFetchHTTPClientFactory(s.HTTPClientFactory)
	// Initialize WebSocket handler early so plugins can wire event broadcasters during Init.
	// Log callbacks are registered later in RegisterAPIRoutes when logging plugin is available.
	// Its routes are registered in RegisterAPIRoutes.
	if h, ok := CreateHandler(handlers.NewWebSocketHandler(s.Ctx, s.Config.ClientSettings().AllowedOrigins)); ok {
		s.WebSocketHandler = h
		s.Config.EventBroadcaster = h.BroadcastEvent
	}
	s.NotificationService = handlers.NewNotificationService(s.Config.ConfigStore, s.WebSocketHandler)
	s.Config.NotificationPublisher = s.NotificationService.Publish
	s.Config.NotificationResolver = s.NotificationService.Resolve
	s.NotificationService.Start(s.Ctx)
	// Warp is built once, in RegisterAPIRoutes below (called from this same
	// Bootstrap, before it returns): that is the first point the logging
	// plugin - and so the log manager Warp's chat route needs - is known.
	// Building one here too used to seem necessary so the config routes would
	// exist early, but RegisterRoutes is only ever called once, later, on
	// whichever handler is current then - so a handler built here never
	// serves a request or gets its routes registered before being replaced.
	// Initializing plugin loader. Allowlist entries are validated now - a malformed entry
	// fails server startup rather than silently no-oping, since this is security-relaxing
	// config for SSRF protection on custom plugin downloads.
	var pluginDownloadAllowlist *network.Allowlist
	if s.Config.ServerConfig != nil && len(s.Config.ServerConfig.PluginDownloadPrivateAllowlist) > 0 {
		pluginDownloadAllowlist, err = network.NewAllowlist(s.Config.ServerConfig.PluginDownloadPrivateAllowlist)
		if err != nil {
			return fmt.Errorf("invalid server.plugin_download_private_allowlist: %w", err)
		}
	}
	s.Config.PluginLoader = dynamicPlugins.NewSharedObjectPluginLoader(pluginDownloadAllowlist, dynamicPlugins.WithHTTPClientFactory(s.HTTPClientFactory))
	// Initialize log retention cleaner if log store is configured
	if s.Config.LogsStore != nil {
		// If log retention days remains 0, then we wont be initializing the log retention cleaner
		logRetentionDays := 0
		if s.Config.ConfigStore != nil {
			// Get logs store config from config store
			clientConfig, err := s.Config.ConfigStore.GetClientConfig(ctx)
			if err != nil {
				logger.Warn("failed to get logs store config: %v", err)
				// So we wont be initializing the log retention cleaner
			}
			if clientConfig != nil {
				logRetentionDays = clientConfig.LogRetentionDays
			}
		} else {
			// We will check if the config file has the log retention days set
			logRetentionDays = s.Config.ClientSettings().LogRetentionDays
		}
		logger.Info("log retention days: %d", logRetentionDays)
		if logRetentionDays > 0 {
			// Type assert to get RDBLogStore (which implements LogRetentionManager)
			if rdbStore, ok := s.Config.LogsStore.(logstore.LogRetentionManager); ok {
				cleanerConfig := logstore.CleanerConfig{
					RetentionDays: logRetentionDays,
				}
				s.LogsCleaner = logstore.NewLogsCleaner(rdbStore, cleanerConfig, logger)
				s.LogsCleaner.StartCleanupRoutine()
				logger.Info("log retention cleaner initialized with %d days retention",
					logRetentionDays)
			}
		}
	}
	// Initialize async job cleaner if log store is configured
	if s.Config.LogsStore != nil {
		s.AsyncJobCleaner = logstore.NewAsyncJobCleaner(s.Config.LogsStore, logger)
		s.AsyncJobCleaner.StartCleanupRoutine()
	}
	// Load all plugins
	if err := s.LoadPlugins(ctx); err != nil {
		return fmt.Errorf("failed to instantiate plugins: %v", err)
	}

	// Initialize the webhook delivery dispatcher (requires both stores; the
	// in-memory endpoint store on Config serves endpoint lookups).
	if s.Config.LogsStore != nil && s.Config.ConfigStore != nil {
		s.WebhookDispatcher = webhooks.NewDispatcher(ctx, "", s.Config.ClientSettings().WebhookConfig.DeliveryHistoryRetention(), s.Config.ConfigStore, s.Config.LogsStore, s.Config, logger, webhooks.WithHTTPClientFactory(s.HTTPClientFactory))
		s.WebhookDispatcher.Start()
		logger.Info("webhook dispatcher initialized")
	}

	// Initialize async job executor (requires LogsStore + governance plugin)
	if s.Config.LogsStore != nil {
		_, govErr := lib.FindPluginAs[governance.BaseGovernancePlugin](s.Config, s.getGovernancePluginName())
		if govErr == nil {
			// The dispatcher interface value must stay nil when no dispatcher
			// exists — a typed-nil pointer would defeat the executor's nil check.
			var jobDispatcher logstore.WebhookDispatcher
			if s.WebhookDispatcher != nil {
				jobDispatcher = s.WebhookDispatcher
			}
			s.Config.AsyncJobExecutor = logstore.NewAsyncJobExecutor(s.Config.LogsStore, s, jobDispatcher, s.Config, logger)
			s.Config.AsyncJobExecutor.SetAdmission(handlers.AsyncJobAdmission(s.Config))
			logger.Info("async job executor initialized")
		}
	}

	// openapi MCP clients synthesize their server from a spec; the framework
	// package does that, core only knows the hook. Registered on the config
	// passed to Init and again on the client below, so a manager created
	// lazily (no mcp block in config.json) gets it too.
	openAPIFactory := openapimcp.Factory(openapimcp.WithConfigDir(s.Config.ConfigDir()), openapimcp.WithMaxSpecBytes(s.Config.MCPOpenAPIMaxSpecBytes))
	clientSettings := s.Config.ClientSettings()
	tableMCPConfig := s.Config.MCPConfig
	var mcpConfig *schemas.MCPConfig
	if tableMCPConfig != nil {
		mcpConfig = s.Config.MCPConfig
		if mcpConfig != nil {
			mcpConfig.FetchNewRequestIDFunc = func(ctx *schemas.BifrostContext) string {
				return uuid.New().String()
			}
			mcpConfig.InProcessServerFactory = openAPIFactory
		}
	}
	// Initialize bifrost client
	// Create account backed by the high-performance store (all processing is done in LoadFromDatabase)
	// The account interface now benefits from ultra-fast config access times via in-memory storage
	account := lib.NewBaseAccount(s.Config)
	// An interface holding a nil store pointer would not read as unset.
	var sharedDiscoveryStore, perUserDiscoveryStore schemas.MCPDiscoveryStore
	if s.Config.MCPSharedDiscoveryStore != nil {
		sharedDiscoveryStore = s.Config.MCPSharedDiscoveryStore
	}
	if s.Config.MCPPerUserDiscoveryStore != nil {
		perUserDiscoveryStore = s.Config.MCPPerUserDiscoveryStore
	}
	// The tracer is built before the client, which takes it at Init and stops it on shutdown: the
	// agent runtime Init builds starts its push relay at once, and the relay traces from its first
	// pass.
	traceStore := tracing.NewTraceStore(60*time.Minute, logger)
	tracer := tracing.NewTracer(traceStore, s.Config.ModelCatalog, logger)
	tracer.SetObservabilityPlugins(s.CollectObservabilityPlugins(), s.CollectObservabilityLimits())
	s.TracingMiddleware = handlers.NewTracingMiddleware(tracer)
	s.Client, err = bifrost.Init(ctx, schemas.BifrostConfig{
		Account:            account,
		Tracer:             tracer,
		InitialPoolSize:    clientSettings.InitialPoolSize,
		DropExcessRequests: clientSettings.DropExcessRequests,
		LLMPlugins:         s.Config.GetLoadedLLMPlugins(),
		MCPPlugins:         s.Config.GetLoadedMCPPlugins(),
		A2APlugins:         s.Config.GetLoadedA2APlugins(),
		RelayPlugins:       s.Config.GetLoadedRelayPlugins(),
		MCPConfig:          mcpConfig,
		RelayConfig:        s.RelaysConfig(),
		AgentConfig:        s.AgentsConfig(),
		OAuth2Provider:     s.Config.OAuthProvider,
		MCPHeadersProvider: s.Config.MCPHeadersProvider,
		Logger:             logger,
		SessionAffinity:    bifrost.NewSessionAffinity(s.Config.SharedTables.Sessions, logger),
		ModelCatalog:       s.Config.ModelCatalog,

		MCPSharedDiscoveryStore:  sharedDiscoveryStore,
		MCPPerUserDiscoveryStore: perUserDiscoveryStore,

		UsageEstimationTokenizers: clientSettings.UsageEstimationTokenizers,
	})
	if err != nil {
		tracer.Stop()
		return fmt.Errorf("failed to initialize bifrost: %v", err)
	}
	s.Client.SetMCPInProcessServerFactory(openAPIFactory)
	logger.Info("bifrost client initialized")
	// Sync plugin execution order from config to core (defensive — Init receives sorted list,
	// but this ensures order consistency if the loading path changes in the future)
	s.Client.ReorderPlugins(s.Config.GetPluginOrder())
	// Seed the catalog: push the initial keyconfig snapshot and fetch per-key
	// live models for every provider concurrently.
	logger.Info("listing all models and adding to model catalog")
	if s.Config.ModelCatalog != nil {
		SeedModelCatalog(s.Config.ModelCatalog, s.Config.LiveStore)
		s.RefreshAllLiveModels(ctx)
	}
	logger.Info("models added to catalog")
	s.Config.SetBifrostClient(s.Client)
	s.WireBatchAccountingSweeper()
	// Initialize routes
	s.Router = router.New()
	// Save the matched route template on each request
	// so metrics can use it as the `path` label instead of the raw URL path.
	s.Router.SaveMatchedRoutePath = true
	// Initialize CORS middleware
	s.CORSMiddleware = handlers.NewCorsMiddleware(s.Config)
	commonMiddlewares := s.PrepareCommonMiddlewares()
	apiMiddlewares := commonMiddlewares
	inferenceMiddlewares := commonMiddlewares
	if s.Config.ConfigStore == nil {
		logger.Error("auth middleware requires config store, skipping auth middleware initialization")
		// No auth runs in this mode, so mark every API request as bypassed; otherwise the
		// handlers that require genuine auth for dangerous changes see an unmarked request and
		// let it through.
		apiMiddlewares = append(apiMiddlewares, handlers.AuthBypassedMiddleware(s.Config.ClientSettings().AllowedOrigins, s.Config.ClientSettings().WhitelistedRoutes))
	} else {
		// Use a signed (stateless) ticket store when an encryption key is configured
		// so tickets are verifiable across nodes; otherwise fall back to in-memory.
		// NewSignedWSTicketStore handles empty key by degrading to in-memory mode.
		wsTickets, err := handlers.NewSignedWSTicketStore(s.Config.LiveStore, encrypt.Key())
		if err != nil {
			return fmt.Errorf("failed to create the websocket ticket store: %w", err)
		}
		s.WSTicketStore = wsTickets
		// Initialize the temp-token service and register all scopes owned by the
		// handlers package. The service is the seam every "scoped, anonymous,
		// browser-only" workflow plugs into (currently just the MCP per-user OAuth
		// auth page
		s.TempTokens = temptoken.NewService(s.Config.ConfigStore, temptoken.NewRegistry())
		if regErr := handlers.RegisterTempTokenScopes(s.TempTokens); regErr != nil {
			s.WSTicketStore.Stop()
			s.WSTicketStore = nil
			return fmt.Errorf("failed to register temp token scopes: %v", regErr)
		}
		// Centralized janitor that reaps expired temp_tokens rows. Independent
		// of the per-user OAuth sweep so any future scope (not just mcp_auth)
		// benefits from the same cleanup loop without piggybacking on OAuth.
		s.TempTokenSweepWorker = temptoken.NewSweepWorker(s.TempTokens, logger)
		if s.TempTokenSweepWorker != nil {
			s.TempTokenSweepWorker.Start(s.Ctx)
		}
		s.StartOAuth2SweepWorker(s.Ctx, nil)
		// Hand the service to the OAuth provider so InitiateUserOAuthFlow mints
		// a mcp_auth token and embeds it as a URL fragment on the auth-page link.
		if s.Config.OAuthProvider != nil {
			s.Config.OAuthProvider.SetTempTokenService(s.TempTokens)
		}
		// Same wiring for the per-user-headers provider — mints
		// mcp_headers_auth tokens on the headers submission URL.
		if s.Config.MCPHeadersProvider != nil {
			s.Config.MCPHeadersProvider.SetTempTokenService(s.TempTokens)
		}
		s.AuthMiddleware, err = handlers.InitAuthMiddleware(s.Config.ConfigStore, s.Config.ClientSettings(), s.WSTicketStore, s.TempTokens, s.Config.SetupToken)
		if err != nil {
			s.WSTicketStore.Stop()
			s.WSTicketStore = nil
			if s.TempTokenSweepWorker != nil {
				s.TempTokenSweepWorker.Stop()
				s.TempTokenSweepWorker = nil
			}
			s.stopOAuth2Background()
			return fmt.Errorf("failed to initialize auth middleware: %v", err)
		}
		if ctx.Value(schemas.BifrostContextKeyIsEnterprise) == nil {
			// OSS only: lock /api behind the setup token while dashboard auth is not
			// active. It must run before APIMiddleware, whose auth-off branch lets
			// every request through.
			apiMiddlewares = append(apiMiddlewares, s.AuthMiddleware.SetupLockMiddleware(), s.AuthMiddleware.APIMiddleware())
			s.setupLockInstalled = true
		}
	}
	// Add semantic cache plugin embedding request executor if it exists
	semanticCachePlugin, err := lib.FindPluginAs[*semanticcache.Plugin](s.Config, semanticcache.PluginName)
	if err == nil && semanticCachePlugin != nil {
		semanticCachePlugin.SetEmbeddingRequestExecutor(s.Client.EmbeddingRequest)
	}
	// Wire the routing plugin's semantic-classification embedding path. The
	// executor cannot be passed at Init: the plugin is built while the bifrost
	// client is still being assembled.
	if routingPlugin, err := s.getRoutingPlugin(); err == nil {
		// Store and executor together: warmup depends on both, and applying them
		// one at a time warms a throwaway generation into the embedded store
		// before the second call redirects it.
		routingPlugin.SetComplexityWarmupDependencies(s.Config.VectorStore, s.Client.EmbeddingRequest)
		routingPlugin.SetWarmupEmbedUsageObserver(s.ObserveWarmupRoutingEmbedding)
		routingPlugin.SetChatRequestExecutor(s.Client.ChatCompletionRequest)
		routingPlugin.SetResponsesRequestExecutor(s.Client.ResponsesRequest)
		routingPlugin.SetDecisionRequestExecutor(s.Client.DecisionRequest)
	} else {
		go s.dropCapturesOfDisabledRouting(s.Ctx) // off the boot path
	}

	// Initialize Sidekiq runner for background jobs
	if s.Config != nil && s.Config.ConfigStore != nil {
		s.SidekiqRunner = sidekiq.New(s.Config.ConfigStore, logger, 4, "")
		s.registerComplexitySuggestionsJob(s.SidekiqRunner)
	}
	// After the runner exists, so phrase suggestion runs are queued on it.
	if routingPlugin, err := s.getRoutingPlugin(); err == nil {
		s.wireRoutingSuggestions(routingPlugin)
	}

	// Register routes
	// /v1/mcp and the Agent Gateway's management routes take the /api chain and are
	// registered after the inference chain is built. Copied now: apiMiddlewares and
	// inferenceMiddlewares grow from the same commonMiddlewares array, so an append
	// to the inference chain below can overwrite an /api entry that fit in its
	// spare capacity (AuthBypassedMiddleware, without a config store).
	apiChain := slices.Clone(apiMiddlewares)
	err = s.RegisterAPIRoutes(s.Ctx, s, apiMiddlewares...)
	if err != nil {
		tracer.Stop()
		if s.WSTicketStore != nil {
			s.WSTicketStore.Stop()
			s.WSTicketStore = nil
		}
		if s.TempTokenSweepWorker != nil {
			s.TempTokenSweepWorker.Stop()
			s.TempTokenSweepWorker = nil
		}
		s.stopOAuth2Background()
		s.stopTraceIngest()
		return fmt.Errorf("failed to initialize routes: %v", err)
	}
	s.setSettlementTracer()

	// Tracing ingest sits outside the LLM pipeline. SDKs send the dashboard credentials as their API
	// key, in whichever header the SDK uses, so the handler checks them itself.
	s.RegisterTraceIngestRoutes(commonMiddlewares...)
	// Registering inference routes
	// The pre-auth plugin phase runs immediately before the auth middlewares so a plugin can
	// supply or translate the credentials they read (see schemas.HTTPTransportPreAuthHook).
	// Skipped entirely when no transport plugin is loaded.
	authStart := len(inferenceMiddlewares) // the gateway bearer check runs here: after tracing and metrics, before auth
	// A browser request from another site is turned away here, before any plugin or credential
	// check, when inference requires no credential. See RefuseCrossOriginOnOpenInference.
	inferenceMiddlewares = append(inferenceMiddlewares, handlers.RefuseCrossOriginOnOpenInference(s.Config))
	inferenceMiddlewares = append(inferenceMiddlewares, handlers.TransportPreAuthInterceptorMiddleware(s.Config))
	if ctx.Value(schemas.BifrostContextKeyIsEnterprise) == nil && s.AuthMiddleware != nil {
		inferenceMiddlewares = append(inferenceMiddlewares, s.AuthMiddleware.InferenceMiddleware())
	}
	// TransportInterceptor runs AFTER the auth middlewares so HTTPTransportPreHook observes an
	// authenticated request, and inside TracingMiddleware so the tracing defer runs AFTER
	// transport post-hooks (capturing HTTPTransportPostHook plugin logs).
	// Recovery sits directly inside Tracing (see handlers.InferenceOuterMiddlewares).
	// Order: Tracing.pre → Recovery → PreAuthInterceptor → auth → TransportInterceptor.pre → handler →
	//        TransportInterceptor.post → Recovery.defer → Tracing.defer
	inferenceMiddlewares = append(inferenceMiddlewares, handlers.TransportInterceptorMiddleware(s.Config))
	outerMiddlewares := handlers.InferenceOuterMiddlewares(s.TracingMiddleware, s.CORSMiddleware)
	s.InferenceAuthStart = len(outerMiddlewares) + authStart
	inferenceMiddlewares = append(outerMiddlewares, inferenceMiddlewares...)

	err = s.RegisterInferenceRoutes(s.Ctx, inferenceMiddlewares...)
	if err == nil {
		err = s.RegisterAgentGatewayRoutes(s, apiChain, inferenceMiddlewares)
	}
	if err != nil {
		s.stopTraceIngest()
		s.CloseAgentGateway()
		if s.WSTicketStore != nil {
			s.WSTicketStore.Stop()
			s.WSTicketStore = nil
		}
		if s.TempTokenSweepWorker != nil {
			s.TempTokenSweepWorker.Stop()
			s.TempTokenSweepWorker = nil
		}
		s.stopOAuth2Background()
		s.stopTraceIngest()
		return fmt.Errorf("failed to initialize inference routes: %v", err)
	}
	// Registered before ConnectConfiguredMCPClients so even the very first
	// boot dial's discovered tools reach the hosted /mcp, not just later
	// reconnects. Writing them to the client's row is the shared discovery
	// store's job.
	s.Client.SetMCPDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		go s.SyncMCPServersAfterToolsChange(s.Ctx, clientID)
	})
	// Dial configured MCP clients now that every plugin is registered in the core,
	// in the background so an unreachable client cannot hold the HTTP listener for
	// its connect retries.
	go s.DialBootMCPClients(s.ReconnectMCPClient)
	// Serve a minimal robots.txt so crawlers/CLI tools (e.g. Claude Code) don't
	// trigger 404 warnings when probing the host before marketplace fetches.
	s.Router.GET("/robots.txt", func(ctx *fasthttp.RequestCtx) {
		ctx.SetContentType("text/plain; charset=utf-8")
		ctx.SetBodyString("User-agent: *\nAllow: /\n")
	})
	// Register UI handler
	s.RegisterUIRoutes()
	if err := lib.CheckBasePathCollision(s.BasePath, s.Router.List(), s.UIContent); err != nil {
		s.stopTraceIngest()
		return err
	}

	// Start the Sidekiq dispatcher: on every node it periodically claims pending and
	// stale (orphaned) jobs, with an atomic claim guaranteeing exactly one node runs
	// each job. Subsumes startup recovery of jobs left behind by a crash or restart.
	if s.SidekiqRunner != nil {
		s.SidekiqDispatcherStop = s.SidekiqRunner.StartDispatcher(sidekiq.DispatchInterval, sidekiq.StaleAfter)
	}
	if s.GovernanceHandler != nil {
		s.GovernanceHandler.StartExpiryCleanupScheduler(s.Ctx)
	}

	// Checking if config has server config and use it to set read buffer size
	logger.Debug("server read buffer size: %d", s.Config.ServerConfig.ReadBufferSize)
	maxRequestBodySizeMB := s.Config.ClientSettings().MaxRequestBodySizeMB
	lib.ApplyBodyBufferPoolLimit(s.Config.ServerConfig, maxRequestBodySizeMB*1024*1024)
	// Create fasthttp server instance
	s.Server = newFastHTTPServer(handlers.ServerRootHandler(s.CORSMiddleware, s.Config, s.Router.Handler), maxRequestBodySizeMB, s.Config.ServerConfig.ReadBufferSize, logger.Warn)
	s.StartBifrostMCP(s.Ctx, handlers.DefaultOpenAPIURL, s.Server.Handler, s.Server.MaxRequestBodySize, s.Server.ReadBufferSize, apiChain...)
	startSkillsOrphanCleanupWorker(s.Ctx, s.Config, nil)
	// Keep the live model catalog current after boot. Without this, a model an
	// upstream starts serving mid-uptime stays invisible until a restart or a
	// key edit, since nothing else re-fetches list-models.
	s.RestartLiveModelRefresher(s.Ctx)
	return nil
}

// StartBifrostMCP serves Bifrost's HTTP API as MCP tools on /v1/mcp. Tool calls
// are served in process through rootHandler, the handler s.Server runs, so each
// call takes the same middleware chain as a request from the network; the build
// passes its own because enterprise wraps the router differently. middlewares is
// the gateway's /api auth chain, so /v1/mcp takes the same credentials /api does.
// defaultSpecURL is the build's spec (handlers.DefaultOpenAPIURL, or another a
// build passes), read while the framework config's openapi_url is unset; only
// operations s.Router routes are served, so a plugin's routes and an enterprise
// build's operations appear only where they are registered. The spec loads in the
// background, and /v1/mcp answers 503 until it has. Call it once, after every route
// is registered and before the server starts.
func (s *BifrostHTTPServer) StartBifrostMCP(ctx context.Context, defaultSpecURL string, rootHandler fasthttp.RequestHandler, maxRequestBodySize, readBufferSize int, middlewares ...schemas.BifrostHTTPMiddleware) {
	specFactory := s.HTTPClientFactory
	if specFactory == nil {
		specFactory = s.Config.HTTPClientFactory
	}
	if specFactory == nil {
		specFactory = network.DefaultHTTPClientFactory()
	}
	var specClient *http.Client
	if specFactory != nil {
		specClient = specFactory.GetHTTPClient(network.ClientPurposeAPI)
	} else {
		specClient = &http.Client{}
	}
	s.defaultOpenAPIURL = defaultSpecURL
	s.bifrostMCPExec = handlers.NewBifrostMCPExecutor(rootHandler, maxRequestBodySize, readBufferSize)
	s.BifrostMCP = handlers.NewBifrostMCP(s.bifrostMCPOptions(handlers.BifrostMCPOptions{
		AppDir:     s.Config.ConfigDir(), // the directory Bootstrap loaded from, which -app-dir only overrides
		Served:     handlers.BifrostMCPServedRoutes(s.Router.List()),
		SpecClient: specClient,
		ExecClient: s.bifrostMCPExec.Client,
		ToolAccess: s.BifrostMCPToolAccess,
	}))
	if h, ok := CreateHandler(handlers.NewBifrostMCPHandler(s.BifrostMCP)); ok {
		h.RegisterRoutes(s.Router, middlewares...)
	}
	// Warp's routes are registered before the Bifrost MCP exists, so its tools
	// are bound here; a Warp handler built later binds them itself.
	if s.WarpHandler != nil {
		s.WarpHandler.Service().SetManagementTools(handlers.NewWarpManagementTools(s.BifrostMCP))
	}
	s.BifrostMCP.Start(ctx)
}

// bifrostMCPOptions fills the settings-driven Bifrost MCP options into base from the
// current config: the spec (the framework config's openapi_url, else the build's default),
// whether /api writes are served, and the base tool calls address: bifrost_url's
// origin, and calls arrive as if through it. Without bifrost_url there is no
// base and the Bifrost MCP does not load (ErrBifrostMCPNoBifrostURL): the
// caller's Host header is never used in its place.
func (s *BifrostHTTPServer) bifrostMCPOptions(base handlers.BifrostMCPOptions) handlers.BifrostMCPOptions {
	base.SpecURL = s.Config.GetOpenAPIURL(s.defaultOpenAPIURL)
	base.AllowWrites = s.Config.GetBifrostMCPAllowWrites()
	base.BaseURL, base.BaseIsEdge = "", false
	if public := s.Config.GetBifrostURL(); public != "" {
		if parsed, err := url.Parse(public); err == nil && parsed.Host != "" {
			base.BaseURL, base.BaseIsEdge = parsed.Scheme+"://"+parsed.Host, true
		}
	}
	return base
}

// reloadBifrostMCP rebuilds the Bifrost MCP when a config save changed its spec,
// writes switch or Bifrost URL. A failed rebuild keeps the server it had and is
// logged; the saved config stands, and the next save or restart tries again.
func (s *BifrostHTTPServer) reloadBifrostMCP(ctx context.Context) {
	if s.BifrostMCP == nil {
		return
	}
	current := s.BifrostMCP.Options()
	next := s.bifrostMCPOptions(current)
	if next.SpecURL == current.SpecURL && next.AllowWrites == current.AllowWrites && next.BaseURL == current.BaseURL && next.BaseIsEdge == current.BaseIsEdge {
		return
	}
	if err := s.BifrostMCP.Reload(ctx, next); err != nil {
		logger.Warn("[Bifrost MCP] settings changed but the rebuild failed (a change that serves less unloads the previous server; any other keeps it): %v", err)
	}
}

// CloseAgentGateway stops the shared gRPC binding once. It runs before the client shuts down, which
// closes the agent runtime, so no new gRPC operation reaches a runtime that is closing.
func (s *BifrostHTTPServer) CloseAgentGateway() {
	s.agentGatewayCloseOnce.Do(func() {
		s.agentGatewayGRPCServer.Stop()
	})
}

// AddShutdownHook registers work that must finish while the bifrost client, the evals runner and
// the stores are still open, such as background jobs that call the client or write to a store. Hooks
// run, in the order they were added, before the server context is cancelled and the shutdown drain
// starts. Call it before Start.
func (s *BifrostHTTPServer) AddShutdownHook(hook func()) {
	s.shutdownHooks = append(s.shutdownHooks, hook)
}

// endServerContext runs the shutdown hooks, then cancels the server context. The hooks run first
// because the evals runner takes jobs on subscriptions bound to that context: a hook that waits for a
// queued evaluation would otherwise never see it run. A hook still running when ctx ends is left
// behind and the context is cancelled anyway, so a stuck hook cannot hold the shutdown.
func (s *BifrostHTTPServer) endServerContext(ctx context.Context) {
	hooksDone := make(chan struct{})
	go func() {
		defer close(hooksDone)
		for _, hook := range s.shutdownHooks {
			hook()
		}
	}()
	select {
	case <-hooksDone:
	case <-ctx.Done():
		logger.Warn("shutdown hooks did not finish before the shutdown deadline")
	}
	if s.cancel != nil {
		s.cancel()
	}
}

// drainClientUsers stops everything that still calls the bifrost client or writes to a store, so the
// shutdown drain can close the client and the stores after it returns. ctx bounds the wait for
// trace connector exports.
func (s *BifrostHTTPServer) drainClientUsers(ctx context.Context) {
	// Shutdown hooks have already run, in endServerContext.
	// Warp first. Its indexer workers call s.Client.EmbeddingRequest (and its
	// chat turns s.Client.ResponsesRequest), and
	// LogIndexer.Close waits for them - so shutting the client down first
	// cancelled its context underneath work that was still being waited on,
	// and pending indexing failed during an orderly shutdown.
	if s.WarpHandler != nil {
		logger.Info("shutting down warp...")
		s.WarpHandler.Shutdown()
		logger.Info("warp shutdown completed")
	}
	// Evals next, for the same reason as Warp: its jobs call the client.
	logger.Info("shutting down evals...")
	s.shutdownEvals()
	logger.Info("closing agent gateway...")
	s.CloseAgentGateway()
	if s.traceGRPCServer != nil {
		s.traceGRPCServer.Stop()
	}
	if s.TraceIngest != nil {
		// Queued trace batches are written before the stores close. The wait for connector
		// exports ends at the shutdown deadline: the ones still pending then are given up.
		s.TraceIngest.CloseContext(ctx)
	}
}

// Start starts the HTTP server at the specified host and port
// Also watches signals and errors
func (s *BifrostHTTPServer) Start() error {
	// Printing plugin status in a table
	for _, pluginStatus := range s.Config.GetPluginStatus() {
		logger.Info("plugin status: %s - %s", pluginStatus.Name, pluginStatus.Status)
	}
	// Create channels for signal and error handling
	sigChan := make(chan os.Signal, 1)
	errChan := make(chan error, 1)
	// Watching for signals
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	// Boot has registered its trace hooks and the exporter by now; traces left waiting for a rollup
	// before a restart are rolled up from here on, not only after the first SDK request.
	if s.TraceIngest != nil {
		s.TraceIngest.StartRollups()
	}
	// Start server in a goroutine
	serverAddr := net.JoinHostPort(s.Host, s.Port)
	ln, err := net.Listen("tcp", serverAddr)
	if err != nil {
		s.stopTraceIngest()
		return fmt.Errorf("failed to create listener on %s: %v", serverAddr, err)
	}
	go func() {
		logger.Info("successfully started bifrost, serving UI on http://%s%s/", serverAddr, s.BasePath)
		if err := s.Server.Serve(ln); err != nil {
			errChan <- err
		}
	}()
	// Wait for either termination signal or server error
	select {
	case sig := <-sigChan:
		logger.Info("received signal %v, initiating graceful shutdown...", sig)
		if s.IntegrationHandler != nil {
			logger.Info("closing realtime transport sessions...")
			s.IntegrationHandler.Close()
		}
		if s.wsLiveHandler != nil {
			s.wsLiveHandler.Close()
		}
		if s.wsSpeechHandler != nil {
			s.wsSpeechHandler.Close()
		}
		if s.webrtcLiveHandler != nil {
			s.webrtcLiveHandler.Close()
		}
		// Create shutdown context with timeout
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Perform graceful shutdown
		if err := s.Server.Shutdown(); err != nil {
			logger.Error("error during graceful shutdown: %v", err)
		} else {
			logger.Info("server gracefully shutdown")
		}
		// After the server: an in-flight /v1/mcp call finishes its /api hop first.
		// Bounded by the shutdown timeout, so a stuck /api handler cannot hold it.
		if err := s.bifrostMCPExec.Shutdown(shutdownCtx); err != nil {
			logger.Warn("error closing the Bifrost MCP executor: %v", err)
		}
		s.endServerContext(shutdownCtx)
		// Wait for shutdown to complete or timeout
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.drainClientUsers(shutdownCtx)
			logger.Info("shutting down bifrost client...")
			s.Client.Shutdown()
			logger.Info("bifrost client shutdown completed")
			logger.Info("cleaning up storage engines...")
			// Cleanup server-specific components
			if s.LogsCleaner != nil {
				logger.Info("stopping log retention cleaner...")
				s.LogsCleaner.StopCleanupRoutine()
			}
			if s.AsyncJobCleaner != nil {
				logger.Info("stopping async job cleaner...")
				s.AsyncJobCleaner.StopCleanupRoutine()
			}
			if s.WebhookDispatcher != nil {
				logger.Info("stopping webhook dispatcher...")
				s.WebhookDispatcher.Stop()
			}
			if s.WSTicketStore != nil {
				logger.Info("stopping ws ticket store...")
				s.WSTicketStore.Stop()
			}
			if s.TempTokenSweepWorker != nil {
				logger.Info("stopping temp-token sweep worker...")
				s.TempTokenSweepWorker.Stop()
			}
			logger.Info("stopping oauth2 sweep worker and client gateways...")
			s.stopOAuth2Background()
			if s.GovernanceHandler != nil {
				s.GovernanceHandler.StopExpiryCleanupScheduler()
			}
			if s.SidekiqDispatcherStop != nil {
				logger.Info("stopping sidekiq dispatcher...")
				s.SidekiqDispatcherStop()
			}
			logger.Info("stopping live model refresher...")
			s.stopLiveModelRefresher()
			if s.SidekiqRunner != nil {
				logger.Info("stopping sidekiq runner...")
				s.SidekiqRunner.Shutdown()
			}
			if s.devPprofHandler != nil {
				logger.Info("stopping dev pprof handler...")
				s.devPprofHandler.Cleanup()
			}
			if s.skillsServingHandler != nil {
				s.skillsServingHandler.Close()
			}
			if s.wsPool != nil {
				logger.Info("closing websocket connection pool...")
				s.wsPool.Close()
			}
			// Cleanup Config and all its background components
			if s.Config != nil {
				s.Config.Close(shutdownCtx)
			}
			logger.Info("storage engines cleanup completed")
		}()
		select {
		case <-done:
			logger.Info("cleanup completed")
		case <-shutdownCtx.Done():
			logger.Warn("cleanup timed out after 30 seconds")
		}

	case err := <-errChan:
		s.cleanupAfterServeError()
		return err
	}
	return nil
}

// cleanupAfterServeError releases what Start had set up when Serve itself
// fails: open realtime sessions, the websocket pool, and the skills serving
// cache, whose exported bare repositories live in temp directories that only
// Close removes, and the trace ingest workers. The graceful-shutdown path above does the same as part of
// its full teardown.
func (s *BifrostHTTPServer) cleanupAfterServeError() {
	if s.IntegrationHandler != nil {
		s.IntegrationHandler.Close()
	}
	if s.wsLiveHandler != nil {
		s.wsLiveHandler.Close()
	}
	if s.wsSpeechHandler != nil {
		s.wsSpeechHandler.Close()
	}
	if s.webrtcLiveHandler != nil {
		s.webrtcLiveHandler.Close()
	}
	if s.wsPool != nil {
		s.wsPool.Close()
	}
	if s.skillsServingHandler != nil {
		s.skillsServingHandler.Close()
	}
	if s.traceGRPCServer != nil {
		s.traceGRPCServer.Stop()
	}
	s.stopTraceIngest()
	s.stopClientGateways()
}

// stopOAuth2Background stops the OAuth2 sweep worker, when one runs, and the client
// gateways. The gateways are stopped on their own: they exist without a config store,
// where no sweep worker is started.
func (s *BifrostHTTPServer) stopOAuth2Background() {
	if s.OAuth2SweepWorker != nil {
		s.OAuth2SweepWorker.stop()
		s.OAuth2SweepWorker = nil
	}
	s.stopClientGateways()
}

// stopClientGateways drains queued client gateway telemetry, for at most five
// seconds, on every shutdown path, including a failed Serve.
func (s *BifrostHTTPServer) stopClientGateways() {
	if s.ClientGatewayHandler == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.ClientGatewayHandler.Close(ctx)
}

// newFastHTTPServer builds the gateway's fasthttp server around root, which must be wrapped by
// handlers.ServerRootHandler (it holds handlers.RequestBodyMiddleware).
//
// Request bodies are streamed (StreamRequestBody) and multipart forms are not parsed while the
// request is read (DisablePreParseMultipartForm). fasthttp's parse at read time buffers the first
// 16 MB of every uploaded file before spilling it to disk, ~64 MB allocated per upload whatever
// its size; parsed later from the stream, the file spills after 8 KB. RequestBodyMiddleware reads
// every non-multipart body into memory as before and enforces MaxRequestBodySize, which a
// streaming server no longer does itself.
func newFastHTTPServer(root fasthttp.RequestHandler, maxRequestBodySizeMB, readBufferSize int, warn func(format string, args ...any)) *fasthttp.Server {
	return &fasthttp.Server{
		Handler:                      root,
		MaxRequestBodySize:           maxRequestBodySizeMB * 1024 * 1024,
		ReadBufferSize:               readBufferSize,
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		// Explain an oversized body (413 naming the configured limit) instead of fasthttp's generic 400.
		ErrorHandler: lib.RequestErrorHandler(maxRequestBodySizeMB, warn),
	}
}
