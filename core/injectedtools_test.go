package bifrost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/toolsearch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeInjectedToolSource struct {
	tools    map[string]schemas.ChatTool
	maxDepth int
}

func (f fakeInjectedToolSource) GetInjectedTool(_ context.Context, clientName, toolName string) (schemas.ChatTool, error) {
	tool, ok := f.tools[clientName+"-"+toolName]
	if !ok {
		return schemas.ChatTool{}, errors.New("not found")
	}
	return schemas.DeepCopyChatTool(tool), nil // the MCP manager's contract: the caller owns the copy
}

func (f fakeInjectedToolSource) GetMaxAgentDepth() int { return f.maxDepth }

func tavilySearchTool() schemas.ChatTool {
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "tavily-search",
			Description: schemas.Ptr("Search the web"),
			Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
		},
	}
}

func webSearchConfig() *schemas.ProviderConfig {
	return &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
	}}
}

func testInjectedSet(t *testing.T) *injectedToolSet {
	t.Helper()
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, webSearchConfig(), schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)
	return set
}

func TestResolveInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}

	for _, rt := range []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest, schemas.ResponsesRequest, schemas.ResponsesStreamRequest} {
		set := resolveInjectedTools(context.Background(), src, webSearchConfig(), rt, nil)
		require.NotNil(t, set, "%s requests get the injected tool", rt)
		assert.True(t, set.isInjected("web_search"), "calls are classified by the configured name")
		assert.False(t, set.isInjected("tavily-search"), "the prefixed MCP name is never shown to the model")
		assert.Equal(t, 4, set.maxDepth)
	}

	assert.Nil(t, resolveInjectedTools(context.Background(), src, webSearchConfig(), schemas.EmbeddingRequest, nil), "only chat and responses carry tools")
	assert.Nil(t, resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{}, schemas.ChatCompletionRequest, nil))
	assert.Nil(t, resolveInjectedTools(context.Background(), src, nil, schemas.ChatCompletionRequest, nil))
	assert.Nil(t, resolveInjectedTools(context.Background(), nil, webSearchConfig(), schemas.ChatCompletionRequest, nil), "no MCP manager, nothing to inject")

	missing := webSearchConfig()
	missing.InjectedTools[0].ToolName = "crawl"
	assert.Nil(t, resolveInjectedTools(context.Background(), src, missing, schemas.ChatCompletionRequest, nil), "an unresolvable tool fails open")

	noDepth := fakeInjectedToolSource{tools: src.tools}
	assert.Equal(t, schemas.DefaultMaxAgentDepth, resolveInjectedTools(context.Background(), noDepth, webSearchConfig(), schemas.ChatCompletionRequest, nil).maxDepth)
}

func TestApplyInjectedToolsChat_ReplacesNativeWebSearch(t *testing.T) {
	set := testInjectedSet(t)
	weather := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_weather"}}
	original := &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude",
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				weather,
				{Type: "web_search_20250305", Name: "web_search", MaxUses: schemas.Ptr(3)},
				{Type: "openrouter:web_search"},
			},
			WebSearchOptions: &schemas.ChatWebSearchOptions{},
			ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
			}},
		},
	}

	got := applyInjectedToolsChat(original, set)

	require.NotSame(t, original, got)
	require.Len(t, got.Params.Tools, 2)
	assert.Equal(t, "get_weather", got.Params.Tools[0].Function.Name)
	assert.Equal(t, "web_search", got.Params.Tools[1].Function.Name)
	assert.Nil(t, got.Params.WebSearchOptions, "web_search_options would turn native search back on")
	assert.Equal(t, "web_search", got.Params.ToolChoice.ChatToolChoiceStruct.Function.Name,
		"a choice pinned to the native tool now pins the tool that replaced it")

	// Copy-on-write: a fallback to another provider reuses the original request.
	assert.Len(t, original.Params.Tools, 3)
	assert.NotNil(t, original.Params.WebSearchOptions)
	assert.Equal(t, "web_search", original.Params.ToolChoice.ChatToolChoiceStruct.Function.Name)
}

func TestApplyInjectedToolsChat_NoToolsAndDuplicates(t *testing.T) {
	set := testInjectedSet(t)

	bare := applyInjectedToolsChat(&schemas.BifrostChatRequest{Model: "m"}, set)
	require.NotNil(t, bare.Params)
	require.Len(t, bare.Params.Tools, 1, "every request gets the tool, even one that sent none")

	// The regular MCP auto-injection may already have added the same client tool.
	dup := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{tavilySearchTool()}}}, set)
	assert.Len(t, dup.Params.Tools, 1, "the injected tool is never declared twice")

	assert.Nil(t, applyInjectedToolsChat(nil, set))
	plain := &schemas.BifrostChatRequest{Model: "m"}
	assert.Same(t, plain, applyInjectedToolsChat(plain, nil))
}

func TestApplyInjectedToolsResponses_ReplacesNativeWebSearch(t *testing.T) {
	set := testInjectedSet(t)
	original := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt",
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather")},
				{Type: schemas.ResponsesToolTypeWebSearch},
				{Type: schemas.ResponsesToolTypeWebSearchPreview},
			},
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
				Type: schemas.ResponsesToolChoiceTypeWebSearchPreview,
			}},
		},
	}

	got := applyInjectedToolsResponses(original, set)

	require.Len(t, got.Params.Tools, 2)
	assert.Equal(t, "get_weather", *got.Params.Tools[0].Name)
	assert.Equal(t, schemas.ResponsesToolTypeFunction, got.Params.Tools[1].Type)
	assert.Equal(t, "web_search", *got.Params.Tools[1].Name)
	choice := got.Params.ToolChoice.ResponsesToolChoiceStruct
	assert.Equal(t, schemas.ResponsesToolChoiceTypeFunction, choice.Type)
	assert.Equal(t, "web_search", *choice.Name)

	assert.Len(t, original.Params.Tools, 3, "the shared request keeps the caller's tools for a fallback")
	assert.Equal(t, schemas.ResponsesToolChoiceTypeWebSearchPreview, original.Params.ToolChoice.ResponsesToolChoiceStruct.Type)
}

// The name decides replacement: a caller's function with the injected tool's name is
// replaced by it, and a choice pinning that name now pins the injected tool.
func TestApplyInjectedTools_ClientToolWithInjectedNameIsReplaced(t *testing.T) {
	set := testInjectedSet(t)
	own := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "web_search"}}
	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{Type: "web_search"}, own},
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
			Type: schemas.ChatToolChoiceTypeFunction, Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
		}},
	}}, set)
	require.Len(t, chat.Params.Tools, 1, "a model cannot be offered two tools with one name")
	assert.Equal(t, "Search the web", *chat.Params.Tools[0].Function.Description, "the injected tool won")
	assert.Equal(t, "web_search", chat.Params.ToolChoice.ChatToolChoiceStruct.Function.Name)

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		Tools: []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeWebSearch},
			{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("web_search")},
		},
		ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("web_search"),
		}},
	}}, set)
	require.Len(t, responses.Params.Tools, 1)
	assert.Equal(t, "Search the web", *responses.Params.Tools[0].Description)
	assert.Equal(t, "web_search", *responses.Params.ToolChoice.ResponsesToolChoiceStruct.Name)
}

// A native server tool is replaced by name too, not only a function: Anthropic names
// its server tools, and a request cannot declare two tools with one name.
func TestApplyInjectedToolsChat_NativeToolWithInjectedNameIsReplaced(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "code_execution", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)
	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{Type: "code_execution_20250522", Name: "code_execution"}},
	}}, set)
	require.Len(t, chat.Params.Tools, 1)
	assert.Equal(t, "code_execution", chat.Params.Tools[0].Function.Name)
}

// Only the tool named web_search replaces native web search. Any other injected tool
// is added next to whatever the caller sent, native web search and its choice included.
func TestApplyInjectedTools_OtherNamesLeaveNativeWebSearch(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)
	assert.Empty(t, set.webSearchName)

	pinNative := &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
		Type: schemas.ChatToolChoiceTypeFunction, Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
	}}
	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools:            []schemas.ChatTool{{Type: "web_search_20250305", Name: "web_search"}},
		WebSearchOptions: &schemas.ChatWebSearchOptions{},
		ToolChoice:       pinNative,
	}}, set)
	require.Len(t, chat.Params.Tools, 2)
	assert.Equal(t, "web_search_20250305", string(chat.Params.Tools[0].Type))
	assert.Nil(t, chat.Params.Tools[0].Function)
	assert.Equal(t, "lookup", chat.Params.Tools[1].Function.Name)
	assert.NotNil(t, chat.Params.WebSearchOptions)
	assert.Same(t, pinNative, chat.Params.ToolChoice)

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
	}}, set)
	require.Len(t, responses.Params.Tools, 2)
	assert.Equal(t, schemas.ResponsesToolTypeWebSearch, responses.Params.Tools[0].Type)
	assert.Equal(t, "lookup", *responses.Params.Tools[1].Name)
}

// MCP auto-injection, or a client, can declare the injected tool under its prefixed MCP
// name and pin it. That declaration is dropped as a duplicate of the alias, so a choice
// naming it must follow to the alias, or the provider gets a choice for an undeclared tool.
func TestApplyInjectedTools_ChoicePinningPrefixedMCPNameFollowsAlias(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools: []schemas.ChatTool{tavilySearchTool()},
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
			Type: schemas.ChatToolChoiceTypeFunction, Function: &schemas.ChatToolChoiceFunction{Name: "tavily-search"},
		}},
	}}, set)
	require.Len(t, chat.Params.Tools, 1)
	assert.Equal(t, "lookup", chat.Params.Tools[0].Function.Name)
	assert.Equal(t, "lookup", chat.Params.ToolChoice.ChatToolChoiceStruct.Function.Name, "the pinned prefixed name now pins the alias")

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("tavily-search")}},
		ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("tavily-search"),
		}},
	}}, set)
	require.Len(t, responses.Params.Tools, 1)
	assert.Equal(t, "lookup", *responses.Params.Tools[0].Name)
	assert.Equal(t, "lookup", *responses.Params.ToolChoice.ResponsesToolChoiceStruct.Name, "the pinned prefixed name now pins the alias")
}

// A choice that already names a declared injected tool is kept, even when that name is
// also another injected tool's prefixed MCP name: the alias the operator configured wins.
func TestApplyInjectedTools_ChoiceNamingAnAliasIsKept(t *testing.T) {
	fetch := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "fetcher-fetch"}}
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool(), "fetcher-fetch": fetch}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		{Name: "tavily-search", MCPClientName: "fetcher", ToolName: "fetch"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
			Type: schemas.ChatToolChoiceTypeFunction, Function: &schemas.ChatToolChoiceFunction{Name: "tavily-search"},
		}},
	}}, set)
	assert.Equal(t, "tavily-search", chat.Params.ToolChoice.ChatToolChoiceStruct.Function.Name, "the fetch alias stays pinned")

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("tavily-search"),
		}},
	}}, set)
	assert.Equal(t, "tavily-search", *responses.Params.ToolChoice.ResponsesToolChoiceStruct.Name, "the fetch alias stays pinned")
}

// A custom tool sharing an injected tool's name is replaced by it, so a custom choice
// for that name must become a function choice for the injected tool.
func TestApplyInjectedTools_CustomChoiceForReplacedToolPinsInjectedFunction(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "apply_patch", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeCustom, Custom: &schemas.ChatToolCustom{Name: "apply_patch"}}},
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
			Type: schemas.ChatToolChoiceTypeCustom, Custom: &schemas.ChatToolChoiceCustom{Name: "apply_patch"},
		}},
	}}, set)
	require.Len(t, chat.Params.Tools, 1)
	assert.Equal(t, schemas.ChatToolTypeFunction, chat.Params.Tools[0].Type, "the custom declaration was replaced")
	choice := chat.Params.ToolChoice.ChatToolChoiceStruct
	assert.Equal(t, schemas.ChatToolChoiceTypeFunction, choice.Type)
	require.NotNil(t, choice.Function)
	assert.Equal(t, "apply_patch", choice.Function.Name)

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeCustom, Name: schemas.Ptr("apply_patch")}},
		ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeCustom, Name: schemas.Ptr("apply_patch"),
		}},
	}}, set)
	require.Len(t, responses.Params.Tools, 1)
	assert.Equal(t, schemas.ResponsesToolTypeFunction, responses.Params.Tools[0].Type, "the custom declaration was replaced")
	rchoice := responses.Params.ToolChoice.ResponsesToolChoiceStruct
	assert.Equal(t, schemas.ResponsesToolChoiceTypeFunction, rchoice.Type)
	assert.Equal(t, "apply_patch", *rchoice.Name)
}

// An allowed_tools choice lists tools by name, so an entry for a declaration an injected
// tool dropped must name the injected tool instead, or the provider gets an allowed tool
// that was never declared. The caller's choice is never written.
func TestApplyInjectedToolsChat_AllowedToolsEntriesFollowInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)
	original := &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
		Type: schemas.ChatToolChoiceTypeAllowedTools,
		AllowedTools: &schemas.ChatToolChoiceAllowedTools{Mode: "required", Tools: []schemas.ChatToolChoiceAllowedToolsTool{
			{Type: "function", Function: schemas.ChatToolChoiceFunction{Name: "tavily-search"}},
			{Type: "function", Function: schemas.ChatToolChoiceFunction{Name: "get_weather"}},
		}},
	}}
	weather := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_weather"}}

	chat := applyInjectedToolsChat(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{
		Tools:      []schemas.ChatTool{tavilySearchTool(), weather},
		ToolChoice: original,
	}}, set)

	allowed := chat.Params.ToolChoice.ChatToolChoiceStruct.AllowedTools
	require.NotNil(t, allowed)
	assert.Equal(t, "required", allowed.Mode)
	var names []string
	for _, tool := range allowed.Tools {
		names = append(names, tool.Function.Name)
	}
	assert.Equal(t, []string{"lookup", "get_weather"}, names, "the dropped prefixed declaration is allowed as its alias")
	assert.Equal(t, "tavily-search", original.ChatToolChoiceStruct.AllowedTools.Tools[0].Function.Name, "the caller's choice is untouched")
}

func TestApplyInjectedToolsResponses_AllowedToolsEntriesFollowInjectedTools(t *testing.T) {
	fetch := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "fetcher-fetch"}}
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool(), "fetcher-fetch": fetch}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		{Name: "web_search", MCPClientName: "fetcher", ToolName: "fetch"},
	}}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)
	original := &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type: schemas.ResponsesToolChoiceTypeAllowedTools,
		Mode: schemas.Ptr("auto"),
		Tools: []schemas.ResponsesToolChoiceAllowedToolDef{
			{Type: "function", Name: schemas.Ptr("tavily-search")},
			{Type: "web_search"},
			{Type: "function", Name: schemas.Ptr("lookup")},
			{Type: "function", Name: schemas.Ptr("get_weather")},
		},
	}}

	responses := applyInjectedToolsResponses(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{
		Tools: []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("tavily-search")},
			{Type: schemas.ResponsesToolTypeWebSearch},
			{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather")},
		},
		ToolChoice: original,
	}}, set)

	choice := responses.Params.ToolChoice.ResponsesToolChoiceStruct
	assert.Equal(t, schemas.ResponsesToolChoiceTypeAllowedTools, choice.Type)
	assert.Equal(t, "auto", *choice.Mode)
	var entries []string
	for _, tool := range choice.Tools {
		name := ""
		if tool.Name != nil {
			name = *tool.Name
		}
		entries = append(entries, tool.Type+":"+name)
	}
	assert.Equal(t, []string{"function:lookup", "function:web_search", "function:get_weather"}, entries,
		"prefixed and native entries name the injected tools, once each")
	assert.Equal(t, "tavily-search", *original.ResponsesToolChoiceStruct.Tools[0].Name, "the caller's choice is untouched")
	assert.Len(t, original.ResponsesToolChoiceStruct.Tools, 4)
}

// Every configured row is injected under its own name. A row that does not resolve,
// or repeats a name, is skipped without taking the others down.
func TestResolveInjectedTools_MultipleRows(t *testing.T) {
	fetch := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "fetcher-fetch"}}
	src := fakeInjectedToolSource{tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool(), "fetcher-fetch": fetch}, maxDepth: 4}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
		{Name: "gone", MCPClientName: "tavily", ToolName: "crawl"},
		{Name: "fetch_page", MCPClientName: "fetcher", ToolName: "fetch"},
		{Name: "fetch_page", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)
	require.Len(t, set.tools, 2)
	assert.Equal(t, "web_search", set.tools[0].Function.Name)
	assert.Equal(t, "fetch_page", set.tools[1].Function.Name)
	assert.Equal(t, "web_search", set.webSearchName)
	assert.Equal(t, injectedTarget{clientName: "fetcher", toolName: "fetcher-fetch"}, set.targets["fetch_page"], "the first row with a name wins")
	assert.False(t, set.isInjected("gone"))
	assert.Equal(t, "fetcher-fetch", fetch.Function.Name, "renaming never reaches the source schema")

	onlyBroken := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "crawl"},
	}}, schemas.ChatCompletionRequest, nil)
	assert.Nil(t, onlyBroken, "with nothing resolved the request goes out as sent")

	// The first row with a name wins even when it cannot be resolved: a later row with the
	// same name must not swap in another backend, and native web search stays as sent.
	brokenFirst := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "crawl"},
		{Name: "web_search", MCPClientName: "fetcher", ToolName: "fetch"},
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, brokenFirst)
	assert.False(t, brokenFirst.isInjected("web_search"), "the later web_search row must not stand in for the unavailable first one")
	assert.Empty(t, brokenFirst.webSearchName, "native web search is left alone")
	assert.True(t, brokenFirst.isInjected("lookup"))

	// Two rows for the same MCP tool: the first row owns it, and the later row is not
	// injected at all, as the management API would have rejected it.
	sameTool := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
		{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
	}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, sameTool)
	assert.Len(t, sameTool.tools, 1)
	assert.True(t, sameTool.isInjected("web_search"))
	assert.False(t, sameTool.isInjected("lookup"), "a later row for an already injected MCP tool is skipped")
	assert.Equal(t, "web_search", sameTool.mcpNames["tavily-search"], "the prefixed MCP name maps to the first row")
}

// The model calls the configured name; the MCP manager and the governance approval
// get the prefixed tool the operator picked.
func TestMCPInjectedCall_MapsNameToMCPTool(t *testing.T) {
	set := testInjectedSet(t)
	call := chatToolCall("c1", "web_search")

	mcpCall, target := mcpInjectedCall(set, call)

	assert.Equal(t, "tavily-search", *mcpCall.Function.Name)
	assert.Equal(t, call.Function.Arguments, mcpCall.Function.Arguments)
	assert.Equal(t, injectedTarget{clientName: "tavily", toolName: "tavily-search"}, target)
	assert.Equal(t, "web_search", *call.Function.Name, "the caller's call keeps the model-facing name")

	other, none := mcpInjectedCall(set, chatToolCall("c2", "get_weather"))
	assert.Equal(t, "get_weather", *other.Function.Name)
	assert.Equal(t, injectedTarget{}, none)
}

func chatToolCall(id, name string) schemas.ChatAssistantMessageToolCall {
	return schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr(id),
		Type:     schemas.Ptr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: `{"query":"q"}`},
	}
}

func chatTurnResponse(text string, finish string, promptTokens int, calls ...schemas.ChatAssistantMessageToolCall) *schemas.BifrostChatResponse {
	msg := &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant}
	if text != "" {
		msg.Content = &schemas.ChatMessageContent{ContentStr: schemas.Ptr(text)}
	}
	if len(calls) > 0 {
		msg.ChatAssistantMessage = &schemas.ChatAssistantMessage{ToolCalls: calls}
	}
	return &schemas.BifrostChatResponse{
		ID: "resp",
		Choices: []schemas.BifrostResponseChoice{{
			FinishReason:                schemas.Ptr(finish),
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: msg},
		}},
		Usage: &schemas.BifrostLLMUsage{PromptTokens: promptTokens, CompletionTokens: 1, TotalTokens: promptTokens + 1},
	}
}

// scriptedChatTurns answers each dispatch with the next scripted response and records
// every request the loop sent.
type scriptedChatTurns struct {
	responses []*schemas.BifrostChatResponse
	sent      []*schemas.BifrostChatRequest
}

func (s *scriptedChatTurns) dispatch(req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	s.sent = append(s.sent, req)
	resp := s.responses[0]
	s.responses = s.responses[1:]
	return resp, nil
}

func searchResult(call schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
	return &schemas.ChatMessage{
		Role:            schemas.ChatMessageRoleTool,
		Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("results for " + *call.ID)},
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: call.ID},
	}
}

func TestRunInjectedChatLoop_ExecutesInjectedCallsAndReturnsFinalAnswer(t *testing.T) {
	set := testInjectedSet(t)
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("Let me search.", "tool_calls", 10, chatToolCall("c1", "web_search")),
		chatTurnResponse("It is sunny.", "stop", 20),
	}}
	var executed []string
	exec := func(call schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
		executed = append(executed, *call.ID)
		return searchResult(call)
	}
	original := &schemas.BifrostChatRequest{Model: "m", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("weather?")}}}}

	resp, err := runInjectedChatLoop(original, set, turns.dispatch, exec)

	require.Nil(t, err)
	assert.Equal(t, []string{"c1"}, executed)
	require.Len(t, turns.sent, 2)
	second := turns.sent[1]
	require.Len(t, second.Input, 3, "user, assistant turn with the injected call, tool result")
	assert.Equal(t, "c1", *second.Input[1].ToolCalls[0].ID)
	assert.Equal(t, "c1", *second.Input[2].ToolCallID)
	assert.Equal(t, "web_search", second.Params.Tools[0].Function.Name, "every turn still declares the injected tool")

	msg := resp.Choices[0].Message
	assert.Nil(t, msg.ChatAssistantMessage, "the client never sees the injected call")
	assert.Equal(t, "Let me search.\n\nIt is sunny.", *msg.Content.ContentStr)
	assert.Equal(t, "stop", *resp.Choices[0].FinishReason)
	assert.Equal(t, 30, resp.Usage.PromptTokens, "usage covers every model turn")
	assert.Equal(t, 32, resp.Usage.TotalTokens)
	assert.Len(t, original.Input, 1, "the caller's request is never appended to")
}

func TestRunInjectedChatLoop_MixedTurnDropsClientCallAndReasks(t *testing.T) {
	set := testInjectedSet(t)
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("", "tool_calls", 10, chatToolCall("c1", "get_weather"), chatToolCall("c2", "web_search")),
		chatTurnResponse("", "tool_calls", 10, chatToolCall("c3", "get_weather")),
	}}
	resp, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, turns.dispatch, searchResult)

	require.Nil(t, err)
	second := turns.sent[1]
	assistant := second.Input[0]
	require.Len(t, assistant.ToolCalls, 1, "the client call is dropped: it has no result to pair with")
	assert.Equal(t, "c2", *assistant.ToolCalls[0].ID)

	calls := resp.Choices[0].Message.ToolCalls
	require.Len(t, calls, 1, "the re-issued client call comes back untouched")
	assert.Equal(t, "c3", *calls[0].ID)
	assert.Equal(t, "tool_calls", *resp.Choices[0].FinishReason)
}

func TestRunInjectedChatLoop_StopsAtMaxDepth(t *testing.T) {
	set := testInjectedSet(t)
	set.maxDepth = 2
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("", "tool_calls", 1, chatToolCall("c1", "web_search")),
		chatTurnResponse("Still searching.", "tool_calls", 1, chatToolCall("c2", "web_search")),
	}}
	resp, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, turns.dispatch, searchResult)

	require.Nil(t, err)
	assert.Len(t, turns.sent, 2)
	assert.Nil(t, resp.Choices[0].Message.ChatAssistantMessage, "an unexecuted injected call never reaches the client")
	assert.Equal(t, "stop", *resp.Choices[0].FinishReason)
}

func TestRunInjectedChatLoop_PropagatesTurnError(t *testing.T) {
	set := testInjectedSet(t)
	calls := 0
	dispatch := func(*schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		calls++
		if calls == 1 {
			return chatTurnResponse("", "tool_calls", 1, chatToolCall("c1", "web_search")), nil
		}
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream down"}}
	}
	resp, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, dispatch, searchResult)
	assert.Nil(t, resp)
	require.NotNil(t, err)
	assert.Equal(t, "upstream down", err.Error.Message)
}

func responsesFunctionCall(callID, name string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		ID:   schemas.Ptr("fc_" + callID),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr(callID), Name: schemas.Ptr(name), Arguments: schemas.Ptr(`{"query":"q"}`),
		},
	}
}

func responsesText(text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)},
	}
}

func TestRunInjectedResponsesLoop_ExecutesInjectedCalls(t *testing.T) {
	set := testInjectedSet(t)
	var sent []*schemas.BifrostResponsesRequest
	scripted := []*schemas.BifrostResponsesResponse{
		{
			Output: []schemas.ResponsesMessage{responsesText("Searching."), responsesFunctionCall("c1", "web_search"), responsesFunctionCall("c2", "get_weather")},
			Usage:  &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11},
		},
		{
			Output: []schemas.ResponsesMessage{responsesText("Sunny.")},
			Usage:  &schemas.ResponsesResponseUsage{InputTokens: 20, OutputTokens: 2, TotalTokens: 22},
		},
	}
	dispatch := func(req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		sent = append(sent, req)
		resp := scripted[0]
		scripted = scripted[1:]
		return resp, nil
	}

	resp, err := runInjectedResponsesLoop(&schemas.BifrostResponsesRequest{Model: "m"}, set, dispatch, searchResult)

	require.Nil(t, err)
	require.Len(t, sent, 2)
	next := sent[1].Input
	require.Len(t, next, 3, "prior text, the injected call and its output; the client call is dropped")
	assert.Equal(t, schemas.ResponsesMessageTypeFunctionCall, *next[1].Type)
	assert.Equal(t, "c1", *next[1].CallID)
	assert.Equal(t, schemas.ResponsesMessageTypeFunctionCallOutput, *next[2].Type)
	assert.Equal(t, "c1", *next[2].CallID)

	require.Len(t, resp.Output, 2, "the client sees both turns' text and no function calls")
	assert.Equal(t, "Searching.", *resp.Output[0].Content.ContentStr)
	assert.Equal(t, "Sunny.", *resp.Output[1].Content.ContentStr)
	assert.Equal(t, 30, resp.Usage.InputTokens)
	assert.Equal(t, 33, resp.Usage.TotalTokens)
}

// Each turn's advisor passes are billed from the merged usage, so the loop keeps every turn's iterations.
func TestRunInjectedResponsesLoop_KeepsAdvisorIterations(t *testing.T) {
	set := testInjectedSet(t)
	advisorPass := func(input int) []schemas.ResponsesResponseUsage {
		return []schemas.ResponsesResponseUsage{{Type: schemas.Ptr("advisor_message"), Model: schemas.Ptr("claude-opus-4-8"), InputTokens: input, OutputTokens: 1}}
	}
	scripted := []*schemas.BifrostResponsesResponse{
		{
			Output: []schemas.ResponsesMessage{responsesFunctionCall("c1", "web_search")},
			Usage:  &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11, Iterations: advisorPass(100)},
		},
		{
			Output: []schemas.ResponsesMessage{responsesText("Sunny.")},
			Usage:  &schemas.ResponsesResponseUsage{InputTokens: 20, OutputTokens: 2, TotalTokens: 22, Iterations: advisorPass(200)},
		},
	}
	dispatch := func(*schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		resp := scripted[0]
		scripted = scripted[1:]
		return resp, nil
	}

	resp, err := runInjectedResponsesLoop(&schemas.BifrostResponsesRequest{Model: "m"}, set, dispatch, searchResult)

	require.Nil(t, err)
	require.Len(t, resp.Usage.Iterations, 2, "both turns' advisor passes must reach pricing")
	assert.Equal(t, 100, resp.Usage.Iterations[0].InputTokens)
	assert.Equal(t, 200, resp.Usage.Iterations[1].InputTokens)
}

// A client that forces web search gets the choice remapped to the injected tool. Kept on
// every turn, it would force another search after each result until maxDepth, so the
// loop relaxes a forced choice to auto once an injected call has run.
func TestRunInjectedChatLoop_ForcedChoiceRelaxedAfterInjectedTurn(t *testing.T) {
	set := testInjectedSet(t)
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("", "tool_calls", 10, chatToolCall("c1", "web_search")),
		chatTurnResponse("Sunny.", "stop", 20),
	}}
	original := &schemas.BifrostChatRequest{Model: "m", Params: &schemas.ChatParameters{
		ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("required")},
	}}
	_, err := runInjectedChatLoop(original, set, turns.dispatch, searchResult)
	require.Nil(t, err)
	assert.Equal(t, "required", *turns.sent[0].Params.ToolChoice.ChatToolChoiceStr, "the first turn keeps the caller's choice")
	assert.Equal(t, "auto", *turns.sent[1].Params.ToolChoice.ChatToolChoiceStr, "after a search the model must be free to answer")
	assert.Equal(t, "required", *original.Params.ToolChoice.ChatToolChoiceStr, "the caller's request is untouched")
}

func TestRunInjectedResponsesLoop_ForcedChoiceRelaxedAfterInjectedTurn(t *testing.T) {
	set := testInjectedSet(t)
	var sent []*schemas.BifrostResponsesRequest
	scripted := []*schemas.BifrostResponsesResponse{
		{Output: []schemas.ResponsesMessage{responsesFunctionCall("c1", "web_search")}},
		{Output: []schemas.ResponsesMessage{responsesText("Sunny.")}},
	}
	dispatch := func(req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		sent = append(sent, req)
		resp := scripted[0]
		scripted = scripted[1:]
		return resp, nil
	}
	original := &schemas.BifrostResponsesRequest{Model: "m", Params: &schemas.ResponsesParameters{
		ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: schemas.ResponsesToolChoiceTypeWebSearchPreview}},
	}}
	_, err := runInjectedResponsesLoop(original, set, dispatch, searchResult)
	require.Nil(t, err)
	assert.Equal(t, schemas.ResponsesToolChoiceTypeFunction, sent[0].Params.ToolChoice.ResponsesToolChoiceStruct.Type, "the first turn forces the injected tool")
	require.NotNil(t, sent[1].Params.ToolChoice.ResponsesToolChoiceStr)
	assert.Equal(t, "auto", *sent[1].Params.ToolChoice.ResponsesToolChoiceStr)
}

// An allowed_tools choice in required mode is relaxed by mode only: its set is the
// client's constraint on which tools may run, and must survive into later turns.
func TestRelaxForcedChoice_AllowedToolsKeepsItsSet(t *testing.T) {
	chatSet := []schemas.ChatToolChoiceAllowedToolsTool{{Type: "function", Function: schemas.ChatToolChoiceFunction{Name: "get_weather"}}}
	chatIn := &schemas.ChatParameters{ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
		Type:         schemas.ChatToolChoiceTypeAllowedTools,
		AllowedTools: &schemas.ChatToolChoiceAllowedTools{Mode: "required", Tools: chatSet},
	}}}
	chat := relaxForcedChatChoice(chatIn)
	require.NotNil(t, chat.ToolChoice.ChatToolChoiceStruct, "the allowed set must not collapse to a bare auto")
	allowed := chat.ToolChoice.ChatToolChoiceStruct.AllowedTools
	require.NotNil(t, allowed)
	assert.Equal(t, "auto", allowed.Mode)
	assert.Equal(t, chatSet, allowed.Tools)
	assert.Equal(t, "required", chatIn.ToolChoice.ChatToolChoiceStruct.AllowedTools.Mode, "the turn's own params are not written")

	respSet := []schemas.ResponsesToolChoiceAllowedToolDef{{Type: "function", Name: schemas.Ptr("get_weather")}}
	respIn := &schemas.ResponsesParameters{ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type:  schemas.ResponsesToolChoiceTypeAllowedTools,
		Mode:  schemas.Ptr("required"),
		Tools: respSet,
	}}}
	resp := relaxForcedResponsesChoice(respIn)
	require.NotNil(t, resp.ToolChoice.ResponsesToolChoiceStruct, "the allowed set must not collapse to a bare auto")
	assert.Equal(t, schemas.ResponsesToolChoiceTypeAllowedTools, resp.ToolChoice.ResponsesToolChoiceStruct.Type)
	assert.Equal(t, "auto", *resp.ToolChoice.ResponsesToolChoiceStruct.Mode)
	assert.Equal(t, respSet, resp.ToolChoice.ResponsesToolChoiceStruct.Tools)
	assert.Equal(t, "required", *respIn.ToolChoice.ResponsesToolChoiceStruct.Mode, "the turn's own params are not written")
}

// With n>1 the loop is driven by the first choice, but no other choice may carry an
// injected call the client cannot run.
func TestRunInjectedChatLoop_OtherChoicesNeverCarryInjectedCalls(t *testing.T) {
	set := testInjectedSet(t)
	resp := chatTurnResponse("Sunny.", "stop", 10)
	second := chatTurnResponse("", "tool_calls", 0, chatToolCall("c9", "web_search"), chatToolCall("c8", "get_weather"))
	second.Choices[0].Index = 1
	resp.Choices = append(resp.Choices, second.Choices[0])
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{resp}}

	out, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, turns.dispatch, searchResult)

	require.Nil(t, err)
	require.Len(t, out.Choices, 2)
	calls := out.Choices[1].Message.ToolCalls
	require.Len(t, calls, 1, "the injected call is removed, the client call stays")
	assert.Equal(t, "get_weather", *calls[0].Function.Name)
}

// Earlier turns' text goes in front of a final answer made of content blocks without
// flattening the blocks.
func TestRunInjectedChatLoop_PrependKeepsContentBlocks(t *testing.T) {
	set := testInjectedSet(t)
	final := chatTurnResponse("", "stop", 20)
	final.Choices[0].Message.Content = &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Sunny."), CacheControl: &schemas.CacheControl{Type: "ephemeral"}},
	}}
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("Let me search.", "tool_calls", 10, chatToolCall("c1", "web_search")),
		final,
	}}

	out, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, turns.dispatch, searchResult)

	require.Nil(t, err)
	blocks := out.Choices[0].Message.Content.ContentBlocks
	require.Len(t, blocks, 2, "earlier text becomes a leading block; the answer's own blocks survive")
	assert.Equal(t, "Let me search.", *blocks[0].Text)
	assert.Equal(t, "Sunny.", *blocks[1].Text)
	assert.NotNil(t, blocks[1].CacheControl, "block details survive")
}

// A later turn's failure must still bill the turns that completed before it.
func TestRunInjectedLoops_ErrorBillsEarlierTurns(t *testing.T) {
	set := testInjectedSet(t)
	calls := 0
	chatDispatch := func(*schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		calls++
		if calls == 1 {
			return chatTurnResponse("", "tool_calls", 10, chatToolCall("c1", "web_search")), nil
		}
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream down"}}
	}
	_, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, chatDispatch, searchResult)
	require.NotNil(t, err)
	require.NotNil(t, err.ExtraFields.BilledUsage, "chat: the completed first turn is billed")
	assert.Equal(t, 10, err.ExtraFields.BilledUsage.PromptTokens)

	rcalls := 0
	responsesDispatch := func(*schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		rcalls++
		if rcalls == 1 {
			return &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{responsesFunctionCall("c1", "web_search")},
				Usage:  &schemas.ResponsesResponseUsage{InputTokens: 7, OutputTokens: 1, TotalTokens: 8},
			}, nil
		}
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream down"}}
	}
	_, err = runInjectedResponsesLoop(&schemas.BifrostResponsesRequest{Model: "m"}, set, responsesDispatch, searchResult)
	require.NotNil(t, err)
	require.NotNil(t, err.ExtraFields.BilledUsage, "responses: the completed first turn is billed")
	assert.Equal(t, 7, err.ExtraFields.BilledUsage.PromptTokens)
}

// A turn cancelled mid-stream carries estimated usage. Adding the earlier turns must keep
// its estimation marker, or logging takes the sum for provider-reported usage and keeps
// the partial tokens and cost it captured before the cancel.
func TestRunInjectedLoops_CancelledTurnKeepsEstimationWhenBillingEarlierTurns(t *testing.T) {
	set := testInjectedSet(t)
	cancelled := func() *schemas.BifrostError {
		return &schemas.BifrostError{
			Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled), Message: "request cancelled"},
			ExtraFields: schemas.BifrostErrorExtraFields{BilledUsage: &schemas.BifrostLLMUsage{
				PromptTokens: 20, CompletionTokens: 4, TotalTokens: 24,
				Estimation: &schemas.TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "o200k_base"},
			}},
		}
	}
	assertEstimated := func(t *testing.T, err *schemas.BifrostError, wantPrompt int) {
		t.Helper()
		require.NotNil(t, err)
		billed := err.ExtraFields.BilledUsage
		require.NotNil(t, billed)
		assert.Equal(t, wantPrompt, billed.PromptTokens, "the earlier turn is added to the estimate")
		assert.Equal(t, &schemas.TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "o200k_base"}, billed.Estimation)
	}

	calls := 0
	chatDispatch := func(*schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
		calls++
		if calls == 1 {
			return chatTurnResponse("", "tool_calls", 10, chatToolCall("c1", "web_search")), nil
		}
		return nil, cancelled()
	}
	_, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, chatDispatch, searchResult)
	assertEstimated(t, err, 30)

	rcalls := 0
	responsesDispatch := func(*schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		rcalls++
		if rcalls == 1 {
			return &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{responsesFunctionCall("c1", "web_search")},
				Usage:  &schemas.ResponsesResponseUsage{InputTokens: 7, OutputTokens: 1, TotalTokens: 8},
			}, nil
		}
		return nil, cancelled()
	}
	_, err = runInjectedResponsesLoop(&schemas.BifrostResponsesRequest{Model: "m"}, set, responsesDispatch, searchResult)
	assertEstimated(t, err, 27)

	// A first-turn cancel has no earlier turn to add: the estimate passes through untouched.
	lone := cancelled()
	billEarlierTurns(lone, nil)
	assertEstimated(t, lone, 20)
}

// The last upstream reply's raw bytes stay on the assembled response: logging
// (store_raw_request_response) and send_back_raw_response clients read them there. The
// Anthropic converter, not the loop, decides not to return them as the whole answer.
func TestRunInjectedLoops_KeepLastTurnRawResponse(t *testing.T) {
	set := testInjectedSet(t)
	final := chatTurnResponse("Sunny.", "stop", 20)
	final.ExtraFields.RawResponse = `{"raw":"turn 2"}`
	turns := &scriptedChatTurns{responses: []*schemas.BifrostChatResponse{
		chatTurnResponse("", "tool_calls", 10, chatToolCall("c1", "web_search")),
		final,
	}}
	chat, err := runInjectedChatLoop(&schemas.BifrostChatRequest{Model: "m"}, set, turns.dispatch, searchResult)
	require.Nil(t, err)
	assert.Equal(t, `{"raw":"turn 2"}`, chat.ExtraFields.RawResponse, "chat: logging still gets the provider reply")

	scripted := []*schemas.BifrostResponsesResponse{
		{Output: []schemas.ResponsesMessage{responsesFunctionCall("c1", "web_search")}},
		{Output: []schemas.ResponsesMessage{responsesText("Sunny.")}, ExtraFields: schemas.BifrostResponseExtraFields{RawResponse: `{"raw":"turn 2"}`}},
	}
	dispatch := func(*schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		resp := scripted[0]
		scripted = scripted[1:]
		return resp, nil
	}
	responses, err := runInjectedResponsesLoop(&schemas.BifrostResponsesRequest{Model: "m"}, set, dispatch, searchResult)
	require.Nil(t, err)
	assert.Equal(t, `{"raw":"turn 2"}`, responses.ExtraFields.RawResponse, "responses: logging still gets the provider reply")
}

// Claude Code reaches Anthropic through raw-body passthrough, which forwards the
// caller's bytes and would carry the native web search tool past the rewrite. An
// attempt with injected tools takes the typed path instead, the same switch a
// non-Anthropic provider gets.
func TestClearAnthropicPassthroughForInjectedTools(t *testing.T) {
	passthrough := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
		ctx.SetValue(schemas.BifrostContextKeyURLPath, "/v1/messages")
		return ctx
	}
	typed := &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{
		Input: []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser)}},
	}}

	ctx := passthrough()
	set := clearAnthropicPassthroughForInjectedTools(ctx, testInjectedSet(t), typed)
	require.NotNil(t, set)
	assert.Equal(t, false, ctx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.Equal(t, false, ctx.Value(schemas.BifrostContextKeySendBackRawResponse), "raw upstream events would leak the injected tool_use blocks")
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyURLPath))

	untouched := passthrough()
	assert.Nil(t, clearAnthropicPassthroughForInjectedTools(untouched, nil, typed))
	assert.Equal(t, true, untouched.Value(schemas.BifrostContextKeyUseRawRequestBody), "a provider without injected tools keeps passthrough")
}

// A request whose messages live only in the raw body (a direct SDK call with an empty
// typed input) has nothing for the typed path to send. It keeps passthrough and goes
// out without the injected tool rather than losing its conversation.
func TestClearAnthropicPassthroughForInjectedTools_RawOnlyRequestKeepsPassthrough(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	rawOnly := &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{
		Input:          []schemas.ResponsesMessage{},
		RawRequestBody: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}}

	assert.Nil(t, clearAnthropicPassthroughForInjectedTools(ctx, testInjectedSet(t), rawOnly), "injection is skipped")
	assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeyUseRawRequestBody), "passthrough is kept")
}

// When an attempt with injected tools fails over to one without them, the later
// attempt gets back the raw-body passthrough the injected attempt switched off.
func TestRestoreAnthropicPassthroughAfterInjectedTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/v1/messages")
	typed := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser}}}}

	require.NotNil(t, clearAnthropicPassthroughForInjectedTools(ctx, testInjectedSet(t), typed))
	require.Equal(t, false, ctx.Value(schemas.BifrostContextKeyUseRawRequestBody))

	restoreAnthropicPassthroughAfterInjectedTools(ctx)
	assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeyUseRawRequestBody))
	assert.Equal(t, true, ctx.Value(schemas.BifrostContextKeySendBackRawResponse))
	assert.Equal(t, "/v1/messages", ctx.Value(schemas.BifrostContextKeyURLPath))

	again := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	again.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	restoreAnthropicPassthroughAfterInjectedTools(again)
	assert.Equal(t, false, again.Value(schemas.BifrostContextKeyUseRawRequestBody), "nothing to restore when injected tools never switched it off")
}

func deferredToolsResponsesRequest(provider schemas.ModelProvider, model string) *schemas.BifrostRequest {
	tool := func(name string, deferred bool) schemas.ResponsesTool {
		t := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr(name), Description: schemas.Ptr(name + " tool"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		}
		if deferred {
			t.DeferLoading = schemas.Ptr(true)
		}
		return t
	}
	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("weather in Tokyo?")},
			}},
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{tool("lookup_city", false), tool("get_weather", true)}},
		},
	}
}

// The gateway tool search joins an attempt only when it defers tools on a provider
// with no tool search of its own, and rides alongside any configured MCP tools.
func TestWithGatewayToolSearch(t *testing.T) {
	gemini := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	set := withGatewayToolSearch(nil, gemini, schemas.Gemini, "gemini-3.8-flash")
	require.NotNil(t, set)
	require.NotNil(t, set.search)
	assert.True(t, set.isInjected("bifrost_tool_search"))
	assert.Equal(t, 3, set.maxDepth)

	assert.Nil(t, withGatewayToolSearch(nil, deferredToolsResponsesRequest(schemas.OpenAI, "gpt-6-sol"), schemas.OpenAI, "gpt-6-sol"),
		"gpt-6-sol searches natively")
	assert.Nil(t, withGatewayToolSearch(nil, deferredToolsResponsesRequest(schemas.Anthropic, "claude-sonnet-4-6"), schemas.Anthropic, "claude-sonnet-4-6"),
		"Claude searches natively")

	stream := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	stream.RequestType = schemas.ResponsesStreamRequest
	assert.NotNil(t, withGatewayToolSearch(nil, stream, schemas.Gemini, "gemini-3.8-flash"), "streaming attempts search too")
	chat := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	chat.RequestType = schemas.ChatCompletionRequest
	assert.Nil(t, withGatewayToolSearch(nil, chat, schemas.Gemini, "gemini-3.8-flash"), "chat requests carry no deferred tools")

	eager := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	eager.ResponsesRequest.Params.Tools[1].DeferLoading = nil
	assert.Nil(t, withGatewayToolSearch(nil, eager, schemas.Gemini, "gemini-3.8-flash"), "nothing deferred")

	mcp := &injectedToolSet{tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "web_search"}}}, maxDepth: 7}
	combined := withGatewayToolSearch(mcp, gemini, schemas.Gemini, "gemini-3.8-flash")
	assert.Same(t, mcp, combined)
	assert.Len(t, combined.tools, 2)
	assert.Equal(t, 7, combined.maxDepth, "the configured agent depth is kept")
}

// GPT-6 on Vertex has no tool search of its own, so its deferred tools are held back by the
// gateway search: the first request carries the eager tools and the gateway search, never the
// deferred tool.
func TestWithGatewayToolSearch_VertexOpenAIPublisher(t *testing.T) {
	req := deferredToolsResponsesRequest(schemas.Vertex, "gpt-6.2-sol")
	set := withGatewayToolSearch(nil, req, schemas.Vertex, "gpt-6.2-sol")
	require.NotNil(t, set)
	require.NotNil(t, set.search)

	first := applyInjectedToolsResponses(req.ResponsesRequest, set)
	var names []string
	for _, tool := range first.Params.Tools {
		if tool.Name != nil {
			names = append(names, *tool.Name)
		} else {
			names = append(names, string(tool.Type))
		}
		assert.Nil(t, tool.DeferLoading, "no tool reaches Vertex marked deferred")
	}
	assert.NotContains(t, names, "get_weather", "the deferred tool is held back")
	assert.Contains(t, names, "lookup_city")
	assert.Contains(t, names, toolsearch.ToolName)
}

// The loop loads what the search found into the next turn, and the caller sees one
// response without the search call.
func TestRunInjectedResponsesLoop_GatewayToolSearchLoadsTools(t *testing.T) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	set := withGatewayToolSearch(nil, req, schemas.Gemini, "gemini-3.8-flash")
	require.NotNil(t, set)

	call := func(callID, name, args string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr(name), Arguments: schemas.Ptr(args)},
		}
	}
	var turns []*schemas.BifrostResponsesRequest
	resp, bifrostErr := runInjectedResponsesLoop(req.ResponsesRequest, set, func(turn *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		turns = append(turns, turn)
		if len(turns) == 1 {
			return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{call("call_s1", "bifrost_tool_search", `{"query":"weather"}`)}}, nil
		}
		return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{call("call_w1", "get_weather", `{"city":"Tokyo"}`)}}, nil
	}, func(c schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
		return set.search.Execute(c)
	})
	require.Nil(t, bifrostErr)
	require.Len(t, turns, 2)
	toolNames := func(r *schemas.BifrostResponsesRequest) []string {
		var names []string
		for _, tool := range r.Params.Tools {
			names = append(names, *tool.Name)
		}
		return names
	}
	assert.Equal(t, []string{"lookup_city", "bifrost_tool_search"}, toolNames(turns[0]))
	assert.Equal(t, []string{"lookup_city", "get_weather", "bifrost_tool_search"}, toolNames(turns[1]))
	require.Len(t, resp.Output, 1)
	assert.Equal(t, "get_weather", *resp.Output[0].Name)
	assert.True(t, *req.ResponsesRequest.Params.Tools[1].DeferLoading, "the caller's request is untouched")
}

// The last turn the loop allows goes out without the search. A model that searched on
// every earlier turn would otherwise spend the last one searching too, and the loop
// would strip that call and hand the caller a completed response with no output. With
// no search to call, it calls a tool it already loaded or answers in text.
func TestRunInjectedResponsesLoop_GatewayToolSearchLastTurnCannotSearch(t *testing.T) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	set := withGatewayToolSearch(nil, req, schemas.Gemini, "gemini-3.8-flash")
	require.NotNil(t, set)
	require.Equal(t, 3, set.maxDepth)

	call := func(callID, name, args string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr(name), Arguments: schemas.Ptr(args)},
		}
	}
	toolNames := func(r *schemas.BifrostResponsesRequest) []string {
		var names []string
		for _, tool := range r.Params.Tools {
			names = append(names, *tool.Name)
		}
		return names
	}
	var turns []*schemas.BifrostResponsesRequest
	resp, bifrostErr := runInjectedResponsesLoop(req.ResponsesRequest, set, func(turn *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		turns = append(turns, turn)
		if slices.Contains(toolNames(turn), toolsearch.ToolName) {
			return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{call(fmt.Sprintf("call_s%d", len(turns)), toolsearch.ToolName, `{"query":"weather"}`)}}, nil
		}
		return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{call("call_w1", "get_weather", `{"city":"Tokyo"}`)}}, nil
	}, func(c schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
		return set.search.Execute(c)
	})
	require.Nil(t, bifrostErr)
	require.Len(t, turns, 3)
	assert.Equal(t, []string{"lookup_city", "get_weather", toolsearch.ToolName}, toolNames(turns[1]), "a turn before the last can still search")
	assert.Equal(t, []string{"lookup_city", "get_weather"}, toolNames(turns[2]), "the last turn has only the tools already loaded")
	// A model shown its own search calls repeats them even with the search undeclared, so
	// the last turn carries the earlier searches as one user message instead.
	var notes []string
	for _, item := range turns[2].Input {
		assert.False(t, isSearchCall(item), "a search call in the last turn's input")
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeFunctionCallOutput {
			t.Errorf("a search result in the last turn's input: %+v", item)
		}
		if item.Role != nil && *item.Role == schemas.ResponsesInputMessageRoleUser && item.Content != nil && item.Content.ContentStr != nil &&
			strings.HasPrefix(*item.Content.ContentStr, "Tool searches already run") {
			notes = append(notes, *item.Content.ContentStr)
		}
	}
	require.Len(t, notes, 1)
	assert.Equal(t, 2, strings.Count(notes[0], "Loaded 1 tool(s): get_weather"), "both searches are reported")
	assert.True(t, isSearchCall(turns[1].Input[len(turns[1].Input)-2]), "a turn before the last keeps the search calls")
	require.Len(t, resp.Output, 1, "the caller gets the model's last call, not an empty completed response")
	assert.Equal(t, "get_weather", *resp.Output[0].Name)
}

// A turn that ran the search alongside another injected tool keeps that tool's call and
// result together: the search summary goes after the turn's results, never between a
// remaining call and its result (Gemini needs each function call answered next).
func TestSearchesAsText_ParallelInjectedCallKeepsItsResult(t *testing.T) {
	call := func(callID, name string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr(name), Arguments: schemas.Ptr(`{}`)},
		}
	}
	result := func(callID, output string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr(output)}},
		}
	}
	user := schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("weather in Tokyo?")}}
	input := []schemas.ResponsesMessage{
		user,
		call("call_s1", toolsearch.ToolName), call("call_w1", "web_search"),
		result("call_s1", "Loaded 1 tool(s): get_weather"), result("call_w1", "sunny"),
	}

	out := searchesAsText(input)
	kinds := make([]string, 0, len(out))
	for _, item := range out {
		switch {
		case isFunctionCall(item):
			kinds = append(kinds, "call:"+*item.CallID)
		case item.Type != nil && *item.Type == schemas.ResponsesMessageTypeFunctionCallOutput:
			kinds = append(kinds, "result:"+*item.CallID)
		case item.Content != nil && item.Content.ContentStr != nil && strings.HasPrefix(*item.Content.ContentStr, "Tool searches already run"):
			kinds = append(kinds, "summary")
		default:
			kinds = append(kinds, "user")
		}
	}
	assert.Equal(t, []string{"user", "call:call_w1", "result:call_w1", "summary"}, kinds)
	assert.Len(t, input, 5, "the caller's input is untouched")
}

// A caller's own tool that happens to be named bifrost_tool_search inside one of its
// namespaces is not the gateway search: the gateway neither runs it nor folds its call
// and result into the last turn's summary. The gateway's tools are never namespaced.
func TestSearchesAsText_KeepsCallerNamespacedCall(t *testing.T) {
	call := func(callID string, namespace *string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr(toolsearch.ToolName),
				Namespace: namespace, Arguments: schemas.Ptr(`{"query":"weather"}`)},
		}
	}
	result := func(callID, output string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr(output)}},
		}
	}
	callers := call("call_c1", schemas.Ptr("mcp__demo"))
	set := &injectedToolSet{search: toolsearch.NewSession(deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash").ResponsesRequest)}
	_, injected := injectedResponsesCall(callers, set)
	assert.False(t, injected, "the gateway does not run the caller's namespaced call")
	_, injected = injectedResponsesCall(call("call_s1", nil), set)
	assert.True(t, injected, "the gateway runs its own search call")

	out := searchesAsText([]schemas.ResponsesMessage{
		callers, result("call_c1", "caller result"),
		call("call_s1", nil), result("call_s1", "Loaded 1 tool(s): get_weather"),
	})
	require.Len(t, out, 3)
	assert.Equal(t, "call_c1", *out[0].CallID)
	assert.Equal(t, "caller result", *out[1].Output.ResponsesToolCallOutputStr)
	assert.Contains(t, *out[2].Content.ContentStr, "Loaded 1 tool(s): get_weather")
	assert.NotContains(t, *out[2].Content.ContentStr, "caller result")
}

// With max_agent_depth 1 the first turn is also the last, so it goes out without the
// search: a search called there could never be followed by a turn that uses it, and
// the caller would get an empty completed response.
func TestRunInjectedResponsesLoop_GatewayToolSearchSingleTurnCannotSearch(t *testing.T) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	set := withGatewayToolSearch(&injectedToolSet{maxDepth: 1}, req, schemas.Gemini, "gemini-3.8-flash")
	require.NotNil(t, set)
	require.NotNil(t, set.search)

	var turns []*schemas.BifrostResponsesRequest
	resp, bifrostErr := runInjectedResponsesLoop(req.ResponsesRequest, set, func(turn *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		turns = append(turns, turn)
		name, args := "lookup_city", `{"city":"Tokyo"}`
		for _, tool := range turn.Params.Tools {
			if tool.Name != nil && *tool.Name == toolsearch.ToolName {
				name, args = toolsearch.ToolName, `{"query":"weather"}`
			}
		}
		return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr(name), Arguments: schemas.Ptr(args)},
		}}}, nil
	}, func(c schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
		return set.search.Execute(c)
	})
	require.Nil(t, bifrostErr)
	require.Len(t, turns, 1)
	require.Len(t, resp.Output, 1, "the caller gets the model's call, not an empty completed response")
	assert.Equal(t, "lookup_city", *resp.Output[0].Name)
}

// The same check on a long conversation: without a tool_search tool the input is never
// scanned for additional_tools items.
func BenchmarkWithGatewayToolSearch_LongInputNoDeferredTools(b *testing.B) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	req.ResponsesRequest.Params.Tools[1].DeferLoading = nil
	input := make([]schemas.ResponsesMessage, 0, 400)
	for i := 0; i < 200; i++ {
		input = append(input,
			schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}},
			schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("c"), Name: schemas.Ptr("exec_command")}},
		)
	}
	req.ResponsesRequest.Input = input
	b.ReportAllocs()
	for b.Loop() {
		if withGatewayToolSearch(nil, req, schemas.Gemini, "gemini-3.8-flash") != nil {
			b.Fatal("unexpected tool search")
		}
	}
}

// A Codex request (client tool_search declared) with a long conversation and nothing
// deferred: the one shape that pays for the additional_tools scan.
func BenchmarkWithGatewayToolSearch_CodexLongInputNoDeferredTools(b *testing.B) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	req.ResponsesRequest.Params.Tools[1].DeferLoading = nil
	req.ResponsesRequest.Params.Tools = append(req.ResponsesRequest.Params.Tools, schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)},
	})
	input := make([]schemas.ResponsesMessage, 0, 400)
	for i := 0; i < 200; i++ {
		input = append(input,
			schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}},
			schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("c"), Name: schemas.Ptr("exec_command")}},
		)
	}
	req.ResponsesRequest.Input = input
	b.ReportAllocs()
	for b.Loop() {
		if withGatewayToolSearch(nil, req, schemas.Gemini, "gemini-3.8-flash") != nil {
			b.Fatal("unexpected tool search")
		}
	}
}

// The per-attempt check every Responses request pays when no tool is deferred.
func BenchmarkWithGatewayToolSearch_NoDeferredTools(b *testing.B) {
	req := deferredToolsResponsesRequest(schemas.Gemini, "gemini-3.8-flash")
	req.ResponsesRequest.Params.Tools[1].DeferLoading = nil
	b.ReportAllocs()
	for b.Loop() {
		if withGatewayToolSearch(nil, req, schemas.Gemini, "gemini-3.8-flash") != nil {
			b.Fatal("unexpected tool search")
		}
	}
}

// vertexDeclarations prepares turn for Vertex as an attempt does and returns the names of
// the function declarations the Gemini request carries.
func vertexDeclarations(t *testing.T, turn *schemas.BifrostResponsesRequest) []string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Vertex}, schemas.Key{}, turn)
	require.Nil(t, bifrostErr)
	geminiReq, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
	require.NoError(t, err)
	var names []string
	for _, tool := range geminiReq.Tools {
		for _, decl := range tool.FunctionDeclarations {
			names = append(names, decl.Name)
		}
	}
	return names
}

// Codex can declare an MCP server's tools in an additional_tools input item rather than
// in the request's tools. The gateway search catalogs and holds back the deferred tools
// declared there too: every turn sends the item's tools from the merged tool list, and
// the item itself never reaches the upstream, where flattening would otherwise hoist all
// 513 members into Vertex's function declarations.
func TestGatewayToolSearch_AdditionalToolsDeferredNamespaceOnVertex(t *testing.T) {
	members := make([]map[string]any, 0, 513)
	for i := 0; i < 513; i++ {
		members = append(members, map[string]any{
			"type": "function", "name": fmt.Sprintf("tool_%d", i), "description": "Demo tool " + strconv.Itoa(i),
			"parameters": map[string]any{"type": "object"},
		})
	}
	raw, err := schemas.Marshal([]map[string]any{{"type": "namespace", "name": "mcp__demo", "description": "Demo MCP server.", "defer_loading": true, "tools": members}})
	require.NoError(t, err)
	req := &schemas.BifrostRequest{
		RequestType: schemas.ResponsesStreamRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex, Model: "gemini-4-carbon",
			Input: []schemas.ResponsesMessage{
				{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}},
				{Type: schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: raw},
			},
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)}},
				{Type: schemas.ResponsesToolTypeNamespace, Name: schemas.Ptr("functions"), ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{
					{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("exec_command"), Description: schemas.Ptr("Run a command"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}},
				}}},
			}},
		},
	}
	assert.Nil(t, withGatewayToolSearch(nil, req, schemas.OpenAI, "gpt-6-sol"), "a model with its own tool search gets the item as sent")
	set := withGatewayToolSearch(nil, req, schemas.Vertex, "gemini-4-carbon")
	require.NotNil(t, set, "the deferred namespace in additional_tools needs the gateway search")
	assert.Contains(t, *set.search.Tool().Function.Description, "- mcp__demo__tool_7: Demo tool 7", "additional_tools members are in the search catalog")

	var declared [][]string
	var turns []*schemas.BifrostResponsesRequest
	_, bifrostErr := runInjectedResponsesLoop(req.ResponsesRequest, set, func(turn *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		turns = append(turns, turn)
		declared = append(declared, vertexDeclarations(t, turn))
		if len(turns) == 1 {
			return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_s1"), Name: schemas.Ptr(toolsearch.ToolName), Arguments: schemas.Ptr(`{"query":"select:mcp__demo__tool_7"}`)},
			}}}, nil
		}
		return &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("done")},
		}}}, nil
	}, func(c schemas.ChatAssistantMessageToolCall) *schemas.ChatMessage {
		return set.search.Execute(c)
	})
	require.Nil(t, bifrostErr)
	require.Len(t, declared, 2)
	assert.Equal(t, []string{"exec_command", toolsearch.ToolName}, declared[0], "the additional_tools members are held back")
	assert.Equal(t, []string{"exec_command", "mcp__demo__tool_7", toolsearch.ToolName}, declared[1], "the searched member is loaded")
	for _, turn := range turns {
		for _, item := range turn.Input {
			assert.False(t, item.Type != nil && *item.Type == schemas.ResponsesMessageTypeAdditionalTools, "the additional_tools item reached the upstream")
		}
	}
	assert.Equal(t, schemas.ResponsesMessageTypeAdditionalTools, *req.ResponsesRequest.Input[1].Type, "the caller's request is untouched")
}

// Codex keeps its deferred tools on its side when it runs the search itself: they reach
// the gateway only inside the client tool_search_output items of the history (a session
// that started on a model with tool search). Gemini drops those items, so the tools
// they loaded were neither callable nor searchable. The gateway search catalogs them,
// starts the most recently loaded ones out loaded, at most toolsearch.MaxHistoryLoaded,
// and leaves the rest to the search.
func TestGatewayToolSearch_ClientSearchOutputsOnVertex(t *testing.T) {
	member := func(name string) string {
		return `{"type":"function","name":"` + name + `","description":"Demo ` + name + `","parameters":{"type":"object","properties":{}}}`
	}
	older := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		older = append(older, member(fmt.Sprintf("t%d", i)))
	}
	output := func(callID string, members []string) string {
		return `{"type":"tool_search_call","execution":"client","call_id":"` + callID + `","status":"completed","arguments":{"query":"demo"}},` +
			`{"type":"tool_search_output","execution":"client","call_id":"` + callID + `","status":"completed","tools":[{"type":"namespace","name":"mcp__demo","description":"Demo MCP server.","tools":[` + strings.Join(members, ",") + `]}]}`
	}
	raw := `{"provider":"vertex","model":"gemini-4-carbon","input":[` +
		`{"type":"message","role":"user","content":"hi"},` + output("call_1", older) + `,` + output("call_2", []string{member("get_weather")}) +
		`],"params":{"tools":[{"type":"tool_search","execution":"client"},` +
		`{"type":"namespace","name":"functions","tools":[` + member("exec_command") + `]}]}}`
	var responses schemas.BifrostResponsesRequest
	require.NoError(t, schemas.Unmarshal([]byte(raw), &responses))
	req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &responses}

	set := withGatewayToolSearch(nil, req, schemas.Vertex, "gemini-4-carbon")
	require.NotNil(t, set, "tools loaded by the client's earlier searches need the gateway search")
	assert.Contains(t, *set.search.Tool().Function.Description, "- mcp__demo__t24: Demo t24", "a tool past the cap stays searchable")

	want := []string{"exec_command"}
	for i := 0; i < 19; i++ {
		want = append(want, fmt.Sprintf("mcp__demo__t%d", i))
	}
	want = append(want, "mcp__demo__get_weather", toolsearch.ToolName)
	first := applyInjectedToolsResponses(set.responsesRequest(req.ResponsesRequest), set)
	assert.Equal(t, want, vertexDeclarations(t, first), "the newest search's tool, then the older search's first 19, up to the cap of 20")
	assert.Len(t, req.ResponsesRequest.Params.Tools, 2, "the caller's request is untouched")
}

// Codex on a Vertex Gemini model: a client tool_search and an MCP namespace of 513
// tools deferred as a whole. Gemini has no tool search, so every member used to reach
// tools[0].function_declarations and Vertex rejected the request ("At most 512 function
// declarations can be specified"). The gateway search now holds the namespace back.
func TestGatewayToolSearch_CodexDeferredNamespaceOnVertex(t *testing.T) {
	members := make([]schemas.ResponsesTool, 0, 513)
	for i := 0; i < 513; i++ {
		members = append(members, schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr(fmt.Sprintf("tool_%d", i)),
			Description: schemas.Ptr("dummy"), ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		})
	}
	req := &schemas.BifrostRequest{
		RequestType: schemas.ResponsesStreamRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Vertex, Model: "gemini-4-carbon",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeToolSearch, ResponsesToolToolSearch: &schemas.ResponsesToolToolSearch{Execution: schemas.Ptr(schemas.ToolSearchExecutionClient)}},
				{Type: schemas.ResponsesToolTypeNamespace, Name: schemas.Ptr("mcp__demo"), DeferLoading: schemas.Ptr(true),
					ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: members}},
			}},
		},
	}
	set := withGatewayToolSearch(nil, req, schemas.Vertex, "gemini-4-carbon")
	require.NotNil(t, set, "Vertex Gemini has no tool search, so the gateway runs one")

	toGemini := func(turn *schemas.BifrostResponsesRequest) *gemini.GeminiGenerationRequest {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Vertex}, schemas.Key{}, turn)
		require.Nil(t, bifrostErr)
		geminiReq, err := gemini.ToGeminiResponsesRequest(ctx, prepared)
		require.NoError(t, err)
		return geminiReq
	}
	declarations := func(turn *schemas.BifrostResponsesRequest) []string {
		var names []string
		for _, tool := range toGemini(turn).Tools {
			for _, decl := range tool.FunctionDeclarations {
				names = append(names, decl.Name)
			}
		}
		return names
	}
	assert.Equal(t, []string{toolsearch.ToolName}, declarations(applyInjectedToolsResponses(req.ResponsesRequest, set)),
		"only the gateway search goes out before anything is loaded")

	set.search.Execute(schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call_s1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(toolsearch.ToolName), Arguments: `{"query":"select:mcp__demo__tool_7"}`},
	})
	assert.Equal(t, []string{"mcp__demo__tool_7", toolsearch.ToolName}, declarations(applyInjectedToolsResponses(req.ResponsesRequest, set)),
		"the loaded member goes out under its flat name")
	assert.Len(t, req.ResponsesRequest.Params.Tools[1].ResponsesToolNamespace.Tools, 513, "the caller's request is untouched")

	// A tool_choice naming a deferred member by its bare name declares that member,
	// and the forced choice reaches Vertex under the member's flat name.
	pinned := *req.ResponsesRequest
	params := *pinned.Params
	params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("tool_42"),
	}}
	pinned.Params = &params
	pinnedReq := &schemas.BifrostRequest{RequestType: schemas.ResponsesStreamRequest, ResponsesRequest: &pinned}
	pinnedSet := withGatewayToolSearch(nil, pinnedReq, schemas.Vertex, "gemini-4-carbon")
	require.NotNil(t, pinnedSet)
	geminiReq := toGemini(applyInjectedToolsResponses(&pinned, pinnedSet))
	require.NotEmpty(t, geminiReq.Tools)
	var pinnedNames []string
	for _, tool := range geminiReq.Tools {
		for _, decl := range tool.FunctionDeclarations {
			pinnedNames = append(pinnedNames, decl.Name)
		}
	}
	assert.Equal(t, []string{"mcp__demo__tool_42", toolsearch.ToolName}, pinnedNames, "the pinned member is declared from the first turn")
	require.NotNil(t, geminiReq.ToolConfig)
	require.NotNil(t, geminiReq.ToolConfig.FunctionCallingConfig)
	assert.Equal(t, []string{"mcp__demo__tool_42"}, geminiReq.ToolConfig.FunctionCallingConfig.AllowedFunctionNames, "the choice is realiased to the declared member")
}

func TestConverseNovaGroundingPin_WithGatewayWebSearch(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "search",
					Description: schemas.Ptr("Search the web"),
					Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)
	require.Equal(t, "web_search", set.webSearchName)

	t.Run("converse_nova_grounding_with_pin_passes_after_gateway_rewrite", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		converseReq := &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
				},
				ToolChoice: &bedrock.BedrockToolChoice{
					Tool: &bedrock.BedrockToolChoiceTool{Name: string(bedrock.BedrockSystemToolNovaGrounding)},
				},
			},
		}
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		rewritten := applyInjectedToolsResponses(bifrostReq, set)
		injectedFunctions := 0
		for _, tool := range rewritten.Params.Tools {
			assert.NotEqual(t, schemas.ResponsesToolTypeWebSearch, tool.Type, "the hosted web_search declaration must be replaced")
			if tool.Type == schemas.ResponsesToolTypeFunction && tool.Name != nil && *tool.Name == "web_search" {
				injectedFunctions++
			}
		}
		assert.Equal(t, 1, injectedFunctions, "the injected web_search function must be declared once")
		bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.NoError(t, err, "valid Converse nova_grounding + pin must not 400 when gateway web search replaces web_search")
		require.NotNil(t, bedrockReq.ToolConfig)
		assert.Nil(t, bedrockReq.ToolConfig.ToolChoice, "reconciliation drops unsendable nova_grounding pin when only injected web_search is sent")
	})

	t.Run("converse_nova_grounding_with_unsubmitted_pin_still_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		converseReq := &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
				},
				ToolChoice: &bedrock.BedrockToolChoice{
					Tool: &bedrock.BedrockToolChoiceTool{Name: "never_submitted"},
				},
			},
		}
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		rewritten := applyInjectedToolsResponses(bifrostReq, set)
		_, err = bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.Error(t, err)
		badRequest, ok := providerUtils.AsBifrostBadRequestError(err)
		require.True(t, ok, "an undeclared pin must be a bad request, got: %v", err)
		require.NotNil(t, badRequest.StatusCode)
		assert.Equal(t, 400, *badRequest.StatusCode)
		assert.Contains(t, err.Error(), "never_submitted")
	})

	t.Run("direct_responses_pin_nova_grounding_without_provenance_still_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		directReq := &schemas.BifrostResponsesRequest{
			Model: "amazon.nova-pro-v1:0",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				},
			},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{Type: schemas.ResponsesToolTypeWebSearch},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr(string(bedrock.BedrockSystemToolNovaGrounding)),
					},
				},
			},
		}
		rewritten := applyInjectedToolsResponses(directReq, set)
		_, err := bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.Error(t, err)
		badRequest, ok := providerUtils.AsBifrostBadRequestError(err)
		require.True(t, ok, "an undeclared pin must be a bad request, got: %v", err)
		require.NotNil(t, badRequest.StatusCode)
		assert.Equal(t, 400, *badRequest.StatusCode)
		assert.Contains(t, err.Error(), string(bedrock.BedrockSystemToolNovaGrounding))
	})
}

func TestConverseNovaGroundingPin_WithGatewayInjectedRename(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	tavilySpec := bedrock.BedrockTool{
		ToolSpec: &bedrock.BedrockToolSpec{
			Name:        "tavily-search",
			Description: schemas.Ptr("Search via Tavily"),
			InputSchema: bedrock.BedrockToolInputSchema{
				JSON: []byte(`{"type":"object","properties":{"query":{"type":"string"}}}`),
			},
		},
	}

	t.Run("converse_nova_grounding_with_injected_rename_pin_passes", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		converseReq := &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
					tavilySpec,
				},
				ToolChoice: &bedrock.BedrockToolChoice{
					Tool: &bedrock.BedrockToolChoiceTool{Name: "tavily-search"},
				},
			},
		}
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		recordPreInjectionResponsesSnapshot(ctx, bifrostReq)
		rewritten := applyInjectedToolsResponses(bifrostReq, set)
		bedrockReq, err := bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.NoError(t, err, "valid Converse pin rewritten by gateway injection must not 400")
		require.NotNil(t, bedrockReq.ToolConfig)
		require.NotNil(t, bedrockReq.ToolConfig.ToolChoice)
		require.NotNil(t, bedrockReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "lookup", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("converse_nova_grounding_with_unsubmitted_injected_name_pin_still_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		converseReq := &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
					tavilySpec,
				},
				ToolChoice: &bedrock.BedrockToolChoice{
					Tool: &bedrock.BedrockToolChoiceTool{Name: "lookup"},
				},
			},
		}
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		rewritten := applyInjectedToolsResponses(bifrostReq, set)
		_, err = bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "lookup")
	})

	t.Run("converse_nova_grounding_with_typo_pin_still_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		converseReq := &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
					tavilySpec,
				},
				ToolChoice: &bedrock.BedrockToolChoice{
					Tool: &bedrock.BedrockToolChoiceTool{Name: "lookupp"},
				},
			},
		}
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		rewritten := applyInjectedToolsResponses(bifrostReq, set)
		_, err = bedrock.ToBedrockResponsesRequest(ctx, rewritten)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "lookupp")
	})

	// converseLookupRequest is a Converse request with a Nova system tool and a client
	// tool named like the injected one.
	converseLookupRequest := func(choice *bedrock.BedrockToolChoice) *bedrock.BedrockConverseRequest {
		return &bedrock.BedrockConverseRequest{
			ModelID: "amazon.nova-pro-v1:0",
			Messages: []bedrock.BedrockMessage{
				{
					Role:    bedrock.BedrockMessageRoleUser,
					Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}},
				},
			},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools: []bedrock.BedrockTool{
					{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}},
					{ToolSpec: &bedrock.BedrockToolSpec{
						Name:        "lookup",
						InputSchema: bedrock.BedrockToolInputSchema{JSON: []byte(`{"type":"object","properties":{}}`)},
					}},
				},
				ToolChoice: choice,
			},
		}
	}

	t.Run("converse_nova_grounding_with_unsent_pin_renamed_to_a_sent_tool_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		bifrostReq, err := converseLookupRequest(&bedrock.BedrockToolChoice{
			Tool: &bedrock.BedrockToolChoiceTool{Name: "tavily-search"},
		}).ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)

		recordPreInjectionResponsesSnapshot(ctx, bifrostReq)
		_, err = bedrock.ToBedrockResponsesRequest(ctx, applyInjectedToolsResponses(bifrostReq, set))
		require.Error(t, err, "a pin the client never sent must not pass under its injected name")
		badRequest, ok := providerUtils.AsBifrostBadRequestError(err)
		require.True(t, ok, "an undeclared pin must be a bad request, got: %v", err)
		require.NotNil(t, badRequest.StatusCode)
		assert.Equal(t, 400, *badRequest.StatusCode)
		assert.Contains(t, err.Error(), "tavily-search")
	})

	t.Run("converse_nova_grounding_pin_added_after_ingress_checks_current_tools", func(t *testing.T) {
		convert := func(pin string) (*bedrock.BedrockConverseRequest, error) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := converseLookupRequest(nil).ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			bifrostReq.Params.Tools = append(bifrostReq.Params.Tools, schemas.ResponsesTool{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("plugin_tool"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			})
			bifrostReq.Params.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr(pin),
				},
			}
			return bedrock.ToBedrockResponsesRequest(ctx, bifrostReq)
		}

		bedrockReq, err := convert("plugin_tool")
		require.NoError(t, err)
		require.NotNil(t, bedrockReq.ToolConfig)
		require.NotNil(t, bedrockReq.ToolConfig.ToolChoice)
		require.NotNil(t, bedrockReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "plugin_tool", bedrockReq.ToolConfig.ToolChoice.Tool.Name)

		_, err = convert(string(bedrock.BedrockSystemToolNovaGrounding))
		require.NoError(t, err, "a system tool the request sent can be pinned by its Converse name")

		_, err = convert("bogus")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bogus")
	})
}

type bedrockPinValidationProvider struct {
	stubProvider
	lastChatReq           *bedrock.BedrockConverseRequest
	lastResponsesReq      *bedrock.BedrockConverseRequest
	seenChatSnapshot      bool
	seenResponsesSnapshot bool
}

// pinConversionError answers a conversion error the way a provider does: a 400 only when
// the converter marked it as the caller's mistake.
func pinConversionError(err error) *schemas.BifrostError {
	if badRequest, ok := providerUtils.AsBifrostBadRequestError(err); ok {
		return badRequest
	}
	return &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     schemas.Ptr(500),
		Error:          &schemas.ErrorField{Message: err.Error()},
	}
}

func (p *bedrockPinValidationProvider) ChatCompletion(ctx *schemas.BifrostContext, _ schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot) != nil {
		p.seenChatSnapshot = true
	}
	req, err := bedrock.ToBedrockChatCompletionRequest(ctx, request)
	if err != nil {
		return nil, pinConversionError(err)
	}
	p.lastChatReq = req
	return &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{
			{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{}}},
		},
	}, nil
}

func (p *bedrockPinValidationProvider) Responses(ctx *schemas.BifrostContext, _ schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot) != nil {
		p.seenResponsesSnapshot = true
	}
	req, err := bedrock.ToBedrockResponsesRequest(ctx, request)
	if err != nil {
		return nil, pinConversionError(err)
	}
	p.lastResponsesReq = req
	return &schemas.BifrostResponsesResponse{}, nil
}

func (p *bedrockPinValidationProvider) ResponsesStream(ctx *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot) != nil {
		p.seenResponsesSnapshot = true
	}
	req, err := bedrock.ToBedrockResponsesRequest(ctx, request)
	if err != nil {
		return nil, pinConversionError(err)
	}
	p.lastResponsesReq = req
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	ch <- &schemas.BifrostStreamChunk{
		BifrostResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeCompleted,
		},
	}
	close(ch)
	return ch, nil
}

func TestDirectChatPinValidation_WithGatewayInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	weatherTool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "get_weather",
			Description: schemas.Ptr("Get weather"),
			Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
		},
	}
	tavilyTool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "tavily-search",
			Description: schemas.Ptr("Search via Tavily"),
			Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
		},
	}
	runChat := func(tools []schemas.ChatTool, pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		msg := &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType: schemas.ChatCompletionRequest,
				ChatRequest: &schemas.BifrostChatRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input: []schemas.ChatMessage{
						{
							Role:    schemas.ChatMessageRoleUser,
							Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
						},
					},
					Params: &schemas.ChatParameters{
						Tools: tools,
						ToolChoice: &schemas.ChatToolChoice{
							ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
								Type:     schemas.ChatToolChoiceTypeFunction,
								Function: &schemas.ChatToolChoiceFunction{Name: pin},
							},
						},
					},
				},
			},
			Context: ctx,
		}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
		return prov.lastChatReq, bifrostErr
	}

	t.Run("unsubmitted_injected_pin_400s", func(t *testing.T) {
		_, bifrostErr := runChat([]schemas.ChatTool{weatherTool}, "lookup")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "lookup")
	})

	t.Run("submitted_pin_honoured", func(t *testing.T) {
		req, bifrostErr := runChat([]schemas.ChatTool{weatherTool}, "get_weather")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "get_weather", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("renamed_pin_original_submitted_honoured", func(t *testing.T) {
		req, bifrostErr := runChat([]schemas.ChatTool{tavilyTool}, "tavily-search")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "lookup", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("typo_pin_400s", func(t *testing.T) {
		_, bifrostErr := runChat([]schemas.ChatTool{tavilyTool}, "lookupp")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "lookupp")
	})

	t.Run("unsent_pin_renamed_to_a_sent_tool_400s", func(t *testing.T) {
		clientLookup := schemas.ChatTool{
			Type: schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{
				Name:       "lookup",
				Parameters: &schemas.ToolFunctionParameters{Type: "object"},
			},
		}
		_, bifrostErr := runChat([]schemas.ChatTool{clientLookup}, "tavily-search")
		require.NotNil(t, bifrostErr, "a pin the client never sent must not pass under its injected name")
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "tavily-search")
	})
}

func TestDirectResponsesPinValidation_WithGatewayInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	weatherTool := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("get_weather"),
		Description:           schemas.Ptr("Get weather"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}
	tavilyTool := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("tavily-search"),
		Description:           schemas.Ptr("Search via Tavily"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}
	runResponses := func(tools []schemas.ResponsesTool, pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		msg := &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType: schemas.ResponsesRequest,
				ResponsesRequest: &schemas.BifrostResponsesRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input: []schemas.ResponsesMessage{
						{
							Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
							Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
						},
					},
					Params: &schemas.ResponsesParameters{
						Tools: tools,
						ToolChoice: &schemas.ResponsesToolChoice{
							ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
								Type: schemas.ResponsesToolChoiceTypeFunction,
								Name: schemas.Ptr(pin),
							},
						},
					},
				},
			},
			Context: ctx,
		}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
		return prov.lastResponsesReq, bifrostErr
	}

	t.Run("unsubmitted_injected_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{weatherTool}, "lookup")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "lookup")
	})

	t.Run("submitted_pin_honoured", func(t *testing.T) {
		req, bifrostErr := runResponses([]schemas.ResponsesTool{weatherTool}, "get_weather")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "get_weather", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("renamed_pin_original_submitted_honoured", func(t *testing.T) {
		req, bifrostErr := runResponses([]schemas.ResponsesTool{tavilyTool}, "tavily-search")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "lookup", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("typo_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{tavilyTool}, "lookupp")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "lookupp")
	})

	clientLookup := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("lookup"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}

	t.Run("unsent_pin_renamed_to_a_sent_tool_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{clientLookup}, "tavily-search")
		require.NotNil(t, bifrostErr, "a pin the client never sent must not pass under its injected name")
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "tavily-search")
	})

	t.Run("unsent_pin_renamed_to_a_sent_tool_streaming_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		ch, bifrostErr := (&Bifrost{}).startInjectedResponsesStream(ctx, prov, &schemas.ProviderConfig{}, schemas.Key{}, &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				},
			},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{clientLookup},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr("tavily-search"),
					},
				},
			},
		}, set, nil, nil)
		if bifrostErr == nil {
			for range ch {
			}
		}
		require.NotNil(t, bifrostErr, "a pin the client never sent must not pass under its injected name")
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "tavily-search")
	})
}

func TestDirectResponsesPinValidation_WithNamespacesAndGatewayInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	namedNS := schemas.ResponsesTool{
		Type:        schemas.ResponsesToolTypeNamespace,
		Name:        schemas.Ptr("ns"),
		Description: schemas.Ptr("Namespace tools"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
			Tools: []schemas.ResponsesTool{
				{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("lookup"),
					Description:           schemas.Ptr("Lookup item"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
				},
			},
		},
	}
	defaultNS := schemas.ResponsesTool{
		Type:        schemas.ResponsesToolTypeNamespace,
		Name:        schemas.Ptr("functions"),
		Description: schemas.Ptr("Default namespace"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
			Tools: []schemas.ResponsesTool{
				{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("get_weather"),
					Description:           schemas.Ptr("Get weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
				},
			},
		},
	}

	makeReq := func(tools []schemas.ResponsesTool, pin string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				},
			},
			Params: &schemas.ResponsesParameters{
				Tools: tools,
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr(pin),
					},
				},
			},
		}
	}

	runResponses := func(tools []schemas.ResponsesTool, pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		msg := &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType:      schemas.ResponsesRequest,
				ResponsesRequest: makeReq(tools, pin),
			},
			Context: ctx,
		}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
		return prov.lastResponsesReq, bifrostErr
	}

	t.Run("named_namespace_pin_honoured", func(t *testing.T) {
		req, bifrostErr := runResponses([]schemas.ResponsesTool{namedNS}, "lookup")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "ns__lookup", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("default_functions_namespace_pin_honoured", func(t *testing.T) {
		req, bifrostErr := runResponses([]schemas.ResponsesTool{defaultNS}, "get_weather")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "get_weather", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("named_namespace_streaming_pin_honoured", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		ch, bifrostErr := (&Bifrost{}).startInjectedResponsesStream(ctx, prov, &schemas.ProviderConfig{}, schemas.Key{}, makeReq([]schemas.ResponsesTool{namedNS}, "lookup"), set, nil, nil)
		require.Nil(t, bifrostErr)
		for range ch {
		}
		require.NotNil(t, prov.lastResponsesReq)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "ns__lookup", prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("undeclared_pin_beside_namespace_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{namedNS}, "bogus")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "bogus")
	})

	t.Run("namespace_container_name_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{namedNS}, "ns")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "ns")
	})
}

func TestPreInjectionSnapshot_SkippedWhenUnpinned(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "lookup", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	chatTools := []schemas.ChatTool{{
		Type:     schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}}
	respTools := []schemas.ResponsesTool{{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("get_weather"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}}

	for _, tc := range []struct {
		name       string
		chatChoice *schemas.ChatToolChoice
		respChoice *schemas.ResponsesToolChoice
	}{
		{name: "absent"},
		{
			name:       "auto",
			chatChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")},
			respChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("auto")},
		},
		{
			name:       "none",
			chatChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("none")},
			respChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("none")},
		},
	} {
		t.Run("chat_"+tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
			msg := &ChannelMessage{
				BifrostRequest: schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionRequest,
					ChatRequest: &schemas.BifrostChatRequest{
						Provider: schemas.Bedrock,
						Model:    "global.anthropic.claude-sonnet-4-6",
						Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}}},
						Params:   &schemas.ChatParameters{Tools: chatTools, ToolChoice: tc.chatChoice},
					},
				},
				Context: ctx,
			}
			_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
			require.Nil(t, bifrostErr)
			assert.False(t, prov.seenChatSnapshot, "unpinned chat request must not set pre-injection snapshot on context")
		})

		t.Run("responses_"+tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
			msg := &ChannelMessage{
				BifrostRequest: schemas.BifrostRequest{
					RequestType: schemas.ResponsesRequest,
					ResponsesRequest: &schemas.BifrostResponsesRequest{
						Provider: schemas.Bedrock,
						Model:    "global.anthropic.claude-sonnet-4-6",
						Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}}},
						Params:   &schemas.ResponsesParameters{Tools: respTools, ToolChoice: tc.respChoice},
					},
				},
				Context: ctx,
			}
			_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
			require.Nil(t, bifrostErr)
			assert.False(t, prov.seenResponsesSnapshot, "unpinned responses request must not set pre-injection snapshot on context")
		})
	}
}

func TestDirectResponsesPinValidation_AdditionalToolsWithGatewayInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	marshalAdditional := func(t *testing.T, tools []schemas.ResponsesTool) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(tools)
		require.NoError(t, err)
		return raw
	}

	lookupTool := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("lookup"),
		Description:           schemas.Ptr("Lookup item"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}
	customTool := schemas.ResponsesTool{
		Type:                schemas.ResponsesToolTypeCustom,
		Name:                schemas.Ptr("apply_patch"),
		Description:         schemas.Ptr("Apply patch"),
		ResponsesToolCustom: &schemas.ResponsesToolCustom{},
	}
	namedNS := schemas.ResponsesTool{
		Type:        schemas.ResponsesToolTypeNamespace,
		Name:        schemas.Ptr("ns"),
		Description: schemas.Ptr("Namespace tools"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
			Tools: []schemas.ResponsesTool{lookupTool},
		},
	}

	makeReq := func(additional []schemas.ResponsesTool, choice *schemas.ResponsesToolChoice) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
				},
				{
					Type:            schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools),
					AdditionalTools: marshalAdditional(t, additional),
				},
			},
			Params: &schemas.ResponsesParameters{
				ToolChoice: choice,
			},
		}
	}

	pinChoice := func(kind schemas.ResponsesToolChoiceType, name string) *schemas.ResponsesToolChoice {
		return &schemas.ResponsesToolChoice{
			ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
				Type: kind,
				Name: schemas.Ptr(name),
			},
		}
	}

	runResponses := func(additional []schemas.ResponsesTool, choice *schemas.ResponsesToolChoice) (*bedrockPinValidationProvider, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		msg := &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType:      schemas.ResponsesRequest,
				ResponsesRequest: makeReq(additional, choice),
			},
			Context: ctx,
		}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
		return prov, bifrostErr
	}

	t.Run("additional_tools_function_pin_honoured", func(t *testing.T) {
		prov, bifrostErr := runResponses([]schemas.ResponsesTool{lookupTool}, pinChoice(schemas.ResponsesToolChoiceTypeFunction, "lookup"))
		require.Nil(t, bifrostErr)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "lookup", prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("additional_tools_function_streaming_pin_honoured", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		ch, bifrostErr := (&Bifrost{}).startInjectedResponsesStream(ctx, prov, &schemas.ProviderConfig{}, schemas.Key{}, makeReq([]schemas.ResponsesTool{lookupTool}, pinChoice(schemas.ResponsesToolChoiceTypeFunction, "lookup")), set, nil, nil)
		require.Nil(t, bifrostErr)
		for range ch {
		}
		require.NotNil(t, prov.lastResponsesReq)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "lookup", prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("additional_tools_undeclared_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses([]schemas.ResponsesTool{lookupTool}, pinChoice(schemas.ResponsesToolChoiceTypeFunction, "bogus"))
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "bogus")
	})

	t.Run("additional_tools_named_namespace_pin_honoured", func(t *testing.T) {
		prov, bifrostErr := runResponses([]schemas.ResponsesTool{namedNS}, pinChoice(schemas.ResponsesToolChoiceTypeFunction, "lookup"))
		require.Nil(t, bifrostErr)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "ns__lookup", prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("additional_tools_custom_pin_honoured", func(t *testing.T) {
		prov, bifrostErr := runResponses([]schemas.ResponsesTool{customTool}, pinChoice(schemas.ResponsesToolChoiceTypeCustom, "apply_patch"))
		require.Nil(t, bifrostErr)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
		require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "apply_patch", prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("additional_tools_unpinned_skips_snapshot", func(t *testing.T) {
		prov, bifrostErr := runResponses([]schemas.ResponsesTool{lookupTool}, nil)
		require.Nil(t, bifrostErr)
		assert.False(t, prov.seenResponsesSnapshot)
	})
}

// TestDirectResponsesPinValidation_ClientToolSearchOutputWithGatewayInjectedTools checks
// that a tool_choice pin on a tool the client's own search loaded is validated against
// the loaded tools when the gateway injects tools too.
func TestDirectResponsesPinValidation_ClientToolSearchOutputWithGatewayInjectedTools(t *testing.T) {
	set := resolveInjectedTools(context.Background(), fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()},
	}, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	const (
		lookupTool  = `{"type":"function","name":"lookup","description":"Lookup item","parameters":{"type":"object","properties":{}}}`
		lookupTools = `[` + lookupTool + `]`
		lookupInNS  = `[{"type":"namespace","name":"ns","description":"Namespace tools","tools":[` + lookupTool + `]}]`
	)

	makeReq := func(t *testing.T, loaded, pin string) *schemas.BifrostResponsesRequest {
		t.Helper()
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Params:   &schemas.ResponsesParameters{},
		}
		require.NoError(t, schemas.Unmarshal([]byte(`[
			{"type":"tool_search","execution":"client"},
			{"type":"function","name":"other","description":"Other tool","parameters":{"type":"object","properties":{}}}
		]`), &req.Params.Tools))
		require.NoError(t, schemas.Unmarshal([]byte(`[
			{"type":"message","role":"user","content":"hello"},
			{"type":"tool_search_call","execution":"client","call_id":"c1","status":"completed","arguments":{"query":"lookup"}},
			{"type":"tool_search_output","execution":"client","call_id":"c1","status":"completed","tools":`+loaded+`}
		]`), &req.Input))
		if pin != "" {
			req.Params.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr(pin),
				},
			}
		}
		return req
	}

	runResponses := func(t *testing.T, loaded, pin string) (*bedrockPinValidationProvider, *schemas.BifrostError) {
		t.Helper()
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType:      schemas.ResponsesRequest,
				ResponsesRequest: makeReq(t, loaded, pin),
			},
			Context: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		}, schemas.Key{}, set)
		return prov, bifrostErr
	}

	runResponsesStream := func(t *testing.T, loaded, pin string) (*bedrockPinValidationProvider, *schemas.BifrostError) {
		t.Helper()
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ch, bifrostErr := (&Bifrost{}).startInjectedResponsesStream(ctx, prov, &schemas.ProviderConfig{}, schemas.Key{}, makeReq(t, loaded, pin), set, nil, nil)
		if bifrostErr == nil {
			for range ch {
			}
		}
		return prov, bifrostErr
	}

	for _, mode := range []struct {
		name string
		run  func(*testing.T, string, string) (*bedrockPinValidationProvider, *schemas.BifrostError)
	}{
		{"non_streaming", runResponses},
		{"streaming", runResponsesStream},
	} {
		for _, tc := range []struct{ name, loaded, sentName string }{
			{"function_pin_honoured", lookupTools, "lookup"},
			{"namespace_member_pin_honoured", lookupInNS, "ns__lookup"},
		} {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				prov, bifrostErr := mode.run(t, tc.loaded, "lookup")
				if bifrostErr != nil {
					t.Fatalf("a pin on a loaded tool must be accepted, got: %s", bifrostErr.Error.Message)
				}
				require.NotNil(t, prov.lastResponsesReq)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
				assert.Equal(t, tc.sentName, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
			})
		}

		t.Run(mode.name+"/undeclared_pin_400s", func(t *testing.T) {
			_, bifrostErr := mode.run(t, lookupTools, "bogus")
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode)
			assert.Equal(t, 400, *bifrostErr.StatusCode)
			assert.Contains(t, bifrostErr.Error.Message, "bogus")
		})

		t.Run(mode.name+"/unpinned_skips_snapshot", func(t *testing.T) {
			prov, bifrostErr := mode.run(t, lookupTools, "")
			require.Nil(t, bifrostErr)
			assert.False(t, prov.seenResponsesSnapshot)
		})
	}

	t.Run("undecodable_item_is_skipped", func(t *testing.T) {
		req := makeReq(t, lookupTools, "other")
		req.Input[2].ToolSearchOutputTools = []byte(`{"not":"a list"}`)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		recordPreInjectionResponsesSnapshot(ctx, req)
		snap, ok := ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot).(schemas.PreInjectionSnapshot)
		require.True(t, ok)
		assert.Equal(t, []string{"other"}, snap.ToolNames)
	})
}

func TestDirectResponsesPinValidation_CustomNamespaceMemberWithGatewayInjectedTools(t *testing.T) {
	src := fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{
			"tavily-search": {
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "tavily-search",
					Description: schemas.Ptr("Search via Tavily"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("query", map[string]any{"type": "string"}),
						),
					},
				},
			},
		},
	}
	set := resolveInjectedTools(context.Background(), src, &schemas.ProviderConfig{
		InjectedTools: []schemas.InjectedTool{
			{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"},
		},
	}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	shellNS := schemas.ResponsesTool{
		Type:        schemas.ResponsesToolTypeNamespace,
		Name:        schemas.Ptr("shell"),
		Description: schemas.Ptr("Shell tools"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
			Tools: []schemas.ResponsesTool{
				{
					Type:                schemas.ResponsesToolTypeCustom,
					Name:                schemas.Ptr("run"),
					Description:         schemas.Ptr("Run shell command"),
					ResponsesToolCustom: &schemas.ResponsesToolCustom{},
				},
			},
		},
	}

	runResponses := func(pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
		msg := &ChannelMessage{
			BifrostRequest: schemas.BifrostRequest{
				RequestType: schemas.ResponsesRequest,
				ResponsesRequest: &schemas.BifrostResponsesRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input: []schemas.ResponsesMessage{
						{
							Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
							Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
						},
					},
					Params: &schemas.ResponsesParameters{
						Tools: []schemas.ResponsesTool{shellNS},
						ToolChoice: &schemas.ResponsesToolChoice{
							ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
								Type: schemas.ResponsesToolChoiceTypeCustom,
								Name: schemas.Ptr(pin),
							},
						},
					},
				},
			},
			Context: ctx,
		}
		_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, msg, schemas.Key{}, set)
		return prov.lastResponsesReq, bifrostErr
	}

	t.Run("named_namespace_custom_member_pin_honoured", func(t *testing.T) {
		req, bifrostErr := runResponses("run")
		require.Nil(t, bifrostErr)
		require.NotNil(t, req.ToolConfig)
		require.NotNil(t, req.ToolConfig.ToolChoice)
		require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
		assert.Equal(t, "shell__run", req.ToolConfig.ToolChoice.Tool.Name)
	})

	t.Run("named_namespace_custom_member_undeclared_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses("bogus")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "bogus")
	})

	t.Run("named_namespace_custom_member_container_pin_400s", func(t *testing.T) {
		_, bifrostErr := runResponses("shell")
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, 400, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "shell")
	})
}

// pinnedChatChoice is a Chat tool_choice that names one function.
func pinnedChatChoice(name string) *schemas.ChatToolChoice {
	return &schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
		Type:     schemas.ChatToolChoiceTypeFunction,
		Function: &schemas.ChatToolChoiceFunction{Name: name},
	}}
}

// pinnedResponsesChoice is a Responses tool_choice that names one function.
func pinnedResponsesChoice(name string) *schemas.ResponsesToolChoice {
	return &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type: schemas.ResponsesToolChoiceTypeFunction,
		Name: schemas.Ptr(name),
	}}
}

// pinChatRequest is a Bedrock Claude Chat request with tools and a pin.
func pinChatRequest(tools []schemas.ChatTool, pin string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}}},
		Params:   &schemas.ChatParameters{Tools: tools, ToolChoice: pinnedChatChoice(pin)},
	}
}

// pinResponsesRequest is a Bedrock Responses request with tools and a pin.
func pinResponsesRequest(model string, tools []schemas.ResponsesTool, pin string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input:    []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}}},
		Params:   &schemas.ResponsesParameters{Tools: tools, ToolChoice: pinnedResponsesChoice(pin)},
	}
}

func pinChatFunction(name string) schemas.ChatTool {
	return schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
		Name: name, Parameters: &schemas.ToolFunctionParameters{Type: "object"},
	}}
}

func pinResponsesFunction(name string) schemas.ResponsesTool {
	return schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr(name), ResponsesToolFunction: &schemas.ResponsesToolFunction{
		Parameters: &schemas.ToolFunctionParameters{Type: "object"},
	}}
}

func requirePin400(t *testing.T, bifrostErr *schemas.BifrostError, pin string) {
	t.Helper()
	require.NotNil(t, bifrostErr, "a pin on %s, which the client never sent, must be refused", pin)
	require.NotNil(t, bifrostErr.StatusCode)
	assert.Equal(t, 400, *bifrostErr.StatusCode)
	assert.Contains(t, bifrostErr.Error.Message, "The tool "+pin+" at")
}

// TestPinValidation_NamelessToolSearch checks that a nameless tool search tool of a known
// type does not turn the pin check off for the tools beside it, while a nameless tool of an
// unknown type does, since the pin may name it.
func TestPinValidation_NamelessToolSearch(t *testing.T) {
	set := resolveInjectedTools(context.Background(), fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()},
	}, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"}}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)

	for _, tc := range []struct {
		toolType string
		known    bool
	}{
		{toolType: "tool_search", known: true},
		{toolType: "tool_search_tool_regex", known: true},
		{toolType: "tool_search_tool_regex_20251119", known: true},
		{toolType: "tool_search_tool_bm25", known: true},
		{toolType: "tool_search_tool_bm25_20251119", known: true},
		{toolType: "tool_search_preview"},
		{toolType: "tool_search_tool_semantic_20260101"},
	} {
		chat := func(pin string) schemas.BifrostRequest {
			return schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: pinChatRequest([]schemas.ChatTool{pinChatFunction("lookup"), {Type: schemas.ChatToolType(tc.toolType)}}, pin)}
		}
		responses := func(pin string) schemas.BifrostRequest {
			return schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: pinResponsesRequest("global.anthropic.claude-sonnet-4-6", []schemas.ResponsesTool{pinResponsesFunction("lookup"), {Type: schemas.ResponsesToolType(tc.toolType)}}, pin)}
		}
		for api, request := range map[string]func(pin string) schemas.BifrostRequest{"chat": chat, "responses": responses} {
			for _, inject := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/injection=%t", tc.toolType, api, inject), func(t *testing.T) {
					run := func(pin string) *schemas.BifrostError {
						ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
						return servePinRequest(ctx, &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}, request(pin), set, inject)
					}
					require.Nil(t, run("lookup"))
					if tc.known {
						requirePin400(t, run("lookupp"), "lookupp")
					} else {
						require.Nil(t, run("lookupp"), "an unknown nameless tool keeps the check lenient")
					}
				})
			}
		}
	}
}

// servePinRequest serves one attempt of request on ctx, with set injected or straight to prov.
func servePinRequest(ctx *schemas.BifrostContext, prov *bedrockPinValidationProvider, request schemas.BifrostRequest, set *injectedToolSet, inject bool) *schemas.BifrostError {
	var bifrostErr *schemas.BifrostError
	switch {
	case inject:
		_, bifrostErr = (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, &ChannelMessage{BifrostRequest: request, Context: ctx}, schemas.Key{}, set)
	case request.ChatRequest != nil:
		_, bifrostErr = prov.ChatCompletion(ctx, schemas.Key{}, request.ChatRequest)
	default:
		_, bifrostErr = prov.Responses(ctx, schemas.Key{}, request.ResponsesRequest)
	}
	return bifrostErr
}

// TestPinValidation_ConverseIngressRecordOnReusedContext checks that the tools and pin a
// Converse request with a Nova system tool records judge that request on every attempt, and
// no later request on the same context.
func TestPinValidation_ConverseIngressRecordOnReusedContext(t *testing.T) {
	const model = "amazon.nova-pro-v1:0"
	set := resolveInjectedTools(context.Background(), fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()},
	}, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{{Name: "gateway_search", MCPClientName: "tavily", ToolName: "search"}}}, schemas.ResponsesRequest, nil)
	require.NotNil(t, set)

	converse := func(t *testing.T, ctx *schemas.BifrostContext, nova bool, function, pin string) *schemas.BifrostResponsesRequest {
		tools := []bedrock.BedrockTool{{ToolSpec: &bedrock.BedrockToolSpec{
			Name:        function,
			InputSchema: bedrock.BedrockToolInputSchema{JSON: []byte(`{"type":"object","properties":{}}`)},
		}}}
		if nova {
			tools = append(tools, bedrock.BedrockTool{SystemTool: &bedrock.BedrockSystemTool{Name: bedrock.BedrockSystemToolNovaGrounding}})
		}
		request, err := (&bedrock.BedrockConverseRequest{
			ModelID:  model,
			Messages: []bedrock.BedrockMessage{{Role: bedrock.BedrockMessageRoleUser, Content: []bedrock.BedrockContentBlock{{Text: schemas.Ptr("hello")}}}},
			ToolConfig: &bedrock.BedrockToolConfig{
				Tools:      tools,
				ToolChoice: &bedrock.BedrockToolChoice{Tool: &bedrock.BedrockToolChoiceTool{Name: pin}},
			},
		}).ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		return request
	}

	for _, inject := range []bool{false, true} {
		for _, tc := range []struct {
			name, firstPin, pin string
			viaConverse         bool // the second request is a Converse one without a Nova tool
			rejected            bool
		}{
			{name: "responses_unknown_pin", firstPin: "lookup", pin: "bogus", rejected: true},
			{name: "responses_valid_pin_after_a_refused_one", firstPin: "never_sent", pin: "other"},
			{name: "converse_unknown_pin", firstPin: "lookup", pin: "bogus", viaConverse: true, rejected: true},
			{name: "converse_same_pin_no_longer_sent", firstPin: "lookup", pin: "lookup", viaConverse: true, rejected: true},
			{name: "converse_valid_pin_after_a_refused_one", firstPin: "never_sent", pin: "other", viaConverse: true},
		} {
			t.Run(fmt.Sprintf("%s/injection=%t", tc.name, inject), func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
				serve := func(request *schemas.BifrostResponsesRequest) *schemas.BifrostError {
					clearPreInjectionSnapshot(ctx) // as every attempt starts
					return servePinRequest(ctx, prov, schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: request}, set, inject)
				}

				first := converse(t, ctx, true, "lookup", tc.firstPin)
				for range 2 { // a retry of the same request gets the same answer
					if bifrostErr := serve(first); tc.firstPin == "lookup" {
						require.Nil(t, bifrostErr)
					} else {
						requirePin400(t, bifrostErr, tc.firstPin)
					}
				}

				second := pinResponsesRequest(model, []schemas.ResponsesTool{pinResponsesFunction("other")}, tc.pin)
				if tc.viaConverse {
					second = converse(t, ctx, false, "other", tc.pin)
				}
				bifrostErr := serve(second)
				if tc.rejected {
					requirePin400(t, bifrostErr, tc.pin)
					return
				}
				require.Nil(t, bifrostErr)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
				assert.Equal(t, tc.pin, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
			})
		}
	}
}

// TestPinValidation_ConvertedRequestType checks that a request converted to the other
// API keeps the check against what the client sent, not against the injected tools.
func TestPinValidation_ConvertedRequestType(t *testing.T) {
	set := resolveInjectedTools(context.Background(), fakeInjectedToolSource{
		tools: map[string]schemas.ChatTool{"tavily-search": tavilySearchTool()},
	}, &schemas.ProviderConfig{InjectedTools: []schemas.InjectedTool{{Name: "lookup", MCPClientName: "tavily", ToolName: "search"}}}, schemas.ChatCompletionRequest, nil)
	require.NotNil(t, set)
	convertTo := func(requestType schemas.RequestType) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, requestType)
		return ctx
	}
	newProvider := func() *bedrockPinValidationProvider {
		return &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
	}

	for name, run := range map[string]func(pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError){
		"chat_to_responses": func(pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
			prov := newProvider()
			_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, &ChannelMessage{
				BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: pinChatRequest([]schemas.ChatTool{pinChatFunction("get_weather")}, pin)},
				Context:        convertTo(schemas.ResponsesRequest),
			}, schemas.Key{}, set)
			return prov.lastResponsesReq, bifrostErr
		},
		"chat_stream_to_responses": func(pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
			prov := newProvider()
			ch, bifrostErr := (&Bifrost{}).startInjectedChatStream(convertTo(schemas.ResponsesRequest), prov, &schemas.ProviderConfig{}, schemas.Key{}, pinChatRequest([]schemas.ChatTool{pinChatFunction("get_weather")}, pin), set, nil, nil)
			if bifrostErr == nil {
				for range ch {
				}
			}
			return prov.lastResponsesReq, bifrostErr
		},
		"responses_to_chat": func(pin string) (*bedrock.BedrockConverseRequest, *schemas.BifrostError) {
			prov := newProvider()
			_, bifrostErr := (&Bifrost{}).runInjectedTools(prov, &schemas.ProviderConfig{}, &ChannelMessage{
				BifrostRequest: schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: pinResponsesRequest("global.anthropic.claude-sonnet-4-6", []schemas.ResponsesTool{pinResponsesFunction("get_weather")}, pin)},
				Context:        convertTo(schemas.ChatCompletionRequest),
			}, schemas.Key{}, set)
			return prov.lastChatReq, bifrostErr
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, bifrostErr := run("lookup")
			requirePin400(t, bifrostErr, "lookup")

			req, bifrostErr := run("get_weather")
			require.Nil(t, bifrostErr)
			require.NotNil(t, req)
			require.NotNil(t, req.ToolConfig)
			require.NotNil(t, req.ToolConfig.ToolChoice)
			require.NotNil(t, req.ToolConfig.ToolChoice.Tool)
			assert.Equal(t, "get_weather", req.ToolConfig.ToolChoice.Tool.Name)
		})
	}

	// Only function tools survive the conversion to Chat, so a pin on another tool the
	// client sent goes with it.
	t.Run("responses_to_chat_drops_a_pin_on_a_dropped_tool", func(t *testing.T) {
		prov := newProvider()
		request := pinResponsesRequest("global.anthropic.claude-sonnet-4-6", []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeWebSearch}, pinResponsesFunction("get_weather"),
		}, "web_search")
		_, bifrostErr := (&Bifrost{}).dispatchResponses(convertTo(schemas.ChatCompletionRequest), prov, &schemas.ProviderConfig{}, schemas.Key{}, request, request)
		require.Nil(t, bifrostErr)
		require.NotNil(t, prov.lastChatReq)
		require.NotNil(t, prov.lastChatReq.ToolConfig)
		require.Len(t, prov.lastChatReq.ToolConfig.Tools, 1)
		assert.Nil(t, prov.lastChatReq.ToolConfig.ToolChoice)
	})
}

// TestPinValidation_ReusedContext serves requests through the provider queue on one
// context: each is judged by its own pin, not by one an earlier attempt recorded. The
// deferred tool makes the gateway inject its tool search, so the first request records
// its pin.
func TestPinValidation_ReusedContext(t *testing.T) {
	const model = "amazon.nova-pro-v1:0"
	deferred := pinResponsesFunction("get_weather")
	deferred.DeferLoading = schemas.Ptr(true)
	first := func(pin string) *schemas.BifrostResponsesRequest {
		return pinResponsesRequest(model, []schemas.ResponsesTool{pinResponsesFunction("lookup"), deferred}, pin)
	}
	second := func(pin string) *schemas.BifrostResponsesRequest {
		return pinResponsesRequest(model, []schemas.ResponsesTool{pinResponsesFunction("other")}, pin)
	}

	for _, streaming := range []bool{true, false} {
		for _, tc := range []struct {
			name, firstPin, pin string
			rejected            bool
		}{
			{name: "valid_pin", firstPin: "lookup", pin: "other"},
			{name: "valid_pin_after_a_refused_one", firstPin: "never_sent", pin: "other"},
			{name: "unknown_pin", firstPin: "lookup", pin: "bogus", rejected: true},
		} {
			t.Run(fmt.Sprintf("%s/second_streams=%t", tc.name, streaming), func(t *testing.T) {
				account := NewMockAccount()
				account.AddProvider(schemas.Bedrock, 1, 1)
				account.SetKeysForProvider(schemas.Bedrock, []schemas.Key{{ID: "pin-key", Value: *schemas.NewSecretVar("test"), Models: schemas.WhiteList{"*"}, Weight: 100}})
				client, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
				require.NoError(t, err)
				t.Cleanup(client.Shutdown)
				cfg, err := account.GetConfigForProvider(schemas.Bedrock)
				require.NoError(t, err)
				cfg.NetworkConfig.MaxRetries = 0

				prov := &bedrockPinValidationProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
				queue := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
				var workers sync.WaitGroup
				workers.Add(1)
				go client.requestWorker(prov, cfg, queue, &workers)
				t.Cleanup(func() {
					queue.signalClosing()
					workers.Wait()
				})

				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				tracer := client.getTracer()
				ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
				ctx.SetValue(schemas.BifrostContextKeyTraceID, tracer.CreateTrace(""))
				send := func(requestType schemas.RequestType, request *schemas.BifrostResponsesRequest) *schemas.BifrostError {
					msg := client.getChannelMessage(schemas.BifrostRequest{RequestType: requestType, ResponsesRequest: request})
					msg.Context = ctx
					queue.queue <- msg
					select {
					case stream := <-msg.ResponseStream:
						for range stream {
						}
						return nil
					case <-msg.Response:
						return nil
					case e := <-msg.Err:
						return &e
					case <-time.After(10 * time.Second):
						t.Fatal("the worker never answered")
						return nil
					}
				}

				if firstErr := send(schemas.ResponsesStreamRequest, first(tc.firstPin)); tc.firstPin == "lookup" {
					require.Nil(t, firstErr)
				} else {
					requirePin400(t, firstErr, tc.firstPin)
				}
				require.True(t, prov.seenResponsesSnapshot, "the first request must record its pin")

				requestType := schemas.ResponsesRequest
				if streaming {
					requestType = schemas.ResponsesStreamRequest
				}
				bifrostErr := send(requestType, second(tc.pin))
				if tc.rejected {
					requirePin400(t, bifrostErr, tc.pin)
					return
				}
				if bifrostErr != nil {
					t.Fatalf("a valid pin must be accepted, got: %s", bifrostErr.Error.Message)
				}
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice)
				require.NotNil(t, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool)
				assert.Equal(t, tc.pin, prov.lastResponsesReq.ToolConfig.ToolChoice.Tool.Name)
			})
		}
	}
}

// TestPreInjectionSnapshot_DroppedByAnUnpinnedRequest checks that recording an unpinned
// request leaves no earlier pin behind.
func TestPreInjectionSnapshot_DroppedByAnUnpinnedRequest(t *testing.T) {
	pinnedChat := pinChatRequest([]schemas.ChatTool{pinChatFunction("lookup")}, "lookup")
	pinnedResponses := pinResponsesRequest("global.anthropic.claude-sonnet-4-6", []schemas.ResponsesTool{pinResponsesFunction("lookup")}, "lookup")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	recordPreInjectionChatSnapshot(ctx, pinnedChat)
	require.NotNil(t, ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot))
	recordPreInjectionChatSnapshot(ctx, &schemas.BifrostChatRequest{})
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot))

	recordPreInjectionResponsesSnapshot(ctx, pinnedResponses)
	require.NotNil(t, ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot))
	recordPreInjectionResponsesSnapshot(ctx, &schemas.BifrostResponsesRequest{})
	assert.Nil(t, ctx.Value(schemas.BifrostContextKeyPreInjectionSnapshot))
}
