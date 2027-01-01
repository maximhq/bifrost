package handlers

import (
	"context"
	"fmt"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/require"
)

// constructorErr keeps the error of a handler constructor's results. A constructor that returns a
// handler alongside its error gets an error that wraps nothing, so the refusal checks fail on it.
func constructorErr[H comparable](h H, err error) error {
	var none H
	if err != nil && h != none {
		return fmt.Errorf("constructor returned a handler with its error: %v", err)
	}
	return err
}

// TestMissingDependencyNamesTheHandlerAndTheDependency checks the refusal error's text names the
// handler and the dependency, and wraps ErrMissingDependency, independently of the table below,
// which compares each refusal with MissingDependency's own text.
func TestMissingDependencyNamesTheHandlerAndTheDependency(t *testing.T) {
	err := MissingDependency("config", "store.LiveStore")
	require.ErrorIs(t, err, ErrMissingDependency)
	require.EqualError(t, err, "config handler: missing required dependency: store.LiveStore")
}

// TestHandlerConstructorsRefuseMissingDependencies checks that every handler constructor refuses
// each required dependency passed as nil: it returns no handler and exactly the error
// MissingDependency gives for the handler and that dependency, which wraps ErrMissingDependency, so
// a server wired without it logs the fault at boot instead of serving routes that cannot work.
// Each row sets every dependency its constructor checks before the one under test; later ones may
// be nil, since the constructor returns at its first refusal. A row whose constructor starts
// checking another dependency first fails naming that dependency.
func TestHandlerConstructorsRefuseMissingDependencies(t *testing.T) {
	client := &bifrost.Bifrost{}
	// config has none of its own dependencies; withLiveStore has its live store, and withProviders
	// its OAuth and per-user headers providers.
	config := &lib.Config{}
	withLiveStore := &lib.Config{LiveStore: &livestore.Store{}}
	withProviders := &lib.Config{OAuthProvider: &oauth2.OAuth2Provider{}, MCPHeadersProvider: &mcp_headers.Provider{}}
	withDiscovery := &lib.Config{MCPPerUserDiscoveryStore: &mcpdiscovery.PerUserStore{}}
	withConfigStore := &lib.Config{ConfigStore: struct{ configstore.ConfigStore }{}}
	withStores := &lib.Config{ConfigStore: struct{ configstore.ConfigStore }{}, LiveStore: liveStoreForTest(t)}
	pool := &bfws.Pool{}
	ctx := context.Background()
	var noContext context.Context
	noAccess := func(*schemas.BifrostContext) (schemas.Access, error) { return nil, nil }
	configManager := struct{ ConfigManager }{}
	mcpManager := struct{ MCPManager }{}
	providerManager := struct{ ProviderManager }{}
	governanceManager := struct{ GovernanceManager }{}
	agentManager := struct{ AgentManager }{}
	resolver := struct{ RedactedKeysResolver }{}
	logManager := struct{ logging.LogManager }{}
	toolExecutor := struct{ MCPToolExecutor }{}
	relayManager := struct{ RelayManager }{}

	for _, tc := range []struct {
		handler, param string
		err            error
	}{
		{"agent gateway", "manager", constructorErr(NewAgentGatewayHandler(nil, config, nil))},
		{"agent gateway", "config", constructorErr(NewAgentGatewayHandler(agentManager, nil, nil))},
		{"agent gateway", "config.ConfigStore", constructorErr(NewAgentGatewayHandler(agentManager, config, nil))},
		{"agent gateway", "config.LiveStore", constructorErr(NewAgentGatewayHandler(agentManager, withConfigStore, nil))},
		{"agent gateway", "governanceManager", constructorErr(NewAgentGatewayHandler(agentManager, withStores, nil))},
		{"async", "client", constructorErr(NewAsyncHandler(nil, config))},
		{"async", "config", constructorErr(NewAsyncHandler(client, nil))},
		{"bifrost mcp", "m", constructorErr(NewBifrostMCPHandler(nil))},
		{"cache", "resolve", constructorErr(NewCacheHandler(nil))},
		{"client gateway", "store", constructorErr(NewClientGatewayHandler(nil, nil, nil))},
		{"client gateway", "store.LiveStore", constructorErr(NewClientGatewayHandler(config, nil, nil))},
		{"config", "manager", constructorErr(NewConfigHandler(nil, config))},
		{"config", "store", constructorErr(NewConfigHandler(configManager, nil))},
		{"config", "store.LiveStore", constructorErr(NewConfigHandler(configManager, config))},
		{"feature flags", "manager", constructorErr(NewFeatureFlagsHandler(nil, nil, nil))},
		{"feature flags", "store", constructorErr(NewFeatureFlagsHandler(struct{ FeatureFlagManager }{}, nil, nil))},
		{"governance", "manager", constructorErr(NewGovernanceHandler(nil, nil, nil, nil, nil, nil, nil))},
		{"governance", "live", constructorErr(NewGovernanceHandler(governanceManager, nil, nil, nil, nil, nil, nil))},
		{"health", "config", constructorErr(NewHealthHandler(nil))},
		{"integration", "client", constructorErr(NewIntegrationHandler(nil, config, nil, nil, nil, nil, nil))},
		{"integration", "handlerStore", constructorErr(NewIntegrationHandler(client, nil, nil, nil, nil, nil, nil))},
		{"inference", "client", constructorErr(NewInferenceHandler(nil, nil, config))},
		{"inference", "config", constructorErr(NewInferenceHandler(nil, client, nil))},
		{"live control", "client", constructorErr(NewLiveControlHandler(nil, config))},
		{"live control", "config", constructorErr(NewLiveControlHandler(client, nil))},
		{"logging", "logManager", constructorErr(NewLoggingHandler(nil, resolver, nil, config))},
		{"logging", "redactedKeysResolver", constructorErr(NewLoggingHandler(logManager, nil, nil, config))},
		{"logging", "config", constructorErr(NewLoggingHandler(logManager, resolver, nil, nil))},
		{"logging", "config.LiveStore", constructorErr(NewLoggingHandler(logManager, resolver, nil, config))},
		{"mcp per-user headers", "manager", constructorErr(NewMCPPerUserHeadersHandler(nil, config, nil))},
		{"mcp per-user headers", "store", constructorErr(NewMCPPerUserHeadersHandler(mcpManager, nil, nil))},
		{"mcp per-user headers", "store.MCPHeadersProvider", constructorErr(NewMCPPerUserHeadersHandler(mcpManager, config, nil))},
		{"mcp per-user headers", "store.MCPPerUserDiscoveryStore", constructorErr(NewMCPPerUserHeadersHandler(mcpManager, withProviders, nil))},
		{"oauth", "oauthProvider", constructorErr(NewOAuthHandler(nil, config, mcpManager))},
		{"oauth", "store", constructorErr(NewOAuthHandler(&oauth2.OAuth2Provider{}, nil, mcpManager))},
		{"oauth", "store.MCPPerUserDiscoveryStore", constructorErr(NewOAuthHandler(&oauth2.OAuth2Provider{}, config, mcpManager))},
		{"oauth", "manager", constructorErr(NewOAuthHandler(&oauth2.OAuth2Provider{}, withDiscovery, nil))},
		{"mcp", "manager", constructorErr(NewMCPHandler(nil, governanceManager, client, config, &OAuthHandler{}))},
		{"mcp", "governanceManager", constructorErr(NewMCPHandler(mcpManager, nil, client, config, &OAuthHandler{}))},
		{"mcp", "client", constructorErr(NewMCPHandler(mcpManager, governanceManager, nil, config, &OAuthHandler{}))},
		{"mcp", "store", constructorErr(NewMCPHandler(mcpManager, governanceManager, client, nil, &OAuthHandler{}))},
		{"mcp", "store.OAuthProvider", constructorErr(NewMCPHandler(mcpManager, governanceManager, client, config, &OAuthHandler{}))},
		{"mcp", "store.MCPHeadersProvider", constructorErr(NewMCPHandler(mcpManager, governanceManager, client, &lib.Config{OAuthProvider: &oauth2.OAuth2Provider{}}, &OAuthHandler{}))},
		{"mcp", "oauthHandler", constructorErr(NewMCPHandler(mcpManager, governanceManager, client, withProviders, nil))},
		{"mcp", "store.LiveStore", constructorErr(NewMCPHandler(mcpManager, governanceManager, client, withProviders, &OAuthHandler{}))},
		{"oauth2 consent", "store", constructorErr(NewOAuth2ConsentHandler(nil, nil, nil))},
		{"mcp inference", "client", constructorErr(NewMCPInferenceHandler(nil, config))},
		{"mcp inference", "config", constructorErr(NewMCPInferenceHandler(client, nil))},
		{"oauth2 discovery", "store", constructorErr(NewOAuth2DiscoveryHandler(nil))},
		{"oauth2 issuance", "store", constructorErr(NewOAuth2IssuanceHandler(nil, nil, nil))},
		{"oauth2 sessions", "store", constructorErr(NewOAuth2SessionsHandler(nil))},
		{"mcp sessions", "store", constructorErr(NewMCPSessionsHandler(nil, mcpManager))},
		{"mcp sessions", "manager", constructorErr(NewMCPSessionsHandler(config, nil))},
		{"mcp sessions", "store.OAuthProvider", constructorErr(NewMCPSessionsHandler(config, mcpManager))},
		{"mcp sessions", "store.MCPHeadersProvider", constructorErr(NewMCPSessionsHandler(&lib.Config{OAuthProvider: &oauth2.OAuth2Provider{}}, mcpManager))},
		{"mcp sessions", "store.MCPPerUserDiscoveryStore", constructorErr(NewMCPSessionsHandler(withProviders, mcpManager))},
		{"mcp server", "config", constructorErr(NewMCPServerHandler(ctx, nil, nil, nil, nil))},
		{"mcp server", "toolExecutor", constructorErr(NewMCPServerHandler(ctx, config, nil, nil, nil))},
		{"mcp server", "config.LiveStore", constructorErr(NewMCPServerHandler(ctx, config, toolExecutor, nil, nil))},
		{"plugins", "manager", constructorErr(NewPluginsHandler(nil, nil))},
		{"prompts", "manager", constructorErr(NewPromptsHandler(nil, nil))},
		{"provider", "manager", constructorErr(NewProviderHandler(nil, config, client))},
		{"provider", "config", constructorErr(NewProviderHandler(providerManager, nil, client))},
		{"provider", "config.LiveStore", constructorErr(NewProviderHandler(providerManager, config, client))},
		{"provider", "client", constructorErr(NewProviderHandler(providerManager, withLiveStore, nil))},
		{"realtime client secrets", "client", constructorErr(NewRealtimeClientSecretsHandler(nil, config))},
		{"realtime client secrets", "config", constructorErr(NewRealtimeClientSecretsHandler(client, nil))},
		{"relay gateway", "manager", constructorErr(NewRelayGatewayHandler(nil, config, nil))},
		{"relay gateway", "handlerStore", constructorErr(NewRelayGatewayHandler(relayManager, nil, nil))},
		{"routing", "manager", constructorErr(NewRoutingHandler(nil, nil))},
		{"rss feeds", "runtime", constructorErr(NewRSSFeedsHandler(nil, nil))},
		{"session", "live", constructorErr(NewSessionHandler(nil, nil, nil))},
		{"relays", "manager", constructorErr(NewRelaysHandler(nil, config))},
		{"relays", "config", constructorErr(NewRelaysHandler(relayManager, nil))},
		{"relays", "config.ConfigStore", constructorErr(NewRelaysHandler(relayManager, config))},
		{"relays", "live store", constructorErr(NewRelaysHandler(relayManager, &lib.Config{ConfigStore: struct{ configstore.ConfigStore }{}}))},
		{"user limits", "reader", constructorErr(NewUserLimitsHandler(nil))},
		{"virtual mcp", "store", constructorErr(NewVirtualMCPHandler(nil, client, governanceManager, &mockLogger{}))},
		{"virtual mcp", "client", constructorErr(NewVirtualMCPHandler(config, nil, governanceManager, &mockLogger{}))},
		{"virtual mcp", "governanceManager", constructorErr(NewVirtualMCPHandler(config, client, nil, &mockLogger{}))},
		{"virtual mcp", "logger", constructorErr(NewVirtualMCPHandler(config, client, governanceManager, nil))},
		{"skills serving", "config", constructorErr(NewSkillsServingHandler(nil, nil, nil))},
		{"webrtc live", "client", constructorErr(NewWebRTCLiveHandler(nil, config, nil))},
		{"webrtc live", "config", constructorErr(NewWebRTCLiveHandler(client, nil, nil))},
		{"webrtc live", "config.LiveStore", constructorErr(NewWebRTCLiveHandler(client, config, nil))},
		{"ui", "uiContent", constructorErr(NewUIHandler(nil, nil, ""))},
		{"warp", "live store", constructorErr(NewWarpHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, WarpResolvers{}))},
		{"ws realtime", "client", constructorErr(NewWSRealtimeHandler(nil, config, pool))},
		{"ws realtime", "config", constructorErr(NewWSRealtimeHandler(client, nil, pool))},
		{"ws realtime", "pool", constructorErr(NewWSRealtimeHandler(client, config, nil))},
		{"ws realtime", "config.WebSocketConfig", constructorErr(NewWSRealtimeHandler(client, config, pool))},
		{"webhook", "manager", constructorErr(NewWebhookHandler(nil, config, nil))},
		{"webhook", "store", constructorErr(NewWebhookHandler(struct{ WebhookEndpointManager }{}, nil, nil))},
		{"webrtc realtime", "client", constructorErr(NewWebRTCRealtimeHandler(nil, config, nil))},
		{"webrtc realtime", "config", constructorErr(NewWebRTCRealtimeHandler(client, nil, nil))},
		{"websocket", "ctx", constructorErr(NewWebSocketHandler(noContext, nil))},
		{"ws speech session", "client", constructorErr(NewWSSpeechSessionHandler(nil, config, pool))},
		{"ws speech session", "config", constructorErr(NewWSSpeechSessionHandler(client, nil, pool))},
		{"ws speech session", "pool", constructorErr(NewWSSpeechSessionHandler(client, config, nil))},
		{"ws speech session", "config.WebSocketConfig", constructorErr(NewWSSpeechSessionHandler(client, config, pool))},
		{"ws live", "client", constructorErr(NewWSLiveHandler(nil, config, pool))},
		{"ws live", "config", constructorErr(NewWSLiveHandler(client, nil, pool))},
		{"ws live", "pool", constructorErr(NewWSLiveHandler(client, config, nil))},
		{"ws live", "config.WebSocketConfig", constructorErr(NewWSLiveHandler(client, config, pool))},
		{"ws responses", "client", constructorErr(NewWSResponsesHandler(nil, config, pool, noAccess))},
		{"ws responses", "config", constructorErr(NewWSResponsesHandler(client, nil, pool, noAccess))},
		{"ws responses", "pool", constructorErr(NewWSResponsesHandler(client, config, nil, noAccess))},
		{"ws responses", "config.WebSocketConfig", constructorErr(NewWSResponsesHandler(client, config, pool, noAccess))},
		{"ws responses", "config.LiveStore", constructorErr(NewWSResponsesHandler(client, &lib.Config{WebSocketConfig: &schemas.WebSocketConfig{}}, pool, noAccess))},
		{"ws responses", "resolveAccess", constructorErr(NewWSResponsesHandler(client, &lib.Config{WebSocketConfig: &schemas.WebSocketConfig{}, LiveStore: &livestore.Store{}}, pool, nil))},
	} {
		t.Run(tc.handler+"/"+tc.param, func(t *testing.T) {
			require.ErrorIs(t, tc.err, ErrMissingDependency)
			require.EqualError(t, tc.err, MissingDependency(tc.handler, tc.param).Error())
		})
	}
}

// TestClientSettingsReadersRefuseAStoreWithoutThem checks that everything here that reads the client
// settings on a request refuses a live store holding none, so its reads need no nil check.
func TestClientSettingsReadersRefuseAStoreWithoutThem(t *testing.T) {
	live := livestoretest.New(t)
	manager := struct{ GovernanceManager }{}
	require.ErrorIs(t, constructorErr(NewGovernanceHandler(manager, nil, live, nil, nil, nil, nil)), livestore.ErrNoClientSettings)
	require.ErrorIs(t, constructorErr(NewSessionHandler(nil, nil, live)), livestore.ErrNoClientSettings)
	require.ErrorIs(t, constructorErr(NewVirtualKeyRotator(nil, manager, live)), livestore.ErrNoClientSettings)
	require.ErrorIs(t, constructorErr(NewVirtualKeyRotator(nil, manager, nil)), livestore.ErrNoLiveStore)
}
