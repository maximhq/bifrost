package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the seam between provider config and the injector: the dispatch
// helpers in bifrost.go that decide whether an attempt gets breakpoints, and - more
// importantly - guarantee that deciding so never writes back onto the shared request.
//
// The injector's own behaviour is covered in core/providers/utils/promptcache_test.go.
// What can only be tested here is fallback isolation, because req.BifrostRequest
// outlives a single attempt.

// TestPrepareResponsesAdditionalTools preserves embedded local MCP declarations and their call identities across providers.
func TestPrepareResponsesAdditionalTools(test *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var incoming openai.OpenAIResponsesRequest
	require.NoError(test, schemas.Unmarshal([]byte(`{
		"model":"anthropic/claude-sonnet-4-5",
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","tools":[{"type":"function","name":"shell","parameters":{"type":"object","properties":{}}}]},
				{"type":"namespace","name":"mcp__local","tools":[
					{"type":"function","name":"read","description":"Read a local note","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}},
					{"type":"function","name":"search","parameters":{"type":"object","properties":{}}},
					{"type":"function","name":"list","parameters":{"type":"object","properties":{}}},
					{"type":"function","name":"write","parameters":{"type":"object","properties":{}}}
				]}
			]},
			{"type":"message","role":"user","content":"Read the note"}
		]
	}`), &incoming))
	request := incoming.ToBifrostResponsesRequest(ctx)
	before, err := schemas.Marshal(request)
	require.NoError(test, err)

	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, request)
	require.Nil(test, bifrostErr)
	require.NotNil(test, prepared.Params)
	require.Len(test, prepared.Params.Tools, 5)
	assert.Equal(test, "shell", *prepared.Params.Tools[0].Name)
	assert.Equal(test, "mcp__local__read", *prepared.Params.Tools[1].Name)
	require.Len(test, prepared.Input, 1)

	wire, err := anthropic.ToAnthropicResponsesRequest(ctx, prepared)
	require.NoError(test, err)
	require.Len(test, wire.Tools, 5)
	encoded, err := schemas.Marshal(wire)
	require.NoError(test, err)
	assert.Contains(test, string(encoded), "\"name\":\"mcp__local__read\"")
	assert.Contains(test, string(encoded), "\"path\":{\"type\":\"string\"}")
	assert.NotContains(test, string(encoded), "additional_tools")
	assert.NotContains(test, string(encoded), "\"messages\":null")

	for _, eventType := range []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeOutputItemAdded,
		schemas.ResponsesStreamResponseTypeOutputItemDone,
	} {
		response := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: eventType,
			Item: &schemas.ResponsesMessage{
				Type: new(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Name: new("mcp__local__read"), CallID: new("call_local"), Arguments: new("{\"path\":\"note\"}"),
				},
			},
		}}
		passthrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return r, e
		}
		providerUtils.WrapResponsesToolRestorePostHookRunner(passthrough, prepared)(nil, response, nil)
		assert.Equal(test, "read", *response.ResponsesStreamResponse.Item.Name)
		assert.Equal(test, "mcp__local", *response.ResponsesStreamResponse.Item.Namespace)
		assert.Equal(test, "call_local", *response.ResponsesStreamResponse.Item.CallID)
	}

	after, err := schemas.Marshal(request)
	require.NoError(test, err)
	assert.JSONEq(test, string(before), string(after))
	native, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.OpenAI}, schemas.Key{}, request)
	require.Nil(test, bifrostErr)
	assert.Same(test, request, native)
	assert.Nil(test, native.NamespaceToolAliases)
}

// codexClientToolSearchRequest is a Codex turn after one client-run tool search: the
// search call, the tools Codex returned for it (an MCP namespace), and a call to one of
// them. Codex keeps the deferred tools on its side, so they appear only in the output.
const codexClientToolSearchRequest = `{
	"model":"%s",
	"input":[
		{"type":"message","role":"user","content":"File a Linear issue for the flaky test"},
		{"type":"tool_search_call","execution":"client","call_id":"call_ts_1","status":"completed","arguments":{"query":"linear issue"}},
		{"type":"tool_search_output","execution":"client","call_id":"call_ts_1","status":"completed","tools":[
			{"type":"namespace","name":"mcp__linear","description":"Linear MCP server","tools":[
				{"type":"function","name":"create_issue","description":"Create an issue","parameters":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]},"defer_loading":true}
			]}
		]},
		{"type":"function_call","namespace":"mcp__linear","name":"create_issue","call_id":"call_2","arguments":"{\"title\":\"flaky test\"}"},
		{"type":"function_call_output","call_id":"call_2","output":"created LIN-1"}
	],
	"tools":[
		{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
		{"type":"function","name":"shell","parameters":{"type":"object","properties":{}}}
	]
}`

// TestPrepareResponsesCodexClientToolSearchForClaude pins Codex's client-run tool search
// on Claude (Anthropic and Bedrock InvokeModel). The search must stay the caller's: a
// plain tool_search function, never Anthropic's server bm25 search, which can only see
// tools already in the request. The search history becomes tool_use / tool_result with
// tool_reference blocks, and the tools Codex returned are declared deferred under their
// flattened names so the references and the later call resolve.
func TestPrepareResponsesCodexClientToolSearchForClaude(test *testing.T) {
	for _, testCase := range []struct {
		provider schemas.ModelProvider
		model    string
	}{
		{provider: schemas.Anthropic, model: "claude-sonnet-4-6"},
		{provider: schemas.Bedrock, model: "global.anthropic.claude-sonnet-4-6"},
	} {
		test.Run(string(testCase.provider), func(test *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var incoming openai.OpenAIResponsesRequest
			require.NoError(test, schemas.Unmarshal([]byte(fmt.Sprintf(codexClientToolSearchRequest, testCase.model)), &incoming))
			request := incoming.ToBifrostResponsesRequest(ctx)
			request.Provider = testCase.provider
			request.Model = testCase.model
			before, err := schemas.Marshal(request)
			require.NoError(test, err)

			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: testCase.provider}, schemas.Key{}, request)
			require.Nil(test, bifrostErr)
			body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, prepared, anthropic.AnthropicRequestBuildConfig{
				Provider: testCase.provider, Model: testCase.model, ValidateTools: true,
			})
			require.Nil(test, bifrostErr)
			wire := string(body)

			var search, loaded map[string]any
			for _, tool := range providerUtils.GetJSONField(body, "tools").Array() {
				assert.False(test, strings.HasPrefix(tool.Get("type").String(), "tool_search_tool_"),
					"a client-run tool_search must not become Anthropic's server search: %s", wire)
				switch tool.Get("name").String() {
				case "tool_search":
					search, _ = tool.Value().(map[string]any)
				case "mcp__linear__create_issue":
					loaded, _ = tool.Value().(map[string]any)
				}
			}
			require.NotNil(test, search, "tool_search function missing: %s", wire)
			assert.Equal(test, "Search the deferred tools", search["description"])
			assert.Contains(test, providerUtils.GetJSONField(body, "tools.#(name==\"tool_search\").input_schema.properties").Raw, "query")
			require.NotNil(test, loaded, "the tool Codex loaded must be declared: %s", wire)
			assert.Equal(test, true, loaded["defer_loading"], wire)

			messages := providerUtils.GetJSONField(body, "messages").Array()
			use := providerUtils.GetJSONField(body, `messages.#.content.#(type=="tool_use")#`).Raw
			assert.Contains(test, use, `"id":"call_ts_1"`, wire)
			assert.Contains(test, use, `"name":"tool_search"`, wire)
			assert.Contains(test, use, `"query":"linear issue"`, wire)
			assert.Contains(test, use, `"name":"mcp__linear__create_issue"`, "the later call must use the flattened name: %s", wire)
			var result string
			for _, message := range messages {
				for _, block := range message.Get("content").Array() {
					if block.Get("type").String() == "tool_result" && block.Get("tool_use_id").String() == "call_ts_1" {
						result = block.Raw
					}
				}
			}
			require.NotEmpty(test, result, "tool_search_output was dropped: %s", wire)
			assert.Contains(test, result, `{"type":"tool_reference","tool_name":"mcp__linear__create_issue"}`, wire)
			if testCase.provider == schemas.Bedrock {
				// InvokeModel takes betas in the body; defer_loading and tool_reference need this one.
				assert.Contains(test, providerUtils.GetJSONField(body, "anthropic_beta").Raw, anthropic.AnthropicToolSearchBetaHeader, wire)
			}

			after, err := schemas.Marshal(request)
			require.NoError(test, err)
			assert.JSONEq(test, string(before), string(after), "the shared request was mutated")
		})
	}
}

// A tool_choice that names a tool only a client tool search loaded resolves: the hoist
// declares the tool before namespace flattening, so the bare name is re-aliased to the
// flat name it goes upstream under. The provider harness forces turn 2 this way.
func TestPrepareResponsesCodexClientToolSearchForcedLoadedTool(test *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	raw, err := providerUtils.SetRawJSONField([]byte(fmt.Sprintf(codexClientToolSearchRequest, "claude-sonnet-4-6")),
		"tool_choice", []byte(`{"type":"function","name":"create_issue"}`))
	require.NoError(test, err)
	var incoming openai.OpenAIResponsesRequest
	require.NoError(test, schemas.Unmarshal(raw, &incoming))
	request := incoming.ToBifrostResponsesRequest(ctx)
	request.Provider = schemas.Anthropic
	request.Model = "claude-sonnet-4-6"

	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, request)
	require.Nil(test, bifrostErr)
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, prepared, anthropic.AnthropicRequestBuildConfig{
		Provider: schemas.Anthropic, Model: "claude-sonnet-4-6", ValidateTools: true,
	})
	require.Nil(test, bifrostErr)
	assert.JSONEq(test, `{"type":"tool","name":"mcp__linear__create_issue"}`, providerUtils.GetJSONField(body, "tool_choice").Raw, string(body))
}

// TestPrepareResponsesClientToolSearchForGeminiGenerateContent pins a client tool search on
// Gemini's generateContent, which has no tool search: the tools the search loaded, a namespace
// here, are declared before namespaces are flattened, so the model can call them under the same
// flat names the rest of the request uses and the call is restored to its namespace. A Gemini
// turn on the Interactions API is left alone, since Google loads the tools from the result.
func TestPrepareResponsesClientToolSearchForGeminiGenerateContent(test *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var incoming openai.OpenAIResponsesRequest
	require.NoError(test, schemas.Unmarshal([]byte(fmt.Sprintf(codexClientToolSearchRequest, "gemini-2.5-flash")), &incoming))
	request := incoming.ToBifrostResponsesRequest(ctx)
	request.Provider = schemas.Gemini
	request.Model = "gemini-2.5-flash"
	before, err := schemas.Marshal(request)
	require.NoError(test, err)

	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Gemini}, schemas.Key{}, request)
	require.Nil(test, bifrostErr)
	native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
	require.NoError(test, err)
	body, err := schemas.Marshal(native)
	require.NoError(test, err)
	wire := string(body)
	declared := providerUtils.GetJSONField(body, "tools.#.functionDeclarations|@flatten|#.name").Raw
	assert.Contains(test, declared, `"tool_search"`, wire)
	assert.Contains(test, declared, `"mcp__linear__create_issue"`, "the namespace member the search loaded is declared under its flat name: %s", wire)
	assert.Contains(test, providerUtils.GetJSONField(body, `contents.#.parts|@flatten|#.functionCall.name`).Raw, `"mcp__linear__create_issue"`,
		"the later call uses the same flat name: %s", wire)
	require.NotNil(test, prepared.NamespaceToolAliases)
	assert.Equal(test, "mcp__linear", prepared.NamespaceToolAliases["mcp__linear__create_issue"].Namespace)

	after, err := schemas.Marshal(request)
	require.NoError(test, err)
	assert.JSONEq(test, string(before), string(after), "the shared request was mutated")

	interactions := *request
	params := *request.Params
	params.PreviousResponseID = schemas.Ptr("v1_prev")
	interactions.Params = &params
	hoisted, bifrostErr := hoistClientToolSearchOutputTools(ctx, &interactions)
	require.Nil(test, bifrostErr)
	assert.Same(test, &interactions, hoisted, "an Interactions turn keeps Google's own loading")
}

// TestPrepareResponsesClientToolSearchWithholdsDeferredToolsOnGenerateContent pins deferred tools on
// generateContent, which has no tool search of its own: only the tools a client search loaded are
// declared, so a large deferred catalog never counts toward Gemini's 512-declaration limit.
func TestPrepareResponsesClientToolSearchWithholdsDeferredToolsOnGenerateContent(test *testing.T) {
	const tools = `[
		{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
		{"type":"function","name":"shell","parameters":{"type":"object","properties":{}}},
		{"type":"function","name":"lookup","defer_loading":true,"parameters":{"type":"object","properties":{}}},
		{"type":"namespace","name":"mcp__big","description":"Big MCP server","tools":[
			{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{"current":{"type":"string"}}}},
			{"type":"function","name":"beta","defer_loading":true,"parameters":{"type":"object","properties":{}}}
		]}
	]`
	const searched = `,
		{"type":"tool_search_call","execution":"client","call_id":"call_ts_1","status":"completed","arguments":{"query":"alpha"}},
		{"type":"tool_search_output","execution":"client","call_id":"call_ts_1","status":"completed","tools":[
			{"type":"namespace","name":"mcp__big","description":"Big MCP server","tools":[
				{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{"stale":{"type":"string"}}}}
			]}
		]}`
	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		for _, testCase := range []struct {
			name, history string
			want          []string
		}{
			{name: "first turn", want: []string{"tool_search", "shell"}},
			{name: "after a search", history: searched, want: []string{"tool_search", "shell", "mcp__big__alpha"}},
		} {
			test.Run(string(provider)+"/"+testCase.name, func(test *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				var incoming openai.OpenAIResponsesRequest
				require.NoError(test, schemas.Unmarshal([]byte(`{"model":"gemini-2.5-flash","input":[{"type":"message","role":"user","content":"Use the alpha tool"}`+testCase.history+`],"tools":`+tools+`}`), &incoming))
				request := incoming.ToBifrostResponsesRequest(ctx)
				request.Provider = provider
				request.Model = "gemini-2.5-flash"
				before, err := schemas.Marshal(request)
				require.NoError(test, err)

				prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: provider}, schemas.Key{}, request)
				require.Nil(test, bifrostErr)
				native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
				require.NoError(test, err)
				body, err := schemas.Marshal(native)
				require.NoError(test, err)
				var declared []string
				require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(body, "tools.#.functionDeclarations|@flatten|#.name").Raw), &declared))
				assert.ElementsMatch(test, testCase.want, declared, string(body))
				if testCase.history != "" {
					alpha := providerUtils.GetJSONField(body, `tools.#.functionDeclarations|@flatten|#(name=="mcp__big__alpha").parametersJsonSchema.properties`)
					assert.True(test, alpha.Get("current").Exists(), "the request's current definition of a loaded tool wins over the search history: %s", alpha.Raw)
				}

				after, err := schemas.Marshal(request)
				require.NoError(test, err)
				assert.JSONEq(test, string(before), string(after), "the shared request was mutated")
			})
		}
	}
}

// TestWithoutDeferredToolsKeysNamespacesApartFromFunctions pins that loading a namespace never
// marks a deferred top-level function of the same name as loaded, while a whole deferred
// namespace the search loaded is still kept.
func TestWithoutDeferredToolsKeysNamespacesApartFromFunctions(test *testing.T) {
	var tools, loaded []schemas.ResponsesTool
	require.NoError(test, schemas.Unmarshal([]byte(`[
		{"type":"function","name":"lookup","defer_loading":true},
		{"type":"namespace","name":"lookup","tools":[{"type":"function","name":"alpha","defer_loading":true}]},
		{"type":"namespace","name":"beta","defer_loading":true,"tools":[{"type":"function","name":"gamma"}]}
	]`), &tools))
	require.NoError(test, schemas.Unmarshal([]byte(`[
		{"type":"namespace","name":"lookup","tools":[{"type":"function","name":"alpha"}]},
		{"type":"namespace","name":"beta","tools":[{"type":"function","name":"gamma"}]}
	]`), &loaded))
	request := &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-2.5-flash", Params: &schemas.ResponsesParameters{Tools: tools}}
	var kept []string
	for _, tool := range withoutDeferredTools(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), request, loaded) {
		kept = append(kept, string(tool.Type)+":"+*tool.Name)
	}
	assert.ElementsMatch(test, []string{"namespace:lookup", "namespace:beta"}, kept, "the unloaded top-level function lookup is withheld")
}

// TestWithoutDeferredToolsHonorsMemberDeferLoadingOverride pins that a member's own defer_loading
// wins over its namespace's, as schemas.IsDeferredNamespaceMember defines: an explicit false keeps
// the member of a deferred namespace, an unset value inherits the namespace's, and an explicit
// true is withheld.
func TestWithoutDeferredToolsHonorsMemberDeferLoadingOverride(test *testing.T) {
	var tools []schemas.ResponsesTool
	require.NoError(test, schemas.Unmarshal([]byte(`[
		{"type":"namespace","name":"mcp__big","defer_loading":true,"tools":[
			{"type":"function","name":"eager","defer_loading":false},
			{"type":"function","name":"inherits"},
			{"type":"function","name":"lazy","defer_loading":true}
		]}
	]`), &tools))
	request := &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-2.5-flash", Params: &schemas.ResponsesParameters{Tools: tools}}
	out := withoutDeferredTools(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), request, nil)
	require.Len(test, out, 1, "the namespace stays because one member is not deferred")
	var kept []string
	for _, member := range out[0].ResponsesToolNamespace.Tools {
		kept = append(kept, *member.Name)
	}
	assert.Equal(test, []string{"eager"}, kept, "defer_loading:false keeps the member; unset inherits the deferred namespace")
	assert.Len(test, tools[0].ResponsesToolNamespace.Tools, 3, "the shared namespace was mutated")
}

// TestPrepareResponsesClientToolSearchKeepsLoadedMembersOfDeferredDefaultNamespace pins a deferred
// "functions" namespace whose member a search returned by its bare name: the member keeps the
// request's current definition, and its unsearched sibling stays withheld.
func TestPrepareResponsesClientToolSearchKeepsLoadedMembersOfDeferredDefaultNamespace(test *testing.T) {
	const body = `{"model":"gemini-2.5-flash","input":[
		{"type":"message","role":"user","content":"Use alpha"},
		{"type":"tool_search_call","execution":"client","call_id":"call_ts_1","status":"completed","arguments":{"query":"alpha"}},
		{"type":"tool_search_output","execution":"client","call_id":"call_ts_1","status":"completed","tools":[
			{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}}
		]}
	],"tools":[
		{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
		{"type":"namespace","name":"functions","defer_loading":true,"tools":[
			{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{"location":{"type":"string"}}}},
			{"type":"function","name":"beta","defer_loading":true,"parameters":{"type":"object","properties":{}}}
		]}
	]}`
	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		test.Run(string(provider), func(test *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var incoming openai.OpenAIResponsesRequest
			require.NoError(test, schemas.Unmarshal([]byte(body), &incoming))
			request := incoming.ToBifrostResponsesRequest(ctx)
			request.Provider = provider
			request.Model = "gemini-2.5-flash"
			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: provider}, schemas.Key{}, request)
			require.Nil(test, bifrostErr)
			native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
			require.NoError(test, err)
			wire, err := schemas.Marshal(native)
			require.NoError(test, err)
			var declared []string
			require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(wire, "tools.#.functionDeclarations|@flatten|#.name").Raw), &declared))
			assert.ElementsMatch(test, []string{"tool_search", "alpha"}, declared, string(wire))
			alpha := providerUtils.GetJSONField(wire, `tools.#.functionDeclarations|@flatten|#(name=="alpha").parametersJsonSchema.properties`)
			assert.True(test, alpha.Get("location").Exists(), "the request's current definition of alpha wins over the search history: %s", alpha.Raw)
		})
	}
}

// TestPrepareResponsesClientToolSearchKeepsChosenDeferredTools pins a tool_choice that names a deferred
// tool no search has loaded: it stays declared, so Gemini accepts the forced choice.
func TestPrepareResponsesClientToolSearchKeepsChosenDeferredTools(test *testing.T) {
	const body = `{"model":"gemini-2.5-flash","input":[{"type":"message","role":"user","content":"What is the weather in Paris?"}],
		"tools":[
			{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
			{"type":"function","name":"get_weather","defer_loading":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}},
			{"type":"function","name":"get_forecast","defer_loading":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}}
		],
		"tool_choice":{"type":"function","name":"get_weather"}}`
	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		test.Run(string(provider), func(test *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var incoming openai.OpenAIResponsesRequest
			require.NoError(test, schemas.Unmarshal([]byte(body), &incoming))
			request := incoming.ToBifrostResponsesRequest(ctx)
			request.Provider = provider
			request.Model = "gemini-2.5-flash"
			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: provider}, schemas.Key{}, request)
			require.Nil(test, bifrostErr)
			native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
			require.NoError(test, err)
			wire, err := schemas.Marshal(native)
			require.NoError(test, err)
			var declared []string
			require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(wire, "tools.#.functionDeclarations|@flatten|#.name").Raw), &declared))
			assert.ElementsMatch(test, []string{"tool_search", "get_weather"}, declared, "the chosen deferred tool is declared and its unchosen sibling withheld: %s", wire)
		})
	}
}

// TestPrepareResponsesClientToolSearchKeepsChosenNamespacedDeferredTools pins a tool_choice naming a
// deferred namespace member, by its flattened alias or its bare name: the member stays declared under the
// alias the choice is rewritten to, and its unchosen sibling is withheld.
func TestPrepareResponsesClientToolSearchKeepsChosenNamespacedDeferredTools(test *testing.T) {
	const body = `{"model":"gemini-2.5-flash","input":[{"type":"message","role":"user","content":"Run alpha"}],
		"tools":[
			{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
			{"type":"namespace","name":"mcp__big","description":"Big MCP server","tools":[
				{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{}}},
				{"type":"function","name":"beta","defer_loading":true,"parameters":{"type":"object","properties":{}}}
			]}
		],
		"tool_choice":{"type":"function","name":"%s"}}`
	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		for _, choice := range []string{"mcp__big__alpha", "alpha"} {
			test.Run(string(provider)+"/"+choice, func(test *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				var incoming openai.OpenAIResponsesRequest
				require.NoError(test, schemas.Unmarshal([]byte(fmt.Sprintf(body, choice)), &incoming))
				request := incoming.ToBifrostResponsesRequest(ctx)
				request.Provider = provider
				request.Model = "gemini-2.5-flash"
				prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: provider}, schemas.Key{}, request)
				require.Nil(test, bifrostErr)
				native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
				require.NoError(test, err)
				wire, err := schemas.Marshal(native)
				require.NoError(test, err)
				var declared, allowed []string
				require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(wire, "tools.#.functionDeclarations|@flatten|#.name").Raw), &declared))
				require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(wire, "toolConfig.functionCallingConfig.allowedFunctionNames").Raw), &allowed))
				assert.ElementsMatch(test, []string{"tool_search", "mcp__big__alpha"}, declared, "the chosen member is declared and its sibling withheld: %s", wire)
				assert.Equal(test, []string{"mcp__big__alpha"}, allowed, string(wire))
			})
		}
	}
}

// TestPrepareResponsesClientToolSearchChosenTopLevelToolWinsOverNamespaces pins tool_choice precedence: a bare
// name that names a top-level tool keeps only that tool, as realiasToolChoice resolves it, not the namespace
// members that share the name. A bare name that only a namespace member has still keeps that member.
func TestPrepareResponsesClientToolSearchChosenTopLevelToolWinsOverNamespaces(test *testing.T) {
	const tools = `[
		{"type":"tool_search","execution":"client","description":"Search the deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
		{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{}}},
		{"type":"namespace","name":"ns1","tools":[{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{}}}]},
		{"type":"namespace","name":"ns2","tools":[{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{}}},
			{"type":"function","name":"gamma","defer_loading":true,"parameters":{"type":"object","properties":{}}}]},
		{"type":"namespace","name":"ns3","tools":[{"type":"function","name":"alpha","defer_loading":true,"parameters":{"type":"object","properties":{}}}]}
	]`
	for _, testCase := range []struct {
		choice string
		want   []string
	}{
		{choice: "alpha", want: []string{"tool_search", "alpha"}},
		{choice: "gamma", want: []string{"tool_search", "ns2__gamma"}},
	} {
		for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
			test.Run(string(provider)+"/"+testCase.choice, func(test *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				var incoming openai.OpenAIResponsesRequest
				require.NoError(test, schemas.Unmarshal([]byte(`{"model":"gemini-2.5-flash","input":[{"type":"message","role":"user","content":"Run it"}],"tools":`+tools+`,"tool_choice":{"type":"function","name":"`+testCase.choice+`"}}`), &incoming))
				request := incoming.ToBifrostResponsesRequest(ctx)
				request.Provider = provider
				request.Model = "gemini-2.5-flash"
				prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: provider}, schemas.Key{}, request)
				require.Nil(test, bifrostErr)
				native, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
				require.NoError(test, err)
				wire, err := schemas.Marshal(native)
				require.NoError(test, err)
				var declared []string
				require.NoError(test, schemas.Unmarshal([]byte(providerUtils.GetJSONField(wire, "tools.#.functionDeclarations|@flatten|#.name").Raw), &declared))
				assert.ElementsMatch(test, testCase.want, declared, string(wire))
			})
		}
	}
}

// TestPrepareResponsesRequest_FlattensNamespacesASearchLoaded pins a namespace a client search loaded on the
// Interactions API, where Google loads the tools from the search's result: the result lists flat functions, history
// calls use the same names, and the aliases restore what the model calls. A search that loaded none is untouched.
func TestPrepareResponsesRequest_FlattensNamespacesASearchLoaded(t *testing.T) {
	request := func(tools string) *schemas.BifrostResponsesRequest {
		var req schemas.BifrostResponsesRequest
		require.NoError(t, schemas.Unmarshal([]byte(`{"model":"gemini-3.8-flash","provider":"gemini","input":[
			{"type":"tool_search_call","call_id":"c","execution":"client","arguments":{"query":"fx"},"status":"completed"},
			{"type":"tool_search_output","call_id":"c","execution":"client","status":"completed","tools":`+tools+`},
			{"type":"function_call","call_id":"d","namespace":"fx","name":"convert_currency","arguments":"{}"},
			{"type":"function_call_output","call_id":"d","output":"1"}]}`), &req))
		req.Provider = schemas.Gemini
		req.Params = &schemas.ResponsesParameters{PreviousResponseID: schemas.Ptr("v1_p"), Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)}}}}
		return &req
	}
	prepare := func(req *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
		before, err := schemas.Marshal(req)
		require.NoError(t, err)
		out, bifrostErr := prepareResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ProviderConfig{}, stubProvider{key: schemas.Gemini}, schemas.Key{}, req)
		require.Nil(t, bifrostErr)
		after, err := schemas.Marshal(req)
		require.NoError(t, err)
		assert.JSONEq(t, string(before), string(after), "the shared request was mutated")
		return out
	}
	const fx = `{"type":"namespace","name":"fx","description":"Money.","tools":[{"type":"function","name":"convert_currency","description":"Convert.","parameters":{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"string"}}}}]}`
	out := prepare(request(`[` + fx + `,{"type":"namespace","name":"functions","tools":[{"type":"function","name":"wait"}]},{"type":"function","name":"plain"}]`))
	native, err := gemini.ToGeminiInteractionsRequest(out)
	require.NoError(t, err)
	body, err := schemas.Marshal(native)
	require.NoError(t, err)
	result := providerUtils.GetJSONField(body, `input.#(type=="function_result").result`)
	assert.Equal(t, `["fx__convert_currency","wait","plain"]`, result.Get("#.name").Raw, string(body))
	assert.Equal(t, `["function","function","function"]`, result.Get("#.type").Raw)
	assert.Equal(t, "Money.\n\nConvert.", result.Get("0.description").String())
	assert.Contains(t, result.Raw, `"properties":{"b":{"type":"string"},"a":{"type":"string"}}`, "schema order is kept")
	assert.Contains(t, providerUtils.GetJSONField(body, `input.#(type=="function_call")#.name`).Raw, "fx__convert_currency")
	assert.Equal(t, schemas.NamespaceToolAlias{Namespace: "fx", Name: "convert_currency"}, out.NamespaceToolAliases["fx__convert_currency"])

	plain := request(`[{"type":"function","name":"plain"}]`)
	assert.Nil(t, prepare(plain).NamespaceToolAliases)

	// A choice names a loaded function as the caller knows it, and follows its flat name.
	const other = `{"type":"namespace","name":"bank","tools":[{"type":"function","name":"convert_currency"}]}`
	for name, tc := range map[string]struct {
		loaded, choice, want string
		refused              bool
	}{
		"forced":                      {`[` + fx + `]`, `{"type":"function","name":"convert_currency"}`, "fx__convert_currency", false},
		"allowed":                     {`[` + fx + `]`, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"convert_currency"}]}`, "fx__convert_currency", false},
		"already flat":                {`[` + fx + `]`, `{"type":"function","name":"fx__convert_currency"}`, "fx__convert_currency", false},
		"unknown":                     {`[` + fx + `]`, `{"type":"function","name":"other"}`, "other", false},
		"a loaded top-level function": {`[` + fx + `,{"type":"function","name":"convert_currency"}]`, `{"type":"function","name":"convert_currency"}`, "convert_currency", false},
		"a default namespace member":  {`[` + fx + `,{"type":"namespace","name":"functions","tools":[{"type":"function","name":"convert_currency"}]}]`, `{"type":"function","name":"convert_currency"}`, "convert_currency", false},
		"the same tool loaded twice":  {`[` + fx + `,` + fx + `]`, `{"type":"function","name":"convert_currency"}`, "fx__convert_currency", false},
		"in two namespaces":           {`[` + fx + `,` + other + `]`, `{"type":"function","name":"convert_currency"}`, "", true},
	} {
		req := request(tc.loaded)
		var choice schemas.ResponsesToolChoice
		require.NoError(t, schemas.Unmarshal([]byte(tc.choice), &choice), name)
		req.Params.ToolChoice = &choice
		out, bifrostErr := prepareResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ProviderConfig{}, stubProvider{key: schemas.Gemini}, schemas.Key{}, req)
		if tc.refused {
			require.NotNil(t, bifrostErr, name)
			assert.Contains(t, bifrostErr.Error.Message, "ambiguous", name)
			continue
		}
		require.Nil(t, bifrostErr, name)
		got, err := schemas.Marshal(out.Params.ToolChoice)
		require.NoError(t, err)
		assert.Contains(t, string(got), `"name":"`+tc.want+`"`, name)
		kept, err := schemas.Marshal(req.Params.ToolChoice)
		require.NoError(t, err)
		assert.JSONEq(t, tc.choice, string(kept), name+": the caller's choice is not modified")
	}

	// A flat name that already stands for another tool is refused: the model's call could not be told apart.
	named := func(name string) schemas.ResponsesTool {
		return schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: &name, ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
	}
	for name, tc := range map[string]struct {
		loaded   string
		declared []schemas.ResponsesTool
		refused  bool
	}{
		"a declared function":             {`[` + fx + `]`, []schemas.ResponsesTool{named("fx__convert_currency")}, true},
		"a loaded function":               {`[` + fx + `,{"type":"function","name":"fx__convert_currency"}]`, nil, true},
		"a member of another namespace":   {`[{"type":"namespace","name":"a","tools":[{"type":"function","name":"b__c"}]},{"type":"namespace","name":"a__b","tools":[{"type":"function","name":"c"}]}]`, nil, true},
		"the same tool loaded twice":      {`[` + fx + `,` + fx + `]`, nil, false},
		"the same namespace, declared":    {`[` + fx + `]`, []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeNamespace, Name: schemas.Ptr("fx"), ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{named("convert_currency")}}}}, false},
		"a declared function, not loaded": {`[{"type":"function","name":"plain"}]`, []schemas.ResponsesTool{named("plain")}, false},
	} {
		req := request(tc.loaded)
		req.Params.Tools = append(req.Params.Tools, tc.declared...)
		_, bifrostErr := prepareResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ProviderConfig{}, stubProvider{key: schemas.Gemini}, schemas.Key{}, req)
		if !tc.refused {
			assert.Nil(t, bifrostErr, name)
			continue
		}
		require.NotNil(t, bifrostErr, name)
		assert.Equal(t, 400, *bifrostErr.StatusCode, name)
		assert.Contains(t, bifrostErr.Error.Message, "not unique", name)
	}
}

// TestPrepareResponsesRequest_DeclaresLoadedToolsOnInteractions pins which functions a client search loaded are also
// declared in tools. Google refuses a tool_choice that names a function tools does not list, so on Gemini the ones it
// names are declared, and no others, as Google loads those from the result. Vertex loads none, so every one is.
func TestPrepareResponsesRequest_DeclaresLoadedToolsOnInteractions(t *testing.T) {
	const fn = `{"type":"function","name":"%s","description":"D.","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}`
	convert, log := fmt.Sprintf(fn, "convert_currency"), fmt.Sprintf(fn, "log_request")
	fx := `{"type":"namespace","name":"fx","description":"Money.","tools":[` + convert + `,` + log + `]}`
	forced := `{"type":"function","name":"log_request"}`
	for name, tc := range map[string]struct {
		provider                 schemas.ModelProvider
		status                   string
		loaded, choice, declared string
		want                     []string
	}{
		"gemini, no choice":            {schemas.Gemini, "completed", fx, "", "", nil},
		"gemini, a choice of mode":     {schemas.Gemini, "completed", fx, `"required"`, "", nil},
		"gemini, forced":               {schemas.Gemini, "completed", fx, forced, "", []string{"fx__log_request"}},
		"gemini, forced by flat name":  {schemas.Gemini, "completed", fx, `{"type":"function","name":"fx__log_request"}`, "", []string{"fx__log_request"}},
		"gemini, allowed":              {schemas.Gemini, "completed", fx, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"log_request"},{"type":"function","name":"convert_currency"}]}`, "", []string{"fx__convert_currency", "fx__log_request"}},
		"gemini, forced top-level":     {schemas.Gemini, "completed", convert + `,` + log, forced, "", []string{"log_request"}},
		"gemini, loaded twice":         {schemas.Gemini, "completed", log + `,` + log, forced, "", []string{"log_request"}},
		"gemini, already declared":     {schemas.Gemini, "completed", log, forced, log, []string{"log_request"}},
		"gemini, not loaded":           {schemas.Gemini, "completed", convert, forced, "", nil},
		"gemini, a search that failed": {schemas.Gemini, "incomplete", log, forced, "", nil},
		"vertex, no choice":            {schemas.Vertex, "completed", fx, "", "", []string{"fx__convert_currency", "fx__log_request"}},
		"vertex, forced":               {schemas.Vertex, "completed", fx, forced, "", []string{"fx__convert_currency", "fx__log_request"}},
		"vertex, top-level":            {schemas.Vertex, "completed", convert + `,` + log, "", "", []string{"convert_currency", "log_request"}},
		"vertex, already declared":     {schemas.Vertex, "completed", log, "", log, []string{"log_request"}},
	} {
		t.Run(name, func(t *testing.T) {
			choice := ""
			if tc.choice != "" {
				choice = `"tool_choice":` + tc.choice + `,`
			}
			declared := ""
			if tc.declared != "" {
				declared = "," + tc.declared
			}
			var incoming openai.OpenAIResponsesRequest
			require.NoError(t, schemas.Unmarshal([]byte(`{"model":"gemini-3.8-flash","previous_response_id":"v1_p",`+choice+`"tools":[{"type":"tool_search","execution":"client","name":"find","description":"Find.","parameters":{"type":"object","properties":{}}}`+declared+`],"input":[
				{"type":"tool_search_output","call_id":"c","execution":"client","status":"`+tc.status+`","tools":[`+tc.loaded+`]}]}`), &incoming))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := incoming.ToBifrostResponsesRequest(ctx)
			req.Provider, req.Model = tc.provider, "gemini-3.8-flash"
			before, err := schemas.Marshal(req)
			require.NoError(t, err)

			out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: tc.provider}, schemas.Key{}, req)
			require.Nil(t, bifrostErr)
			native, err := gemini.ToGeminiInteractionsRequest(out)
			require.NoError(t, err)
			body, err := schemas.Marshal(native)
			require.NoError(t, err)
			var got []string
			for _, tool := range providerUtils.GetJSONField(body, "tools").Array() {
				if tool.Get("type").String() != "function" {
					continue
				}
				got = append(got, tool.Get("name").String())
				assert.False(t, tool.Get("defer_loading").Exists(), "Google refuses a deferred tool beside a client search: %s", body)
				assert.Equal(t, "object", tool.Get("parameters.type").String(), "the declaration is whole: %s", body)
			}
			slices.Sort(got)
			assert.Equal(t, tc.want, got, string(body))
			if strings.Contains(tc.choice, "log_request") && len(tc.want) > 0 {
				chosen := providerUtils.GetJSONField(body, "generation_config.tool_choice.allowed_tools.tools").Array()
				require.NotEmpty(t, chosen, string(body))
				for _, name := range chosen {
					assert.Contains(t, got, name.String(), "a chosen tool is declared")
				}
			}

			after, err := schemas.Marshal(req)
			require.NoError(t, err)
			assert.JSONEq(t, string(before), string(after), "the shared request was mutated")
		})
	}
}

// TestHoistClientToolSearchOutputTools covers the declaration of tools a client-run
// tool search loaded: deferred, declared once however many searches found them, merged
// into a namespace the request already declares, and left alone off Claude or without
// a client tool_search.
func TestHoistClientToolSearchOutputTools(test *testing.T) {
	const search = `{"type":"tool_search","execution":"client"}`
	output := func(callID, tools string) string {
		return `{"type":"tool_search_output","execution":"client","call_id":"` + callID + `","status":"completed","tools":` + tools + `}`
	}
	linear := `{"type":"namespace","name":"mcp__linear","tools":[{"type":"function","name":"create_issue","parameters":{"type":"object","properties":{}}}]}`
	build := func(test *testing.T, model, tools string, items ...string) *schemas.BifrostResponsesRequest {
		var request schemas.BifrostResponsesRequest
		raw := `{"provider":"anthropic","model":"` + model + `","input":[` + strings.Join(items, ",") + `],"params":{"tools":[` + tools + `]}}`
		require.NoError(test, schemas.Unmarshal([]byte(raw), &request))
		return &request
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	test.Run("repeated searches declare each tool once, deferred", func(test *testing.T) {
		request := build(test, "claude-sonnet-4-6", search,
			output("call_1", `[`+linear+`,{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]`),
			output("call_2", `[`+linear+`,{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]`))
		prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
		require.Nil(test, bifrostErr)
		require.Len(test, prepared.Params.Tools, 3)
		assert.Equal(test, "mcp__linear", *prepared.Params.Tools[1].Name)
		require.Len(test, prepared.Params.Tools[1].ResponsesToolNamespace.Tools, 1)
		assert.True(test, *prepared.Params.Tools[1].ResponsesToolNamespace.Tools[0].DeferLoading)
		assert.Equal(test, "lookup", *prepared.Params.Tools[2].Name)
		assert.True(test, *prepared.Params.Tools[2].DeferLoading)
		assert.Len(test, prepared.Input, 2, "the outputs stay for the converter")
		assert.Len(test, request.Params.Tools, 1, "the shared request was mutated")
	})

	test.Run("loaded custom tools are declared once, deferred", func(test *testing.T) {
		applyPatch := `{"type":"custom","name":"apply_patch","format":{"type":"text"}}`
		request := build(test, "claude-sonnet-4-6", search, output("call_1", `[`+applyPatch+`]`), output("call_2", `[`+applyPatch+`]`))
		prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
		require.Nil(test, bifrostErr)
		require.Len(test, prepared.Params.Tools, 2)
		assert.Equal(test, schemas.ResponsesToolTypeCustom, prepared.Params.Tools[1].Type)
		assert.Equal(test, "apply_patch", *prepared.Params.Tools[1].Name)
		assert.True(test, *prepared.Params.Tools[1].DeferLoading)
	})

	test.Run("members merge into a declared namespace", func(test *testing.T) {
		declared := `{"type":"namespace","name":"mcp__linear","tools":[{"type":"function","name":"list_issues","parameters":{"type":"object","properties":{}}}]}`
		request := build(test, "claude-sonnet-4-6", search+","+declared, output("call_1", `[`+linear+`]`))
		prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
		require.Nil(test, bifrostErr)
		require.Len(test, prepared.Params.Tools, 2)
		members := prepared.Params.Tools[1].ResponsesToolNamespace.Tools
		require.Len(test, members, 2)
		assert.Equal(test, "list_issues", *members[0].Name)
		assert.Nil(test, members[0].DeferLoading, "a tool the caller declared keeps its own loading")
		assert.Equal(test, "create_issue", *members[1].Name)
		assert.True(test, *members[1].DeferLoading)
		assert.Len(test, request.Params.Tools[1].ResponsesToolNamespace.Tools, 1, "the shared namespace was mutated")
	})

	for _, testCase := range []struct {
		name, model, tools string
	}{
		{name: "a model that loads searched tools itself", model: "gpt-5.4", tools: search},
		{name: "server-run tool_search", model: "claude-sonnet-4-6", tools: `{"type":"tool_search"}`},
	} {
		test.Run(testCase.name+" is left alone", func(test *testing.T) {
			request := build(test, testCase.model, testCase.tools, output("call_1", `[`+linear+`]`))
			prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
			require.Nil(test, bifrostErr)
			assert.Same(test, request, prepared)
		})
	}

	test.Run("a client search added by tool_addition declares the loaded tools", func(test *testing.T) {
		var request schemas.BifrostResponsesRequest
		raw := `{"provider":"anthropic","model":"claude-sonnet-4-6","input":[` +
			`{"type":"message","role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":` + search + `}}]},` +
			output("call_1", `[`+linear+`]`) + `]}`
		require.NoError(test, schemas.Unmarshal([]byte(raw), &request))
		prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, &request)
		require.Nil(test, bifrostErr)
		require.NotNil(test, prepared.Params)
		require.Len(test, prepared.Params.Tools, 1)
		assert.Equal(test, "mcp__linear", *prepared.Params.Tools[0].Name)
		assert.True(test, *prepared.Params.Tools[0].ResponsesToolNamespace.Tools[0].DeferLoading)
		assert.Nil(test, request.Params, "the shared request was mutated")
	})

	// A tool loaded both as a member of the functions namespace and at top level is one tool.
	ns := `{"type":"namespace","name":"functions","tools":[{"type":"function","name":"apply_patch","parameters":{"type":"object","properties":{"patch":{"type":"string"}}}}]}`
	topCustom := `{"type":"custom","name":"apply_patch"}`
	topFunction := `{"type":"function","name":"apply_patch","parameters":{"type":"object","properties":{}}}`
	for _, testCase := range []struct {
		name, tools string
		items       []string
		want        int
	}{
		{name: "search loads ns then top-level custom", tools: search, items: []string{output("call_1", `[`+ns+`]`), output("call_2", `[`+topCustom+`]`)}, want: 1},
		{name: "search loads top-level custom then ns", tools: search, items: []string{output("call_1", `[`+topCustom+`]`), output("call_2", `[`+ns+`]`)}, want: 1},
		{name: "search loads ns then top-level function", tools: search, items: []string{output("call_1", `[`+ns+`]`), output("call_2", `[`+topFunction+`]`)}, want: 1},
		{name: "ns declared, search loads top-level custom", tools: search + "," + ns, items: []string{output("call_1", `[`+topCustom+`]`)}, want: 1},
		{name: "top-level function declared, search loads ns", tools: search + "," + topFunction, items: []string{output("call_1", `[`+ns+`]`)}, want: 1},
	} {
		test.Run(testCase.name+" declares apply_patch once", func(test *testing.T) {
			request := build(test, "claude-sonnet-4-6", testCase.tools, testCase.items...)
			prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
			require.Nil(test, bifrostErr)
			unwrapped, bifrostErr := providerUtils.UnwrapDefaultNamespaceTools(prepared)
			require.Nil(test, bifrostErr)
			count := 0
			for _, tool := range unwrapped.Params.Tools {
				if tool.Name != nil && *tool.Name == "apply_patch" {
					count++
				}
			}
			assert.Equal(test, testCase.want, count)
		})
	}

	test.Run("a member of another namespace and a top-level tool stay separate", func(test *testing.T) {
		other := `{"type":"namespace","name":"mcp__a","tools":[{"type":"function","name":"search","parameters":{"type":"object","properties":{}}}]}`
		topSearch := `{"type":"function","name":"search","parameters":{"type":"object","properties":{}}}`
		request := build(test, "claude-sonnet-4-6", search+","+other, output("call_1", `[`+topSearch+`]`))
		prepared, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
		require.Nil(test, bifrostErr)
		require.Len(test, prepared.Params.Tools, 3)
		assert.Equal(test, "search", *prepared.Params.Tools[2].Name)
		assert.Equal(test, "search", *prepared.Params.Tools[1].ResponsesToolNamespace.Tools[0].Name)
	})

	test.Run("malformed tools are a 400", func(test *testing.T) {
		request := build(test, "claude-sonnet-4-6", search, output("call_1", `[{"type":"namespace","name":"mcp__linear","tools":"oops"}]`))
		_, bifrostErr := hoistClientToolSearchOutputTools(ctx, request)
		require.NotNil(test, bifrostErr)
		assert.Contains(test, bifrostErr.Error.Message, "tool_search_output")
	})
}

// BenchmarkPrepareResponsesRequestClaudeWithoutToolSearch measures the dispatch prep for
// an ordinary Claude request, which the client tool search hoist must leave untouched.
func BenchmarkPrepareResponsesRequestClaudeWithoutToolSearch(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := responsesReqWithText("hello")
	request.Provider = schemas.Anthropic
	request.Model = "claude-sonnet-4-6"
	request.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("shell"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		{Type: schemas.ResponsesToolTypeWebSearch},
	}}
	provider := stubProvider{key: schemas.Anthropic}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, provider, schemas.Key{}, request)
	}
}

// BenchmarkHoistClientToolSearchGemini measures the hoist on Gemini generateContent: requests without
// deferred tools must pass through untouched, and withholding a deferred catalog copies the tool list once.
func BenchmarkHoistClientToolSearchGemini(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	search := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)}}
	shell := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: new("shell"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
	deferred := []schemas.ResponsesTool{search, shell}
	for i := range 600 {
		deferred = append(deferred, schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: new(fmt.Sprintf("mcp_tool_%d", i)), DeferLoading: schemas.Ptr(true), ResponsesToolFunction: &schemas.ResponsesToolFunction{}})
	}
	for _, testCase := range []struct {
		name  string
		tools []schemas.ResponsesTool
	}{
		{"no tool search", []schemas.ResponsesTool{shell}},
		{"client search without deferred tools", []schemas.ResponsesTool{search, shell}},
		{"client search with 600 deferred tools", deferred},
	} {
		request := responsesReqWithText("hello")
		request.Provider = schemas.Gemini
		request.Model = "gemini-2.5-flash"
		request.Params = &schemas.ResponsesParameters{Tools: testCase.tools}
		b.Run(testCase.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = hoistClientToolSearchOutputTools(ctx, request)
			}
		})
	}
}

// BenchmarkResolveAdvisorToolAliases measures the advisor alias step; the common cases must not allocate.
func BenchmarkResolveAdvisorToolAliases(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	plain := responsesReqWithText("hello")
	plain.Model = "claude-opus-5"
	plain.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("shell"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
	}}
	advisor := responsesReqWithText("hello")
	advisor.Model = "claude-opus-5"
	advisor.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("shell"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		{Type: schemas.ResponsesToolTypeAdvisor, ResponsesToolAdvisor: &schemas.ResponsesToolAdvisor{Model: "anthropic.claude-opus-5"}},
	}}
	aliased := schemas.Key{Aliases: schemas.KeyAliases{"anthropic.claude-opus-5": {ModelID: "claude-opus-5"}}}
	for _, testCase := range []struct {
		name    string
		key     schemas.Key
		request *schemas.BifrostResponsesRequest
	}{
		{"no aliases", schemas.Key{}, advisor},
		{"aliases without advisor", aliased, plain},
		{"aliased advisor", aliased, advisor},
	} {
		b.Run(testCase.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = resolveAdvisorToolAliases(ctx, testCase.key, testCase.request)
			}
		})
	}
}

// BenchmarkPrepareCountTokensRequest measures the preparation count tokens now shares with
// dispatch: the common case (plain tools) and a request whose custom tool is rewritten.
func BenchmarkPrepareCountTokensRequest(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var provider schemas.Provider = stubProvider{key: schemas.Anthropic}
	plain := responsesReqWithText("hello")
	plain.Model = "claude-sonnet-4-6"
	plain.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("shell"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		{Type: schemas.ResponsesToolTypeWebSearch},
	}}
	custom := applyPatchResponsesRequest(schemas.Anthropic, "claude-sonnet-4-6")
	prepare := func(r *schemas.BifrostResponsesRequest) {
		_, _ = prepareResponsesRequest(ctx, nil, provider, schemas.Key{}, r)
	}
	b.Run("plain_tools", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			prepare(plain)
		}
	})
	b.Run("custom_tool", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			prepare(custom)
		}
	})
}

// TestPrepareResponsesClaudeLocalMCP verifies that Claude's local function declarations survive conversion to OpenAI.
func TestPrepareResponsesClaudeLocalMCP(test *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var incoming anthropic.AnthropicMessageRequest
	require.NoError(test, schemas.Unmarshal([]byte(`{
		"model":"openai/gpt-4o-mini","max_tokens":128,
		"messages":[{"role":"user","content":"Read the note"}],
		"tools":[{"name":"mcp__local__read","description":"Read a local note","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]
	}`), &incoming))
	request := incoming.ToBifrostResponsesRequest(ctx)
	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.OpenAI}, schemas.Key{}, request)
	require.Nil(test, bifrostErr)
	wire := openai.ToOpenAIResponsesRequest(ctx, prepared)
	require.Len(test, wire.Tools, 1)
	assert.Equal(test, "mcp__local__read", *wire.Tools[0].Name)
	assert.Equal(test, schemas.ResponsesToolTypeFunction, wire.Tools[0].Type)
}

// TestPrepareResponsesAdditionalToolsHistory keeps forced calls and replay aligned with the promoted declarations.
func TestPrepareResponsesAdditionalToolsHistory(test *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var request schemas.BifrostResponsesRequest
	require.NoError(test, schemas.Unmarshal([]byte(`{
		"provider":"anthropic","model":"claude-sonnet-4-5",
		"input":[
			{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"mcp__local","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]},
			{"type":"function_call","namespace":"mcp__local","name":"read","call_id":"call_1","arguments":"{\"path\":\"note\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"local note contents"}
		],
		"params":{
			"tools":[{"type":"function","name":"shell","parameters":{"type":"object","properties":{}}}],
			"tool_choice":{"type":"function","name":"read"}
		}
	}`), &request))
	before, err := schemas.Marshal(request)
	require.NoError(test, err)
	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, &request)
	require.Nil(test, bifrostErr)
	require.Len(test, prepared.Params.Tools, 2)
	assert.Equal(test, "shell", *prepared.Params.Tools[0].Name)
	require.Len(test, prepared.Input, 2)
	assert.Equal(test, "mcp__local__read", *prepared.Input[0].Name)
	assert.Nil(test, prepared.Input[0].Namespace)
	assert.Equal(test, "call_1", *prepared.Input[1].CallID)
	choice, err := schemas.Marshal(prepared.Params.ToolChoice)
	require.NoError(test, err)
	assert.Contains(test, string(choice), "mcp__local__read")
	after, err := schemas.Marshal(request)
	require.NoError(test, err)
	assert.JSONEq(test, string(before), string(after))
}

// TestHoistResponsesAdditionalTools validates malformed declarations instead of silently losing tools.
func TestHoistResponsesAdditionalTools(test *testing.T) {
	for _, testCase := range []struct {
		name      string
		raw       string
		wantError bool
	}{
		{name: "flat function with nil params", raw: `[{"type":"function","name":"mcp__local__read","parameters":{"type":"object","properties":{}}}]`},
		{name: "empty list", raw: `[]`},
		{name: "object instead of array", raw: `{"type":"function","name":"read"}`, wantError: true},
		{name: "missing tools", wantError: true},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			request := &schemas.BifrostResponsesRequest{
				Input: []schemas.ResponsesMessage{{
					Type:            new(schemas.ResponsesMessageTypeAdditionalTools),
					AdditionalTools: []byte(testCase.raw),
				}},
			}
			prepared, bifrostErr := hoistResponsesAdditionalTools(request)
			if testCase.wantError {
				require.NotNil(test, bifrostErr)
				assert.Nil(test, prepared)
			} else {
				require.Nil(test, bifrostErr)
				require.NotNil(test, prepared.Params)
				assert.Empty(test, prepared.Input)
				if testCase.name == "flat function with nil params" {
					require.Len(test, prepared.Params.Tools, 1)
					assert.Equal(test, "mcp__local__read", *prepared.Params.Tools[0].Name)
				}
			}
			assert.Nil(test, request.Params)
			require.Len(test, request.Input, 1)
			assert.Equal(test, testCase.raw, string(request.Input[0].AdditionalTools))
		})
	}
}

// Codex re-declares a tool in a later additional_tools item when its definition changes
// mid-thread (a Codex upgrade or a plugin update on a resumed session). The later
// declaration replaces the earlier one in the earlier one's position, so the hoisted
// list never carries the same tool twice.
func TestHoistResponsesAdditionalToolsRedeclaration(test *testing.T) {
	type wantTool struct{ namespace, name, description string }
	text := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	flatten := func(tools []schemas.ResponsesTool) []wantTool {
		var out []wantTool
		for _, tool := range tools {
			if tool.Type != schemas.ResponsesToolTypeNamespace {
				out = append(out, wantTool{"", *tool.Name, text(tool.Description)})
				continue
			}
			for _, member := range tool.ResponsesToolNamespace.Tools {
				out = append(out, wantTool{*tool.Name, *member.Name, text(member.Description)})
			}
		}
		return out
	}
	for _, testCase := range []struct {
		name  string
		top   []schemas.ResponsesTool
		items []string
		want  []wantTool
		count int
	}{
		{
			name: "default namespace member re-declared alone keeps its siblings",
			items: []string{
				`[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v1"},{"type":"function","name":"wait","description":"w"}]}]`,
				`[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v2"}]}]`,
			},
			want:  []wantTool{{"functions", "exec", "v2"}, {"functions", "wait", "w"}},
			count: 1,
		},
		{
			name: "top-level function re-declared",
			items: []string{
				`[{"type":"function","name":"exec","description":"v1"},{"type":"function","name":"wait","description":"w"}]`,
				`[{"type":"function","name":"exec","description":"v2"}]`,
			},
			want:  []wantTool{{"", "exec", "v2"}, {"", "wait", "w"}},
			count: 2,
		},
		{
			name: "bare function re-declared under the default namespace",
			items: []string{
				`[{"type":"function","name":"exec","description":"v1"}]`,
				`[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v2"},{"type":"function","name":"wait","description":"w"}]}]`,
			},
			want:  []wantTool{{"", "exec", "v2"}, {"functions", "wait", "w"}},
			count: 2,
		},
		{
			name: "default namespace member re-declared as a bare function",
			items: []string{
				`[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v1"}]}]`,
				`[{"type":"function","name":"exec","description":"v2"}]`,
			},
			want:  []wantTool{{"functions", "exec", "v2"}},
			count: 1,
		},
		{
			name: "custom namespace member re-declared, same name elsewhere untouched",
			items: []string{
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"read","description":"v1"}]},{"type":"function","name":"read","description":"top"}]`,
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"read","description":"v2"}]}]`,
			},
			want:  []wantTool{{"mcp", "read", "v2"}, {"", "read", "top"}},
			count: 2,
		},
		{
			name: "additional_tools item overrides a top-level tool",
			top:  []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: new("exec"), Description: new("v1")}},
			items: []string{
				`[{"type":"function","name":"exec","description":"v2"}]`,
			},
			want:  []wantTool{{"", "exec", "v2"}},
			count: 1,
		},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			request := &schemas.BifrostResponsesRequest{}
			if testCase.top != nil {
				request.Params = &schemas.ResponsesParameters{Tools: testCase.top}
			}
			for _, raw := range testCase.items {
				request.Input = append(request.Input, schemas.ResponsesMessage{
					Type:            new(schemas.ResponsesMessageTypeAdditionalTools),
					AdditionalTools: []byte(raw),
				})
			}
			prepared, bifrostErr := hoistResponsesAdditionalTools(request)
			require.Nil(test, bifrostErr)
			require.Len(test, prepared.Params.Tools, testCase.count)
			assert.Equal(test, testCase.want, flatten(prepared.Params.Tools))
			if testCase.top != nil {
				assert.Equal(test, "v1", *request.Params.Tools[0].Description, "caller's tools must not be mutated")
			}

			_, bifrostErr = providerUtils.UnwrapDefaultNamespaceTools(prepared)
			assert.Nil(test, bifrostErr)
		})
	}
}

// A later additional_tools item that extends a namespace merges its members into the
// first declaration's namespace entry. Each member keeps the deferral the item that
// declared it gave it, not the first declaration's: the gateway tool search and the
// flattening both read a member's deferral from its namespace when it has none.
func TestHoistResponsesAdditionalToolsNamespaceDeferral(test *testing.T) {
	for _, testCase := range []struct {
		name  string
		items []string
		want  map[string]bool // member -> deferred
	}{
		{
			name: "eager namespace, then a deferred fragment",
			items: []string{
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"a"}]}]`,
				`[{"type":"namespace","name":"mcp","defer_loading":true,"tools":[{"type":"function","name":"b"}]}]`,
			},
			want: map[string]bool{"a": false, "b": true},
		},
		{
			name: "deferred namespace, then an eager fragment",
			items: []string{
				`[{"type":"namespace","name":"mcp","defer_loading":true,"tools":[{"type":"function","name":"a"}]}]`,
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"b"}]}]`,
			},
			want: map[string]bool{"a": true, "b": false},
		},
		{
			name: "an explicit member value wins over its fragment",
			items: []string{
				`[{"type":"namespace","name":"mcp","defer_loading":true,"tools":[{"type":"function","name":"a"}]}]`,
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"b","defer_loading":true}]}]`,
			},
			want: map[string]bool{"a": true, "b": true},
		},
		{
			name: "a re-declared member takes the later fragment's deferral",
			items: []string{
				`[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"a","description":"v1"},{"type":"function","name":"b"}]}]`,
				`[{"type":"namespace","name":"mcp","defer_loading":true,"tools":[{"type":"function","name":"a","description":"v2"}]}]`,
			},
			want: map[string]bool{"a": true, "b": false},
		},
		// A re-declaration keeps the earlier one's container, across the top level and
		// the default namespace too, so it carries its own deferral into that container.
		{
			name: "an eager bare function replaces a member of a deferred default namespace",
			items: []string{
				`[{"type":"namespace","name":"functions","defer_loading":true,"tools":[{"type":"function","name":"exec","description":"v1"},{"type":"function","name":"wait"}]}]`,
				`[{"type":"function","name":"exec","description":"v2"}]`,
			},
			want: map[string]bool{"exec": false, "wait": true},
		},
		{
			name: "a member of a deferred default namespace replaces an eager bare function",
			items: []string{
				`[{"type":"function","name":"exec","description":"v1"}]`,
				`[{"type":"namespace","name":"functions","defer_loading":true,"tools":[{"type":"function","name":"exec","description":"v2"},{"type":"function","name":"wait"}]}]`,
			},
			want: map[string]bool{"exec": true, "wait": true},
		},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			request := &schemas.BifrostResponsesRequest{}
			for _, raw := range testCase.items {
				request.Input = append(request.Input, schemas.ResponsesMessage{
					Type:            new(schemas.ResponsesMessageTypeAdditionalTools),
					AdditionalTools: []byte(raw),
				})
			}
			prepared, bifrostErr := hoistResponsesAdditionalTools(request)
			require.Nil(test, bifrostErr)
			got := map[string]bool{}
			for i := range prepared.Params.Tools {
				tool := &prepared.Params.Tools[i]
				if tool.Type != schemas.ResponsesToolTypeNamespace {
					got[*tool.Name] = tool.DeferLoading != nil && *tool.DeferLoading
					continue
				}
				for j := range tool.ResponsesToolNamespace.Tools {
					member := &tool.ResponsesToolNamespace.Tools[j]
					got[*member.Name] = schemas.IsDeferredNamespaceMember(tool, member)
				}
			}
			assert.Equal(test, testCase.want, got)
		})
	}
}

// BenchmarkHoistResponsesAdditionalTools measures the hoist for a Codex-shaped request:
// one additional_tools item declaring a "functions" namespace of twelve tools, and the
// same history with a second item re-declaring exec.
func BenchmarkHoistResponsesAdditionalTools(b *testing.B) {
	var members []string
	for i := range 12 {
		members = append(members, fmt.Sprintf(`{"type":"function","name":"tool_%d","description":"d","parameters":{"type":"object"}}`, i))
	}
	first := `[{"type":"namespace","name":"functions","tools":[` + strings.Join(members, ",") + `]}]`
	second := `[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"tool_0","description":"v2","parameters":{"type":"object"}}]}]`
	item := func(raw string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: []byte(raw)}
	}
	for _, bc := range []struct {
		name  string
		input []schemas.ResponsesMessage
	}{
		{"single declaration", []schemas.ResponsesMessage{item(first)}},
		{"re-declaration", []schemas.ResponsesMessage{item(first), item(second)}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			request := &schemas.BifrostResponsesRequest{Input: bc.input}
			b.ReportAllocs()
			for b.Loop() {
				_, _ = hoistResponsesAdditionalTools(request)
			}
		})
	}
}

func promptCacheOn() *schemas.ProviderConfig {
	return &schemas.ProviderConfig{PromptCache: &schemas.PromptCacheConfig{AutoInject: true}}
}

func responsesReqWithText(text string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4",
		Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type: schemas.ResponsesInputMessageContentBlockTypeText,
					Text: schemas.Ptr(text),
				}},
			},
		}},
	}
}

func chatReqWithText(text string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{
				ContentBlocks: []schemas.ChatContentBlock{{
					Type: schemas.ChatContentBlockTypeText,
					Text: schemas.Ptr(text),
				}},
			},
		}},
	}
}

func TestPromptCacheResponsesRequest_InjectsWhenEnabled(t *testing.T) {
	req := responsesReqWithText("stable prefix")

	out := promptCacheResponsesRequest(nil, promptCacheOn(), schemas.Anthropic, req)

	require.NotNil(t, out)
	require.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl, "expected a breakpoint on the first cacheable block")
	assert.Equal(t, schemas.CacheControlTypeEphemeral, out.Input[0].Content.ContentBlocks[0].CacheControl.Type)
}

// TestPromptCacheResponsesRequest_DoesNotMutateSharedRequest is the fallback-isolation
// guarantee. req.BifrostRequest survives across retries and fallbacks, so writing an
// injected marker back onto it would let a later attempt against a provider with
// injection disabled inherit a breakpoint the caller never sent. That is the failure
// CodeRabbit flagged on the closed PR #6181, one level further up than the injector.
func TestPromptCacheResponsesRequest_DoesNotMutateSharedRequest(t *testing.T) {
	req := responsesReqWithText("stable prefix")
	sharedContent := req.Input[0].Content

	out := promptCacheResponsesRequest(nil, promptCacheOn(), schemas.Anthropic, req)

	require.NotSame(t, req, out, "an injecting attempt must dispatch a copy, not the shared request")
	assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl,
		"the shared request was mutated; a fallback would inherit this marker")
	assert.Nil(t, sharedContent.ContentBlocks[0].CacheControl,
		"the shared Content pointer was mutated")
	assert.Equal(t, req.Model, out.Model, "the copy must otherwise be identical")
	assert.Equal(t, req.Provider, out.Provider)
}

// TestPromptCacheResponsesRequest_FallbackDoesNotInherit walks the actual scenario:
// attempt 1 goes to a provider with injection on, attempt 2 falls back to one with it
// off. The second attempt must see a clean request.
func TestPromptCacheResponsesRequest_FallbackDoesNotInherit(t *testing.T) {
	req := responsesReqWithText("stable prefix")

	first := promptCacheResponsesRequest(nil, promptCacheOn(), schemas.Anthropic, req)
	require.NotNil(t, first.Input[0].Content.ContentBlocks[0].CacheControl, "sanity: attempt 1 injected")

	// Attempt 2: a provider whose config has no prompt_cache at all.
	second := promptCacheResponsesRequest(nil, &schemas.ProviderConfig{}, schemas.Anthropic, req)

	assert.Same(t, req, second, "a non-injecting attempt should dispatch the request unchanged")
	assert.Nil(t, second.Input[0].Content.ContentBlocks[0].CacheControl,
		"the fallback attempt inherited a marker from the previous attempt")
}

func TestPromptCacheResponsesRequest_PassesThroughWhenNotApplicable(t *testing.T) {
	cases := []struct {
		name     string
		config   *schemas.ProviderConfig
		provider schemas.ModelProvider
		model    string
	}{
		{"nil config", nil, schemas.Anthropic, "claude-sonnet-4"},
		{"no prompt_cache", &schemas.ProviderConfig{}, schemas.Anthropic, "claude-sonnet-4"},
		{"auto_inject off", &schemas.ProviderConfig{PromptCache: &schemas.PromptCacheConfig{}}, schemas.Anthropic, "claude-sonnet-4"},
		// The capability gate is what makes it safe to call this for every provider:
		// implicit-caching models are never handed a marker they would ignore.
		{"model without explicit caching", promptCacheOn(), schemas.OpenAI, "gpt-4o"},
		{"gemini uses cachedContent, not markers", promptCacheOn(), schemas.Gemini, "gemini-2.5-pro"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := responsesReqWithText("stable prefix")
			req.Provider, req.Model = tc.provider, tc.model

			out := promptCacheResponsesRequest(nil, tc.config, tc.provider, req)

			assert.Same(t, req, out, "expected the request to pass through untouched")
			assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl)
		})
	}
}

func TestPromptCacheResponsesRequest_NilRequest(t *testing.T) {
	assert.Nil(t, promptCacheResponsesRequest(nil, promptCacheOn(), schemas.Anthropic, nil))
}

func TestPromptCacheChatRequest_InjectsAndIsolates(t *testing.T) {
	req := chatReqWithText("stable prefix")

	out := promptCacheChatRequest(nil, promptCacheOn(), schemas.Anthropic, req)

	require.NotSame(t, req, out)
	require.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl, "expected a breakpoint")
	assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl,
		"the shared chat request was mutated; a fallback would inherit this marker")
}

func TestPromptCacheChatRequest_PassesThroughWhenDisabled(t *testing.T) {
	req := chatReqWithText("stable prefix")
	assert.Same(t, req, promptCacheChatRequest(nil, &schemas.ProviderConfig{}, schemas.Anthropic, req))
	assert.Nil(t, promptCacheChatRequest(nil, promptCacheOn(), schemas.Anthropic, nil))
}

// mcpInstructionsChatRequest builds the chat request an MCP-bearing turn dispatches: the gateway
// prepended its server-instructions system message ahead of the caller's transcript, and
// recorded it on ctx the way the MCP tool manager does.
func mcpInstructionsChatRequest() (*schemas.BifrostContext, *schemas.BifrostChatRequest) {
	instructions := "<mcp_server name=\"sse_mcp\">\nUse the echo tool.\n</mcp_server>"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyMCPInstructionsInjected, true)
	ctx.SetValue(schemas.BifrostContextKeyMCPInstructionsText, &instructions)
	return ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: &instructions}},
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("caller system prompt")}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("caller question")}},
		},
	}
}

// chatMessageHasMarker reports whether any content block of msg carries cache_control.
func chatMessageHasMarker(msg schemas.ChatMessage) bool {
	if msg.Content == nil {
		return false
	}
	for _, block := range msg.Content.ContentBlocks {
		if block.CacheControl != nil {
			return true
		}
	}
	return false
}

// TestPromptCacheChatRequest_SkipsInjectedMCPInstructions pins #6180's cache points against the
// caller's transcript when the gateway has prepended MCP server instructions: the auto marker
// lands on the caller's first block, and positional and role points count only the caller's
// messages, instead of everything shifting by the injected message.
func TestPromptCacheChatRequest_SkipsInjectedMCPInstructions(t *testing.T) {
	t.Run("auto marks the caller's first block", func(t *testing.T) {
		ctx, req := mcpInstructionsChatRequest()
		out := promptCacheChatRequest(ctx, promptCacheOn(), schemas.Anthropic, req)
		assert.False(t, chatMessageHasMarker(out.Input[0]), "the auto marker landed on the gateway's MCP instructions")
		assert.True(t, chatMessageHasMarker(out.Input[1]), "the auto marker did not land on the caller's first block")
		assert.False(t, chatMessageHasMarker(out.Input[2]))
		require.NotNil(t, out.Input[0].Content.ContentStr, "the injected instructions must be sent unchanged")
	})

	t.Run("index and role points count the caller's messages", func(t *testing.T) {
		ctx, req := mcpInstructionsChatRequest()
		config := &schemas.ProviderConfig{PromptCache: &schemas.PromptCacheConfig{InjectionPoints: []schemas.CacheControlInjectionPoint{
			{Location: "message", Index: schemas.Ptr(1)},
			{Location: "message", Role: schemas.Ptr("system"), Index: schemas.Ptr(0)},
		}}}
		out := promptCacheChatRequest(ctx, config, schemas.Anthropic, req)
		assert.False(t, chatMessageHasMarker(out.Input[0]), "a point resolved against the gateway's MCP instructions")
		assert.True(t, chatMessageHasMarker(out.Input[1]), "role system + index 0 should name the caller's system message")
		assert.True(t, chatMessageHasMarker(out.Input[2]), "index 1 should name the caller's second message")
	})

	t.Run("a chat turn dispatched through the Responses API skips them too", func(t *testing.T) {
		ctx, req := mcpInstructionsChatRequest()
		responsesReq := req.ToResponsesRequest()
		require.NotNil(t, responsesReq)
		require.Len(t, responsesReq.Input, 3)
		out := promptCacheResponsesRequest(ctx, promptCacheOn(), schemas.Anthropic, responsesReq)
		hasMarker := func(msg schemas.ResponsesMessage) bool {
			if msg.Content == nil {
				return false
			}
			for _, block := range msg.Content.ContentBlocks {
				if block.CacheControl != nil {
					return true
				}
			}
			return false
		}
		assert.False(t, hasMarker(out.Input[0]), "the auto marker landed on the gateway's MCP instructions")
		assert.True(t, hasMarker(out.Input[1]), "the auto marker did not land on the caller's first block")
	})

	t.Run("without injected instructions placement is unchanged", func(t *testing.T) {
		_, req := mcpInstructionsChatRequest()
		out := promptCacheChatRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), promptCacheOn(), schemas.Anthropic, req)
		assert.True(t, chatMessageHasMarker(out.Input[0]), "a caller's own leading system message keeps the auto marker")
	})
}

// TestPromptCacheChatRequest_CachePointOnlyReachesBedrock covers a Bedrock -> OpenAI fallback on the same shared request.
func TestPromptCacheChatRequest_CachePointOnlyReachesBedrock(t *testing.T) {
	req := chatReqWithText("stable prefix")
	req.Input[0].Content.ContentBlocks = append(req.Input[0].Content.ContentBlocks, schemas.ChatContentBlock{CachePoint: &schemas.CachePoint{Type: "default"}})

	assert.Same(t, req, promptCacheChatRequest(nil, nil, schemas.Bedrock, req))

	out := promptCacheChatRequest(nil, nil, schemas.OpenAI, req)
	require.NotSame(t, req, out)
	assert.Len(t, out.Input[0].Content.ContentBlocks, 1)
	assert.Len(t, req.Input[0].Content.ContentBlocks, 2, "the shared request lost its cachePoint; a Bedrock fallback would not see it")
}

// TestPromptCacheChatRequest_CachePointGatedOnModel covers the second half of the gate:
// Converse itself rejects a cachePoint on a model that does not publish support for one,
// and the datasheet is what decides, with the model name only the fallback.
func TestPromptCacheChatRequest_CachePointGatedOnModel(t *testing.T) {
	withCachePoint := func(model string) *schemas.BifrostChatRequest {
		req := chatReqWithText("stable prefix")
		req.Provider = schemas.Bedrock
		req.Model = model
		req.Input[0].Content.ContentBlocks = append(req.Input[0].Content.ContentBlocks, schemas.ChatContentBlock{CachePoint: &schemas.CachePoint{Type: "default"}})
		return req
	}

	llama := withCachePoint("meta.llama3-70b-instruct-v1:0")
	out := promptCacheChatRequest(nil, nil, schemas.Bedrock, llama)
	require.NotSame(t, llama, out)
	assert.Len(t, out.Input[0].Content.ContentBlocks, 1, "Converse rejects a cachePoint on a model without support for one")
	assert.Len(t, llama.Input[0].Content.ContentBlocks, 2, "the shared request was mutated")

	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if model == "meta.llama3-70b-instruct-v1:0" {
			return &schemas.ModelCapabilities{SupportsCachePoint: schemas.Ptr(true)}
		}
		return &schemas.ModelCapabilities{SupportsCachePoint: schemas.Ptr(false)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	assert.Same(t, llama, promptCacheChatRequest(nil, nil, schemas.Bedrock, llama),
		"a datasheet row saying yes must win over the name-based fallback")

	claude := withCachePoint("anthropic.claude-3-5-haiku-20241022-v1:0")
	out = promptCacheChatRequest(nil, nil, schemas.Bedrock, claude)
	require.NotSame(t, claude, out)
	assert.Len(t, out.Input[0].Content.ContentBlocks, 1, "a datasheet row saying no must win too")
}

// TestPromptCacheDispatch_InjectsForAliasWithOpaqueModelID covers #10026: a Bedrock
// application inference profile alias sends an opaque profile ID as the wire model,
// so the capability gate has to judge the alias's canonical model_name instead.
func TestPromptCacheDispatch_InjectsForAliasWithOpaqueModelID(t *testing.T) {
	const profileID = "abc123xyz456"
	aliasCtx := func(modelName *string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
			Key: "claude-sonnet",
			Config: &schemas.AliasConfig{
				ModelID:     profileID,
				ModelName:   modelName,
				ModelFamily: schemas.Ptr(schemas.ModelFamilyAnthropic),
			},
		})
		return ctx
	}
	claude := schemas.Ptr("anthropic.claude-sonnet-4-20250514-v1:0")

	t.Run("chat", func(t *testing.T) {
		req := chatReqWithText("stable prefix")
		req.Provider, req.Model = schemas.Bedrock, profileID

		out := promptCacheChatRequest(aliasCtx(claude), promptCacheOn(), schemas.Bedrock, req)

		require.NotSame(t, req, out, "the alias's canonical model is Claude, so a marker should be injected")
		assert.True(t, chatMessageHasMarker(out.Input[0]))
		assert.Equal(t, profileID, out.Model, "the wire model must stay the profile ID")
		assert.False(t, chatMessageHasMarker(req.Input[0]), "the shared request was mutated")
	})

	t.Run("responses", func(t *testing.T) {
		req := responsesReqWithText("stable prefix")
		req.Provider, req.Model = schemas.Bedrock, profileID

		out := promptCacheResponsesRequest(aliasCtx(claude), promptCacheOn(), schemas.Bedrock, req)

		require.NotSame(t, req, out, "the alias's canonical model is Claude, so a marker should be injected")
		require.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl)
		assert.Equal(t, profileID, out.Model, "the wire model must stay the profile ID")
		assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl, "the shared request was mutated")
	})

	t.Run("anthropic messages route", func(t *testing.T) {
		// /anthropic/v1/messages converts the body to a Responses request and
		// dispatches it through prepareResponsesRequest.
		ctx := aliasCtx(claude)
		var incoming anthropic.AnthropicMessageRequest
		require.NoError(t, schemas.Unmarshal([]byte(`{
			"model":"bedrock/`+profileID+`","max_tokens":128,
			"messages":[{"role":"user","content":[{"type":"text","text":"stable prefix"}]}]
		}`), &incoming))
		req := incoming.ToBifrostResponsesRequest(ctx)

		out, bifrostErr := prepareResponsesRequest(ctx, promptCacheOn(), stubProvider{key: schemas.Bedrock}, schemas.Key{}, req)

		require.Nil(t, bifrostErr)
		require.NotSame(t, req, out, "the alias's canonical model is Claude, so a marker should be injected")
		require.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl)
		assert.Equal(t, profileID, out.Model, "the wire model must stay the profile ID")
		assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl, "the shared request was mutated")
	})

	t.Run("an alias without model_name still judges the opaque ID", func(t *testing.T) {
		req := chatReqWithText("stable prefix")
		req.Provider, req.Model = schemas.Bedrock, profileID

		assert.Same(t, req, promptCacheChatRequest(aliasCtx(nil), promptCacheOn(), schemas.Bedrock, req))
	})
}

// TestPromptCacheDispatch_CallerMarkerSurvivesUnchanged proves the two guarantees
// compose: a caller that set its own marker gets the request through untouched, and
// nothing extra is added on top of it.
func TestPromptCacheDispatch_CallerMarkerSurvivesUnchanged(t *testing.T) {
	req := responsesReqWithText("stable prefix")
	req.Input[0].Content.ContentBlocks = append(req.Input[0].Content.ContentBlocks,
		schemas.ResponsesMessageContentBlock{
			Type:         schemas.ResponsesInputMessageContentBlockTypeText,
			Text:         schemas.Ptr("caller marked this"),
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
		})

	out := promptCacheResponsesRequest(nil, promptCacheOn(), schemas.Anthropic, req)

	blocks := out.Input[0].Content.ContentBlocks
	assert.Nil(t, blocks[0].CacheControl, "no marker may be added when the caller already set one")
	require.NotNil(t, blocks[1].CacheControl, "the caller's own marker must survive")
}

// TestPromptCacheDispatch_HonoursPerRequestOverride checks the override reaches the
// dispatch helpers, and that turning it on for one request still does not write back
// onto the shared request or the shared provider config.
func TestPromptCacheDispatch_HonoursPerRequestOverride(t *testing.T) {
	ctxWith := func(v bool) *schemas.BifrostContext {
		c := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		c.SetValue(schemas.BifrostContextKeyPromptCacheAutoInject, v)
		return c
	}

	t.Run("header turns a configured-off provider on", func(t *testing.T) {
		config := &schemas.ProviderConfig{PromptCache: &schemas.PromptCacheConfig{AutoInject: false}}
		req := responsesReqWithText("stable prefix")

		out := promptCacheResponsesRequest(ctxWith(true), config, schemas.Anthropic, req)

		require.NotSame(t, req, out)
		assert.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl, "override should have enabled injection")
		assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl, "the shared request was mutated")
		assert.False(t, config.PromptCache.AutoInject, "the shared provider config was written through")
	})

	t.Run("header opts a request out of an enabled provider", func(t *testing.T) {
		req := responsesReqWithText("stable prefix")

		out := promptCacheResponsesRequest(ctxWith(false), promptCacheOn(), schemas.Anthropic, req)

		assert.Same(t, req, out, "an opted-out request should dispatch unchanged")
		assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl)
	})

	t.Run("header cannot enable an unconfigured provider", func(t *testing.T) {
		req := responsesReqWithText("stable prefix")

		out := promptCacheResponsesRequest(ctxWith(true), &schemas.ProviderConfig{}, schemas.Anthropic, req)

		assert.Same(t, req, out, "a header must not manufacture operator opt-in")
		assert.Nil(t, req.Input[0].Content.ContentBlocks[0].CacheControl)
	})
}

// stubProvider satisfies schemas.Provider for the dispatch seam; only GetProviderKey is
// ever called by prepareResponsesRequest. Everything else panics on the nil embed.
type stubProvider struct {
	schemas.Provider
	key schemas.ModelProvider
}

func (s stubProvider) GetProviderKey() schemas.ModelProvider { return s.key }

// namespaceCapableStub is a provider that answers the namespace question itself, the
// way Bedrock does from its surface resolver.
type namespaceCapableStub struct {
	stubProvider
	supported bool
}

func (s namespaceCapableStub) SupportsResponsesNamespaceTools(*schemas.BifrostContext, schemas.Key, string) bool {
	return s.supported
}

func responsesReqWithNamespaces(provider schemas.ModelProvider) *schemas.BifrostResponsesRequest {
	req := responsesReqWithText("Test the tools")
	req.Provider = provider
	nested := func(name string) schemas.ResponsesTool {
		return schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: new(name), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
	}
	req.Params = &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeNamespace, Name: new("namespace_a"), ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{nested("js")}}},
		{Type: schemas.ResponsesToolTypeNamespace, Name: new("namespace_b"), ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{nested("js")}}},
	}}
	return req
}

// TestPrepareResponsesRequest_FlattensForUnsupportedWireAndIsolatesSharedRequest is the
// dispatch-seam half of issue #7048: an attempt against a wire without namespace support
// gets flattened, prefixed tools, and the shared request keeps the caller's namespaces
// for the next attempt.
func TestPrepareResponsesRequest_FlattensForUnsupportedWireAndIsolatesSharedRequest(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := responsesReqWithNamespaces(schemas.Anthropic)

	out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, req)

	require.Nil(t, bifrostErr)
	require.NotSame(t, req, out)
	require.Len(t, out.Params.Tools, 2)
	assert.Equal(t, "namespace_a__js", *out.Params.Tools[0].Name)
	assert.Equal(t, "namespace_b__js", *out.Params.Tools[1].Name)
	assert.Equal(t, schemas.ResponsesToolTypeNamespace, req.Params.Tools[0].Type, "the shared request was mutated")

	// The chat fallback must see function tools, not an empty list.
	chat := out.ToChatRequest()
	require.NotNil(t, chat)
	require.Len(t, chat.Params.Tools, 2)
}

func TestPrepareResponsesRequest_PassesThroughForOpenAI(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := responsesReqWithNamespaces(schemas.OpenAI)

	out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.OpenAI}, schemas.Key{}, req)

	require.Nil(t, bifrostErr)
	assert.Same(t, req, out, "OpenAI understands namespace tools; the request must dispatch unchanged")
}

func TestPrepareResponsesRequest_ProviderAnswerWins(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := responsesReqWithNamespaces(schemas.Bedrock)

	out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{},
		namespaceCapableStub{stubProvider: stubProvider{key: schemas.Bedrock}, supported: true}, schemas.Key{}, req)

	require.Nil(t, bifrostErr)
	assert.Same(t, req, out, "a provider that reports namespace support must not be flattened")
}

// TestPrepareResponsesRequest_AliasesTravelWithThePreparedRequest pins the ownership
// rule: the alias map is request state, carried on the prepared copy and applied to
// that attempt's response. A later attempt on a wire that accepts namespaces gets the
// shared request back with no map, so nothing from the earlier attempt can leak into
// its response, without any context key or process-wide store.
func TestPrepareResponsesRequest_AliasesTravelWithThePreparedRequest(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := responsesReqWithNamespaces(schemas.Anthropic)

	// Attempt 1: unsupported wire, the prepared copy carries the map.
	first, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, req)
	require.Nil(t, bifrostErr)
	require.Len(t, first.NamespaceToolAliases, 2, "attempt 1 must carry the aliases it produced")
	assert.Nil(t, req.NamespaceToolAliases, "the shared request never carries a map")

	// Attempt 2: supported wire on the same request, nothing to restore.
	req.Provider = schemas.OpenAI
	second, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.OpenAI}, schemas.Key{}, req)
	require.Nil(t, bifrostErr)
	assert.Same(t, req, second)
	assert.Nil(t, second.NamespaceToolAliases)

	// Restoring attempt 2's response with attempt 2's (empty) map leaves it untouched.
	resp := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("c"), Name: new("namespace_a__js"), Arguments: new("{}")},
	}}}
	providerUtils.RestoreResponsesToolCalls(second, resp)
	assert.Equal(t, "namespace_a__js", *resp.Output[0].Name)
	assert.Nil(t, resp.Output[0].Namespace)
}

// The streaming path restores through a wrapped PostHookRunner built from the prepared
// request's map, so every chunk reaches the post hooks with the caller's names.
func TestWrapResponsesToolRestorePostHookRunner_Namespace(t *testing.T) {
	aliases := &schemas.BifrostResponsesRequest{NamespaceToolAliases: map[string]schemas.NamespaceToolAlias{"namespace_a__js": {Namespace: "namespace_a", Name: "js"}}}
	var seen *schemas.BifrostResponse
	inner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		seen = result
		return result, err
	}
	chunk := func() *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
			Item: &schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("c"), Name: new("namespace_a__js"), Arguments: new("{}")}},
		}}
	}

	wrapped := providerUtils.WrapResponsesToolRestorePostHookRunner(inner, aliases)
	wrapped(nil, chunk(), nil)
	require.NotNil(t, seen)
	assert.Equal(t, "js", *seen.ResponsesStreamResponse.Item.Name)
	assert.Equal(t, "namespace_a", *seen.ResponsesStreamResponse.Item.Namespace)

	// No aliases: the runner is returned as is and chunks pass through untouched.
	plain := providerUtils.WrapResponsesToolRestorePostHookRunner(inner, nil)
	plain(nil, chunk(), nil)
	assert.Equal(t, "namespace_a__js", *seen.ResponsesStreamResponse.Item.Name)
}

// Only a flattened wire Bifrost translates, which cannot encrypt tool arguments, marks the
// prepared copy, so restored calls tell Codex the collaboration message is plain text.
func TestPrepareResponsesRequest_PlaintextToolArgsOnTranslatedWiresOnly(t *testing.T) {
	cases := []struct {
		name     string
		provider schemas.Provider
		model    string
		want     bool
	}{
		{"gemini", stubProvider{key: schemas.Gemini}, "gemini-4-neon", true},
		{"bedrock converse claude", namespaceCapableStub{stubProvider: stubProvider{key: schemas.Bedrock}}, "anthropic.claude-sonnet-5-5", true},
		{"bedrock gpt flattened", namespaceCapableStub{stubProvider: stubProvider{key: schemas.Bedrock}}, "openai.gpt-5.6-sol", false},
		{"third-party wire", stubProvider{key: schemas.DeepSeek}, "deepseek-v4.1-flash", false},
		{"openai keeps namespaces", stubProvider{key: schemas.OpenAI}, "gpt-5.6-sol", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := responsesReqWithNamespaces(tc.provider.GetProviderKey())
			req.Model = tc.model

			out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, tc.provider, schemas.Key{}, req)

			require.Nil(t, bifrostErr)
			assert.Equal(t, tc.want, out.PlaintextToolArgs)
			assert.False(t, req.PlaintextToolArgs, "the shared request was marked")
		})
	}
}

// Codex >= 0.147 sends a "functions" namespace on every request. It is the default
// namespace by definition, so it is unwrapped for EVERY provider, including ones
// whose wire accepts namespaces: Bedrock Mantle reserves the name and 400s, and on
// OpenAI the unwrap is a no-op semantically.
func TestPrepareResponsesRequest_UnwrapsFunctionsNamespaceForEveryWire(t *testing.T) {
	functionsNS := schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeNamespace,
		Name: new("functions"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeFunction, Name: new("wait"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
		}},
	}

	t.Run("namespace-capable provider still gets it unwrapped", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := responsesReqWithNamespaces(schemas.Bedrock)
		req.Params.Tools = []schemas.ResponsesTool{functionsNS, req.Params.Tools[0]}

		out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{},
			namespaceCapableStub{stubProvider: stubProvider{key: schemas.Bedrock}, supported: true}, schemas.Key{}, req)

		require.Nil(t, bifrostErr)
		require.NotSame(t, req, out)
		require.Len(t, out.Params.Tools, 2)
		assert.Equal(t, schemas.ResponsesToolTypeFunction, out.Params.Tools[0].Type)
		assert.Equal(t, "wait", *out.Params.Tools[0].Name, "functions members are hoisted without a prefix")
		assert.Equal(t, schemas.ResponsesToolTypeNamespace, out.Params.Tools[1].Type, "other namespaces pass through on a capable wire")
		assert.Equal(t, schemas.ResponsesToolTypeNamespace, req.Params.Tools[0].Type, "the shared request was mutated")
	})

	t.Run("flattening wire hoists functions members without a prefix", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := responsesReqWithNamespaces(schemas.Anthropic)
		req.Params.Tools = []schemas.ResponsesTool{functionsNS, req.Params.Tools[0]}

		out, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Anthropic}, schemas.Key{}, req)

		require.Nil(t, bifrostErr)
		require.Len(t, out.Params.Tools, 2)
		assert.Equal(t, "wait", *out.Params.Tools[0].Name)
		assert.Equal(t, "namespace_a__js", *out.Params.Tools[1].Name)
	})
}

// captureBody records each request body the server receives, then replies with status and body.
func captureBody(mu *sync.Mutex, bodies *[]string, status int, reply string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}
}

const billingHeaderFixture = "x-anthropic-billing-header: cc_version=2.1.270.42c; cc_entrypoint=cli; cc_is_subagent=true;"

func billingHeaderRequest(t testing.TB, header ...string) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest) {
	t.Helper()
	ctx := schemas.NewBifrostContextWithValue(context.Background(), schemas.NoDeadline, schemas.BifrostContextKeyIntegrationType, "anthropic")
	var incoming anthropic.AnthropicMessageRequest
	require.NoError(t, schemas.Unmarshal([]byte(`{
		"model":"openai/gpt-4o-mini","max_tokens":64,
		"system":[
			{"type":"text","text":"`+billingHeaderFixture+`"},
			{"type":"text","text":"Stable instructions","cache_control":{"type":"ephemeral"}}
		],
		"messages":[{"role":"user","content":"Hello"}]
	}`), &incoming))
	if len(header) > 0 {
		incoming.System.ContentBlocks[0].Text = schemas.Ptr(header[0])
	}
	req := incoming.ToBifrostResponsesRequest(ctx)
	req.ExtractAnthropicBillingHeader()
	return ctx, req
}

func TestBillingHeaderNormalizedIngress(t *testing.T) {
	_, req := billingHeaderRequest(t)
	require.Len(t, req.Input[0].Content.ContentBlocks, 1)
	assert.Equal(t, "Stable instructions", *req.Input[0].Content.ContentBlocks[0].Text)
}

func TestBillingHeaderNonAnthropicNoCopy(t *testing.T) {
	ctx, req := billingHeaderRequest(t)
	out, bifrostErr := prepareResponsesRequest(ctx, nil, stubProvider{key: schemas.OpenAI}, schemas.Key{}, req)
	require.Nil(t, bifrostErr)
	assert.Same(t, req, out, "non-Anthropic attempts must reuse the normalized input")
}

func TestBillingHeaderRawPassthrough(t *testing.T) {
	ctx, req := billingHeaderRequest(t)
	req.Model = "claude-sonnet-4"
	req.RawRequestBody = []byte(`{"system":"` + billingHeaderFixture + `"}`)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	out := restoreResponsesBillingHeader(ctx, schemas.Anthropic, req)
	assert.Same(t, req, out, "raw passthrough does not need a normalized copy")
	assert.Contains(t, string(out.RawRequestBody), billingHeaderFixture)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	assert.Len(t, restoreResponsesBillingHeader(ctx, schemas.Anthropic, req).Input[0].Content.ContentBlocks, 2)
}

func BenchmarkBillingHeaderNonAnthropic100MB(b *testing.B) {
	ctx, req := billingHeaderRequest(b)
	// Allocate 100 distinct 1 MiB payloads before timing. Filtering should neither
	// inspect them nor allocate a new message slice on subsequent GPT attempts.
	for i := 0; i < 100; i++ {
		req.Input = append(req.Input, schemas.ResponsesMessage{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(strings.Repeat("x", 1<<20))},
		})
	}
	b.ReportAllocs()
	var out *schemas.BifrostResponsesRequest
	for b.Loop() {
		out = restoreResponsesBillingHeader(ctx, schemas.OpenAI, req)
	}
	if out != req {
		b.Fatal("non-Anthropic attempt copied the request")
	}
}

func TestPrepareResponsesBillingHeaderModelFamily(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		base     schemas.ModelProvider
		alias    *schemas.AliasConfig
		keep     bool
	}{
		{name: "GPT", provider: schemas.OpenAI, model: "gpt-4o-mini"},
		{name: "Gemini", provider: schemas.Gemini, model: "gemini-2.5-flash"},
		{name: "self hosted opaque", provider: schemas.Ollama, model: "local-model"},
		{name: "custom OpenAI", provider: customOpenAIProviderKey, base: schemas.OpenAI, model: "deployment"},
		{name: "Anthropic opaque", provider: schemas.Anthropic, model: "deployment", keep: true},
		{name: "custom Anthropic opaque", provider: customAnthropicProviderKey, base: schemas.Anthropic, model: "deployment", keep: true},
		{name: "Anthropic", provider: schemas.Anthropic, model: "claude-sonnet-4", keep: true},
		{name: "Bedrock Claude", provider: schemas.Bedrock, model: "anthropic.claude-sonnet-4", keep: true},
		{name: "Vertex Claude", provider: schemas.Vertex, model: "claude-sonnet-4", keep: true},
		{name: "Azure Claude", provider: schemas.Azure, model: "claude-sonnet-4", keep: true},
		{name: "OpenRouter Claude", provider: schemas.OpenRouter, model: "anthropic/claude-sonnet-4", keep: true},
		{name: "Claude named GPT alias", provider: schemas.OpenAI, model: "claude-alias", alias: &schemas.AliasConfig{ModelID: "opaque", ModelFamily: schemas.Ptr(schemas.ModelFamilyOpenAI)}},
		{name: "opaque Claude alias", provider: schemas.Azure, model: "deployment", alias: &schemas.AliasConfig{ModelID: "opaque", ModelFamily: schemas.Ptr(schemas.ModelFamilyAnthropic)}, keep: true},
		{name: "canonical Claude alias", provider: schemas.OpenRouter, model: "deployment", alias: &schemas.AliasConfig{ModelID: "opaque", ModelName: schemas.Ptr("claude-sonnet-4")}, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, req := billingHeaderRequest(t)
			req.Provider, req.Model = tc.provider, tc.model
			if tc.base != "" {
				ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, tc.base)
			}
			if tc.alias != nil {
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: tc.model, Config: tc.alias})
			}
			before, err := providerUtils.MarshalSorted(req)
			require.NoError(t, err)
			out, bifrostErr := prepareResponsesRequest(ctx, nil, stubProvider{key: tc.provider}, schemas.Key{}, req)
			require.Nil(t, bifrostErr)
			if tc.keep {
				require.Len(t, out.Input[0].Content.ContentBlocks, 2)
				assert.Equal(t, billingHeaderFixture, *out.Input[0].Content.ContentBlocks[0].Text)
			} else {
				assert.Same(t, req, out)
				require.Len(t, out.Input[0].Content.ContentBlocks, 1)
				assert.Equal(t, "Stable instructions", *out.Input[0].Content.ContentBlocks[0].Text)
				assert.Equal(t, req.Input[0].Content.ContentBlocks[0].CacheControl, out.Input[0].Content.ContentBlocks[0].CacheControl)
			}
			after, err := providerUtils.MarshalSorted(req)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "preparation mutated the original request")
		})
	}
}

func TestPrepareResponsesBillingHeaderStableWireAndFallback(t *testing.T) {
	var previous []byte
	for _, header := range []string{billingHeaderFixture, "x-anthropic-billing-header: cc_version=2.1.270.abc; cch=fffff;"} {
		ctx, req := billingHeaderRequest(t, header)
		// Both directions: Claude -> GPT -> Claude, sharing the original input.
		for _, family := range []schemas.ModelFamily{schemas.ModelFamilyAnthropic, schemas.ModelFamilyOpenAI, schemas.ModelFamilyAnthropic} {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Config: &schemas.AliasConfig{ModelID: "deployment", ModelFamily: &family}})
			out, bifrostErr := prepareResponsesRequest(ctx, nil, stubProvider{key: schemas.OpenAI}, schemas.Key{}, req)
			require.Nil(t, bifrostErr)
			if family == schemas.ModelFamilyAnthropic {
				require.Len(t, out.Input[0].Content.ContentBlocks, 2)
				assert.Equal(t, header, *out.Input[0].Content.ContentBlocks[0].Text)
				continue
			}
			wire, err := providerUtils.MarshalSorted(openai.ToOpenAIResponsesRequest(ctx, out))
			require.NoError(t, err)
			assert.NotContains(t, string(wire), "x-anthropic-billing-header:")
			if previous != nil {
				assert.Equal(t, string(previous), string(wire))
			}
			previous = wire
		}
	}
}

// Capture at the provider boundary so all four dispatch paths must prepare the
// request, including Responses -> Chat conversion before streaming dispatch.
type billingHeaderCaptureProvider struct {
	stubProvider
	responses *schemas.BifrostResponsesRequest
	chat      *schemas.BifrostChatRequest
}

func (p *billingHeaderCaptureProvider) Responses(_ *schemas.BifrostContext, _ schemas.Key, r *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	p.responses = r
	return &schemas.BifrostResponsesResponse{}, nil
}

func (p *billingHeaderCaptureProvider) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, r *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.chat = r
	return &schemas.BifrostChatResponse{}, nil
}

func (p *billingHeaderCaptureProvider) ResponsesStream(_ *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, r *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.responses = r
	ch := make(chan *schemas.BifrostStreamChunk)
	close(ch)
	return ch, nil
}

func (p *billingHeaderCaptureProvider) ChatCompletionStream(_ *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, r *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.chat = r
	ch := make(chan *schemas.BifrostStreamChunk)
	close(ch)
	return ch, nil
}

func TestBillingHeaderDispatch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, chat := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/chat=%t", stream, chat), func(t *testing.T) {
				ctx, req := billingHeaderRequest(t)
				if chat {
					ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ChatCompletionRequest)
				}
				message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: req}}
				provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
				client := &Bifrost{}
				if stream {
					message.RequestType = schemas.ResponsesStreamRequest
					_, bifrostErr := client.handleProviderStreamRequest(provider, nil, message, schemas.Key{}, nil, nil)
					require.Nil(t, bifrostErr)
				} else {
					_, bifrostErr := client.handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
					require.Nil(t, bifrostErr)
				}
				var captured any
				if chat {
					require.NotNil(t, provider.chat)
					captured = provider.chat
				} else {
					require.NotNil(t, provider.responses)
					captured = provider.responses
				}
				body, err := providerUtils.MarshalSorted(captured)
				require.NoError(t, err)
				assert.NotContains(t, string(body), "x-anthropic-billing-header:")
				assert.Contains(t, string(body), "Stable instructions")
				require.Len(t, req.Input[0].Content.ContentBlocks, 1)
				assert.Equal(t, "Stable instructions", *req.Input[0].Content.ContentBlocks[0].Text)
			})
		}
	}
}

// TestChatCachePoint_StrippedForPrimaryKeptForBedrockFallback runs an OpenAI -> Bedrock fallback end to end.
func TestChatCachePoint_StrippedForPrimaryKeptForBedrockFallback(t *testing.T) {
	var mu sync.Mutex
	var openaiBodies, bedrockBodies []string

	primary := httptest.NewServer(captureBody(&mu, &openaiBodies, http.StatusInternalServerError,
		`{"error":{"message":"boom","type":"server_error"}}`))
	defer primary.Close()
	fallback := httptest.NewTLSServer(captureBody(&mu, &bedrockBodies, http.StatusOK,
		`{"output":{"message":{"role":"assistant","content":[{"text":"hello"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`))
	defer fallback.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, primary.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	account.AddProviderWithBaseURL(schemas.Bedrock, 1, 1, "")
	account.configs[schemas.Bedrock].NetworkConfig.MaxRetries = 0
	account.configs[schemas.Bedrock].NetworkConfig.InsecureSkipVerify = true
	account.SetKeysForProvider(schemas.Bedrock, []schemas.Key{{
		ID: "bedrock-key", Models: schemas.WhiteList{"*"}, Weight: 100,
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIATEST"),
			SecretKey: *schemas.NewSecretVar("secret"),
			Region:    schemas.NewSecretVar("us-east-1"),
			Endpoints: &schemas.BedrockEndpoints{Runtime: schemas.NewSecretVar(strings.TrimPrefix(fallback.URL, "https://"))},
		},
	}})
	client := newStreamTestClient(t, account)

	req := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("stable prefix")},
				{CachePoint: &schemas.CachePoint{Type: "default"}},
			}},
		}},
		Fallbacks: []schemas.Fallback{{Provider: schemas.Bedrock, Model: "anthropic.claude-3-5-haiku-20241022-v1:0"}},
	}

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	resp, bifrostErr := client.ChatCompletionRequest(ctx, req)
	if bifrostErr != nil && bifrostErr.Error != nil {
		t.Fatalf("fallback failed: %s", bifrostErr.Error.Message)
	}
	require.NotNil(t, resp)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, openaiBodies, 1, "primary was not attempted")
	require.Len(t, bedrockBodies, 1, "fallback was not attempted")
	assert.NotContains(t, openaiBodies[0], "cachePoint", "primary wire body leaked the Bedrock marker")
	assert.Contains(t, bedrockBodies[0], "cachePoint", "fallback lost the caller's cachePoint")
	assert.Len(t, req.Input[0].Content.ContentBlocks, 2, "caller's request was mutated")
}

func TestVertexPublisherChatDispatch(t *testing.T) {
	key := schemas.Key{Aliases: schemas.KeyAliases{"alias": {
		ModelID:        "meta/custom",
		VertexAliasCfg: &schemas.VertexAliasCfg{VertexEndpoint: &schemas.VertexEndpoint{Format: schemas.VertexEndpointOpenAIResponses, Publisher: "meta"}},
	}}}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			client := &Bifrost{}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Vertex, Model: "meta/custom",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hello")}}},
				Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Mode: new("pro")}},
			}
			provider := &logprobsResponsesProvider{billingHeaderCaptureProvider: billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.Vertex}}}
			dispatch := func() (*schemas.BifrostChatResponse, *schemas.BifrostError) {
				provider.chat, provider.responses, provider.streamed = nil, nil, nil
				if !stream {
					return client.dispatchChat(ctx, provider, nil, key, req, req)
				}
				hook := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return r, err
				}
				_, err := client.dispatchChatStream(ctx, provider, nil, key, req, hook, nil)
				if provider.streamed != nil {
					return provider.streamed.ChatResponse, err
				}
				return nil, err
			}
			ctx.SetValue(schemas.BifrostContextKeyCompatDroppedParams, []string{"service_tier"})
			_, err := dispatch()
			require.Nil(t, err)
			require.NotNil(t, provider.chat)
			assert.Equal(t, []string{"service_tier", "reasoning.mode"}, ctx.Value(schemas.BifrostContextKeyCompatDroppedParams))

			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "alias", Config: key.Aliases.ResolveConfig("alias")})
			chat, err := dispatch()
			require.Nil(t, err)
			require.NotNil(t, provider.responses)
			require.NotNil(t, chat)
			assert.Equal(t, schemas.ResponsesRequest, chat.ExtraFields.ConvertedRequestType)
			assert.NotEmpty(t, chat.Model)
			body, marshalErr := providerUtils.MarshalSorted(openai.ToOpenAIResponsesRequest(ctx, provider.responses))
			require.NoError(t, marshalErr)
			assert.Equal(t, "pro", providerUtils.GetJSONField(body, "reasoning.mode").Str)
			assert.Equal(t, []string{"service_tier"}, ctx.Value(schemas.BifrostContextKeyCompatDroppedParams))
			assert.Nil(t, ctx.Value(schemas.BifrostContextKeyChangeRequestType))

			req.Params = &schemas.ChatParameters{Seed: new(123)}
			ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
			_, err = dispatch()
			require.NotNil(t, err)
			assert.Equal(t, 400, err.EffectiveHTTPStatus())
			assert.Nil(t, provider.responses)
			assert.Equal(t, schemas.ResponsesRequest, ctx.Value(schemas.BifrostContextKeyChangeRequestType))

			ctx.ClearValue(schemas.BifrostContextKeyChangeRequestType)
			req.Params = nil
			_, err = dispatch()
			require.Nil(t, err)
			require.NotNil(t, provider.responses)
			ctx.ClearValue(schemas.BifrostContextKeyResolvedAlias)
			_, err = dispatch()
			require.Nil(t, err)
			assert.NotNil(t, provider.chat)
			assert.Nil(t, provider.responses)
		})
	}
}

// TestChatReasoningModeDispatch: reasoning.mode only exists on the OpenAI Responses
// API, so a chat request that sets it must reach Responses on OpenAI/Azure wires
// (custom providers resolve through their base type) and stay on chat everywhere
// else, where the drop is reported through the compat dropped-params list.
func TestChatReasoningModeDispatch(t *testing.T) {
	cases := []struct {
		name          string
		key           schemas.ModelProvider
		base          schemas.ModelProvider
		mode          *string
		wantResponses bool
		wantDropped   bool
	}{
		{name: "openai with mode", key: schemas.OpenAI, mode: new("pro"), wantResponses: true},
		{name: "azure with mode", key: schemas.Azure, mode: new("pro"), wantResponses: true},
		{name: "custom openai with mode", key: "my-openai", base: schemas.OpenAI, mode: new("pro"), wantResponses: true},
		{name: "openai without mode", key: schemas.OpenAI},
		{name: "anthropic with mode", key: schemas.Anthropic, mode: new("pro"), wantDropped: true},
		{name: "anthropic without mode", key: schemas.Anthropic},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if tc.base != "" {
					ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, tc.base)
				}
				prior := []string{"service_tier"}
				ctx.SetValue(schemas.BifrostContextKeyCompatDroppedParams, prior)
				req := &schemas.BifrostChatRequest{
					Provider: tc.key,
					Model:    "gpt-6-luna",
					Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
					Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: new("low"), Mode: tc.mode}},
				}
				message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
				provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: tc.key}}
				client := &Bifrost{}
				if stream {
					message.RequestType = schemas.ChatCompletionStreamRequest
					_, bifrostErr := client.handleProviderStreamRequest(provider, nil, message, schemas.Key{}, nil, nil)
					require.Nil(t, bifrostErr)
				} else {
					_, bifrostErr := client.handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
					require.Nil(t, bifrostErr)
				}

				changeType, _ := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType)
				if tc.wantResponses {
					require.NotNil(t, provider.responses, "reasoning.mode must route the chat request to the Responses API")
					assert.Nil(t, provider.chat)
					require.NotNil(t, provider.responses.Params)
					require.NotNil(t, provider.responses.Params.Reasoning)
					require.NotNil(t, provider.responses.Params.Reasoning.Mode)
					assert.Equal(t, "pro", *provider.responses.Params.Reasoning.Mode)
					assert.Equal(t, schemas.ResponsesRequest, changeType)
				} else {
					require.NotNil(t, provider.chat)
					assert.Nil(t, provider.responses)
					assert.Empty(t, changeType)
				}

				dropped, _ := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
				if tc.wantDropped {
					assert.Equal(t, []string{"service_tier", "reasoning.mode"}, dropped)
				} else {
					assert.Equal(t, []string{"service_tier"}, dropped)
				}
				assert.Equal(t, []string{"service_tier"}, prior, "the caller's dropped slice must not be mutated in place")
			})
		}
	}

	// The Responses API has no n, so a mode request asking for several choices on
	// OpenAI/Azure is rejected instead of silently returning one.
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("openai with mode and n=2/stream=%t", stream), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-6-luna",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
				Params:   &schemas.ChatParameters{N: new(2), Reasoning: &schemas.ChatReasoning{Mode: new("pro")}},
			}
			message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
			provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
			client := &Bifrost{}
			var bifrostErr *schemas.BifrostError
			if stream {
				message.RequestType = schemas.ChatCompletionStreamRequest
				_, bifrostErr = client.handleProviderStreamRequest(provider, nil, message, schemas.Key{}, nil, nil)
			} else {
				_, bifrostErr = client.handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
			}
			require.NotNil(t, bifrostErr, "mode with n=2 must be rejected, not served as one choice")
			require.NotNil(t, bifrostErr.StatusCode)
			assert.Equal(t, 400, *bifrostErr.StatusCode)
			assert.Contains(t, bifrostErr.Error.Message, "n > 1")
			assert.Nil(t, provider.responses)
			assert.Nil(t, provider.chat)
		})
	}

	// Chat parameters with no Responses equivalent would be dropped silently by the
	// conversion, so a mode request that sets any of them is rejected, naming each one.
	unsupported := []struct {
		name   string
		want   []string
		params schemas.ChatParameters
	}{
		{name: "stop", want: []string{"stop"}, params: schemas.ChatParameters{Stop: []string{"END"}}},
		{name: "seed", want: []string{"seed"}, params: schemas.ChatParameters{Seed: new(7)}},
		{name: "logit_bias", want: []string{"logit_bias"}, params: schemas.ChatParameters{LogitBias: &map[string]float64{"50256": -100}}},
		{name: "presence_penalty", want: []string{"presence_penalty"}, params: schemas.ChatParameters{PresencePenalty: new(0.5)}},
		{name: "frequency_penalty", want: []string{"frequency_penalty"}, params: schemas.ChatParameters{FrequencyPenalty: new(0.5)}},
		{name: "audio modality", want: []string{"audio"}, params: schemas.ChatParameters{Modalities: []string{"text", "audio"}}},
		{name: "prediction", want: []string{"prediction"}, params: schemas.ChatParameters{Prediction: &schemas.ChatPrediction{Type: "content", Content: "x"}}},
		{name: "web_search_options", want: []string{"web_search_options"}, params: schemas.ChatParameters{WebSearchOptions: &schemas.ChatWebSearchOptions{}}},
		{name: "several at once", want: []string{"n > 1", "stop", "seed"}, params: schemas.ChatParameters{N: new(3), Stop: []string{"END"}, Seed: new(1)}},
	}
	for _, tc := range unsupported {
		t.Run("openai with mode and "+tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			params := tc.params
			params.Reasoning = &schemas.ChatReasoning{Mode: new("pro")}
			req := &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-6-luna",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
				Params:   &params,
			}
			message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
			provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
			_, bifrostErr := (&Bifrost{}).handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
			require.NotNil(t, bifrostErr, "%s must be rejected, not dropped by the Responses conversion", tc.name)
			require.NotNil(t, bifrostErr.StatusCode)
			assert.Equal(t, 400, *bifrostErr.StatusCode)
			for _, field := range tc.want {
				assert.Contains(t, bifrostErr.Error.Message, field)
			}
			assert.Nil(t, provider.responses)
			assert.Nil(t, provider.chat)
		})
	}

	// Values the conversion keeps or that ask for nothing must still route.
	t.Run("openai with mode and harmless chat params", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-6-luna",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
			Params: &schemas.ChatParameters{
				N: new(1), LogProbs: new(false), Modalities: []string{"text"}, Stop: []string{},
				Reasoning: &schemas.ChatReasoning{Mode: new("pro")},
			},
		}
		message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
		provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
		_, bifrostErr := (&Bifrost{}).handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
		require.Nil(t, bifrostErr)
		require.NotNil(t, provider.responses)
	})

	// A raw-body request is sent upstream byte for byte, so it is never converted (the
	// chat body would reach /responses), never rejected for n, and never reported as
	// dropping a mode its body still carries.
	for _, key := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s raw body with mode and n=2/stream=%t", key, stream), func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
				ctx.SetValue(schemas.BifrostContextKeyCompatDroppedParams, []string{"service_tier"})
				req := &schemas.BifrostChatRequest{
					Provider:       key,
					Model:          "gpt-6-luna",
					Input:          []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
					Params:         &schemas.ChatParameters{N: new(2), Reasoning: &schemas.ChatReasoning{Mode: new("pro")}},
					RawRequestBody: []byte(`{"model":"gpt-6-luna","n":2,"reasoning":{"mode":"pro"},"messages":[{"role":"user","content":"Reply with OK."}]}`),
				}
				message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
				provider := &billingHeaderCaptureProvider{stubProvider: stubProvider{key: key}}
				client := &Bifrost{}
				var bifrostErr *schemas.BifrostError
				if stream {
					message.RequestType = schemas.ChatCompletionStreamRequest
					_, bifrostErr = client.handleProviderStreamRequest(provider, nil, message, schemas.Key{}, nil, nil)
				} else {
					_, bifrostErr = client.handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
				}
				require.Nil(t, bifrostErr, "a raw-body request must not be rejected or rewritten")
				require.NotNil(t, provider.chat, "a raw-body chat request must stay on the chat endpoint")
				assert.Nil(t, provider.responses)
				changeType, _ := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType)
				assert.Empty(t, changeType)
				dropped, _ := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
				assert.Equal(t, []string{"service_tier"}, dropped, "the raw body still carries reasoning.mode")
			})
		}
	}
}

var reasoningModeLogProbs = []schemas.ResponsesOutputMessageContentTextLogProb{{Bytes: []int{79, 75}, LogProb: -0.01, Token: "OK", TopLogProbs: []schemas.LogProb{}}}

// logprobsResponsesProvider answers Responses with output_text logprobs; its stream
// pushes one output_text.delta carrying them through the runner dispatch hands it.
type logprobsResponsesProvider struct {
	billingHeaderCaptureProvider
	streamed *schemas.BifrostResponse
}

func (p *logprobsResponsesProvider) Responses(_ *schemas.BifrostContext, _ schemas.Key, r *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	p.responses = r
	return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type: new(schemas.ResponsesMessageTypeMessage),
		Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type:                              schemas.ResponsesOutputMessageContentTypeText,
			Text:                              new("OK"),
			ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{LogProbs: reasoningModeLogProbs},
		}}},
	}}}, nil
}

func (p *logprobsResponsesProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, r *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.responses = r
	p.streamed, _ = postHookRunner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Type:     schemas.ResponsesStreamResponseTypeOutputTextDelta,
		Delta:    new("OK"),
		LogProbs: reasoningModeLogProbs,
	}}, nil)
	ch := make(chan *schemas.BifrostStreamChunk)
	close(ch)
	return ch, nil
}

// TestChatReasoningModeForwardsLogProbs: a reasoning.mode chat request asking for
// logprobs is served through Responses with the output_text include, and the returned
// token logprobs come back on the chat choice, streamed or not.
func TestChatReasoningModeForwardsLogProbs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-6-luna",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Reply with OK.")}}},
				Params:   &schemas.ChatParameters{LogProbs: new(true), TopLogProbs: new(2), Reasoning: &schemas.ChatReasoning{Mode: new("pro")}},
			}
			message := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: req}}
			provider := &logprobsResponsesProvider{billingHeaderCaptureProvider: billingHeaderCaptureProvider{stubProvider: stubProvider{key: schemas.OpenAI}}}
			client := &Bifrost{}

			var chat *schemas.BifrostChatResponse
			if stream {
				message.RequestType = schemas.ChatCompletionStreamRequest
				passthrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return r, e
				}
				_, bifrostErr := client.handleProviderStreamRequest(provider, nil, message, schemas.Key{}, passthrough, nil)
				require.Nil(t, bifrostErr, "logprobs must not block the reasoning.mode reroute")
				require.NotNil(t, provider.streamed)
				chat = provider.streamed.ChatResponse
			} else {
				resp, bifrostErr := client.handleProviderRequest(provider, nil, message, schemas.Key{}, nil)
				require.Nil(t, bifrostErr, "logprobs must not block the reasoning.mode reroute")
				chat = resp.ChatResponse
			}

			require.NotNil(t, provider.responses, "reasoning.mode must route the chat request to the Responses API")
			require.NotNil(t, provider.responses.Params)
			assert.Contains(t, provider.responses.Params.Include, schemas.ResponsesIncludeOutputTextLogProbs)
			require.NotNil(t, provider.responses.Params.TopLogProbs)
			assert.Equal(t, 2, *provider.responses.Params.TopLogProbs)

			require.NotNil(t, chat)
			require.Len(t, chat.Choices, 1)
			lp := chat.Choices[0].LogProbs
			require.NotNil(t, lp, "returned logprobs must reach the chat choice")
			require.Len(t, lp.Content, 1)
			assert.Equal(t, "OK", lp.Content[0].Token)
		})
	}
}

// Drive the real custom OpenAI decoder through reasoning.mode dispatch and back to Chat.
func TestChatReasoningModePreservesZeroUsage(t *testing.T) {
	for _, tc := range []struct{ usage, want string }{
		{`{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`},
		{`{"input_tokens":12,"output_tokens":0,"total_tokens":12}`, `{"prompt_tokens":12,"completion_tokens":0,"total_tokens":12}`},
		{`{"input_tokens":0,"total_tokens":12}`, `{"prompt_tokens":0,"total_tokens":12}`},
		{`{"input_tokens":null,"output_tokens":null,"total_tokens":12}`, `{"total_tokens":12}`},
		{`{"total_tokens":12}`, `{"total_tokens":12}`},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.usage, streaming), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/responses" {
						t.Errorf("unexpected route: %s", r.URL.Path)
						w.WriteHeader(404)
						return
					}
					body := `{"id":"resp-usage","object":"response","model":"fixture","status":"completed","output":[],"usage":` + tc.usage + `}`
					if streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, `data: {"type":"response.completed","sequence_number":1,"response":`+body+"}\n\n")
					} else {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, body)
					}
				}))
				defer server.Close()
				config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, AllowPrivateNetwork: true}, CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, CustomProviderKey: "zero-usage-fixture"}}
				provider := openai.NewOpenAIProvider(config, NewNoOpLogger())
				ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
				request := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: "zero-usage-fixture", Model: "fixture", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}}}, Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Mode: schemas.Ptr("pro")}}}}}
				check := func(response *schemas.BifrostChatResponse) {
					t.Helper()
					require.NotNil(t, response)
					require.NotNil(t, response.Usage)
					wire, err := schemas.MarshalSorted(response.WithPreservedUsage())
					require.NoError(t, err)
					var body struct{ Usage json.RawMessage }
					require.NoError(t, json.Unmarshal(wire, &body))
					require.JSONEq(t, tc.want, string(body.Usage))
				}
				client := &Bifrost{}
				key := schemas.Key{Value: *schemas.NewSecretVar("fixture-only")}
				if !streaming {
					response, err := client.handleProviderRequest(provider, config, request, key, nil)
					require.Nil(t, err)
					check(response.ChatResponse)
					return
				}
				request.RequestType = schemas.ChatCompletionStreamRequest
				hook := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return r, e
				}
				ch, err := client.handleProviderStreamRequest(provider, config, request, key, hook, nil)
				require.Nil(t, err)
				var responses []*schemas.BifrostChatResponse
				for chunk := range ch {
					require.Nil(t, chunk.BifrostError)
					if chunk.BifrostChatResponse != nil && chunk.BifrostChatResponse.Usage != nil {
						responses = append(responses, chunk.BifrostChatResponse)
					}
				}
				require.Len(t, responses, 1)
				check(responses[0])
			})
		}
	}
}

// customToolStub answers chat and Responses calls the way a model without custom tool
// support does: a function call to the rewritten tool, with the input wrapped.
type customToolStub struct {
	stubProvider
	chatReq      *schemas.BifrostChatRequest
	responsesReq *schemas.BifrostResponsesRequest
}

func (s *customToolStub) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	s.chatReq = req
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		FinishReason: new("tool_calls"),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
				ID: new("call_1"), Type: new("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("code_exec"), Arguments: `{"input":"print(1)"}`},
			}}},
		}},
	}}}, nil
}

func (s *customToolStub) ChatCompletionStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	s.chatReq = req
	chunk := func(finish *string, calls ...schemas.ChatAssistantMessageToolCall) {
		runner(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
			FinishReason:             finish,
			ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{ToolCalls: calls}},
		}}}}, nil)
	}
	chunk(nil, schemas.ChatAssistantMessageToolCall{ID: new("call_1"), Type: new("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: new("code_exec")}})
	chunk(nil, schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"input":"print(1)"}`}})
	chunk(new("tool_calls"))
	return nil, nil
}

func customFunctionCallItem() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		ID:                   new("fc_1"),
		Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
		Status:               new("completed"),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_1"), Name: new("code_exec"), Arguments: new(`{"input":"print(1)"}`)},
	}
}

func (s *customToolStub) Responses(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	s.responsesReq = req
	return &schemas.BifrostResponsesResponse{Status: new(schemas.ResponsesResponseStatusCompleted), Output: []schemas.ResponsesMessage{customFunctionCallItem()}}, nil
}

func (s *customToolStub) ResponsesStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	s.responsesReq = req
	item := customFunctionCallItem()
	added := item
	added.ResponsesToolMessage = &schemas.ResponsesToolMessage{CallID: item.CallID, Name: item.Name, Arguments: new("")}
	for _, event := range []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: new(0), Item: &added},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: new(0), ItemID: item.ID, Delta: new(`{"input":"print(1)"}`)},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, OutputIndex: new(0), ItemID: item.ID, Arguments: new(`{"input":"print(1)"}`)},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: new(0), Item: &item},
		{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{item}}},
	} {
		runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
	}
	return nil, nil
}

func customToolChatRequest(provider schemas.ModelProvider, model string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: provider,
		Model:    model,
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("run it")}}},
		Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
			Type:   schemas.ChatToolTypeCustom,
			Custom: &schemas.ChatToolCustom{Name: "code_exec", Format: &schemas.ChatToolCustomFormat{Type: "text"}},
		}}},
	}
}

func requireRestoredCustomCall(t *testing.T, calls []schemas.ChatAssistantMessageToolCall, input string) {
	t.Helper()
	require.Len(t, calls, 1)
	require.Equal(t, "custom", *calls[0].Type)
	require.NotNil(t, calls[0].Custom)
	require.Equal(t, "code_exec", *calls[0].Custom.Name)
	require.Equal(t, input, calls[0].Custom.Input)
}

// collectChatStream runs a dispatchChatStream attempt against the stub and accumulates the
// tool calls the caller saw.
func collectChatStream(t *testing.T, ctx *schemas.BifrostContext, stub *customToolStub, req *schemas.BifrostChatRequest) []schemas.ChatAssistantMessageToolCall {
	t.Helper()
	calls := map[uint16]*schemas.ChatAssistantMessageToolCall{}
	runner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if result == nil || result.ChatResponse == nil {
			return result, err
		}
		for _, choice := range result.ChatResponse.Choices {
			if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
				continue
			}
			for _, tc := range choice.Delta.ToolCalls {
				acc, ok := calls[tc.Index]
				if !ok {
					acc = &schemas.ChatAssistantMessageToolCall{Index: tc.Index}
					calls[tc.Index] = acc
				}
				if tc.Type != nil {
					acc.Type = tc.Type
				}
				if tc.Custom != nil {
					if acc.Custom == nil {
						acc.Custom = &schemas.ChatAssistantMessageToolCallCustom{}
					}
					if tc.Custom.Name != nil {
						acc.Custom.Name = tc.Custom.Name
					}
					acc.Custom.Input += tc.Custom.Input
				}
				acc.Function.Arguments += tc.Function.Arguments
			}
		}
		return result, err
	}
	_, bifrostErr := (&Bifrost{}).dispatchChatStream(ctx, stub, &schemas.ProviderConfig{}, schemas.Key{}, req, runner, nil)
	require.Nil(t, bifrostErr)
	var out []schemas.ChatAssistantMessageToolCall
	for i := uint16(0); int(i) < len(calls); i++ {
		out = append(out, *calls[i])
	}
	return out
}

// A chat custom tool rewritten to a function for a model without custom tools comes back
// to the caller as a custom call, on the chat wire and through the Responses conversion.
func TestDispatchChat_RestoresRewrittenCustomToolCalls(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stub := &customToolStub{stubProvider: stubProvider{key: schemas.Anthropic}}
		req := customToolChatRequest(schemas.Anthropic, "claude-sonnet-5-5")
		resp, bifrostErr := (&Bifrost{}).dispatchChat(ctx, stub, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
		require.Nil(t, bifrostErr)
		require.Equal(t, schemas.ChatToolTypeFunction, stub.chatReq.Params.Tools[0].Type)
		requireRestoredCustomCall(t, resp.Choices[0].Message.ChatAssistantMessage.ToolCalls, "print(1)")
	})
	t.Run("chat via responses", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
		stub := &customToolStub{stubProvider: stubProvider{key: schemas.OpenAI}}
		req := customToolChatRequest(schemas.OpenAI, "gpt-4o")
		resp, bifrostErr := (&Bifrost{}).dispatchChat(ctx, stub, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
		require.Nil(t, bifrostErr)
		require.Equal(t, schemas.ResponsesToolTypeFunction, stub.responsesReq.Params.Tools[0].Type)
		requireRestoredCustomCall(t, resp.Choices[0].Message.ChatAssistantMessage.ToolCalls, "print(1)")
	})
	t.Run("chat stream", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stub := &customToolStub{stubProvider: stubProvider{key: schemas.Anthropic}}
		calls := collectChatStream(t, ctx, stub, customToolChatRequest(schemas.Anthropic, "claude-sonnet-5-5"))
		requireRestoredCustomCall(t, calls, "print(1)")
		require.Empty(t, calls[0].Function.Arguments)
	})
	t.Run("chat stream via responses", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
		stub := &customToolStub{stubProvider: stubProvider{key: schemas.OpenAI}}
		calls := collectChatStream(t, ctx, stub, customToolChatRequest(schemas.OpenAI, "gpt-4o"))
		requireRestoredCustomCall(t, calls, "print(1)")
		require.Empty(t, calls[0].Function.Arguments)
	})
}
