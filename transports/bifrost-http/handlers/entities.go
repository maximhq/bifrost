package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// The entity API addresses every kind of organization record through one route family:
// /api/governance/entity-types and /api/governance/entities/{type}[/{id}[/links]].
//
// Records of a kind that has its own per-kind routes (teams, customers, and kinds a deployment
// registers) are served by that kind's handlers, so validation, budgets and in-memory updates stay in
// one place; the record id is handed to them as their own path parameter. Records of any other kind
// are stored in the entity table directly.

// EntityKindHandlers serves one entity kind's records through its own handlers. IDParam is the path
// parameter those handlers read the record id from.
type EntityKindHandlers struct {
	IDParam string
	List    fasthttp.RequestHandler
	Get     fasthttp.RequestHandler
	Create  fasthttp.RequestHandler
	Update  fasthttp.RequestHandler
	Delete  fasthttp.RequestHandler
}

// EntityLinkWriter adds or removes links from records of one kind into records of another, for kinds
// whose links are kept outside the entity link table. Either the functions are set, or the handlers
// of the per-kind routes that manage those links: then the child id is handed to them under
// ChildParam, the parent id under ParentParam on removal, and as {ParentBodyField: id} on addition.
type EntityLinkWriter struct {
	Add    func(ctx context.Context, childID, parentID string, primary bool) error
	Remove func(ctx context.Context, childID, parentID string) error

	AddHandler      fasthttp.RequestHandler
	RemoveHandler   fasthttp.RequestHandler
	ChildParam      string
	ParentParam     string
	ParentBodyField string
}

var (
	entityKindsMu      sync.RWMutex
	entityKindHandlers = map[string]EntityKindHandlers{}
	entityLinkWriters  = map[string]EntityLinkWriter{}
)

// RegisterEntityKindHandlers routes one entity kind's records to its own handlers.
func RegisterEntityKindHandlers(entityType string, handlers EntityKindHandlers) {
	entityKindsMu.Lock()
	defer entityKindsMu.Unlock()
	entityKindHandlers[entityType] = handlers
}

// RegisterEntityLinkWriter routes links from childType records into parentType records to a writer.
func RegisterEntityLinkWriter(childType, parentType string, writer EntityLinkWriter) {
	entityKindsMu.Lock()
	defer entityKindsMu.Unlock()
	entityLinkWriters[childType+">"+parentType] = writer
}

// kindHandlers returns the handlers registered for an entity kind.
func kindHandlers(entityType string) (EntityKindHandlers, bool) {
	entityKindsMu.RLock()
	defer entityKindsMu.RUnlock()
	handlers, ok := entityKindHandlers[entityType]
	return handlers, ok
}

// linkWriter returns the writer registered for links from childType into parentType.
func linkWriter(childType, parentType string) (EntityLinkWriter, bool) {
	entityKindsMu.RLock()
	defer entityKindsMu.RUnlock()
	writer, ok := entityLinkWriters[childType+">"+parentType]
	return writer, ok
}

// reloadEntityLinks re-reads the stored links into memory after a write to the entity link table, so
// the organization graph follows. A failure is answered as saved but not reloaded.
func (h *GovernanceHandler) reloadEntityLinks(ctx *fasthttp.RequestCtx, what string) bool {
	if err := h.manager.ReloadEntityLinks(ctx); err != nil {
		logger.Error("%s saved but failed to reload the organization links: %v", what, err)
		SendError(ctx, fasthttp.StatusInternalServerError, what+" saved in database but failed to reload in-memory state")
		return false
	}
	return true
}

// reloadEntityLinksAfterDelegate re-reads the stored links after a per-kind handler answered a link
// write; the response is already sent, so a failure is only logged.
func (h *GovernanceHandler) reloadEntityLinksAfterDelegate(ctx *fasthttp.RequestCtx) {
	if err := h.manager.ReloadEntityLinks(ctx); err != nil {
		logger.Error("failed to reload the organization links after a link write: %v", err)
	}
}

// registerEntityRoutes registers the entity API and the built-in kinds' handlers.
func (h *GovernanceHandler) registerEntityRoutes(r *router.Router, teams EntityKindHandlers, middlewares ...schemas.BifrostHTTPMiddleware) {
	RegisterEntityKindHandlers(configstoreTables.EntityTypeTeam, teams)
	RegisterEntityKindHandlers(configstoreTables.EntityTypeCustomer, EntityKindHandlers{
		IDParam: "customer_id", List: h.getCustomers, Get: h.getCustomer,
		Create: h.createCustomer, Update: h.updateCustomer, Delete: h.deleteCustomer,
	})
	if _, ok := linkWriter(configstoreTables.EntityTypeTeam, configstoreTables.EntityTypeCustomer); !ok {
		RegisterEntityLinkWriter(configstoreTables.EntityTypeTeam, configstoreTables.EntityTypeCustomer, EntityLinkWriter{
			Add: h.setTeamCustomerColumn,
			Remove: func(ctx context.Context, teamID, customerID string) error {
				return h.clearTeamCustomerColumn(ctx, teamID, customerID)
			},
		})
	}

	r.GET("/api/governance/entity-types", lib.ChainMiddlewares(h.getEntityTypes, middlewares...))
	r.GET("/api/governance/entities/{entity_type}", lib.ChainMiddlewares(h.listEntities, middlewares...))
	r.POST("/api/governance/entities/{entity_type}", lib.ChainMiddlewares(h.createEntity, middlewares...))
	r.GET("/api/governance/entities/{entity_type}/{entity_id}", lib.ChainMiddlewares(h.getEntity, middlewares...))
	r.PUT("/api/governance/entities/{entity_type}/{entity_id}", lib.ChainMiddlewares(h.updateEntity, middlewares...))
	r.DELETE("/api/governance/entities/{entity_type}/{entity_id}", lib.ChainMiddlewares(h.deleteEntity, middlewares...))
	r.GET("/api/governance/entities/{entity_type}/{entity_id}/links", lib.ChainMiddlewares(h.getEntityLinks, middlewares...))
	r.PUT("/api/governance/entities/{entity_type}/{entity_id}/links", lib.ChainMiddlewares(h.putEntityLink, middlewares...))
	r.DELETE("/api/governance/entities/{entity_type}/{entity_id}/links/{parent_type}/{parent_id}", lib.ChainMiddlewares(h.deleteEntityLink, middlewares...))
}

// entityTypeResponse is an entity type as the API returns it.
type entityTypeResponse struct {
	configstoreTables.TableEntityType
	RecordCount int64 `json:"record_count"`
}

// getEntityTypes lists every entity type with how many records it holds.
func (h *GovernanceHandler) getEntityTypes(ctx *fasthttp.RequestCtx) {
	types, err := h.configStore.GetEntityTypes(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load entity types")
		return
	}
	out := make([]entityTypeResponse, 0, len(types))
	for _, t := range types {
		_, total, err := h.configStore.GetEntities(ctx, configstore.EntitiesQueryParams{EntityType: t.Slug, Limit: 1})
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to count entity records")
			return
		}
		out = append(out, entityTypeResponse{TableEntityType: t, RecordCount: total})
	}
	SendJSON(ctx, map[string]any{"entity_types": out})
}

// entityPathType returns the entity type named in the path, answering 404 when no such type exists.
func (h *GovernanceHandler) entityPathType(ctx *fasthttp.RequestCtx) (string, bool) {
	entityType, _ := ctx.UserValue("entity_type").(string)
	if _, err := h.configStore.GetEntityType(ctx, entityType); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "unknown entity type "+strconv.Quote(entityType))
		} else {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to load entity type")
		}
		return "", false
	}
	return entityType, true
}

// delegate hands a request to a kind's own handler with the record id under the handler's parameter.
func delegate(ctx *fasthttp.RequestCtx, handlers EntityKindHandlers, handler fasthttp.RequestHandler) {
	if handler == nil {
		SendError(ctx, fasthttp.StatusMethodNotAllowed, "this entity type does not support the operation")
		return
	}
	if id, ok := ctx.UserValue("entity_id").(string); ok && handlers.IDParam != "" {
		ctx.SetUserValue(handlers.IDParam, id)
	}
	handler(ctx)
}

// listEntities lists records of a type.
func (h *GovernanceHandler) listEntities(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	if handlers, ok := kindHandlers(entityType); ok {
		delegate(ctx, handlers, handlers.List)
		return
	}
	limit, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	entities, total, err := h.configStore.GetEntities(ctx, configstore.EntitiesQueryParams{
		EntityType: entityType,
		Search:     string(ctx.QueryArgs().Peek("search")),
		ParentType: string(ctx.QueryArgs().Peek("parent_type")),
		ParentID:   string(ctx.QueryArgs().Peek("parent_id")),
		Limit:      limit, Offset: offset,
	})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to list entity records")
		return
	}
	SendJSON(ctx, map[string]any{"entities": entities, "total_count": total, "limit": limit, "offset": offset})
}

// getEntity returns one record.
func (h *GovernanceHandler) getEntity(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	if handlers, ok := kindHandlers(entityType); ok {
		delegate(ctx, handlers, handlers.Get)
		return
	}
	entity, err := h.configStore.GetEntity(ctx, entityType, ctx.UserValue("entity_id").(string))
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"entity": entity})
}

// entityRequest is the body creating or updating a record of a kind stored in the entity table.
type entityRequest struct {
	ID              string `json:"id,omitempty"`
	Name            string `json:"name"`
	CalendarAligned *bool  `json:"calendar_aligned,omitempty"`
}

// createEntity creates a record.
func (h *GovernanceHandler) createEntity(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	if handlers, ok := kindHandlers(entityType); ok {
		delegate(ctx, handlers, handlers.Create)
		return
	}
	var req entityRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || strings.TrimSpace(req.Name) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	entity := &configstoreTables.TableEntity{EntityType: entityType, ID: req.ID, Name: strings.TrimSpace(req.Name)}
	if entity.ID == "" {
		entity.ID = uuid.NewString()
	}
	if req.CalendarAligned != nil {
		entity.CalendarAligned = *req.CalendarAligned
	}
	if userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string); userID != "" {
		entity.CreatedByUserID = &userID
	}
	now := time.Now()
	entity.CreatedAt, entity.UpdatedAt = now, now
	if err := h.configStore.CreateEntity(ctx, entity); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, entityType+".created", entityType, entity.ID, entity.Name, nil, entity)
	if err := h.manager.ReloadEntity(ctx, entityType, entity.ID); err != nil {
		logger.Error("entity %s:%s created but failed to reload: %v", entityType, entity.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "entity created in database but failed to reload in-memory state")
		return
	}
	SendJSONWithStatus(ctx, map[string]any{"message": "entity created", "entity": entity}, fasthttp.StatusCreated)
}

// updateEntity renames a record or changes its calendar alignment.
func (h *GovernanceHandler) updateEntity(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	if handlers, ok := kindHandlers(entityType); ok {
		delegate(ctx, handlers, handlers.Update)
		return
	}
	entity, err := h.configStore.GetEntity(ctx, entityType, ctx.UserValue("entity_id").(string))
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	var req entityRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
		return
	}
	before := *entity
	if name := strings.TrimSpace(req.Name); name != "" {
		entity.Name = name
	}
	if req.CalendarAligned != nil {
		entity.CalendarAligned = *req.CalendarAligned
	}
	entity.UpdatedAt = time.Now()
	if err := h.configStore.UpdateEntity(ctx, entity); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, entityType+".updated", entityType, entity.ID, entity.Name, &before, entity)
	if err := h.manager.ReloadEntity(ctx, entityType, entity.ID); err != nil {
		logger.Error("entity %s:%s updated but failed to reload: %v", entityType, entity.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "entity updated in database but failed to reload in-memory state")
		return
	}
	SendJSON(ctx, map[string]any{"message": "entity updated", "entity": entity})
}

// deleteEntity deletes a record and everything that refers to it.
func (h *GovernanceHandler) deleteEntity(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	if handlers, ok := kindHandlers(entityType); ok {
		delegate(ctx, handlers, handlers.Delete)
		return
	}
	id := ctx.UserValue("entity_id").(string)
	existing, err := h.configStore.GetEntity(ctx, entityType, id)
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	if err := h.configStore.DeleteEntity(ctx, entityType, id); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, entityType+".deleted", entityType, id, existing.Name, existing, nil)
	if err := h.manager.RemoveEntity(ctx, entityType, id); err != nil {
		logger.Error("entity %s:%s deleted but failed to reload: %v", entityType, id, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "entity deleted in database but failed to reload in-memory state")
		return
	}
	SendJSON(ctx, map[string]any{"message": "entity deleted"})
}

// getEntityLinks returns the records a record is linked into and the records linked into it.
func (h *GovernanceHandler) getEntityLinks(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id := ctx.UserValue("entity_id").(string)
	parents, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: entityType, ChildID: id})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	children, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ParentType: entityType, ParentID: id})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"parents": parents, "children": children})
}

// entityLinkRequest links a record into a parent record.
type entityLinkRequest struct {
	ParentType string `json:"parent_type"`
	ParentID   string `json:"parent_id"`
	IsPrimary  bool   `json:"is_primary,omitempty"`
}

// putEntityLink links the record into a parent. The parent's type must contain the record's type.
func (h *GovernanceHandler) putEntityLink(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	var req entityLinkRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || req.ParentType == "" || req.ParentID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "parent_type and parent_id are required")
		return
	}
	id := ctx.UserValue("entity_id").(string)
	var err error
	if writer, ok := linkWriter(entityType, req.ParentType); ok && writer.AddHandler != nil {
		ctx.SetUserValue(writer.ChildParam, id)
		body, _ := json.Marshal(map[string]string{writer.ParentBodyField: req.ParentID})
		ctx.Request.SetBody(body)
		writer.AddHandler(ctx)
		h.reloadEntityLinksAfterDelegate(ctx)
		return
	} else if ok {
		err = writer.Add(ctx, id, req.ParentID, req.IsPrimary)
	} else {
		link := &configstoreTables.TableEntityLink{ChildType: entityType, ChildID: id, ParentType: req.ParentType, ParentID: req.ParentID, IsPrimary: req.IsPrimary, CreatedAt: time.Now()}
		if userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string); userID != "" {
			link.CreatedByUserID = &userID
		}
		err = h.configStore.UpsertEntityLink(ctx, link)
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	lib.RecordAuditChange(ctx, entityType+".linked", entityType, id, id, nil, map[string]any{"parent_type": req.ParentType, "parent_id": req.ParentID})
	if !h.reloadEntityLinks(ctx, "link") {
		return
	}
	SendJSON(ctx, map[string]any{"message": "linked"})
}

// deleteEntityLink removes one link.
func (h *GovernanceHandler) deleteEntityLink(ctx *fasthttp.RequestCtx) {
	entityType, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id := ctx.UserValue("entity_id").(string)
	parentType, _ := ctx.UserValue("parent_type").(string)
	parentID, _ := ctx.UserValue("parent_id").(string)
	var err error
	if writer, ok := linkWriter(entityType, parentType); ok && writer.RemoveHandler != nil {
		ctx.SetUserValue(writer.ChildParam, id)
		ctx.SetUserValue(writer.ParentParam, parentID)
		writer.RemoveHandler(ctx)
		h.reloadEntityLinksAfterDelegate(ctx)
		return
	} else if ok {
		err = writer.Remove(ctx, id, parentID)
	} else {
		err = h.configStore.DeleteEntityLink(ctx, entityType, id, parentType, parentID)
	}
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, entityType+".unlinked", entityType, id, id, map[string]any{"parent_type": parentType, "parent_id": parentID}, nil)
	if !h.reloadEntityLinks(ctx, "unlink") {
		return
	}
	SendJSON(ctx, map[string]any{"message": "unlinked"})
}

// setTeamCustomerColumn makes a customer the team's customer, the only customer link a team has
// without a deployment that adds more.
func (h *GovernanceHandler) setTeamCustomerColumn(ctx context.Context, teamID, customerID string, _ bool) error {
	team, err := h.configStore.GetTeam(ctx, teamID)
	if err != nil {
		return err
	}
	if team.CustomerID != nil && *team.CustomerID != "" && *team.CustomerID != customerID {
		return errors.New("this team already belongs to a customer")
	}
	team.CustomerID = &customerID
	team.Customer = nil
	if err := h.configStore.UpdateTeam(ctx, team); err != nil {
		return err
	}
	_, err = h.manager.ReloadTeam(ctx, teamID)
	return err
}

// clearTeamCustomerColumn removes the team's customer when it is the one named.
func (h *GovernanceHandler) clearTeamCustomerColumn(ctx context.Context, teamID, customerID string) error {
	team, err := h.configStore.GetTeam(ctx, teamID)
	if err != nil {
		return err
	}
	if team.CustomerID == nil || *team.CustomerID != customerID {
		return configstore.ErrNotFound
	}
	team.CustomerID = nil
	team.Customer = nil
	if err := h.configStore.UpdateTeam(ctx, team); err != nil {
		return err
	}
	_, err = h.manager.ReloadTeam(ctx, teamID)
	return err
}

// sendEntityStoreError maps a store error to a response.
func sendEntityStoreError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusNotFound, "not found")
		return
	}
	SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
}
