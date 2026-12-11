package handlers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	loggingplugin "github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const secretPrompt = "the secret prompt"

const judgeReason = "judge matched card 4111"

type staticContentAccess struct{ llm, mcp bool }

func (s staticContentAccess) CanViewLogContent(*fasthttp.RequestCtx) bool    { return s.llm }
func (s staticContentAccess) CanViewMCPLogContent(*fasthttp.RequestCtx) bool { return s.mcp }

// contentLogManager serves one content-bearing log through every read the handlers make.
type contentLogManager struct {
	loggingplugin.LogManager
	searched bool
}

func contentLog() *logstore.Log {
	prompt := secretPrompt
	cost := 0.25
	return &logstore.Log{
		ID:                 "log-1",
		Provider:           "openai",
		Model:              "gpt-4o",
		Status:             "error",
		Cost:               &cost,
		ContentSummary:     secretPrompt,
		RawRequest:         `{"messages":"` + secretPrompt + `"}`,
		RawResponse:        `{"output":"` + secretPrompt + `"}`,
		InputHistoryParsed: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &prompt}}},
		TokenUsageParsed:   &schemas.BifrostLLMUsage{PromptTokens: 12, CompletionTokens: 3, TotalTokens: 15},
		ErrorDetailsParsed: &schemas.BifrostError{
			Error:       &schemas.ErrorField{Message: "rate limited"},
			ExtraFields: schemas.BifrostErrorExtraFields{RawRequest: secretPrompt, RawResponse: secretPrompt},
		},
		RevealRedactionMapping: &schemas.RedactionMapsByPhase{Input: map[string]string{"EMAIL-1": secretPrompt}},
		GuardrailDebugParsed:   &schemas.BifrostGuardrailMetadata{JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{Phase: "input", Action: "block", Reason: judgeReason}}},
	}
}

func (m *contentLogManager) GetLog(context.Context, string) (*logstore.Log, error) {
	return contentLog(), nil
}

func (m *contentLogManager) Search(context.Context, *logstore.SearchFilters, *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	m.searched = true
	return &logstore.SearchResult{Logs: []logstore.Log{*contentLog()}}, nil
}

func (m *contentLogManager) GetMCPToolLog(context.Context, string) (*logstore.MCPToolLog, error) {
	return &logstore.MCPToolLog{ID: "mcp-1", ToolName: "search", Status: "success", ArgumentsParsed: map[string]any{"q": secretPrompt}, ResultParsed: secretPrompt, MetadataParsed: map[string]any{"input_responses": secretPrompt, "retry_later": true}}, nil
}

func newContentHandler(t *testing.T, access LogContentAccessChecker) (*LoggingHandler, *contentLogManager) {
	SetLogger(&mockLogger{})
	manager := &contentLogManager{}
	h := &LoggingHandler{logManager: manager, redactedKeysManager: noRedactedKeys{}, config: &lib.Config{ClientConfig: &configstore.ClientConfig{}}}
	if access != nil {
		h.SetLogContentAccessChecker(access)
	}
	return h, manager
}

// TestLogContentWithheldOnDetail checks a caller without content access gets metrics and the error
// message but no messages, raw JSON, preview or reveal mapping.
func TestLogContentWithheldOnDetail(t *testing.T) {
	h, _ := newContentHandler(t, staticContentAccess{})
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", "log-1")

	h.getLogByID(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	body := string(ctx.Response.Body())
	require.NotContains(t, body, secretPrompt)
	var got map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &got))
	require.Equal(t, true, got["content_withheld"])
	require.Equal(t, 0.25, got["cost"])
	require.NotNil(t, got["token_usage"])
	require.Contains(t, body, "rate limited")
}

// TestLogContentServedWithAccess checks the checker leaves content alone for permitted callers and without a checker.
func TestLogContentServedWithAccess(t *testing.T) {
	for name, access := range map[string]LogContentAccessChecker{"permitted": staticContentAccess{llm: true}, "no checker": nil} {
		t.Run(name, func(t *testing.T) {
			h, _ := newContentHandler(t, access)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", "log-1")

			h.getLogByID(ctx)

			require.Contains(t, string(ctx.Response.Body()), secretPrompt)
			require.NotContains(t, string(ctx.Response.Body()), "content_withheld")
		})
	}
}

// TestLogTraceWithholdsJudgeReasons checks the trace route drops guardrail judge reasons for callers
// without content access, since a reason can quote the prompt.
func TestLogTraceWithholdsJudgeReasons(t *testing.T) {
	for name, tc := range map[string]struct {
		access LogContentAccessChecker
		served bool
	}{
		"denied":    {access: staticContentAccess{}, served: false},
		"permitted": {access: staticContentAccess{llm: true}, served: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newContentHandler(t, tc.access)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", "log-1")

			h.getLogTrace(ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			body := string(ctx.Response.Body())
			require.Equal(t, tc.served, strings.Contains(body, judgeReason), body)
			require.Contains(t, body, "rate limited")
		})
	}
}

// TestLogContentWithheldOnList checks list rows are stripped the same way as the detail.
func TestLogContentWithheldOnList(t *testing.T) {
	h, _ := newContentHandler(t, staticContentAccess{})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/logs")

	h.withContentSearchGate(h.getLogs)(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), secretPrompt)
	require.Contains(t, string(ctx.Response.Body()), `"content_withheld":true`)
}

// TestContentSearchRejectedWithoutAccess checks content_search is refused before the store is queried,
// since matching rows by text would reveal it.
func TestContentSearchRejectedWithoutAccess(t *testing.T) {
	h, manager := newContentHandler(t, staticContentAccess{})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/logs?content_search=secret")

	h.withContentSearchGate(h.getLogs)(ctx)

	require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
	require.False(t, manager.searched)
}

// TestSemanticSearchRequiresContentAccess checks the by-meaning search route is closed to metrics-only callers.
func TestSemanticSearchRequiresContentAccess(t *testing.T) {
	h, _ := newContentHandler(t, staticContentAccess{})
	reached := false
	ctx := &fasthttp.RequestCtx{}

	h.requireContentAccess(func(*fasthttp.RequestCtx) { reached = true })(ctx)

	require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
	require.False(t, reached)
}

// TestMCPLogContentFollowsItsOwnPermission checks MCP arguments and results follow the MCP check, not the LLM one.
func TestMCPLogContentFollowsItsOwnPermission(t *testing.T) {
	for _, tt := range []struct {
		name     string
		access   staticContentAccess
		withheld bool
	}{
		{name: "mcp denied", access: staticContentAccess{llm: true}, withheld: true},
		{name: "mcp allowed", access: staticContentAccess{mcp: true}, withheld: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newContentHandler(t, tt.access)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", "mcp-1")

			h.getMCPLogByID(ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			body := string(ctx.Response.Body())
			require.Equal(t, !tt.withheld, strings.Contains(body, secretPrompt), body)
			require.Equal(t, tt.withheld, strings.Contains(body, `"content_withheld":true`), body)
		})
	}
}

// contentSearchKinds names the log content each GET route's content_search reads. Every GET route
// the logging handler registers needs a row, so a new route has to say what it searches.
var contentSearchKinds = map[string]struct{ llm, mcp bool }{
	"/api/logs":                                  {llm: true},
	"/api/logs/search":                           {llm: true},
	"/api/logs/stats":                            {llm: true},
	"/api/logs/histogram":                        {llm: true},
	"/api/logs/histogram/tokens":                 {llm: true},
	"/api/logs/histogram/cost":                   {llm: true},
	"/api/logs/histogram/models":                 {llm: true},
	"/api/logs/histogram/latency":                {llm: true},
	"/api/logs/histogram/cost/by-provider":       {llm: true},
	"/api/logs/histogram/tokens/by-provider":     {llm: true},
	"/api/logs/histogram/latency/by-provider":    {llm: true},
	"/api/logs/histogram/throughput":             {llm: true},
	"/api/logs/histogram/throughput/by-provider": {llm: true},
	"/api/logs/histogram/cost/by-dimension":      {llm: true},
	"/api/logs/histogram/tokens/by-dimension":    {llm: true},
	"/api/logs/histogram/latency/by-dimension":   {llm: true},
	"/api/logs/rankings":                         {llm: true},
	"/api/logs/rankings/by-dimension":            {llm: true},
	"/api/logs/dashboard":                        {llm: true, mcp: true},
	"/api/mcp-logs":                              {mcp: true},
	"/api/mcp-logs/stats":                        {mcp: true},
	"/api/mcp-logs/histogram":                    {mcp: true},
	"/api/mcp-logs/histogram/cost":               {mcp: true},
	"/api/mcp-logs/histogram/latency":            {mcp: true},
	"/api/mcp-logs/histogram/top-tools":          {mcp: true},
	"/api/logs/sessions/{session_id}/summary":    {},
	"/api/logs/sessions/{session_id}":            {},
	"/api/logs/user-agent-mappings":              {},
	"/api/logs/app-icons":                        {},
	"/api/logs/{id}":                             {},
	"/api/logs/{id}/trace":                       {},
	"/api/logs/dropped":                          {},
	"/api/logs/filterdata":                       {},
	"/api/logs/recalculate-cost/status":          {},
	"/api/mcp-logs/filterdata":                   {},
	"/api/mcp-logs/{id}":                         {},
}

// TestEveryContentSearchFollowsTheContentItSearches walks every GET route the logging handler
// registers and checks content_search is refused for each kind of content the route searches and
// the caller may not read, since the matching rows or counts reveal that content.
func TestEveryContentSearchFollowsTheContentItSearches(t *testing.T) {
	SetLogger(&mockLogger{})
	r := router.New()
	(&LoggingHandler{logManager: &dashboardLogManager{}, redactedKeysManager: noRedactedKeys{}, config: &lib.Config{ClientConfig: &configstore.ClientConfig{}}}).RegisterRoutes(r)

	for _, path := range r.List()[fasthttp.MethodGet] {
		kinds, ok := contentSearchKinds[path]
		require.True(t, ok, "GET %s has no row in contentSearchKinds: say which log content its content_search reads", path)
		for _, denied := range []struct {
			name    string
			access  staticContentAccess
			refused bool
		}{
			{name: "llm content denied", access: staticContentAccess{mcp: true}, refused: kinds.llm},
			{name: "mcp content denied", access: staticContentAccess{llm: true}, refused: kinds.mcp},
		} {
			t.Run(path+"/"+denied.name, func(t *testing.T) {
				h := &LoggingHandler{logManager: &dashboardLogManager{}, redactedKeysManager: noRedactedKeys{}, config: &lib.Config{ClientConfig: &configstore.ClientConfig{}}}
				h.SetLogContentAccessChecker(denied.access)
				routes := router.New()
				h.RegisterRoutes(routes)
				ctx := requestCtx()
				ctx.Request.Header.SetMethod(fasthttp.MethodGet)
				ctx.Request.SetRequestURI(strings.NewReplacer("{id}", "x", "{session_id}", "x").Replace(path) + "?content_search=secret")
				func() {
					defer func() { _ = recover() }() // a handler without its other dependencies is still past the gate
					routes.Handler(ctx)
				}()
				refused := ctx.Response.StatusCode() == fasthttp.StatusForbidden &&
					strings.Contains(string(ctx.Response.Body()), "permission to view log content")
				require.Equal(t, denied.refused, refused, "GET %s with %s: %d %s", path, denied.name, ctx.Response.StatusCode(), ctx.Response.Body())
			})
		}
	}
}
