package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// The entity API addresses every organization record through one route family:
// /api/governance/entity-types and /api/governance/entities/{type}[/{id}[/links]]. Every record funds
// itself the same way, with budgets, a rate limit and calendar alignment, unless an access profile
// governs it. Defining types and changing how they connect is enterprise only.

// registerEntityRoutes registers the entity API.
func (h *GovernanceHandler) registerEntityRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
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
func (h *GovernanceHandler) entityPathType(ctx *fasthttp.RequestCtx) (*configstoreTables.TableEntityType, bool) {
	entityType, _ := ctx.UserValue("entity_type").(string)
	t, err := h.configStore.GetEntityType(ctx, entityType)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "unknown entity type "+strconv.Quote(entityType))
		} else {
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to load entity type")
		}
		return nil, false
	}
	return t, true
}

// entityResponse is a record with the records it is linked into.
type entityResponse struct {
	configstoreTables.TableEntity
	Parents []entityParent `json:"parents"`
}

// entityParent is one record a record is linked into.
type entityParent struct {
	EntityType string `json:"entity_type"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	IsPrimary  bool   `json:"is_primary"`
}

// withParents adds each record's parents, read with one query for the links and one per parent type
// for the names. A parent the caller cannot see is left out.
func (h *GovernanceHandler) withParents(ctx *fasthttp.RequestCtx, records []configstoreTables.TableEntity) ([]entityResponse, error) {
	if len(records) == 0 {
		return []entityResponse{}, nil
	}
	ids := make([]string, len(records))
	for i, r := range records {
		ids[i] = r.ID
	}
	links, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: records[0].EntityType, ChildIDs: ids})
	if err != nil {
		return nil, err
	}
	return h.withLinkedParents(ctx, records, links)
}

// withLinkedParents is withParents over links already read; a link whose child is not in records is
// skipped.
func (h *GovernanceHandler) withLinkedParents(ctx *fasthttp.RequestCtx, records []configstoreTables.TableEntity, links []configstoreTables.TableEntityLink) ([]entityResponse, error) {
	out := make([]entityResponse, len(records))
	index := make(map[string]int, len(records))
	for i, r := range records {
		out[i] = entityResponse{TableEntity: r, Parents: []entityParent{}}
		index[r.ID] = i
	}
	parentIDs := map[string][]string{}
	for _, l := range links {
		if _, ok := index[l.ChildID]; ok {
			parentIDs[l.ParentType] = append(parentIDs[l.ParentType], l.ParentID)
		}
	}
	names := map[[2]string]string{}
	for parentType, ids := range parentIDs {
		rows, err := h.configStore.GetEntityNames(ctx, parentType, ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			names[[2]string{row.EntityType, row.ID}] = row.Name
		}
	}
	for _, l := range links {
		i, ok := index[l.ChildID]
		if !ok {
			continue
		}
		name, visible := names[[2]string{l.ParentType, l.ParentID}]
		if !visible {
			continue
		}
		out[i].Parents = append(out[i].Parents, entityParent{EntityType: l.ParentType, ID: l.ParentID, Name: name, IsPrimary: l.IsPrimary})
	}
	return out, nil
}

// listEntities lists one page of a type's records with their limits, key counts and parents.
func (h *GovernanceHandler) listEntities(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	sortBy, desc, ok := ListSortParams(ctx, "order", entitySortValues...)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ := strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	if entitiesFromMemoryRequested(ctx) {
		h.listEntitiesInMemory(ctx, t.Slug, sortBy, desc, offset, limit)
		return
	}
	fetch := func(offset, limit int) ([]configstoreTables.TableEntity, int64, error) {
		return h.configStore.GetEntities(ctx, configstore.EntitiesQueryParams{
			EntityType: t.Slug,
			Search:     string(ctx.QueryArgs().Peek("search")),
			ParentType: string(ctx.QueryArgs().Peek("parent_type")),
			ParentID:   string(ctx.QueryArgs().Peek("parent_id")),
			Limit:      limit, Offset: offset,
			WithLimits: true, WithCounts: true,
		})
	}
	var records []configstoreTables.TableEntity
	var total int64
	var err error
	if sortBy == "" {
		records, total, err = fetch(offset, limit)
	} else if records, total, err = LoadAllPages(fetch); err == nil {
		// A sort reads every page first, so the order holds across pages.
		h.sortEntities(ctx, t.Slug, records, sortBy, desc)
		records = PageOf(records, offset, limit)
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to list entity records")
		return
	}
	out, err := h.withParents(ctx, records)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"entities": out, "total_count": total, "limit": limit, "offset": offset})
}

// getEntity returns one record with its limits, key count and parents.
func (h *GovernanceHandler) getEntity(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	if entitiesFromMemoryRequested(ctx) {
		h.getEntityInMemory(ctx, t.Slug, id)
		return
	}
	record, err := h.configStore.GetEntity(ctx, t.Slug, id)
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	out, err := h.withParents(ctx, []configstoreTables.TableEntity{*record})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"entity": out[0]})
}

// entitiesFromMemoryRequested reports whether the caller asked for the records this node holds in
// memory (from_memory=true) instead of the stored ones.
func entitiesFromMemoryRequested(ctx *fasthttp.RequestCtx) bool {
	return string(ctx.QueryArgs().Peek("from_memory")) == "true"
}

// listEntitiesInMemory answers a list with the records this node holds in memory, under the filters,
// sort and page the stored list takes. Without a sort they come in ID order.
func (h *GovernanceHandler) listEntitiesInMemory(ctx *fasthttp.RequestCtx, entityType, sortBy string, desc bool, offset, limit int) {
	records, links, ok := h.manager.EntitiesInMemory(ctx, entityType)
	if !ok {
		SendError(ctx, fasthttp.StatusInternalServerError, "Governance data is not available")
		return
	}
	if search := strings.ToLower(strings.TrimSpace(string(ctx.QueryArgs().Peek("search")))); search != "" {
		records = slices.DeleteFunc(records, func(r configstoreTables.TableEntity) bool { return !strings.Contains(strings.ToLower(r.Name), search) })
	}
	parentType, parentID := string(ctx.QueryArgs().Peek("parent_type")), string(ctx.QueryArgs().Peek("parent_id"))
	if parentType != "" && parentID != "" {
		under := map[string]bool{}
		for _, l := range links {
			if l.ParentType == parentType && l.ParentID == parentID {
				under[l.ChildID] = true
			}
		}
		records = slices.DeleteFunc(records, func(r configstoreTables.TableEntity) bool { return !under[r.ID] })
	}
	total := len(records)
	if sortBy != "" {
		h.sortEntities(ctx, entityType, records, sortBy, desc)
	}
	out, err := h.withLinkedParents(ctx, PageOf(records, offset, limit), links)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"entities": out, "total_count": total, "limit": limit, "offset": offset})
}

// getEntityInMemory answers with one record as this node holds it in memory, 404 when it holds none.
func (h *GovernanceHandler) getEntityInMemory(ctx *fasthttp.RequestCtx, entityType, id string) {
	records, links, ok := h.manager.EntitiesInMemory(ctx, entityType)
	if !ok {
		SendError(ctx, fasthttp.StatusInternalServerError, "Governance data is not available")
		return
	}
	i := slices.IndexFunc(records, func(r configstoreTables.TableEntity) bool { return r.ID == id })
	if i < 0 {
		SendError(ctx, fasthttp.StatusNotFound, "not found")
		return
	}
	out, err := h.withLinkedParents(ctx, records[i:i+1], links)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"entity": out[0]})
}

// EntityRequest creates or updates a record of any type. Budgets: nil leaves them, an empty list
// removes them. A rate limit with neither maximum removes it.
type EntityRequest struct {
	ID              string                  `json:"id,omitempty"`
	Name            *string                 `json:"name,omitempty"`
	SourceID        *string                 `json:"source_id,omitempty"`
	CalendarAligned *bool                   `json:"calendar_aligned,omitempty"`
	Budgets         *[]CreateBudgetRequest  `json:"budgets,omitempty"`
	Budget          *UpdateBudgetRequest    `json:"budget,omitempty"` // Deprecated: use budgets
	RateLimit       *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	// ResetBudgetUsage zeroes current usage on the reconciled budgets when true.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
	// DisableContentLogging is the record's own content-logging decision, tri-state on the wire:
	// omitted leaves it, null clears it back to inheriting, true or false set it. Only records of types
	// that hold people can set one.
	DisableContentLogging schemas.OptionalJSON[bool] `json:"disable_content_logging,omitempty"`
}

// checkContentLogging refuses a content-logging decision on a record of a type that holds other records:
// no request is made by a member of one, so nothing would ever read it.
func (req *EntityRequest) checkContentLogging(t *configstoreTables.TableEntityType) error {
	if req.DisableContentLogging.Set && !req.DisableContentLogging.Null && t.Attachment != configstoreTables.EntityAttachmentUsers {
		return fmt.Errorf("disable_content_logging applies only to records that hold people, and %s records hold other records", strings.ToLower(t.Name))
	}
	return nil
}

// applyContentLogging applies the request's tri-state content-logging decision to a record.
func (req *EntityRequest) applyContentLogging(record *configstoreTables.TableEntity) {
	if !req.DisableContentLogging.Set {
		return
	}
	if req.DisableContentLogging.Null {
		record.DisableContentLogging = nil
		return
	}
	record.DisableContentLogging = new(req.DisableContentLogging.Value)
}

// setsOwnLimits reports whether the request leaves the record with a budget or rate limit of its own.
// An outright removal does not count.
func (req *EntityRequest) setsOwnLimits() bool {
	if req.Budgets != nil && len(*req.Budgets) > 0 {
		return true
	}
	if req.Budget != nil && !isBudgetRemovalRequest(req.Budget) {
		return true
	}
	return req.RateLimit != nil && (req.RateLimit.TokenMaxLimit != nil || req.RateLimit.RequestMaxLimit != nil)
}

// createEntity creates a record, with the budgets and rate limit it funds itself with when given.
func (h *GovernanceHandler) createEntity(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	var req EntityRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}
	if err := req.checkContentLogging(t); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	now := time.Now()
	record := &configstoreTables.TableEntity{EntityType: t.Slug, ID: req.ID, Name: strings.TrimSpace(*req.Name), SourceID: req.SourceID, CreatedAt: now, UpdatedAt: now}
	if record.ID == "" {
		record.ID = uuid.NewString()
	}
	if req.CalendarAligned != nil {
		record.CalendarAligned = *req.CalendarAligned
	}
	req.applyContentLogging(record)
	if userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string); userID != "" {
		record.CreatedByUserID = &userID
	}
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := h.configStore.CreateEntity(ctx, record, tx); err != nil {
			if errors.Is(err, configstore.ErrUnknownEntityType) {
				return &badRequestError{err: err}
			}
			return err
		}
		return h.applyEntityLimits(ctx, tx, record, &req, &budgetUsageReset{})
	}); err != nil {
		h.sendEntityWriteError(ctx, err, "create")
		return
	}
	rec := lib.RecordAuditChange(ctx, t.Slug+".created", t.Slug, record.ID, record.Name, nil, lib.AuditSnapshot(*record))
	if err := h.manager.ReloadEntity(ctx, t.Slug, record.ID); err != nil {
		logger.Error("failed to reload %s %s: %v", t.Slug, record.ID, err)
		SendReloadFailure(ctx, t.Name+" created")
		return
	}
	// The row the response shows, read back with the retries a reload gives its re-read.
	saved, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*configstoreTables.TableEntity, error) {
		return h.configStore.GetEntity(readCtx, t.Slug, record.ID)
	})
	if err != nil {
		logger.Error("failed to read back created %s %s: %v", t.Slug, record.ID, err)
		sendReadBackFailure(ctx, err, t.Name+" created", func(error) { SendError(ctx, fasthttp.StatusNotFound, t.Name+" not found") })
		return
	}
	h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{saved.Budgets}, []*configstoreTables.TableRateLimit{saved.RateLimit})
	rec.SetAfter(lib.AuditSnapshot(*saved))
	SendJSONWithStatus(ctx, map[string]any{"message": t.Name + " created", "entity": saved}, fasthttp.StatusCreated)
}

// updateEntity changes a record's name, calendar alignment, budgets or rate limit.
func (h *GovernanceHandler) updateEntity(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	var req EntityRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}
	if req.Budgets != nil && req.Budget != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "only one of 'budget' or 'budgets' may be set")
		return
	}
	if err := req.checkContentLogging(t); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// A record governed by an access profile cannot also carry budgets and a rate limit of its own:
	// they would be a second cap on the same keys.
	if req.setsOwnLimits() {
		governedBy, err := governance.LegacyLimitsGovernedBy(ctx, nil, t.Slug, id)
		if err != nil {
			logger.Error("failed to check whether %s %s is governed: %v", t.Slug, id, err)
			SendError(ctx, fasthttp.StatusServiceUnavailable, "unable to verify whether an access profile governs this record, please retry")
			return
		}
		if governedBy != "" {
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("this %s is governed by access profile %q, so it cannot have budgets or a rate limit of its own - edit the access profile instead", strings.ToLower(t.Name), governedBy))
			return
		}
	}
	record, err := h.configStore.GetEntity(ctx, t.Slug, id)
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	before := lib.AuditSnapshot(*record)
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	alignmentSwitchedOn := false
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
			record.Name = strings.TrimSpace(*req.Name)
		}
		if req.SourceID != nil {
			record.SourceID = req.SourceID
		}
		req.applyContentLogging(record)
		if req.CalendarAligned != nil {
			alignmentSwitchedOn = !record.CalendarAligned && *req.CalendarAligned
			record.CalendarAligned = *req.CalendarAligned
		}
		record.UpdatedAt = time.Now()
		if err := h.configStore.UpdateEntity(ctx, record, tx); err != nil {
			return err
		}
		return h.applyEntityLimits(ctx, tx, record, &req, usageReset)
	}); err != nil {
		h.sendEntityWriteError(ctx, err, "update")
		return
	}
	rec := lib.RecordAuditChange(ctx, t.Slug+".updated", t.Slug, id, record.Name, before, lib.AuditSnapshot(*record))
	if err := h.manager.ReloadEntity(ctx, t.Slug, id); err != nil {
		logger.Error("failed to reload %s %s: %v", t.Slug, id, err)
		SendReloadFailure(ctx, t.Name+" updated")
		return
	}
	owner := BudgetUsageResetOwner{Kind: t.Slug, ID: id}
	// Cleared after the reload, which carries each budget's cached usage forward and would undo it.
	if len(usageReset.budgetIDs) > 0 {
		if err := h.manager.ResetBudgetUsageInMemory(ctx, owner, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage for %s %s: %v", t.Slug, id, err)
			SendReloadFailure(ctx, t.Name+" updated")
			return
		}
	}
	saved, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*configstoreTables.TableEntity, error) {
		return h.configStore.GetEntity(readCtx, t.Slug, id)
	})
	if err != nil {
		logger.Error("failed to read back updated %s %s: %v", t.Slug, id, err)
		sendReadBackFailure(ctx, err, t.Name+" updated", func(error) { SendError(ctx, fasthttp.StatusNotFound, t.Name+" not found") })
		return
	}
	if err := h.adoptCalendarAlignment(ctx, alignmentSwitchedOn, owner, saved.Budgets, saved.RateLimitID()); err != nil {
		logger.Error("failed to adopt calendar alignment for %s %s: %v", t.Slug, id, err)
		SendReloadFailure(ctx, t.Name+" updated")
		return
	}
	// After the reload and its follow-ups, so the response shows the usage they left.
	h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{saved.Budgets}, []*configstoreTables.TableRateLimit{saved.RateLimit})
	rec.SetAfter(lib.AuditSnapshot(*saved))
	SendJSON(ctx, map[string]any{"message": t.Name + " updated", "entity": saved})
}

// applyEntityLimits writes the budgets and rate limit a request gives a record, owned by the record.
func (h *GovernanceHandler) applyEntityLimits(ctx *fasthttp.RequestCtx, tx *gorm.DB, record *configstoreTables.TableEntity, req *EntityRequest, usageReset *budgetUsageReset) error {
	effectiveBudgets := req.Budgets
	if effectiveBudgets == nil && req.Budget != nil {
		if len(record.Budgets) > 1 {
			return &badRequestError{err: fmt.Errorf("deprecated 'budget' field cannot be used when multiple budgets already exist; use 'budgets'")}
		}
		var existing *configstoreTables.TableBudget
		if len(record.Budgets) == 1 {
			existing = &record.Budgets[0]
		}
		effectiveBudgets = BudgetsFromSingleBudgetUpdate(req.Budget, existing)
		if effectiveBudgets == nil && !isBudgetRemovalRequest(req.Budget) {
			return &badRequestError{err: fmt.Errorf("both max_limit and reset_duration are required when creating a new budget")}
		}
	}
	ownerType, ownerID := record.EntityType, record.ID
	if effectiveBudgets != nil {
		// A new team budget starts at zero, as teams always have; every other type starts a new budget
		// with its shorter window's spend, as customers always have.
		newBudgetUsage := NewBudgetInheritsShorterWindow
		if ownerType == configstoreTables.EntityTypeTeam {
			newBudgetUsage = NewBudgetStartsAtZero
		}
		reconciled, err := ReconcileOwnedBudgets(ctx, h.configStore, tx, record.Budgets, *effectiveBudgets, record.CalendarAligned, func(b *configstoreTables.TableBudget) {
			b.OwnerType, b.OwnerID = &ownerType, &ownerID
		}, usageReset, newBudgetUsage)
		if err != nil {
			return err
		}
		record.Budgets = reconciled
	}
	if req.RateLimit == nil {
		return nil
	}
	if req.RateLimit.TokenMaxLimit == nil && req.RateLimit.RequestMaxLimit == nil {
		if record.RateLimit != nil {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", record.RateLimit.ID).Error; err != nil {
				return err
			}
			record.RateLimit = nil
		}
		return nil
	}
	if record.RateLimit != nil {
		rateLimit := configstoreTables.TableRateLimit{}
		if err := tx.First(&rateLimit, "id = ?", record.RateLimit.ID).Error; err != nil {
			return err
		}
		applyRateLimitUpdate(&rateLimit, req.RateLimit)
		if err := validateRateLimit(&rateLimit); err != nil {
			return &badRequestError{err: err}
		}
		if err := h.configStore.UpdateRateLimit(ctx, &rateLimit, tx); err != nil {
			return err
		}
		record.RateLimit = &rateLimit
		return nil
	}
	rateLimit := configstoreTables.TableRateLimit{
		ID:                      uuid.NewString(),
		TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
		TokenResetDuration:      req.RateLimit.TokenResetDuration,
		RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
		RequestResetDuration:    req.RateLimit.RequestResetDuration,
		ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
		TokenLastReset:          time.Now(),
		RequestLastReset:        time.Now(),
		OwnerType:               &ownerType,
		OwnerID:                 &ownerID,
	}
	if err := validateRateLimit(&rateLimit); err != nil {
		return &badRequestError{err: err}
	}
	if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
		return err
	}
	record.RateLimit = &rateLimit
	return nil
}

// sendEntityWriteError answers a failed create or update.
func (h *GovernanceHandler) sendEntityWriteError(ctx *fasthttp.RequestCtx, err error, verb string) {
	var badReqErr *badRequestError
	if errors.As(err, &badReqErr) {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, configstore.ErrAlreadyExists) {
		SendError(ctx, fasthttp.StatusConflict, "A record with this ID already exists")
		return
	}
	logger.Error("failed to %s entity record: %v", verb, err)
	SendError(ctx, fasthttp.StatusInternalServerError, "Failed to "+verb+" record")
}

// deleteEntity deletes a record and everything that refers to it.
func (h *GovernanceHandler) deleteEntity(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	record, err := h.configStore.GetEntity(ctx, t.Slug, id)
	if err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	if err := h.configStore.DeleteEntity(ctx, t.Slug, id); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, t.Slug+".deleted", t.Slug, id, record.Name, lib.AuditSnapshot(*record), nil)
	if err := h.manager.RemoveEntity(ctx, t.Slug, id); err != nil {
		logger.Error("failed to remove %s %s from memory: %v", t.Slug, id, err)
		SendReloadFailure(ctx, t.Name+" deleted")
		return
	}
	SendJSON(ctx, map[string]any{"message": t.Name + " deleted"})
}

// getEntityLinks returns the records a record is linked into and the records linked into it.
func (h *GovernanceHandler) getEntityLinks(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	if _, err := h.configStore.GetEntity(ctx, t.Slug, id); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	parents, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: t.Slug, ChildID: id})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	children, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ParentType: t.Slug, ParentID: id})
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	// Only linked records the caller can see are listed: a link names a record it may not know of.
	parents, err = h.visibleEntityLinks(ctx, parents, func(l configstoreTables.TableEntityLink) (string, string) { return l.ParentType, l.ParentID })
	if err == nil {
		children, err = h.visibleEntityLinks(ctx, children, func(l configstoreTables.TableEntityLink) (string, string) { return l.ChildType, l.ChildID })
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	SendJSON(ctx, map[string]any{"parents": parents, "children": children})
}

// visibleEntityLinks keeps the links whose other end, as end names it, is a record the caller's
// scoped read returns, with one read per entity type.
func (h *GovernanceHandler) visibleEntityLinks(ctx *fasthttp.RequestCtx, links []configstoreTables.TableEntityLink, end func(configstoreTables.TableEntityLink) (entityType, id string)) ([]configstoreTables.TableEntityLink, error) {
	ids := map[string][]string{}
	for _, l := range links {
		entityType, id := end(l)
		ids[entityType] = append(ids[entityType], id)
	}
	visible := map[[2]string]bool{}
	for entityType, typeIDs := range ids {
		rows, err := h.configStore.GetEntityNames(ctx, entityType, typeIDs)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			visible[[2]string{entityType, row.ID}] = true
		}
	}
	return slices.DeleteFunc(links, func(l configstoreTables.TableEntityLink) bool {
		entityType, id := end(l)
		return !visible[[2]string{entityType, id}]
	}), nil
}

// entityLinkRequest links a record into a parent record.
type entityLinkRequest struct {
	ParentType string `json:"parent_type"`
	ParentID   string `json:"parent_id"`
	IsPrimary  bool   `json:"is_primary,omitempty"`
}

// putEntityLink links the record into a parent. The parent's type must contain the record's type.
func (h *GovernanceHandler) putEntityLink(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	var req entityLinkRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil || req.ParentType == "" || req.ParentID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "parent_type and parent_id are required")
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	if _, err := h.configStore.GetEntity(ctx, t.Slug, id); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	if _, err := h.configStore.GetEntity(ctx, req.ParentType, req.ParentID); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	link := &configstoreTables.TableEntityLink{ChildType: t.Slug, ChildID: id, ParentType: req.ParentType, ParentID: req.ParentID, IsPrimary: req.IsPrimary, CreatedAt: time.Now()}
	if userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string); userID != "" {
		link.CreatedByUserID = &userID
	}
	if err := h.configStore.UpsertEntityLink(ctx, link); err != nil {
		if errors.Is(err, configstore.ErrInvalidEntityLink) {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		logger.Error("failed to link %s %s: %v", t.Slug, id, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to save link")
		return
	}
	lib.RecordAuditChange(ctx, t.Slug+".linked", t.Slug, id, id, nil, map[string]any{"parent_type": req.ParentType, "parent_id": req.ParentID})
	// The child's refresh re-reads its links, which rebuilds the organization graph.
	if err := h.manager.ReloadEntity(ctx, t.Slug, id); err != nil {
		logger.Error("link of %s %s saved but failed to reload: %v", t.Slug, id, err)
		SendReloadFailure(ctx, "Link saved")
		return
	}
	SendJSON(ctx, map[string]any{"message": "linked"})
}

// deleteEntityLink removes one link.
func (h *GovernanceHandler) deleteEntityLink(ctx *fasthttp.RequestCtx) {
	t, ok := h.entityPathType(ctx)
	if !ok {
		return
	}
	id, ok := pathEntityID(ctx, "entity_id")
	if !ok {
		return
	}
	parentType, _ := ctx.UserValue("parent_type").(string)
	parentID, ok := pathEntityID(ctx, "parent_id")
	if !ok {
		return
	}
	// Both ends are read through the caller's scope, as linking them does.
	if _, err := h.configStore.GetEntity(ctx, t.Slug, id); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	if _, err := h.configStore.GetEntity(ctx, parentType, parentID); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	links, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: t.Slug, ChildID: id, ParentType: parentType, ParentID: parentID})
	if err != nil {
		logger.Error("failed to read link of %s %s: %v", t.Slug, id, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to load links")
		return
	}
	if len(links) == 0 {
		SendError(ctx, fasthttp.StatusNotFound, "not found")
		return
	}
	if err := h.configStore.DeleteEntityLink(ctx, t.Slug, id, parentType, parentID); err != nil {
		sendEntityStoreError(ctx, err)
		return
	}
	lib.RecordAuditChange(ctx, t.Slug+".unlinked", t.Slug, id, id, map[string]any{"parent_type": parentType, "parent_id": parentID}, nil)
	if err := h.manager.RemoveEntityLink(ctx, registry.NumericID(links[0].ID), t.Slug, id); err != nil {
		logger.Error("unlink of %s %s saved but failed to reload: %v", t.Slug, id, err)
		SendReloadFailure(ctx, "Link deleted")
		return
	}
	SendJSON(ctx, map[string]any{"message": "unlinked"})
}

// sendEntityStoreError maps a store error to a response; anything but a missing row is a 500 that
// keeps the database's error text out of the answer.
func sendEntityStoreError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusNotFound, "not found")
		return
	}
	logger.Error("entity store error: %v", err)
	SendError(ctx, fasthttp.StatusInternalServerError, "failed to read records")
}

// pathEntityID reads a record id from the path, decoding it: ids may hold spaces, slashes or other
// characters a client escapes. Malformed escaping answers 400 and reports false.
func pathEntityID(ctx *fasthttp.RequestCtx, param string) (string, bool) {
	raw, _ := ctx.UserValue(param).(string)
	id, err := url.PathUnescape(raw)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid "+param)
		return "", false
	}
	return id, true
}
