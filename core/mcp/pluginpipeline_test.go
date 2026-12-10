package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorRecordingPipeline records the error its MCP post-hook is handed; short, when set, is what its
// pre-hook short-circuits with.
type errorRecordingPipeline struct {
	short *schemas.MCPPluginShortCircuit
	seen  *schemas.BifrostError
}

func (p *errorRecordingPipeline) RunMCPPreHooks(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int) {
	return req, p.short, 1
}

func (p *errorRecordingPipeline) RunMCPPostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	p.seen = bifrostErr
	return resp, bifrostErr
}

func (p *errorRecordingPipeline) RunMCPPreConnectionHooks(_ *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, int) {
	return req, nil, 0
}

func (p *errorRecordingPipeline) RunMCPPostConnectionHooks(_ *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError) {
	return resp, bifrostErr
}

// A failed MCP call's error names the client and tool it was for, the way its response would, so a
// post-hook can tell which call failed: when the call itself fails, when a pre-hook refuses it, and
// with no plugins at all.
func TestRunWithPluginPipeline_ErrorsNameTheClientAndTool(t *testing.T) {
	failing := func(*schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		return nil, errors.New("upstream failed")
	}
	for _, tc := range []struct {
		name     string
		pipeline *errorRecordingPipeline
	}{
		{"the call fails", &errorRecordingPipeline{}},
		{"a pre-hook refuses it", &errorRecordingPipeline{short: &schemas.MCPPluginShortCircuit{
			Error: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "refused"}},
		}}},
		{"no plugins", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := schemas.MCPConfig{}
			if tc.pipeline != nil {
				config.PluginPipelineProvider = func() interface{} { return tc.pipeline }
				config.ReleasePluginPipeline = func(interface{}) {}
			}
			m := NewMCPManager(context.Background(), config, nil, &MockLogger{}, nil)
			name := "notes-search"
			req := &schemas.BifrostMCPRequest{
				RequestType:                  schemas.MCPRequestTypeChatToolCall,
				ClientName:                   "notes",
				ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name}},
			}

			_, bErr := m.RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req, failing)
			require.NotNil(t, bErr)
			assert.Equal(t, "notes", bErr.ExtraFields.MCPClientName)
			assert.Equal(t, "notes-search", bErr.ExtraFields.MCPToolName)
			if tc.pipeline != nil {
				require.NotNil(t, tc.pipeline.seen, "the post-hook ran")
				assert.Equal(t, "notes", tc.pipeline.seen.ExtraFields.MCPClientName, "the post-hook sees the client")
				assert.Equal(t, "notes-search", tc.pipeline.seen.ExtraFields.MCPToolName, "and the tool")
			}
		})
	}
}

// responseRecordingPipeline is errorRecordingPipeline that also records the
// response its post-hook is handed.
type responseRecordingPipeline struct {
	errorRecordingPipeline
	seenResponse *schemas.BifrostMCPResponse
}

func (p *responseRecordingPipeline) RunMCPPostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, n int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	p.seenResponse = resp
	return p.errorRecordingPipeline.RunMCPPostHooks(ctx, resp, bifrostErr, n)
}

// pricedToolManager has one client, notes, pricing search at 0.002 and free at
// 0, with send-back cost on when enabled. A nil pipeline means no plugins.
func pricedToolManager(pipeline PluginPipeline, enabled bool) *MCPManager {
	config := schemas.MCPConfig{ResponseCostEnabled: func(*schemas.BifrostContext) bool { return enabled }}
	if pipeline != nil {
		config.PluginPipelineProvider = func() interface{} { return pipeline }
		config.ReleasePluginPipeline = func(interface{}) {}
	}
	m := NewMCPManager(context.Background(), config, nil, &MockLogger{}, nil)
	notes := &schemas.MCPClientConfig{ID: "notes-id", Name: "notes", ToolPricing: map[string]float64{"search": 0.002, "free": 0}}
	m.clientMap[notes.ID] = &schemas.MCPClientState{Name: notes.Name, ExecutionConfig: notes, State: schemas.MCPConnectionStateHealthy}
	return m
}

// toolCallOn is an execute-tool request for client's tool, named the way the
// gate receives it (prefixed); code-mode tools have no client.
func toolCallOn(client, tool string) *schemas.BifrostMCPRequest {
	name := tool
	if client != "" {
		name = client + "-" + tool
	}
	return &schemas.BifrostMCPRequest{
		RequestType:                  schemas.MCPRequestTypeChatToolCall,
		ClientName:                   client,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name}},
	}
}

// toolResult answers a tool call the way ToolsManager does: with the client
// and the unprefixed tool name already stamped.
func toolResult(client, tool string) MCPOpFunc {
	return func(*schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		return &schemas.BifrostMCPResponse{
			ChatMessage: &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ok")}},
			ExtraFields: schemas.BifrostMCPResponseExtraFields{ClientName: client, ToolName: tool},
		}, nil
	}
}

// A successful call of a priced tool carries its tool_pricing price as MCPCost,
// set after the post-hooks on a copy: the response a post-hook saw is unpriced.
func TestRunWithPluginPipeline_PricesToolCallsOnACopy(t *testing.T) {
	pipeline := &responseRecordingPipeline{}
	m := pricedToolManager(pipeline, true)

	resp, bErr := m.RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("notes", "search"), toolResult("notes", "search"))
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost)
	assert.Equal(t, schemas.BifrostCost{
		AdditionalCost:        0.002,
		AdditionalCostDetails: &schemas.AdditionalCostDetails{MCPCost: 0.002},
		TotalCost:             0.002,
	}, *resp.ExtraFields.Cost)
	require.NotNil(t, pipeline.seenResponse)
	assert.NotSame(t, pipeline.seenResponse, resp, "the priced response is a copy")
	assert.Nil(t, pipeline.seenResponse.ExtraFields.Cost, "the response the post-hook saw is not written")
	assert.Equal(t, "ok", *resp.ChatMessage.Content.ContentStr)

	// With no plugins configured the call is priced the same way.
	resp, bErr = pricedToolManager(nil, true).RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("notes", "search"), toolResult("notes", "search"))
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost)
	assert.Equal(t, 0.002, resp.ExtraFields.Cost.TotalCost)
}

// The gate reads the price from the client's current record, so an edit saved and applied with
// UpdateClient reaches the next call's cost, as it reaches what governance charges.
func TestRunWithPluginPipeline_PricesFromTheEditedRecord(t *testing.T) {
	m := pricedToolManager(&responseRecordingPipeline{}, true)
	price := func() float64 {
		t.Helper()
		resp, bErr := m.RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("notes", "search"), toolResult("notes", "search"))
		require.Nil(t, bErr)
		require.NotNil(t, resp.ExtraFields.Cost)
		return resp.ExtraFields.Cost.TotalCost
	}
	require.Equal(t, 0.002, price())

	edited := *m.clientMap["notes-id"].ExecutionConfig
	edited.ToolPricing = map[string]float64{"search": 0.005}
	require.NoError(t, m.UpdateClient("notes-id", &edited))
	assert.Equal(t, 0.005, price(), "the edited price is the one returned")
}

// Only a successful call of a tool with a positive price is priced.
func TestRunWithPluginPipeline_LeavesUnpricedCallsUnpriced(t *testing.T) {
	failing := func(*schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		return nil, errors.New("upstream failed")
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		req     *schemas.BifrostMCPRequest
		op      MCPOpFunc
	}{
		{"setting off", false, toolCallOn("notes", "search"), toolResult("notes", "search")},
		{"failed call", true, toolCallOn("notes", "search"), failing},
		{"tool without a price", true, toolCallOn("notes", "other"), toolResult("notes", "other")},
		{"price of zero", true, toolCallOn("notes", "free"), toolResult("notes", "free")},
		{"unknown client", true, toolCallOn("drive", "search"), toolResult("drive", "search")},
		{"code-mode tool", true, toolCallOn("", ToolTypeListToolFiles), toolResult("", ToolTypeListToolFiles)},
		{"executeToolCode, whose total executeToolWithHooks attaches", true, toolCallOn("", ToolTypeExecuteToolCode), toolResult("", ToolTypeExecuteToolCode)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := pricedToolManager(&responseRecordingPipeline{}, tc.enabled).RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), tc.req, tc.op)
			if resp != nil {
				assert.Nil(t, resp.ExtraFields.Cost)
			}
		})
	}
}

// costCodeMode is a CodeMode whose executeToolCode reports total as the send-back cost of
// the tool calls its code made, as Starlark's ExecuteToolWithCost does.
type costCodeMode struct {
	CodeMode
	total *schemas.BifrostCost
}

func (*costCodeMode) IsCodeModeTool(name string) bool { return name == ToolTypeExecuteToolCode }

func (*costCodeMode) ExecuteTool(*schemas.BifrostContext, schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	return &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ran")}}, nil
}

func (c *costCodeMode) ExecuteToolWithCost(ctx *schemas.BifrostContext, call schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostCost, error) {
	msg, err := c.ExecuteTool(ctx, call)
	return msg, c.total, err
}

// plainCodeMode is a CodeMode without ExecuteToolWithCost, as a third-party one may be.
type plainCodeMode struct{ CodeMode }

// mcpCost is a tool cost of price.
func mcpCost(price float64) *schemas.BifrostCost {
	return &schemas.BifrostCost{AdditionalCost: price, AdditionalCostDetails: &schemas.AdditionalCostDetails{MCPCost: price}, TotalCost: price}
}

// replacingPipeline's post-hook hands back a new response in place of the one it was given.
type replacingPipeline struct{ responseRecordingPipeline }

func (p *replacingPipeline) RunMCPPostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, n int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, bifrostErr = p.responseRecordingPipeline.RunMCPPostHooks(ctx, resp, bifrostErr, n)
	if resp != nil {
		resp = &schemas.BifrostMCPResponse{ChatMessage: resp.ChatMessage, ExtraFields: resp.ExtraFields}
	}
	return resp, bifrostErr
}

// executeToolCode is not priced itself; it carries the total its Code Mode added up from the
// tool calls its code made, attached after the post-hooks on a copy, as the gate prices every
// other tool, so a post-hook that hands back a new response keeps it too.
func TestExecuteToolWithHooks_CarriesTheCodeModeTotal(t *testing.T) {
	pipeline := &responseRecordingPipeline{}
	m := pricedToolManager(pipeline, true)
	m.toolsManager.SetCodeMode(&costCodeMode{total: mcpCost(0.004)})

	resp, bErr := m.executeToolWithHooks(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("", ToolTypeExecuteToolCode), schemas.ChatCompletionRequest)
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost)
	assert.Equal(t, *mcpCost(0.004), *resp.ExtraFields.Cost)
	require.NotNil(t, pipeline.seenResponse)
	assert.NotSame(t, pipeline.seenResponse, resp, "the priced response is a copy")
	assert.Nil(t, pipeline.seenResponse.ExtraFields.Cost, "the post-hooks never see the total")

	m = pricedToolManager(&replacingPipeline{}, true)
	m.toolsManager.SetCodeMode(&costCodeMode{total: mcpCost(0.004)})
	resp, bErr = m.executeToolWithHooks(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("", ToolTypeExecuteToolCode), schemas.ChatCompletionRequest)
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost, "a replaced response still carries the total")
	assert.Equal(t, 0.004, resp.ExtraFields.Cost.TotalCost)
}

// executeToolCode carries no cost when nothing its code called was priced (so also when the
// setting is off), or when its CodeMode does not add costs up.
func TestExecuteToolWithHooks_CodeModeWithoutATotal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		codeMode CodeMode
	}{
		{"no priced nested call", &costCodeMode{}},
		{"a total of zero", &costCodeMode{total: mcpCost(0)}},
		{"a CodeMode without ExecuteToolWithCost", plainCodeMode{&costCodeMode{total: mcpCost(0.004)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := pricedToolManager(&responseRecordingPipeline{}, true)
			m.toolsManager.SetCodeMode(tc.codeMode)
			resp, bErr := m.executeToolWithHooks(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("", ToolTypeExecuteToolCode), schemas.ChatCompletionRequest)
			require.Nil(t, bErr)
			require.NotNil(t, resp.ChatMessage, "the call still runs")
			assert.Nil(t, resp.ExtraFields.Cost)
		})
	}
}

// With send-back cost off, the gate's tool-cost steps add no allocation. The
// callback reads the per-request override through a context chain, as core's does.
func BenchmarkWithToolCostOff(b *testing.B) {
	m := pricedToolManager(nil, false)
	m.responseCostEnabled = func(ctx *schemas.BifrostContext) bool {
		enabled, _ := ctx.Value(schemas.BifrostContextKeySendBackCost).(bool)
		return enabled
	}
	ctx := schemas.NewBifrostContext(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), schemas.NoDeadline)
	req := toolCallOn("notes", "search")
	resp, _ := toolResult("notes", "search")(nil)
	b.ReportAllocs()
	for b.Loop() {
		_ = m.withToolCost(ctx, req.RequestType, resp)
	}
}

// retargetPipeline is a pipeline whose pre-hook sends every call to another tool.
type retargetPipeline struct {
	responseRecordingPipeline
	to *schemas.BifrostMCPRequest
}

func (p *retargetPipeline) RunMCPPreHooks(*schemas.BifrostContext, *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int) {
	return p.to, nil, 1
}

// A pre-hook may retarget a call. The cost follows the tool that ran: executeToolCode sent
// to a priced tool carries that tool's price, and a priced tool sent to executeToolCode
// carries the total its code added up.
func TestRunWithPluginPipeline_PricesTheRetargetedTool(t *testing.T) {
	m := pricedToolManager(&retargetPipeline{to: toolCallOn("notes", "search")}, true)
	resp, bErr := m.RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("", ToolTypeExecuteToolCode), toolResult("notes", "search"))
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost, "the retargeted tool's price is returned")
	assert.Equal(t, 0.002, resp.ExtraFields.Cost.TotalCost)

	m = pricedToolManager(&retargetPipeline{to: toolCallOn("", ToolTypeExecuteToolCode)}, true)
	m.toolsManager.SetCodeMode(&costCodeMode{total: mcpCost(0.004)})
	resp, bErr = m.executeToolWithHooks(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), toolCallOn("notes", "search"), schemas.ChatCompletionRequest)
	require.Nil(t, bErr)
	require.NotNil(t, resp.ExtraFields.Cost, "the code's total is returned, not the original tool's price")
	assert.Equal(t, 0.004, resp.ExtraFields.Cost.TotalCost)
}
