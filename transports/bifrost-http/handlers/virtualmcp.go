// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains Virtual MCP server management handlers.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// VirtualMCPHandler manages CRUD for Virtual MCP servers and their VK assignments.
type VirtualMCPHandler struct {
	store             *lib.Config
	client            *bifrost.Bifrost
	governanceManager GovernanceManager
	logger            schemas.Logger
}

// NewVirtualMCPHandler creates a Virtual MCP handler. store, client, governanceManager and logger
// are required.
func NewVirtualMCPHandler(store *lib.Config, client *bifrost.Bifrost, governanceManager GovernanceManager, logger schemas.Logger) (*VirtualMCPHandler, error) {
	if store == nil {
		return nil, MissingDependency("virtual mcp", "store")
	}
	if client == nil {
		return nil, MissingDependency("virtual mcp", "client")
	}
	if governanceManager == nil {
		return nil, MissingDependency("virtual mcp", "governanceManager")
	}
	if logger == nil {
		return nil, MissingDependency("virtual mcp", "logger")
	}
	return &VirtualMCPHandler{store: store, client: client, governanceManager: governanceManager, logger: logger}, nil
}

// RegisterRoutes registers the Virtual MCP routes.
func (h *VirtualMCPHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/mcp/virtual-mcps", lib.ChainMiddlewares(h.listVirtualMCPs, middlewares...))
	r.GET("/api/mcp/virtual-mcps/{id}", lib.ChainMiddlewares(h.getVirtualMCP, middlewares...))
	r.POST("/api/mcp/virtual-mcps", lib.ChainMiddlewares(h.createVirtualMCP, middlewares...))
	r.PUT("/api/mcp/virtual-mcps/{id}", lib.ChainMiddlewares(h.updateVirtualMCP, middlewares...))
	r.DELETE("/api/mcp/virtual-mcps/{id}", lib.ChainMiddlewares(h.deleteVirtualMCP, middlewares...))
	r.POST("/api/mcp/virtual-mcps/{id}/virtual-keys/{vkId}", lib.ChainMiddlewares(h.attachVirtualKey, middlewares...))
	r.DELETE("/api/mcp/virtual-mcps/{id}/virtual-keys/{vkId}", lib.ChainMiddlewares(h.detachVirtualKey, middlewares...))
}

// VirtualMCPRequest is the create/update body. EndpointSlug is honored only on create (immutable
// after); Enabled is a pointer so a false is not lost to the column default.
type VirtualMCPRequest struct {
	Name         string                          `json:"name"`
	EndpointSlug string                          `json:"endpoint_slug,omitempty"`
	Description  *string                         `json:"description,omitempty"`
	Enabled      *bool                           `json:"enabled,omitempty"`
	Tools        []configstoreTables.MCPToolSpec `json:"tools"`
}

// VirtualMCPResponse is a Virtual MCP with its VK assignments.
type VirtualMCPResponse struct {
	ID            uint                            `json:"id"`
	Name          string                          `json:"name"`
	EndpointSlug  string                          `json:"endpoint_slug"`
	Description   *string                         `json:"description,omitempty"`
	Enabled       bool                            `json:"enabled"`
	Tools         []configstoreTables.MCPToolSpec `json:"tools"`
	VirtualKeyIDs []string                        `json:"virtual_key_ids"`
	// ConfigIssues lists, one per line, what config.json reconciliation could not apply.
	ConfigIssues *string `json:"config_issues,omitempty"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

// toResponse builds the API shape from a definition and its assigned virtual keys. vkIDs are passed in
// rather than loaded here: the list batch-loads them for the whole page in one query, while the
// single-definition paths load them via withVKs.
func (h *VirtualMCPHandler) toResponse(def *configstoreTables.TableVirtualMCP, vkIDs []string) VirtualMCPResponse {
	tools := def.ParsedTools
	if tools == nil {
		tools = []configstoreTables.MCPToolSpec{}
	}
	if vkIDs == nil {
		vkIDs = []string{}
	}
	return VirtualMCPResponse{
		ID:            def.ID,
		Name:          def.Name,
		EndpointSlug:  def.EndpointSlug,
		Description:   def.Description,
		Enabled:       def.Enabled,
		Tools:         tools,
		VirtualKeyIDs: vkIDs,
		ConfigIssues:  def.ConfigIssues,
		CreatedAt:     def.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:     def.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// withVKs builds the response with the definition's assigned virtual keys loaded (one query). The list
// path uses toResponse(def, nil) instead, since it does not show per-row assignment.
// withVKs returns the lookup error rather than a stale-empty list: get/update feed the edit sheet,
// where empty-on-error would make a save detach real assignments. (The list path degrades instead.)
func (h *VirtualMCPHandler) withVKs(ctx context.Context, def *configstoreTables.TableVirtualMCP) (VirtualMCPResponse, error) {
	vkIDs, err := h.store.ConfigStore.GetVirtualKeyIDsForVirtualMCP(ctx, def.ID)
	if err != nil {
		return VirtualMCPResponse{}, err
	}
	return h.toResponse(def, vkIDs), nil
}

// validateToolSpecs rejects specs whose MCP client is not configured. A spec names its client by
// client_id, the key grants are resolved by; a client's name is refused rather than saved as a spec
// that grants nothing. Tool names are not checked here: a client's advertised set can change between
// save and use, so names are enforced at call time.
func (h *VirtualMCPHandler) validateToolSpecs(tools []configstoreTables.MCPToolSpec) string {
	if len(tools) == 0 {
		return ""
	}
	known := map[string]bool{}
	clients, err := h.client.GetMCPClients()
	if err != nil {
		h.logger.Error("failed to list MCP clients for validation: %v", err)
		return "could not validate MCP clients"
	}
	for _, c := range clients {
		if c.Config != nil {
			known[c.Config.ID] = true
		}
	}
	var invalid []string
	for _, spec := range tools {
		if spec.MCPClientID == "" || !known[spec.MCPClientID] {
			invalid = append(invalid, spec.MCPClientID)
		}
	}
	if len(invalid) > 0 {
		return "invalid MCP client IDs: " + strings.Join(invalid, ", ")
	}
	return ""
}

func (h *VirtualMCPHandler) listVirtualMCPs(ctx *fasthttp.RequestCtx) {
	limit, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	limit, offset = ClampPaginationParams(limit, offset)
	search := string(ctx.QueryArgs().Peek("search"))
	// Reverse lookup: only the Virtual MCPs that bundle this source server, matched in the query so
	// total_count is exact and no page has to be scanned client-side.
	mcpClientID := string(ctx.QueryArgs().Peek("mcp_client_id"))

	defs, total, err := h.store.ConfigStore.GetVirtualMCPsPaginated(ctx, configstore.VirtualMCPsQueryParams{
		Limit:       limit,
		Offset:      offset,
		Search:      search,
		MCPClientID: mcpClientID,
	})
	if err != nil {
		h.logger.Error("failed to list virtual MCPs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	ids := make([]uint, len(defs))
	for i := range defs {
		ids[i] = defs[i].ID
	}
	// One batch query for all VK assignments on the page (not an N+1), so the list can show "Assigned to".
	vkIDsByVMCP, err := h.store.ConfigStore.GetVirtualKeyIDsForVirtualMCPs(ctx, ids)
	if err != nil {
		h.logger.Error("failed to load VK assignments for virtual MCPs: %v", err)
		vkIDsByVMCP = map[uint][]string{}
	}
	responses := make([]VirtualMCPResponse, len(defs))
	for i := range defs {
		responses[i] = h.toResponse(&defs[i], vkIDsByVMCP[defs[i].ID])
	}
	SendJSON(ctx, map[string]any{
		"virtual_mcps": responses,
		"count":        len(responses),
		"total_count":  total,
		"limit":        limit,
		"offset":       offset,
	})
}

func (h *VirtualMCPHandler) getVirtualMCP(ctx *fasthttp.RequestCtx) {
	id, ok := h.parseID(ctx)
	if !ok {
		return
	}
	def, err := h.store.ConfigStore.GetVirtualMCPByID(ctx, id)
	if err != nil {
		h.sendLookupError(ctx, err)
		return
	}
	resp, err := h.withVKs(ctx, def)
	if err != nil {
		h.logger.Error("failed to load VK assignments for virtual MCP %d: %v", def.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	SendJSON(ctx, map[string]any{"virtual_mcp": resp})
}

func (h *VirtualMCPHandler) createVirtualMCP(ctx *fasthttp.RequestCtx) {
	var req VirtualMCPRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	if msg := h.validateToolSpecs(req.Tools); msg != "" {
		SendError(ctx, fasthttp.StatusBadRequest, msg)
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	def := &configstoreTables.TableVirtualMCP{
		Name:         req.Name,
		EndpointSlug: req.EndpointSlug,
		Description:  req.Description,
		Enabled:      enabled,
		ParsedTools:  req.Tools,
	}
	if err := h.store.ConfigStore.CreateVirtualMCP(ctx, def); err != nil {
		if code, msg, ok := virtualMCPStoreError(err); ok {
			SendError(ctx, code, msg)
			return
		}
		h.logger.Error("failed to create virtual MCP: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, "virtual_mcp.created", "virtual_mcp", strconv.FormatUint(uint64(def.ID), 10), def.Name, nil, h.toResponse(def, nil))
	if err := h.refreshDefinition(ctx, def.ID); err != nil {
		SendReloadFailure(ctx, "Virtual MCP created")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusCreated)
	SendJSON(ctx, map[string]any{"virtual_mcp": h.toResponse(def, nil)})
}

func (h *VirtualMCPHandler) updateVirtualMCP(ctx *fasthttp.RequestCtx) {
	id, ok := h.parseID(ctx)
	if !ok {
		return
	}
	var req VirtualMCPRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	def, err := h.store.ConfigStore.GetVirtualMCPByID(ctx, id)
	if err != nil {
		h.sendLookupError(ctx, err)
		return
	}
	before := lib.AuditSnapshot(h.toResponse(def, nil))
	if req.Tools != nil {
		if msg := h.validateToolSpecs(req.Tools); msg != "" {
			SendError(ctx, fasthttp.StatusBadRequest, msg)
			return
		}
		def.ParsedTools = req.Tools
	}
	if req.Name != "" {
		def.Name = req.Name
	}
	if req.Description != nil {
		def.Description = req.Description
	}
	if req.Enabled != nil {
		def.Enabled = *req.Enabled
	}
	// EndpointSlug is immutable: ignored even if the body carries one.
	if err := h.store.ConfigStore.UpdateVirtualMCP(ctx, def); err != nil {
		if code, msg, ok := virtualMCPStoreError(err); ok {
			SendError(ctx, code, msg)
			return
		}
		h.logger.Error("failed to update virtual MCP: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	rec := lib.RecordAuditChange(ctx, "virtual_mcp.updated", "virtual_mcp", strconv.FormatUint(uint64(def.ID), 10), def.Name, before, h.toResponse(def, nil))
	if err := h.refreshDefinition(ctx, def.ID); err != nil {
		SendReloadFailure(ctx, "Virtual MCP updated")
		return
	}
	resp, err := h.withVKs(ctx, def)
	if err != nil {
		h.logger.Error("failed to load VK assignments for virtual MCP %d: %v", def.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	rec.SetAfter(h.toResponse(def, nil))
	SendJSON(ctx, map[string]any{"virtual_mcp": resp})
}

func (h *VirtualMCPHandler) deleteVirtualMCP(ctx *fasthttp.RequestCtx) {
	id, ok := h.parseID(ctx)
	if !ok {
		return
	}
	def, err := h.store.ConfigStore.GetVirtualMCPByID(ctx, id)
	if err != nil {
		h.sendLookupError(ctx, err)
		return
	}
	// The delete cascades over the keys' assignments of this Virtual MCP. The keys holding one are
	// listed first and reloaded once the rows are gone, so no key record keeps the deleted ID. Keys
	// that cannot be listed cannot be reloaded, so nothing is deleted then.
	assigned, err := h.store.ConfigStore.GetVirtualKeyIDsForVirtualMCP(ctx, id)
	if err != nil {
		h.logger.Error("failed to list the virtual keys assigned virtual MCP %d before deleting it: %v", id, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to read the virtual keys assigned this Virtual MCP, so nothing was deleted")
		return
	}
	if _, err := h.store.ConfigStore.DeleteVirtualMCP(ctx, id); err != nil {
		// A definition gone since the read above was deleted elsewhere: 404, memory untouched.
		if errors.Is(err, configstore.ErrNotFound) {
			h.sendLookupError(ctx, err)
			return
		}
		h.logger.Error("failed to delete virtual MCP: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, "virtual_mcp.deleted", "virtual_mcp", strconv.FormatUint(uint64(def.ID), 10), def.Name, h.toResponse(def, nil), nil)
	h.removeDefinition(ctx, id)
	if err := reloadGrantingVirtualKeys(ctx, h.governanceManager, assigned); err != nil {
		h.logger.Error("failed to reload the virtual keys assigned virtual MCP %d after delete: %v", id, err)
		SendReloadFailure(ctx, "Virtual MCP deleted")
		return
	}
	SendJSON(ctx, map[string]any{"success": true})
}

// attachVirtualKey assigns a Virtual MCP to a virtual key. When the key fails to reload after the
// write, the assignment stands and the request answers 500.
func (h *VirtualMCPHandler) attachVirtualKey(ctx *fasthttp.RequestCtx) {
	id, ok := h.parseID(ctx)
	if !ok {
		return
	}
	vkID, _ := ctx.UserValue("vkId").(string)
	if vkID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "virtual key id is required")
		return
	}
	def, err := h.store.ConfigStore.GetVirtualMCPByID(ctx, id)
	if err != nil {
		h.sendLookupError(ctx, err)
		return
	}
	vk, err := h.store.ConfigStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "virtual key not found")
			return
		}
		h.logger.Error("failed to look up virtual key %s: %v", vkID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	if err := h.store.ConfigStore.AttachVirtualMCPToVirtualKey(ctx, id, vkID); err != nil {
		if errors.Is(err, configstore.ErrVirtualKeyAccessProfileManaged) {
			SendError(ctx, fasthttp.StatusConflict, "this virtual key is managed by an access profile; assign the Virtual MCP through that access profile instead")
			return
		}
		h.logger.Error("failed to attach virtual MCP %d to VK %s: %v", id, vkID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, "virtual_mcp.virtual_key_attached", "virtual_mcp", strconv.FormatUint(uint64(def.ID), 10), def.Name, nil, map[string]any{"virtual_key_id": vkID, "virtual_key_name": vk.Name})
	if err := h.refreshAttachment(ctx, vkID, id, true); err != nil {
		h.logger.Error("failed to reload VK %s after attaching virtual MCP %d: %v", vkID, id, err)
		SendReloadFailure(ctx, "Virtual MCP assignment attached")
		return
	}
	SendJSON(ctx, map[string]any{"success": true})
}

// detachVirtualKey removes a Virtual MCP from a virtual key. When the key fails to reload after the
// write, the removal stands and the request answers 500.
func (h *VirtualMCPHandler) detachVirtualKey(ctx *fasthttp.RequestCtx) {
	id, ok := h.parseID(ctx)
	if !ok {
		return
	}
	vkID, _ := ctx.UserValue("vkId").(string)
	if vkID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "virtual key id is required")
		return
	}
	// Gate on the vMCP like attach does: no visibility (404 under DAC), no detach.
	def, err := h.store.ConfigStore.GetVirtualMCPByID(ctx, id)
	if err != nil {
		h.sendLookupError(ctx, err)
		return
	}
	vkName := vkID
	if vk, err := h.store.ConfigStore.GetVirtualKey(ctx, vkID); err == nil && vk != nil {
		vkName = vk.Name
	}
	if err := h.store.ConfigStore.DetachVirtualMCPFromVirtualKey(ctx, id, vkID); err != nil {
		h.logger.Error("failed to detach virtual MCP %d from VK %s: %v", id, vkID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, "virtual_mcp.virtual_key_detached", "virtual_mcp", strconv.FormatUint(uint64(def.ID), 10), def.Name, map[string]any{"virtual_key_id": vkID, "virtual_key_name": vkName}, nil)
	if err := h.refreshAttachment(ctx, vkID, id, false); err != nil {
		h.logger.Error("failed to reload VK %s after detaching virtual MCP %d: %v", vkID, id, err)
		SendReloadFailure(ctx, "Virtual MCP assignment detached")
		return
	}
	SendJSON(ctx, map[string]any{"success": true})
}

// refreshDefinition updates the governance cache after a definition write and returns a failure,
// which the caller answers as a saved change memory did not follow: the write already persisted.
func (h *VirtualMCPHandler) refreshDefinition(ctx context.Context, id uint) error {
	if err := h.governanceManager.ReloadVirtualMCP(ctx, id); err != nil {
		h.logger.Error("failed to refresh virtual MCP %d in cache: %v", id, err)
		return err
	}
	return nil
}

// removeDefinition drops a deleted definition from the governance cache. A failure is logged: the
// delete already persisted.
func (h *VirtualMCPHandler) removeDefinition(ctx context.Context, id uint) {
	if err := h.governanceManager.RemoveVirtualMCP(ctx, id); err != nil {
		h.logger.Error("failed to drop virtual MCP %d from cache: %v", id, err)
	}
}

// refreshAttachment brings a key's Virtual MCP assignment, attached or detached in the database, into
// memory. A failure is returned so the caller answers it: until the key is reloaded, it keeps the
// assignment it had before the write.
func (h *VirtualMCPHandler) refreshAttachment(ctx context.Context, vkID string, id uint, attached bool) error {
	return h.governanceManager.ReloadVirtualMCPAssignment(ctx, vkID, id, attached)
}

func (h *VirtualMCPHandler) parseID(ctx *fasthttp.RequestCtx) (uint, bool) {
	idStr, _ := ctx.UserValue("id").(string)
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid virtual MCP id")
		return 0, false
	}
	return uint(id), true
}

// virtualMCPStoreError maps a store error the caller caused to its status and a clear message: an
// explicit endpoint clash or a name clash surfaced by the table's own unique index is a 409, and a
// name that yields no endpoint slug, with none supplied, is a 400.
func virtualMCPStoreError(err error) (int, string, bool) {
	switch {
	case errors.Is(err, configstore.ErrMCPEndpointSlugExists):
		return fasthttp.StatusConflict, configstore.ErrMCPEndpointSlugExists.Error(), true
	case errors.Is(err, configstore.ErrMCPEndpointSlugInvalid):
		return fasthttp.StatusBadRequest, configstore.ErrMCPEndpointSlugInvalid.Error(), true
	case IsUniqueConstraintError(err):
		return fasthttp.StatusConflict, "a virtual MCP with this name or endpoint already exists", true
	}
	return 0, "", false
}

func (h *VirtualMCPHandler) sendLookupError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusNotFound, "virtual MCP not found")
		return
	}
	h.logger.Error("failed to load virtual MCP: %v", err)
	SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
}
