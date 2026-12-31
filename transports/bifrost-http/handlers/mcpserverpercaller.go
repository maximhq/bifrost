package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	coremcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// Serving clients with per_user_discovery on.
//
// Such a client has no tool list of its own: each caller's tools, prompts and resources are
// discovered with that caller's credential. The shared server is filled with no caller, so for these
// clients it holds placeholders: each client's connect tool, and the names seen across its callers'
// discoveries, with no description, schema or other detail from any of them. A placeholder only lets
// tools/call, prompts/get and resources/read reach a handler here. The list hooks replace each
// placeholder with the caller's own entry or drop it, and a placeholder the caller does not hold is
// answered exactly as mcp-go answers a name nobody holds, so names cannot be probed for what another
// caller's account has.

// perCallerNamesTimeout bounds the read of the names a sync registers.
const perCallerNamesTimeout = 10 * time.Second

// perCallerEntries are the placeholders the shared server holds for clients with per_user_discovery on.
type perCallerEntries struct {
	tools     map[string]struct{} // <client>-connect and <client>-<tool>
	connects  map[string]struct{} // each client's <client>-connect, also in tools
	prompts   map[string]struct{} // <client>-<prompt>
	resources map[string]struct{} // resource URIs
	templates map[string]struct{} // resource template URIs
}

func newPerCallerEntries() *perCallerEntries {
	return &perCallerEntries{tools: map[string]struct{}{}, connects: map[string]struct{}{}, prompts: map[string]struct{}{}, resources: map[string]struct{}{}, templates: map[string]struct{}{}}
}

func (e *perCallerEntries) holdsTool(name string) bool {
	if e == nil {
		return false
	}
	_, ok := e.tools[name]
	return ok
}

func (e *perCallerEntries) equal(other *perCallerEntries) bool {
	if e == nil || other == nil {
		return e == other
	}
	return maps.Equal(e.tools, other.tools) && maps.Equal(e.connects, other.connects) && maps.Equal(e.prompts, other.prompts) &&
		maps.Equal(e.resources, other.resources) && maps.Equal(e.templates, other.templates)
}

// union holds every placeholder of e and other, so that while the server swaps one set for the
// other, the list hooks treat every placeholder either set registers as one.
func (e *perCallerEntries) union(other *perCallerEntries) *perCallerEntries {
	if e == nil {
		return other
	}
	if other == nil {
		return e
	}
	merged := newPerCallerEntries()
	for _, from := range []*perCallerEntries{e, other} {
		maps.Copy(merged.tools, from.tools)
		maps.Copy(merged.connects, from.connects)
		maps.Copy(merged.prompts, from.prompts)
		maps.Copy(merged.resources, from.resources)
		maps.Copy(merged.templates, from.templates)
	}
	return merged
}

// codeModeToolNames are the tools a caller reaches a code-mode client through.
var codeModeToolNames = []string{coremcp.ToolTypeListToolFiles, coremcp.ToolTypeReadToolFile, coremcp.ToolTypeGetToolDocs, coremcp.ToolTypeExecuteToolCode}

// mcpPerUserDiscoveryClient is an enabled MCP client with per_user_discovery on, as the MCP gateway
// registers it.
type mcpPerUserDiscoveryClient struct {
	Name     string
	CodeMode bool // reached through the code-mode tools on /mcp or its own /mcp/<slug>
}

// perUserDiscoveryClients returns every enabled MCP client with per_user_discovery on, keyed by
// client ID.
func (h *MCPServerHandler) perUserDiscoveryClients() map[string]mcpPerUserDiscoveryClient {
	var result map[string]mcpPerUserDiscoveryClient
	h.config.LiveStore.Collections.MCPClients.Range(func(client *registry.MCPClient) bool {
		config := &client.Config
		if config.Disabled || config.PerUserDiscovery == nil || !*config.PerUserDiscovery {
			return true
		}
		if result == nil {
			result = make(map[string]mcpPerUserDiscoveryClient)
		}
		result[config.ID] = mcpPerUserDiscoveryClient{Name: config.Name, CodeMode: config.UsesCodeModeGlobalOrSlug()}
		return true
	})
	return result
}

// loadPerCallerEntries reads the placeholders for every enabled client with per_user_discovery on,
// or nil when there is none. When the names cannot be read it returns the clients' connect tools
// with the read error, and the caller keeps the names it already installed.
func (h *MCPServerHandler) loadPerCallerEntries(ctx context.Context) (*perCallerEntries, error) {
	clients := h.perUserDiscoveryClients()
	if len(clients) == 0 {
		return nil, nil
	}
	entries := newPerCallerEntries()
	ids := make([]string, 0, len(clients))
	for id, client := range clients {
		ids = append(ids, id)
		entries.tools[coremcp.ConnectToolName(client.Name)] = struct{}{}
		entries.connects[coremcp.ConnectToolName(client.Name)] = struct{}{}
		if client.CodeMode {
			// The shared list holds the code-mode tools only for a client it can see, which a
			// client with per_user_discovery on is not while no caller is known.
			for _, name := range codeModeToolNames {
				entries.tools[name] = struct{}{}
			}
		}
	}
	if h.config.ConfigStore == nil {
		return entries, nil
	}
	ctx, cancel := context.WithTimeout(ctx, perCallerNamesTimeout)
	defer cancel()
	names, err := h.config.ConfigStore.GetMCPPerUserDiscoveryNames(ctx, ids)
	if err != nil {
		return entries, fmt.Errorf("failed to read the names in per-user MCP discoveries: %w", err)
	}
	for id, held := range names {
		prefix := clients[id].Name + "-"
		for _, tool := range held.Tools {
			entries.tools[prefix+tool] = struct{}{}
		}
		for _, prompt := range held.Prompts {
			entries.prompts[prefix+prompt] = struct{}{}
		}
		// A ui:// entry is also held under its aggregate /mcp form, ui://<client>/... (MCP Apps).
		for _, uri := range held.Resources {
			entries.resources[uri] = struct{}{}
			entries.resources[coremcp.GatewayUIResourceURI(clients[id].Name, uri)] = struct{}{}
		}
		for _, uri := range held.ResourceTemplates {
			entries.templates[uri] = struct{}{}
			entries.templates[coremcp.GatewayUIResourceURI(clients[id].Name, uri)] = struct{}{}
		}
	}
	return entries, nil
}

// ResyncPerCallerEntries brings the placeholders up to date after a discovery of a client with
// per_user_discovery on was written or deleted, by this process or another. mode and identity name
// the caller whose discovery it was; an empty identity means every caller's. The server is replaced
// only when a placeholder was added or dropped. Otherwise only that caller's lists changed.
func (h *MCPServerHandler) ResyncPerCallerEntries(ctx context.Context, mode schemas.MCPAuthMode, identity string) error {
	h.syncMu.Lock()
	defer h.syncMu.Unlock()
	next, err := h.loadPerCallerEntries(ctx)
	if err != nil {
		return err
	}
	if next.equal(h.perCaller.Load()) {
		if identity == "" {
			h.notifyListsChanged()
		} else {
			h.notifyCallerListsChanged(perCallerKey{mode: mode, identity: identity})
		}
		return nil
	}
	h.install(next)
	return nil
}

// listChangedMethods are the list_changed notifications the server declares it sends.
func (h *MCPServerHandler) listChangedMethods() []string {
	if h.served == nil {
		return []string{mcp.MethodNotificationToolsListChanged}
	}
	return []string{mcp.MethodNotificationToolsListChanged, mcp.MethodNotificationPromptsListChanged, mcp.MethodNotificationResourcesListChanged}
}

// notifyListsChanged tells every listening client to list its tools, prompts and resources again.
func (h *MCPServerHandler) notifyListsChanged() {
	for _, method := range h.listChangedMethods() {
		h.mcpServer.SendNotificationToAllClients(method, nil)
	}
}

// notifyCallerListsChanged tells caller's listening clients alone to list again. A subscriptions/listen
// stream cannot be sent to on its own yet, so a caller holding one is told through a broadcast.
func (h *MCPServerHandler) notifyCallerListsChanged(caller perCallerKey) {
	sessionIDs, listens := h.callerSessions.of(caller)
	if listens > 0 {
		h.notifyListsChanged()
		return
	}
	for _, method := range h.listChangedMethods() {
		for _, id := range sessionIDs {
			_ = h.mcpServer.SendNotificationToSpecificClient(id, method, nil)
		}
	}
}

// perCallerKey names the caller a per-user discovery is stored under.
type perCallerKey struct {
	mode     schemas.MCPAuthMode
	identity string
}

// perCallerKeyOf is the caller a discovery made on ctx is stored under, resolved in the order of
// BifrostContext.MCPAuthMode. Session-mode and anonymous callers keep no discovery.
func perCallerKeyOf(ctx context.Context) (perCallerKey, bool) {
	if id, _ := ctx.Value(schemas.BifrostContextKeyUserID).(string); id != "" {
		return perCallerKey{mode: schemas.MCPAuthModeUser, identity: id}, true
	}
	if id, _ := ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID).(string); id != "" {
		return perCallerKey{mode: schemas.MCPAuthModeVK, identity: id}, true
	}
	return perCallerKey{}, false
}

// The live-store tables perCallerSessions keeps.
const (
	mcpCallerStreamsTable = "mcp_server_caller_streams"
	mcpSessionOwnersTable = "mcp_server_session_owners"
)

// perCallerSessions maps each user or virtual-key caller to the sessions a notification can reach
// it on, in two live-store tables: the streams each caller holds, and the caller each session
// belongs to. An entry lives exactly as long as mcp-go keeps the session registered, so it follows
// the connection, not the caller's record. mu guards both tables together and the streams a caller's
// entry points at, which add and forget change in place, so a session costs no allocation beyond its
// first for a caller.
type perCallerSessions struct {
	mu      sync.Mutex
	callers *livestore.Table[perCallerKey, *perCallerStreams]
	owners  *livestore.Table[server.ClientSession, perCallerOwner]
}

type perCallerStreams struct {
	sessionIDs []string // registered sessions of clients older than 2026-07-28
	listens    int      // open subscriptions/listen streams
}

type perCallerOwner struct {
	caller perCallerKey
	listen bool
}

// newPerCallerSessions creates the registry's tables on live.
func newPerCallerSessions(ctx context.Context, live *livestore.Store) (*perCallerSessions, error) {
	callers, err := live.NewTable[perCallerKey, *perCallerStreams](ctx, mcpCallerStreamsTable)
	if err != nil {
		return nil, err
	}
	owners, err := live.NewTable[server.ClientSession, perCallerOwner](ctx, mcpSessionOwnersTable, livestore.HoldsHandles())
	if err != nil {
		return nil, err
	}
	return &perCallerSessions{callers: callers, owners: owners}, nil
}

// add records session under the caller on ctx; listen marks a subscriptions/listen stream.
func (p *perCallerSessions) add(ctx context.Context, session server.ClientSession, listen bool) {
	caller, ok := perCallerKeyOf(ctx)
	if !ok || session == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, held := p.owners.Get(session); held {
		return
	}
	streams, held := p.callers.Get(caller)
	if !held {
		streams = &perCallerStreams{}
		p.callers.Put(caller, streams)
	}
	if listen {
		streams.listens++
	} else {
		streams.sessionIDs = append(streams.sessionIDs, session.SessionID())
	}
	p.owners.Put(session, perCallerOwner{caller: caller, listen: listen})
}

// remove forgets session, and its caller once no session of theirs is left.
func (p *perCallerSessions) remove(session server.ClientSession) { p.forget(session, false) }

// endListen forgets session only if it is a subscriptions/listen stream.
func (p *perCallerSessions) endListen(session server.ClientSession) { p.forget(session, true) }

func (p *perCallerSessions) forget(session server.ClientSession, listenOnly bool) {
	if session == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, held := p.owners.Get(session)
	if !held || (listenOnly && !owner.listen) {
		return
	}
	p.owners.Delete(session)
	streams, _ := p.callers.Get(owner.caller)
	if owner.listen {
		streams.listens--
	} else if i := slices.Index(streams.sessionIDs, session.SessionID()); i >= 0 {
		streams.sessionIDs = slices.Delete(streams.sessionIDs, i, i+1)
	}
	if streams.listens == 0 && len(streams.sessionIDs) == 0 {
		p.callers.Delete(owner.caller)
	}
}

// of returns a copy of caller's session IDs and how many subscriptions/listen streams it holds.
func (p *perCallerSessions) of(caller perCallerKey) ([]string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	streams, held := p.callers.Get(caller)
	if !held {
		return nil, 0
	}
	return slices.Clone(streams.sessionIDs), streams.listens
}

// trackCallerSessions keeps callerSessions in step with the sessions mcp-go can notify.
func (h *MCPServerHandler) trackCallerSessions(hooks *server.Hooks) {
	hooks.AddOnRegisterSession(func(ctx context.Context, session server.ClientSession) {
		h.callerSessions.add(ctx, session, false)
	})
	hooks.AddOnUnregisterSession(func(_ context.Context, session server.ClientSession) {
		h.callerSessions.remove(session)
	})
	// subscriptions/listen runs for as long as its stream is open, then ends in one of the two hooks below.
	hooks.AddBeforeSubscriptionsListen(func(ctx context.Context, _ any, _ *mcp.SubscriptionsListenRequest) {
		h.callerSessions.add(ctx, server.ClientSessionFromContext(ctx), true)
	})
	hooks.AddAfterSubscriptionsListen(func(ctx context.Context, _ any, _ *mcp.SubscriptionsListenRequest, _ *mcp.SubscriptionsListenResult) {
		h.callerSessions.endListen(server.ClientSessionFromContext(ctx))
	})
	// A refused listen on an earlier revision carries a registered session, which stays.
	hooks.AddOnError(func(ctx context.Context, _ any, method mcp.MCPMethod, _ any, _ error) {
		if method == mcp.MethodSubscriptionsListen {
			h.callerSessions.endListen(server.ClientSessionFromContext(ctx))
		}
	})
}

// perCallerServerTools is a placeholder server tool for each per-caller tool name, skipping a name a
// shared tool already holds.
func (h *MCPServerHandler) perCallerServerTools(entries *perCallerEntries, shared []server.ServerTool) []server.ServerTool {
	if entries == nil {
		return nil
	}
	taken := make(map[string]struct{}, len(shared))
	for _, tool := range shared {
		taken[tool.Tool.Name] = struct{}{}
	}
	tools := make([]server.ServerTool, 0, len(entries.tools))
	for _, name := range slices.Sorted(maps.Keys(entries.tools)) {
		if _, ok := taken[name]; ok {
			continue
		}
		_, connect := entries.connects[name]
		tools = append(tools, server.ServerTool{
			Tool:    mcp.Tool{Name: name, InputSchema: mcp.ToolInputSchema{Type: "object"}},
			Handler: h.perCallerToolHandler(name, connect),
		})
	}
	return tools
}

// perCallerToolHandler runs name as the caller's own tool, with the caller's own output schema, or
// answers as for a name nobody holds when the caller does not hold it. A client's connect tool is
// the exception: it is listed only until the caller connects, but a call to it always reaches
// Bifrost, which answers it as on every other path (already connected, a sign-in link, or refused).
func (h *MCPServerHandler) perCallerToolHandler(name string, connect bool) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		own, ok := callersTool(h.toolExecutor.GetAvailableMCPTools(ctx), name)
		if !ok && connect {
			return h.runTool(ctx, name, false, request), nil
		}
		if !ok {
			return nil, server.NewHandlerError(jsonRPCError{
				code:    mcp.INVALID_PARAMS,
				message: fmt.Errorf("tool '%s' not found: %w", name, server.ErrToolNotFound).Error(),
			})
		}
		return h.runTool(ctx, name, own.MCP != nil && len(own.MCP.OutputSchema) > 0, request), nil
	}
}

// callersTool finds name among the caller's tools.
func callersTool(tools []schemas.ChatTool, name string) (schemas.ChatTool, bool) {
	for _, tool := range tools {
		if tool.Function != nil && tool.Function.Name == name {
			return tool, true
		}
	}
	return schemas.ChatTool{}, false
}

// perCallerServerPrompts is a placeholder for each per-caller prompt name a shared prompt does not hold.
func (h *MCPServerHandler) perCallerServerPrompts(entries *perCallerEntries, shared []mcp.Prompt) []server.ServerPrompt {
	if entries == nil {
		return nil
	}
	var prompts []server.ServerPrompt
	for _, name := range slices.Sorted(maps.Keys(entries.prompts)) {
		if slices.ContainsFunc(shared, func(p mcp.Prompt) bool { return p.Name == name }) {
			continue
		}
		prompts = append(prompts, server.ServerPrompt{
			Prompt: mcp.Prompt{Name: name},
			Handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				if !slices.ContainsFunc(h.served.GetAvailableMCPPrompts(ctx), func(p mcp.Prompt) bool { return p.Name == name }) {
					return nil, server.NewHandlerError(jsonRPCError{
						code:    mcp.INVALID_PARAMS,
						message: fmt.Errorf("prompt '%s' not found: %w", name, server.ErrPromptNotFound).Error(),
					})
				}
				return h.getPrompt(ctx, request)
			},
		})
	}
	return prompts
}

// perCallerServerResources is a placeholder for each per-caller resource URI a shared resource does
// not hold.
func (h *MCPServerHandler) perCallerServerResources(entries *perCallerEntries, shared []mcp.Resource) []server.ServerResource {
	if entries == nil {
		return nil
	}
	var resources []server.ServerResource
	for _, uri := range slices.Sorted(maps.Keys(entries.resources)) {
		if slices.ContainsFunc(shared, func(r mcp.Resource) bool { return r.URI == uri }) {
			continue
		}
		resources = append(resources, server.ServerResource{
			Resource: mcp.Resource{URI: uri, Name: uri},
			Handler:  h.perCallerReadHandler,
		})
	}
	return resources
}

// perCallerServerTemplates is a placeholder for each per-caller resource template a shared template
// does not hold. A template that does not parse is left out: no caller could read through it either.
func (h *MCPServerHandler) perCallerServerTemplates(entries *perCallerEntries, shared []mcp.ResourceTemplate) []server.ServerResourceTemplate {
	if entries == nil {
		return nil
	}
	var templates []server.ServerResourceTemplate
	for _, uri := range slices.Sorted(maps.Keys(entries.templates)) {
		if slices.ContainsFunc(shared, func(t mcp.ResourceTemplate) bool { return coremcp.ResourceTemplateURI(t) == uri }) {
			continue
		}
		var template mcp.ResourceTemplate
		if err := json.Unmarshal(fmt.Appendf(nil, `{"uriTemplate":%q,"name":%q}`, uri, uri), &template); err != nil {
			continue
		}
		templates = append(templates, server.ServerResourceTemplate{
			Template: template,
			Handler:  h.perCallerReadHandler,
		})
	}
	return templates
}

// perCallerReadHandler reads a URI that reached a per-caller resource or template placeholder, as the
// caller, when one of the caller's own resources or templates covers it, and otherwise answers as for
// a URI nobody holds. The placeholder a read reaches need not be the caller's own entry: mcp-go hands a
// read to an exact resource before any template, and to one of several templates that match.
func (h *MCPServerHandler) perCallerReadHandler(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	if !h.callerCanRead(ctx, request.Params.URI) {
		return nil, resourceNotFound(ctx, request.Params.URI)
	}
	return h.readResource(ctx, request)
}

// callerCanRead reports whether one of the caller's own resources or templates covers uri, matched as
// Bifrost matches it when it picks the client that reads it.
func (h *MCPServerHandler) callerCanRead(ctx context.Context, uri string) bool {
	if slices.ContainsFunc(h.served.GetAvailableMCPResources(ctx), func(r mcp.Resource) bool { return r.URI == uri }) {
		return true
	}
	return slices.ContainsFunc(h.served.GetAvailableMCPResourceTemplates(ctx), func(t mcp.ResourceTemplate) bool {
		raw := coremcp.ResourceTemplateURI(t)
		return raw != "" && (raw == uri || t.URITemplate.Regexp().MatchString(uri))
	})
}

// resourceNotFound is what mcp-go answers for a URI no resource or template serves.
func resourceNotFound(ctx context.Context, uri string) error {
	code := mcp.RESOURCE_NOT_FOUND
	if mcp.IsModernProtocol(server.RequestProtocolVersion(ctx)) {
		code = mcp.INVALID_PARAMS
	}
	return server.NewHandlerError(jsonRPCError{
		code:    code,
		message: fmt.Errorf("handler not found for resource URI '%s': %w", uri, server.ErrResourceNotFound).Error(),
	})
}
