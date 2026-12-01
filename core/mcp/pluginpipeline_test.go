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
			m := NewMCPManager(context.Background(), config, newTestAccount(), nil, &MockLogger{}, nil)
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

// refusalRecordingPipeline counts its MCP hook runs and keeps the context, request and error they saw.
type refusalRecordingPipeline struct {
	errorRecordingPipeline
	preRuns, postRuns int
	preCtx            *schemas.BifrostContext
	req               *schemas.BifrostMCPRequest
}

func (p *refusalRecordingPipeline) RunMCPPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int) {
	p.preRuns++
	p.preCtx = ctx
	p.req = req
	return req, nil, 1
}

func (p *refusalRecordingPipeline) RunMCPPostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, n int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	p.postRuns++
	return p.errorRecordingPipeline.RunMCPPostHooks(ctx, resp, bifrostErr, n)
}

func refusalRecordingManager(state schemas.MCPConnectionState) (*MCPManager, *refusalRecordingPipeline) {
	m := injectedToolTestManager(state)
	pipeline := &refusalRecordingPipeline{}
	m.SetPluginPipeline(func() PluginPipeline { return pipeline }, func(PluginPipeline) {})
	return m, pipeline
}

// Recording an authentication refusal for a tool an enabled client exposes runs the gate once for a
// tool call that names only the client and tool: the post-hooks see the refusal as a policy denial
// with the status and reason the caller received, never as an upstream auth challenge, and the row
// is keyed by a fresh log ID rather than the caller's request ID.
func TestRecordAuthenticationRefusalRunsTheGateForAnExposedTool(t *testing.T) {
	m, pipeline := refusalRecordingManager(schemas.MCPConnectionStateHealthy)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "caller-request-id")

	m.RecordAuthenticationRefusal(ctx, "tavily-search", schemas.AuthenticationRefusal{
		Status: 401,
		Reason: schemas.AuthenticationRefusalTokenInvalid,
	})

	require.Equal(t, 1, pipeline.preRuns, "pre-hooks run once")
	require.Equal(t, 1, pipeline.postRuns, "post-hooks run once")

	refused, _ := pipeline.preCtx.Value(schemas.BifrostContextKeyAuthenticationRefusal).(bool)
	assert.True(t, refused, "hooks see the refusal marker")
	logID, _ := ctx.Value(schemas.BifrostContextKeyMCPLogID).(string)
	assert.NotEmpty(t, logID)
	assert.NotEqual(t, "caller-request-id", logID, "the log row is not keyed by the caller's request ID")

	require.NotNil(t, pipeline.req)
	assert.Equal(t, schemas.MCPRequestTypeChatToolCall, pipeline.req.RequestType)
	assert.Equal(t, "tavily", pipeline.req.ClientName)
	assert.Equal(t, "tavily-search", pipeline.req.GetToolName())
	assert.Empty(t, pipeline.req.Function.Arguments, "the request carries no arguments")
	assert.Nil(t, pipeline.req.ID)
	assert.Nil(t, pipeline.req.ResponsesToolMessage)

	bErr := pipeline.seen
	require.NotNil(t, bErr)
	assert.True(t, bErr.IsBifrostError)
	require.NotNil(t, bErr.StatusCode)
	assert.Equal(t, 401, *bErr.StatusCode)
	require.NotNil(t, bErr.Type)
	assert.Equal(t, string(schemas.AuthenticationRefusalTokenInvalid), *bErr.Type)
	assert.Equal(t, schemas.ErrorTypePolicyAccessDenied, bErr.ExtraFields.ErrorType)
	assert.Nil(t, bErr.ExtraFields.MCPAuthRequired, "a refusal is not an upstream auth challenge")
	assert.Equal(t, "tavily", bErr.ExtraFields.MCPClientName)
	assert.Equal(t, "tavily-search", bErr.ExtraFields.MCPToolName)
	assert.Equal(t, "unauthenticated", mcpErrorType(bErr))
}

// A refusal records nothing unless its name resolves to a tool an enabled client exposes: an unknown
// client, a disabled client, a tool the client does not expose and a name with no client prefix (a
// Code Mode tool) run no hooks and leave the context unmarked.
func TestRecordAuthenticationRefusalSkipsNamesThatAreNotExposedTools(t *testing.T) {
	refusal := schemas.AuthenticationRefusal{Status: 401, Reason: schemas.AuthenticationRefusalCredentialRequired}
	for _, tc := range []struct {
		name, toolName string
		state          schemas.MCPConnectionState
	}{
		{"unknown client", "exa-search", schemas.MCPConnectionStateHealthy},
		{"disabled client", "tavily-search", schemas.MCPConnectionStateDisabled},
		{"tool not exposed", "tavily-crawl", schemas.MCPConnectionStateHealthy},
		{"no client prefix", "executeToolCode", schemas.MCPConnectionStateHealthy},
		{"empty name", "", schemas.MCPConnectionStateHealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, pipeline := refusalRecordingManager(tc.state)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			m.RecordAuthenticationRefusal(ctx, tc.toolName, refusal)
			assert.Zero(t, pipeline.preRuns)
			assert.Zero(t, pipeline.postRuns)
			_, marked := ctx.Value(schemas.BifrostContextKeyAuthenticationRefusal).(bool)
			assert.False(t, marked)
			_, hasLogID := ctx.Value(schemas.BifrostContextKeyMCPLogID).(string)
			assert.False(t, hasLogID)
		})
	}
}

// A refusal run with no plugins configured still carries its status and reason on the gate's error.
func TestRunWithPluginPipeline_AuthenticationRefusalWithoutPlugins(t *testing.T) {
	m := injectedToolTestManager(schemas.MCPConnectionStateHealthy)
	name := "tavily-search"
	req := &schemas.BifrostMCPRequest{
		RequestType:                  schemas.MCPRequestTypeChatToolCall,
		ClientName:                   "tavily",
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name}},
	}
	_, bErr := m.RunWithPluginPipeline(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req, func(*schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		return nil, schemas.AuthenticationRefusal{Status: 403, Reason: schemas.AuthenticationRefusalConflictingCredentials}
	})
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	assert.Equal(t, 403, *bErr.StatusCode)
	require.NotNil(t, bErr.Type)
	assert.Equal(t, string(schemas.AuthenticationRefusalConflictingCredentials), *bErr.Type)
	assert.Equal(t, schemas.ErrorTypePolicyAccessDenied, bErr.ExtraFields.ErrorType)
	assert.Nil(t, bErr.ExtraFields.MCPAuthRequired)
}
