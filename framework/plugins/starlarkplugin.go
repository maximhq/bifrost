package plugins

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/canonical/starlark/starlark"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/starlarkrt"
)

// starlarkHook identifies one hook function a plugin script may define.
type starlarkHook uint8

const (
	hookHTTPPreAuth starlarkHook = iota
	hookHTTPPre
	hookHTTPPost
	hookHTTPStreamChunk
	hookHTTPResponseHeaders
	hookPreRequest
	hookPreLLM
	hookPostLLM
	hookPreMCP
	hookPostMCP
	hookPreMCPConnection
	hookPostMCPConnection
	hookPreA2A
	hookPostA2A
	hookInject
	hookCount
)

// starlarkHookSpec is the name a hook has in a script, how many parameters it takes, and the
// plugin kinds defining it makes the plugin belong to.
type starlarkHookSpec struct {
	name   string
	params int
	kinds  []schemas.PluginType
	family matchFamily
}

var starlarkHookSpecs = [hookCount]starlarkHookSpec{
	hookHTTPPreAuth:         {"http_pre_auth_hook", 2, []schemas.PluginType{schemas.PluginTypeHTTP}, familyHTTP},
	hookHTTPPre:             {"http_pre_hook", 2, []schemas.PluginType{schemas.PluginTypeHTTP}, familyHTTP},
	hookHTTPPost:            {"http_post_hook", 3, []schemas.PluginType{schemas.PluginTypeHTTP}, familyHTTP},
	hookHTTPStreamChunk:     {"http_stream_chunk_hook", 3, []schemas.PluginType{schemas.PluginTypeHTTP}, familyHTTP},
	hookHTTPResponseHeaders: {"http_response_headers_hook", 3, []schemas.PluginType{schemas.PluginTypeHTTP}, familyHTTP},
	hookPreRequest:          {"pre_request_hook", 2, []schemas.PluginType{schemas.PluginTypeLLM}, familyLLM},
	hookPreLLM:              {"pre_llm_hook", 2, []schemas.PluginType{schemas.PluginTypeLLM}, familyLLM},
	hookPostLLM:             {"post_llm_hook", 3, []schemas.PluginType{schemas.PluginTypeLLM}, familyLLM},
	hookPreMCP:              {"pre_mcp_hook", 2, []schemas.PluginType{schemas.PluginTypeMCP}, familyMCP},
	hookPostMCP:             {"post_mcp_hook", 3, []schemas.PluginType{schemas.PluginTypeMCP}, familyMCP},
	// Core runs connection hooks for the plugins in its MCP pipeline, so they need both kinds.
	hookPreMCPConnection:  {"pre_mcp_connection_hook", 2, []schemas.PluginType{schemas.PluginTypeMCP, schemas.PluginTypeMCPConnection}, familyMCP},
	hookPostMCPConnection: {"post_mcp_connection_hook", 3, []schemas.PluginType{schemas.PluginTypeMCP, schemas.PluginTypeMCPConnection}, familyMCP},
	hookPreA2A:            {"pre_a2a_hook", 2, []schemas.PluginType{schemas.PluginTypeA2A}, familyNone},
	hookPostA2A:           {"post_a2a_hook", 3, []schemas.PluginType{schemas.PluginTypeA2A}, familyNone},
	hookInject:            {"inject", 1, []schemas.PluginType{schemas.PluginTypeObservability}, familyNone},
}

// maxPluginErrorBytes bounds a script error kept in a hook's returned error, which reaches the
// logs and the plugin's status.
const maxPluginErrorBytes = 512

// StarlarkPlugin runs a plugin script's hooks. The script was compiled and its top level run
// once at load; its globals are frozen, so every hook call shares them read-only and calls run
// concurrently. A hook the script does not define, or defines with a body that does nothing,
// is never called, and the plugin does not declare that hook's kind.
type StarlarkPlugin struct {
	name    string
	hooks   [hookCount]*starlark.Function
	cleanup *starlark.Function
	kinds   map[schemas.PluginType]bool // read-only after load
	match   [hookCount]*hookMatch       // nil when the hook has no MATCH filter
	limits  schemas.StarlarkPluginLimits
	threads sync.Pool // *starlark.Thread, re-armed for every call
	calls   sync.Pool // *proxyCall

	cleanupOnce sync.Once
}

var (
	_ schemas.LLMPlugin           = (*StarlarkPlugin)(nil)
	_ schemas.MCPPlugin           = (*StarlarkPlugin)(nil)
	_ schemas.MCPConnectionPlugin = (*StarlarkPlugin)(nil)
	_ schemas.A2APlugin           = (*StarlarkPlugin)(nil)
	_ schemas.HTTPTransportPlugin = (*StarlarkPlugin)(nil)
	_ schemas.ObservabilityPlugin = (*StarlarkPlugin)(nil)
	_ schemas.PluginTypeDeclarer  = (*StarlarkPlugin)(nil)
)

// GetName returns the plugin's configured name.
func (p *StarlarkPlugin) GetName() string { return p.name }

// DeclaresPluginType reports whether the script defines a hook of kind t.
func (p *StarlarkPlugin) DeclaresPluginType(t schemas.PluginType) bool { return p.kinds[t] }

// Hooks returns the names of the hooks the script defines and Bifrost calls.
func (p *StarlarkPlugin) Hooks() []string {
	var names []string
	for h, fn := range p.hooks {
		if fn != nil {
			names = append(names, starlarkHookSpecs[h].name)
		}
	}
	return names
}

// Cleanup runs the script's cleanup function, if it has one, once.
func (p *StarlarkPlugin) Cleanup() error {
	var err error
	p.cleanupOnce.Do(func() {
		if p.cleanup == nil {
			return
		}
		var call *proxyCall
		if _, call, err = p.call(p.cleanup, nil, "cleanup"); err == nil {
			p.finish(call, false)
		}
	})
	return err
}

func (p *StarlarkPlugin) newThread() *starlark.Thread {
	thread := starlarkrt.NewThread("plugin:"+p.name, 0, 0)
	thread.Print = func(*starlark.Thread, string) {} // scripts have no log sink
	return thread
}

// acquire returns a thread armed with a fresh per-call budget and an empty call state.
func (p *StarlarkPlugin) acquire() (*starlark.Thread, *proxyCall) {
	thread, _ := p.threads.Get().(*starlark.Thread)
	if thread == nil || !starlarkrt.Arm(thread, int64(p.limits.MaxSteps), int64(p.limits.MaxMemoryBytes)) {
		thread = p.newThread()
		starlarkrt.Arm(thread, int64(p.limits.MaxSteps), int64(p.limits.MaxMemoryBytes))
	}
	call, _ := p.calls.Get().(*proxyCall)
	if call == nil {
		call = &proxyCall{}
	}
	call.thread = thread
	call.limits = p.limits
	return thread, call
}

func (p *StarlarkPlugin) release(thread *starlark.Thread, call *proxyCall, reusable bool) {
	if reusable {
		p.threads.Put(thread)
	}
	call.reset()
	p.calls.Put(call)
}

// call runs fn with the arguments args builds and returns its result with the call state, which
// the caller must hand back to finish. A script error, a limit hit or a panic comes back as err,
// with nothing written to any argument.
func (p *StarlarkPlugin) call(fn *starlark.Function, args func(*proxyCall) starlark.Tuple, hookName string) (result starlark.Value, call *proxyCall, err error) {
	thread, call := p.acquire()
	reusable := true
	defer func() {
		if r := recover(); r != nil {
			reusable = false
			result = nil
			err = fmt.Errorf("starlark plugin %s: %s panicked: %v", p.name, hookName, r)
		}
		if err != nil {
			p.release(thread, call, reusable)
			call = nil
		}
	}()
	var argv starlark.Tuple
	if args != nil {
		argv = args(call)
	}
	if call.err != nil {
		return nil, call, p.resultError(hookName, call.err)
	}
	result, err = starlark.Call(thread, fn, argv, nil)
	if err != nil {
		reusable = !errors.Is(err, starlark.ErrSafety)
		return nil, call, p.scriptError(hookName, err)
	}
	if call.err != nil {
		return nil, call, p.resultError(hookName, call.err)
	}
	return result, call, nil
}

// finish commits the script's edits when commit is true, then releases the call state. The
// script's ctx.set writes are published when its edits commit, or when the hook's result was
// accepted (see proxyCall.accept), and dropped otherwise.
func (p *StarlarkPlugin) finish(call *proxyCall, commit bool) {
	if commit {
		call.commit()
	}
	if commit || call.accepted {
		call.ctx.publish()
	}
	p.release(call.thread, call, true)
}

// invalidatedFor is the error an MCP invalidation returns, carrying the client the operation
// was for, so a post hook that runs next still matches it. An unknown client stays unknown.
func invalidatedFor(r *hookResult, client string) *schemas.BifrostError {
	invalidated := r.err.bifrostError()
	if client != "" {
		invalidated.ExtraFields.MCPClientName = client
	}
	return invalidated
}

func (p *StarlarkPlugin) scriptError(hookName string, err error) error {
	msg := starlarkrt.Traceback(err, 6)
	if len(msg) > maxPluginErrorBytes {
		msg = msg[:maxPluginErrorBytes] + "..."
	}
	return fmt.Errorf("starlark plugin %s: %s: %s", p.name, hookName, msg)
}

// failClosed is the refusal a pre hook returns when its script fails: an error from the
// script, a step or memory limit reached on a large input, or a result the hook does not
// accept. A plugin that cannot finish its check must not let the request through, so the
// request fails with a gateway error and no fallback runs. The script's error itself is
// returned to the pipeline, which logs it; the client gets no traceback.
func (p *StarlarkPlugin) failClosed() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode:     schemas.Ptr(500),
		AllowFallbacks: schemas.Ptr(false),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("plugin_error"),
			Message: fmt.Sprintf("starlark plugin %q failed to check this request", p.name),
		},
	}
}

func (p *StarlarkPlugin) resultError(hookName string, err error) error {
	return fmt.Errorf("starlark plugin %s: %s: %w", p.name, hookName, err)
}

func rootOf(call *proxyCall, v interface{}) starlark.Value {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.IsNil() {
		return starlark.None
	}
	return call.newRoot(rv)
}

// expectNone rejects a hook result other than None or one of the argument proxies, for hooks
// that can only edit their arguments.
func expectNone(result starlark.Value) error {
	switch result.(type) {
	case starlark.NoneType, proxyValue:
		return nil
	}
	return fmt.Errorf("this hook returns None, got %s", result.Type())
}

func llmFacts(req *schemas.BifrostRequest) matchFacts {
	provider, model, _ := req.GetRequestFields()
	return matchFacts{provider: string(provider), model: model, requestType: req.RequestType}
}

func (p *StarlarkPlugin) skip(h starlarkHook, facts matchFacts) bool {
	return p.hooks[h] == nil || (p.match[h] != nil && !p.match[h].matches(facts))
}

// PreRequestHook runs pre_request_hook(ctx, req), which may edit req.
func (p *StarlarkPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if req == nil || p.hooks[hookPreRequest] == nil {
		return nil
	}
	facts := llmFacts(req)
	if p.skip(hookPreRequest, facts) {
		return nil
	}
	result, call, err := p.call(p.hooks[hookPreRequest], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name, requestType: req.RequestType, provider: schemas.ModelProvider(facts.provider), model: facts.model}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, "pre_request_hook")
	if err != nil {
		return err
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return p.resultError("pre_request_hook", err)
	}
	p.finish(call, true)
	return nil
}

// PreLLMHook runs pre_llm_hook(ctx, req), which may edit req or return bifrost.short_circuit.
// A script that fails refuses the request (see failClosed).
func (p *StarlarkPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	req, sc, err := p.preLLM(ctx, req)
	if err != nil && sc == nil {
		sc = &schemas.LLMPluginShortCircuit{Error: p.failClosed()}
	}
	return req, sc, err
}

// preLLM runs the script hook for PreLLMHook.
func (p *StarlarkPlugin) preLLM(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if req == nil || p.hooks[hookPreLLM] == nil {
		return req, nil, nil
	}
	facts := llmFacts(req)
	if p.skip(hookPreLLM, facts) {
		return req, nil, nil
	}
	result, call, err := p.call(p.hooks[hookPreLLM], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name, requestType: req.RequestType, provider: schemas.ModelProvider(facts.provider), model: facts.model}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, "pre_llm_hook")
	if err != nil {
		return req, nil, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind != resultShortCircuit {
			return req, nil, p.resultError("pre_llm_hook", fmt.Errorf("only bifrost.short_circuit can be returned here"))
		}
		if r.err != nil {
			call.accept()
			return req, &schemas.LLMPluginShortCircuit{Error: r.err.bifrostError()}, nil
		}
		resp, err := call.toBifrostResponse(req.RequestType, r.response)
		if err != nil {
			return req, nil, p.resultError("pre_llm_hook", err)
		}
		call.accept()
		return req, &schemas.LLMPluginShortCircuit{Response: resp}, nil
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return req, nil, p.resultError("pre_llm_hook", err)
	}
	p.finish(call, true)
	return req, nil, nil
}

// PostLLMHook runs post_llm_hook(ctx, resp, err) for every response, stream chunks included.
// The script may edit resp or err, return bifrost.recover(response=...) to replace an error
// with a response, or bifrost.invalidate(error=...) to replace a response with an error.
func (p *StarlarkPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if p.hooks[hookPostLLM] == nil {
		return resp, bifrostErr, nil
	}
	var facts matchFacts
	switch {
	case resp != nil:
		extra := resp.GetExtraFields()
		facts = matchFacts{provider: string(extra.Provider), model: extra.OriginalModelRequested, requestType: extra.RequestType}
	case bifrostErr != nil:
		facts = matchFacts{provider: string(bifrostErr.ExtraFields.Provider), model: bifrostErr.ExtraFields.OriginalModelRequested, requestType: bifrostErr.ExtraFields.RequestType}
	}
	if p.match[hookPostLLM] != nil && !p.match[hookPostLLM].matches(facts) {
		return resp, bifrostErr, nil
	}
	result, call, err := p.call(p.hooks[hookPostLLM], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name, requestType: facts.requestType, provider: schemas.ModelProvider(facts.provider), model: facts.model}
		return c.tuple(&c.ctx, rootOf(c, resp), rootOf(c, bifrostErr))
	}, "post_llm_hook")
	if err != nil {
		return resp, bifrostErr, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		switch r.kind {
		case resultRecover:
			recovered, err := call.toBifrostResponse(facts.requestType, r.response)
			if err != nil {
				return resp, bifrostErr, p.resultError("post_llm_hook", err)
			}
			// Keep the request's identity on the response, as on an invalidation below, so a
			// post hook that runs next still matches it.
			if extra := recovered.GetExtraFields(); extra != nil {
				extra.RequestType = facts.requestType
				extra.Provider = schemas.ModelProvider(facts.provider)
				extra.OriginalModelRequested = facts.model
			}
			call.accept()
			return recovered, nil, nil
		case resultInvalidate:
			// Keep the request's identity on the error, so a post hook that runs next can still
			// tell what the request was, and recover it.
			invalidated := r.err.bifrostError()
			invalidated.ExtraFields.RequestType = facts.requestType
			invalidated.ExtraFields.Provider = schemas.ModelProvider(facts.provider)
			invalidated.ExtraFields.OriginalModelRequested = facts.model
			call.accept()
			return nil, invalidated, nil
		}
		return resp, bifrostErr, p.resultError("post_llm_hook", fmt.Errorf("only bifrost.recover or bifrost.invalidate can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return resp, bifrostErr, p.resultError("post_llm_hook", err)
	}
	p.finish(call, true)
	return resp, bifrostErr, nil
}

// PreMCPHook runs pre_mcp_hook(ctx, req), which may edit req or return bifrost.short_circuit.
// A script that fails refuses the request (see failClosed).
func (p *StarlarkPlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	req, sc, err := p.preMCP(ctx, req)
	if err != nil && sc == nil {
		sc = &schemas.MCPPluginShortCircuit{Error: p.failClosed()}
	}
	return req, sc, err
}

// preMCP runs the script hook for PreMCPHook.
func (p *StarlarkPlugin) preMCP(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	if req == nil || p.skip(hookPreMCP, matchFacts{mcpClient: req.ClientName}) {
		return req, nil, nil
	}
	result, call, err := p.call(p.hooks[hookPreMCP], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, "pre_mcp_hook")
	if err != nil {
		return req, nil, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind != resultShortCircuit {
			return req, nil, p.resultError("pre_mcp_hook", fmt.Errorf("only bifrost.short_circuit can be returned here"))
		}
		if r.err != nil {
			call.accept()
			return req, &schemas.MCPPluginShortCircuit{Error: r.err.bifrostError()}, nil
		}
		out := &schemas.BifrostMCPResponse{}
		if err := call.unmarshalMCPResponse(r.response, req.RequestType, out); err != nil {
			return req, nil, p.resultError("pre_mcp_hook", err)
		}
		call.accept()
		return req, &schemas.MCPPluginShortCircuit{Response: out}, nil
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return req, nil, p.resultError("pre_mcp_hook", err)
	}
	p.finish(call, true)
	return req, nil, nil
}

// unmarshalMCPResponse fills a short-circuit MCP response from the script's value: either a
// response proxy, or a message answering a tool call in the format the call was made in, a
// Chat message for a Chat tool call and a Responses item for a Responses one. Only a tool call
// is answered with a message: any other request needs a response proxy.
func (c *proxyCall) unmarshalMCPResponse(v starlark.Value, requestType schemas.MCPRequestType, out *schemas.BifrostMCPResponse) error {
	if p, ok := v.(proxyValue); ok {
		if rv := p.node().read(); rv.IsValid() && rv.Type() == reflect.TypeOf(schemas.BifrostMCPResponse{}) {
			*out = rv.Interface().(schemas.BifrostMCPResponse)
			return nil
		}
	}
	switch requestType {
	case schemas.MCPRequestTypeChatToolCall:
		msg := &schemas.ChatMessage{}
		if err := c.unmarshalInto(v, msg); err != nil {
			return fmt.Errorf("a short-circuit answer to a Chat tool call must be a chat message: %w", err)
		}
		out.ChatMessage = msg
	case schemas.MCPRequestTypeResponsesToolCall:
		msg := &schemas.ResponsesMessage{}
		if err := c.unmarshalInto(v, msg); err != nil {
			return fmt.Errorf("a short-circuit answer to a Responses tool call must be a Responses item: %w", err)
		}
		out.ResponsesMessage = msg
	default:
		return fmt.Errorf("a %s request cannot be answered with a message; return a response or an error", requestType)
	}
	return nil
}

// PostMCPHook runs post_mcp_hook(ctx, resp, err), which may edit resp or err, or return
// bifrost.invalidate(error=...).
func (p *StarlarkPlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	if p.hooks[hookPostMCP] == nil {
		return resp, bifrostErr, nil
	}
	var client string
	switch {
	case resp != nil:
		client = resp.ExtraFields.ClientName
	case bifrostErr != nil:
		client = bifrostErr.ExtraFields.MCPClientName
	}
	if p.match[hookPostMCP] != nil && !p.match[hookPostMCP].matches(matchFacts{mcpClient: client}) {
		return resp, bifrostErr, nil
	}
	result, call, err := p.call(p.hooks[hookPostMCP], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, resp), rootOf(c, bifrostErr))
	}, "post_mcp_hook")
	if err != nil {
		return resp, bifrostErr, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind == resultInvalidate {
			call.accept()
			return nil, invalidatedFor(r, client), nil
		}
		return resp, bifrostErr, p.resultError("post_mcp_hook", fmt.Errorf("only bifrost.invalidate can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return resp, bifrostErr, p.resultError("post_mcp_hook", err)
	}
	p.finish(call, true)
	return resp, bifrostErr, nil
}

// PreMCPConnectionHook runs pre_mcp_connection_hook(ctx, req), which may edit the connection's
// URL, headers or command, or refuse it with bifrost.short_circuit(error=...). A script that
// fails refuses the connection (see failClosed).
func (p *StarlarkPlugin) PreMCPConnectionHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, error) {
	req, sc, err := p.preMCPConnection(ctx, req)
	if err != nil && sc == nil {
		sc = &schemas.MCPConnectionShortCircuit{Error: p.failClosed()}
	}
	return req, sc, err
}

// preMCPConnection runs the script hook for PreMCPConnectionHook.
func (p *StarlarkPlugin) preMCPConnection(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, error) {
	if req == nil || p.skip(hookPreMCPConnection, matchFacts{mcpClient: req.ClientName}) {
		return req, nil, nil
	}
	result, call, err := p.call(p.hooks[hookPreMCPConnection], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, "pre_mcp_connection_hook")
	if err != nil {
		return req, nil, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind == resultShortCircuit && r.err != nil {
			call.accept()
			return req, &schemas.MCPConnectionShortCircuit{Error: r.err.bifrostError()}, nil
		}
		return req, nil, p.resultError("pre_mcp_connection_hook", fmt.Errorf("only bifrost.short_circuit(error=...) can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return req, nil, p.resultError("pre_mcp_connection_hook", err)
	}
	p.finish(call, true)
	return req, nil, nil
}

// PostMCPConnectionHook runs post_mcp_connection_hook(ctx, resp, err), which may edit resp or
// err, or reject the connection with bifrost.invalidate(error=...).
func (p *StarlarkPlugin) PostMCPConnectionHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError, error) {
	var client string
	switch {
	case resp != nil:
		client = resp.ExtraFields.ClientName
	case bifrostErr != nil:
		client = bifrostErr.ExtraFields.MCPClientName
	}
	if p.skip(hookPostMCPConnection, matchFacts{mcpClient: client}) {
		return resp, bifrostErr, nil
	}
	result, call, err := p.call(p.hooks[hookPostMCPConnection], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, resp), rootOf(c, bifrostErr))
	}, "post_mcp_connection_hook")
	if err != nil {
		return resp, bifrostErr, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind == resultInvalidate {
			call.accept()
			return nil, invalidatedFor(r, client), nil
		}
		return resp, bifrostErr, p.resultError("post_mcp_connection_hook", fmt.Errorf("only bifrost.invalidate can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return resp, bifrostErr, p.resultError("post_mcp_connection_hook", err)
	}
	p.finish(call, true)
	return resp, bifrostErr, nil
}

// PreA2AHook runs pre_a2a_hook(ctx, req), which may edit req or refuse it with
// bifrost.short_circuit(error=...). A script that fails refuses the request (see failClosed).
func (p *StarlarkPlugin) PreA2AHook(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, error) {
	req, sc, err := p.preA2A(ctx, req)
	if err != nil && sc == nil {
		sc = &schemas.A2APluginShortCircuit{Error: p.failClosed()}
	}
	return req, sc, err
}

// preA2A runs the script hook for PreA2AHook.
func (p *StarlarkPlugin) preA2A(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, error) {
	if req == nil || p.hooks[hookPreA2A] == nil {
		return req, nil, nil
	}
	result, call, err := p.call(p.hooks[hookPreA2A], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, "pre_a2a_hook")
	if err != nil {
		return req, nil, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind == resultShortCircuit && r.err != nil {
			call.accept()
			return req, &schemas.A2APluginShortCircuit{Error: r.err.bifrostError()}, nil
		}
		return req, nil, p.resultError("pre_a2a_hook", fmt.Errorf("only bifrost.short_circuit(error=...) can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return req, nil, p.resultError("pre_a2a_hook", err)
	}
	p.finish(call, true)
	return req, nil, nil
}

// PostA2AHook runs post_a2a_hook(ctx, resp, err), which may edit resp or err, or return
// bifrost.invalidate(error=...).
func (p *StarlarkPlugin) PostA2AHook(ctx *schemas.BifrostContext, resp *schemas.BifrostA2AResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostA2AResponse, *schemas.BifrostError, error) {
	if p.hooks[hookPostA2A] == nil {
		return resp, bifrostErr, nil
	}
	result, call, err := p.call(p.hooks[hookPostA2A], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, resp), rootOf(c, bifrostErr))
	}, "post_a2a_hook")
	if err != nil {
		return resp, bifrostErr, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind == resultInvalidate {
			call.accept()
			return nil, r.err.bifrostError(), nil
		}
		return resp, bifrostErr, p.resultError("post_a2a_hook", fmt.Errorf("only bifrost.invalidate can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return resp, bifrostErr, p.resultError("post_a2a_hook", err)
	}
	p.finish(call, true)
	return resp, bifrostErr, nil
}

func httpFacts(req *schemas.HTTPRequest) matchFacts {
	if req == nil {
		return matchFacts{}
	}
	return matchFacts{path: req.Path}
}

// runHTTPPre runs an HTTP pre hook, which may edit req or answer with bifrost.http_response.
// The transport sends a pre hook's error to the client, and the pre-auth hook runs before the
// caller is authenticated, so a failed script answers with a fixed message; the script's own
// error, which can carry a traceback and text the script chose, goes to the plugin's log.
func (p *StarlarkPlugin) runHTTPPre(h starlarkHook, ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	resp, err := p.httpPre(h, ctx, req)
	if err != nil {
		if ctx != nil {
			ctx.Log(schemas.LogLevelError, err.Error())
		}
		return nil, fmt.Errorf("starlark plugin %q failed to handle this request", p.name)
	}
	return resp, nil
}

// httpPre runs the script hook for runHTTPPre.
func (p *StarlarkPlugin) httpPre(h starlarkHook, ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	if req == nil || p.skip(h, httpFacts(req)) {
		return nil, nil
	}
	name := starlarkHookSpecs[h].name
	result, call, err := p.call(p.hooks[h], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req))
	}, name)
	if err != nil {
		return nil, err
	}
	if r, ok := result.(*hookResult); ok {
		defer p.finish(call, false)
		if r.kind != resultHTTPResponse {
			return nil, p.resultError(name, fmt.Errorf("only bifrost.http_response can be returned here"))
		}
		resp, err := call.httpResponse(r)
		if err != nil {
			return nil, p.resultError(name, err)
		}
		call.accept()
		return resp, nil
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return nil, p.resultError(name, err)
	}
	p.finish(call, true)
	return nil, nil
}

// chargeRawBody bounds a string or bytes response body by max_value_bytes and charges its copy,
// as the conversion does for a body sent as JSON.
func (c *proxyCall) chargeRawBody(n int) error {
	if n > c.limits.MaxValueBytes {
		return fmt.Errorf("response body exceeds max_value_bytes")
	}
	return c.thread.AddAllocs(starlark.SafeInt(n))
}

// httpResponse builds the response bifrost.http_response described. A body that is not a string
// or bytes is sent as JSON.
func (c *proxyCall) httpResponse(r *hookResult) (*schemas.HTTPResponse, error) {
	resp := &schemas.HTTPResponse{StatusCode: r.status, Headers: map[string]string{}}
	jsonBody := false
	switch b := r.body.(type) {
	case starlark.String:
		if err := c.chargeRawBody(len(b)); err != nil {
			return nil, err
		}
		resp.Body = []byte(b)
	case starlark.Bytes:
		if err := c.chargeRawBody(len(b)); err != nil {
			return nil, err
		}
		resp.Body = []byte(b)
	default:
		conv := c.conversion()
		goValue, err := conv.ToGo(r.body, 0)
		if err != nil {
			return nil, err
		}
		data, err := sonic.Marshal(goValue)
		if err != nil {
			return nil, err
		}
		resp.Body = data
		jsonBody = true
	}
	if r.headers != starlark.None {
		mapping, ok := r.headers.(starlark.IterableMapping)
		if !ok {
			return nil, fmt.Errorf("http_response: headers must be a dict")
		}
		items := mapping.Items()
		// A proxy's Items records a value it could not read on the call instead of returning it.
		if c.err != nil {
			return nil, c.err
		}
		for _, kv := range items {
			k, ok1 := starlark.AsString(kv[0])
			v, ok2 := starlark.AsString(kv[1])
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("http_response: header names and values must be strings")
			}
			resp.Headers[k] = v
		}
	}
	// A JSON body gets a JSON content type unless the script named one in any letter case.
	if jsonBody && !hasHeaderFold(resp.Headers, "Content-Type") {
		resp.Headers["Content-Type"] = "application/json"
	}
	return resp, nil
}

// hasHeaderFold reports whether headers has name in any letter case.
func hasHeaderFold(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// HTTPTransportPreAuthHook runs http_pre_auth_hook(ctx, req) before the request is authenticated.
func (p *StarlarkPlugin) HTTPTransportPreAuthHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return p.runHTTPPre(hookHTTPPreAuth, ctx, req)
}

// HTTPTransportPreHook runs http_pre_hook(ctx, req) after the request is authenticated.
func (p *StarlarkPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return p.runHTTPPre(hookHTTPPre, ctx, req)
}

// runHTTPEdit runs an HTTP hook that can only edit its arguments.
func (p *StarlarkPlugin) runHTTPEdit(h starlarkHook, ctx *schemas.BifrostContext, req *schemas.HTTPRequest, second interface{}) error {
	if p.skip(h, httpFacts(req)) {
		return nil
	}
	name := starlarkHookSpecs[h].name
	result, call, err := p.call(p.hooks[h], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req), rootOf(c, second))
	}, name)
	if err != nil {
		return err
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return p.resultError(name, err)
	}
	p.finish(call, true)
	return nil
}

// HTTPTransportPostHook runs http_post_hook(ctx, req, resp), which may edit resp.
func (p *StarlarkPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return p.runHTTPEdit(hookHTTPPost, ctx, req, resp)
}

// HTTPTransportResponseHeadersHook runs http_response_headers_hook(ctx, req, resp), which may
// edit the response headers before they are sent.
func (p *StarlarkPlugin) HTTPTransportResponseHeadersHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
	return p.runHTTPEdit(hookHTTPResponseHeaders, ctx, req, resp)
}

// HTTPTransportStreamChunkHook runs http_stream_chunk_hook(ctx, req, chunk) for every chunk the
// client receives. The script may edit the chunk or drop it with bifrost.skip(). A failing script
// never ends the stream: the chunk goes out as it was and the error is logged.
func (p *StarlarkPlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	if chunk == nil || p.skip(hookHTTPStreamChunk, httpFacts(req)) {
		return chunk, nil
	}
	result, call, err := p.call(p.hooks[hookHTTPStreamChunk], func(c *proxyCall) starlark.Tuple {
		c.ctx = ctxProxy{ctx: ctx, plugin: p.name}
		return c.tuple(&c.ctx, rootOf(c, req), rootOf(c, chunk))
	}, "http_stream_chunk_hook")
	if err != nil {
		return chunk, err
	}
	if r, ok := result.(*hookResult); ok {
		if r.kind == resultSkip {
			call.accept()
			p.finish(call, false)
			return nil, nil
		}
		p.finish(call, false)
		return chunk, p.resultError("http_stream_chunk_hook", fmt.Errorf("only bifrost.skip can be returned here"))
	}
	if err := expectNone(result); err != nil {
		p.finish(call, false)
		return chunk, p.resultError("http_stream_chunk_hook", err)
	}
	p.finish(call, true)
	return chunk, nil
}

// Inject runs inject(trace) with the completed trace in its JSON form, after the response was
// sent. The trace is read-only.
func (p *StarlarkPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	if p.hooks[hookInject] == nil || trace == nil {
		return nil
	}
	// Refuse a trace that cannot fit before paying for its encoding.
	if minJSONSize(reflect.ValueOf(trace), p.limits.MaxValueBytes) > p.limits.MaxValueBytes {
		return p.resultError("inject", fmt.Errorf("trace exceeds max_value_bytes"))
	}
	data, err := sonic.Marshal(trace)
	if err != nil {
		return p.resultError("inject", err)
	}
	if len(data) > p.limits.MaxValueBytes {
		return p.resultError("inject", fmt.Errorf("trace exceeds max_value_bytes"))
	}
	var goValue interface{}
	if err := sonic.Unmarshal(data, &goValue); err != nil {
		return p.resultError("inject", err)
	}
	_, call, err := p.call(p.hooks[hookInject], func(c *proxyCall) starlark.Tuple {
		conv := c.conversion()
		value, err := conv.FromGo(goValue, 0)
		if err != nil {
			c.fail(err) // inject does not run on a trace it cannot see whole
			return nil
		}
		value.Freeze()
		return c.tuple(value)
	}, "inject")
	if err != nil {
		return err
	}
	p.finish(call, false)
	return nil
}
