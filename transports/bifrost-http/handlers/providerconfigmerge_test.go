package handlers

import (
	"encoding/json"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// PUT /api/providers/{provider} is a partial update, not a full replace. A client that
// predates a nested config block omits it, and erasing saved settings on an unrelated
// update is data loss the caller never asked for. Omission means "leave this alone";
// an explicit null is the request that clears a block, and stays supported so a block
// added by mistake can still be removed through the API.
func decodeUpdate(t *testing.T, body string) (*providerUpdatePayload, map[string]json.RawMessage) {
	t.Helper()
	var payload providerUpdatePayload
	require.NoError(t, sonic.Unmarshal([]byte(body), &payload))
	var fields map[string]json.RawMessage
	require.NoError(t, sonic.Unmarshal([]byte(body), &fields))
	return &payload, fields
}

func savedConfig() configstore.ProviderConfig {
	return configstore.ProviderConfig{
		ProxyConfig:          &schemas.ProxyConfig{Type: schemas.HTTPProxy},
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic},
		OpenAIConfig:         &schemas.OpenAIConfig{DisableStore: true},
		PromptCache:          &schemas.PromptCacheConfig{AutoInject: true, TTL: schemas.Ptr("1h")},
		InjectedTools: []schemas.InjectedTool{
			{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
		},
		Passthrough: &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{{Methods: []string{"POST"}, Path: "/v1/chat/completions"}}},
	}
}

func TestApplyProviderConfigUpdates_OmittedBlocksArePreserved(t *testing.T) {
	config := savedConfig()
	// The shape an older client sends: it knows nothing of these blocks.
	payload, fields := decodeUpdate(t, `{"network_config":{},"concurrency_and_buffer_size":{"concurrency":1,"buffer_size":2}}`)

	applyProviderConfigUpdates(&config, payload, fields)

	assert.NotNil(t, config.ProxyConfig, "an omitted proxy_config must survive an unrelated update")
	assert.NotNil(t, config.CustomProviderConfig, "an omitted custom_provider_config must survive")
	assert.NotNil(t, config.OpenAIConfig, "an omitted openai_config must survive")
	require.NotNil(t, config.PromptCache, "an omitted prompt_cache must survive")
	assert.True(t, config.PromptCache.AutoInject)
	require.NotNil(t, config.PromptCache.TTL)
	assert.Equal(t, "1h", *config.PromptCache.TTL)
	require.NotNil(t, config.InjectedTools, "an omitted injected_tools must survive")
	assert.Equal(t, "tavily", config.InjectedTools[0].MCPClientName)
	require.NotNil(t, config.Passthrough, "an omitted passthrough must survive")
	assert.Equal(t, "/v1/chat/completions", config.Passthrough.AllowedRoutes[0].Path)
}

func TestApplyProviderConfigUpdates_ExplicitNullClears(t *testing.T) {
	config := savedConfig()
	payload, fields := decodeUpdate(t, `{"proxy_config":null,"custom_provider_config":null,"openai_config":null,"prompt_cache":null,"injected_tools":null,"passthrough":null}`)

	applyProviderConfigUpdates(&config, payload, fields)

	assert.Nil(t, config.ProxyConfig, "an explicit null is how a block is cleared")
	assert.Nil(t, config.CustomProviderConfig)
	assert.Nil(t, config.OpenAIConfig)
	assert.Nil(t, config.PromptCache)
	assert.Nil(t, config.InjectedTools)
	assert.Nil(t, config.Passthrough, "null returns passthrough to the provider default")
}

func TestApplyProviderConfigUpdates_PresentBlocksAreReplaced(t *testing.T) {
	config := savedConfig()
	payload, fields := decodeUpdate(t, `{"prompt_cache":{"auto_inject":false}}`)

	applyProviderConfigUpdates(&config, payload, fields)

	require.NotNil(t, config.PromptCache)
	assert.False(t, config.PromptCache.AutoInject, "a supplied block replaces the saved one wholesale")
	assert.Nil(t, config.PromptCache.TTL, "replacement is not a field-level merge")
	assert.NotNil(t, config.ProxyConfig, "the blocks this request did not mention are untouched")
}

// Labels follow the nested-block rule: omitted keeps them, a supplied map or list replaces
// them as a whole, and {} / [] / null clears them.
func TestApplyProviderConfigUpdates_Labels(t *testing.T) {
	saved := func() configstore.ProviderConfig {
		return configstore.ProviderConfig{Metadata: map[string]string{"owner": "team-a"}, Tags: []string{"prod"}}
	}
	cases := []struct {
		name         string
		body         string
		wantMetadata map[string]string
		wantTags     []string
	}{
		{name: "omitted", body: `{"network_config":{}}`, wantMetadata: map[string]string{"owner": "team-a"}, wantTags: []string{"prod"}},
		{name: "replaced", body: `{"metadata":{"region":"eu"},"tags":["staging"]}`, wantMetadata: map[string]string{"region": "eu"}, wantTags: []string{"staging"}},
		{name: "only tags carried", body: `{"tags":["staging"]}`, wantMetadata: map[string]string{"owner": "team-a"}, wantTags: []string{"staging"}},
		{name: "cleared with empty values", body: `{"metadata":{},"tags":[]}`},
		{name: "cleared with null", body: `{"metadata":null,"tags":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := saved()
			payload, fields := decodeUpdate(t, tc.body)
			applyProviderConfigUpdates(&config, payload, fields)
			if tc.wantMetadata == nil {
				assert.Empty(t, config.Metadata)
			} else {
				assert.Equal(t, tc.wantMetadata, config.Metadata)
			}
			if tc.wantTags == nil {
				assert.Empty(t, config.Tags)
			} else {
				assert.Equal(t, tc.wantTags, config.Tags)
			}
		})
	}
}

func TestApplyProviderConfigUpdates_InjectedToolsReplaced(t *testing.T) {
	config := savedConfig()
	payload, fields := decodeUpdate(t, `{"injected_tools":[{"name":"web_search","mcp_client_name":"exa","tool_name":"web_search_exa"},{"name":"read_page","mcp_client_name":"exa","tool_name":"crawl"}]}`)

	applyProviderConfigUpdates(&config, payload, fields)

	assert.Equal(t, []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "exa", ToolName: "web_search_exa"},
		{Name: "read_page", MCPClientName: "exa", ToolName: "crawl"},
	}, config.InjectedTools, "the list is replaced whole, in order")
	assert.NotNil(t, config.PromptCache, "the blocks this request did not mention are untouched")
}

// An empty allowed_routes is not the same as no policy: [] forwards nothing, while a
// cleared policy forwards every route. The update must keep that distinction.
func TestApplyProviderConfigUpdates_OnClientDisconnect(t *testing.T) {
	config := savedConfig()
	payload, fields := decodeUpdate(t, `{"on_client_disconnect":{"unary":"complete_if_billed"}}`)
	applyProviderConfigUpdates(&config, payload, fields)
	assert.Equal(t, &schemas.ClientDisconnectPolicy{Unary: schemas.ClientDisconnectCompleteIfBilled}, config.OnClientDisconnect)

	payload, fields = decodeUpdate(t, `{"passthrough":{"allowed_routes":[]}}`)
	applyProviderConfigUpdates(&config, payload, fields)
	assert.NotNil(t, config.OnClientDisconnect, "an update that does not mention it leaves it in place")

	payload, fields = decodeUpdate(t, `{"on_client_disconnect":null}`)
	applyProviderConfigUpdates(&config, payload, fields)
	assert.Nil(t, config.OnClientDisconnect, "null clears it back to cancel")
}

func TestApplyProviderConfigUpdates_PassthroughReplaced(t *testing.T) {
	config := savedConfig()
	payload, fields := decodeUpdate(t, `{"passthrough":{"allowed_routes":[{"methods":["GET"],"path":"/v1/files/*"}]}}`)

	applyProviderConfigUpdates(&config, payload, fields)

	assert.Equal(t, &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{"GET"}, Path: "/v1/files/*"},
	}}, config.Passthrough, "the policy is replaced whole")
	assert.NotNil(t, config.InjectedTools, "the blocks this request did not mention are untouched")

	payload, fields = decodeUpdate(t, `{"passthrough":{"allowed_routes":[]}}`)
	applyProviderConfigUpdates(&config, payload, fields)
	require.NotNil(t, config.Passthrough, "an empty allowlist is a policy that forwards nothing")
	assert.Empty(t, config.Passthrough.AllowedRoutes)
}
