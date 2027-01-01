package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// The team and customer routes that predate the record routes. They are deprecated and keep their
// paths, messages and shapes, over the same records and the same writes.

// RecordWriter is the shared create, update, delete and ordering of records, for an edition's own routes.
type RecordWriter interface {
	// CreateRecord writes a new record of a type and answers.
	CreateRecord(ctx *fasthttp.RequestCtx, t *configstoreTables.TableEntityType, req *EntityRequest, answers RecordAnswers)
	// UpdateRecord changes a record and answers.
	UpdateRecord(ctx *fasthttp.RequestCtx, t *configstoreTables.TableEntityType, id string, req *EntityRequest, answers RecordAnswers)
	// DeleteRecord deletes a record and answers.
	DeleteRecord(ctx *fasthttp.RequestCtx, t *configstoreTables.TableEntityType, id string, answers RecordAnswers)
	// TeamAnswers is how the deprecated team routes answer a write.
	TeamAnswers() RecordAnswers
	// SortRecords orders records of one type by name, created_at, virtual_key_count or a usage sort.
	SortRecords(ctx context.Context, entityType string, records []configstoreTables.TableEntity, sortBy string, desc bool)
	// RemoveEntityLink drops a deleted link from memory and re-reads the record it placed.
	RemoveEntityLink(ctx context.Context, linkID, childType, childID string) error
}

// registerRetiredRecordRoutes registers the deprecated team and customer routes.
func (h *GovernanceHandler) registerRetiredRecordRoutes(r *router.Router, overrides GovernanceRouteOverrides, middlewares ...schemas.BifrostHTTPMiddleware) {
	listTeams, getTeam := overrides.ListTeams, overrides.GetTeam
	if listTeams == nil {
		listTeams = h.getTeams
	}
	if getTeam == nil {
		getTeam = h.getTeam
	}
	r.GET("/api/governance/teams", lib.ChainMiddlewares(listTeams, middlewares...))
	r.POST("/api/governance/teams", lib.ChainMiddlewares(h.createTeam, middlewares...))
	r.GET("/api/governance/teams/{team_id}", lib.ChainMiddlewares(getTeam, middlewares...))
	r.PUT("/api/governance/teams/{team_id}", lib.ChainMiddlewares(h.updateTeam, middlewares...))
	r.DELETE("/api/governance/teams/{team_id}", lib.ChainMiddlewares(h.deleteTeam, middlewares...))

	r.GET("/api/governance/customers", lib.ChainMiddlewares(h.getCustomers, middlewares...))
	r.POST("/api/governance/customers", lib.ChainMiddlewares(h.createCustomer, middlewares...))
	r.GET("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.getCustomer, middlewares...))
	r.PUT("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.updateCustomer, middlewares...))
	r.DELETE("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.deleteCustomer, middlewares...))
}

// RemoveEntityLink drops a deleted link from memory and re-reads the record it placed.
func (h *GovernanceHandler) RemoveEntityLink(ctx context.Context, linkID, childType, childID string) error {
	return h.manager.RemoveEntityLink(ctx, linkID, childType, childID)
}

// teamRequest is the body of a team create or update.
type teamRequest struct {
	EntityRequest
	// CustomerID places the team under a customer; an empty one takes it off.
	CustomerID *string `json:"customer_id,omitempty"`
}

// teamSortValues and customerSortValues are the sort_by values the team and customer lists accept.
var (
	teamSortValues     = append([]string{"name", "created_at", "virtual_key_count"}, UsageSortValues...)
	customerSortValues = append([]string{"name", "created_at", "team_count", "virtual_key_count"}, UsageSortValues...)
)

// TeamAnswers is how the deprecated team routes answer a write.
func (h *GovernanceHandler) TeamAnswers() RecordAnswers {
	body := func(verb string) func(*fasthttp.RequestCtx, *configstoreTables.TableEntity) (any, error) {
		return func(ctx *fasthttp.RequestCtx, record *configstoreTables.TableEntity) (any, error) {
			views, err := h.teamViews(ctx, []configstoreTables.TableEntity{*record})
			if err != nil {
				return nil, err
			}
			return map[string]any{"message": "Team " + verb + " successfully", "team": views[0]}, nil
		}
	}
	answers := RetiredRecordAnswers("team")
	answers.Created, answers.Updated = body("created"), body("updated")
	answers.ParentType = schemas.EntityTypeCustomer
	answers.Snapshot = func(record *configstoreTables.TableEntity, customerID string) any {
		view := configstoreTables.NewTeamView(record)
		if customerID != "" {
			view.CustomerID = &customerID
		}
		return view
	}
	return answers
}

// customerAnswers is how the deprecated customer routes answer a write.
func (h *GovernanceHandler) customerAnswers() RecordAnswers {
	body := func(verb string) func(*fasthttp.RequestCtx, *configstoreTables.TableEntity) (any, error) {
		return func(ctx *fasthttp.RequestCtx, record *configstoreTables.TableEntity) (any, error) {
			views, err := h.customerViews(ctx, []configstoreTables.TableEntity{*record}, true, true)
			if err != nil {
				return nil, err
			}
			return map[string]any{"message": "Customer " + verb + " successfully", "customer": views[0]}, nil
		}
	}
	answers := RetiredRecordAnswers("customer")
	answers.Created, answers.Updated = body("created"), body("updated")
	answers.Snapshot = func(record *configstoreTables.TableEntity, _ string) any {
		return configstoreTables.NewCustomerView(record)
	}
	return answers
}

// RetiredRecordAnswers is the wording the deprecated per-kind routes share, for a kind named in lower
// case. The caller sets how a record is shaped.
func RetiredRecordAnswers(kind string) RecordAnswers {
	title := strings.ToUpper(kind[:1]) + kind[1:]
	return RecordAnswers{
		Label: title, NotFound: title + " not found", Exists: "A " + kind + " with this name already exists",
		ReadFailed: "Failed to retrieve " + kind, CreateFailed: "failed to create " + kind,
		UpdateFailed: fmt.Sprintf("Failed to update %s", kind), DeleteFailed: "Failed to delete " + kind,
		Governed: func(profile string) string {
			return "this " + kind + " is governed by access profile \"" + profile + "\", so it cannot have budgets or a rate limit of its own - edit the access profile instead"
		},
		GovernedUnknown: "unable to verify whether an access profile governs this " + kind + ", please retry",
		CreatedStatus:   fasthttp.StatusOK,
		Deleted:         map[string]any{"message": title + " deleted successfully"},
	}
}

// getTeams handles GET /api/governance/teams, optionally only the teams of one customer.
func (h *GovernanceHandler) getTeams(ctx *fasthttp.RequestCtx) {
	params := configstore.EntitiesQueryParams{EntityType: schemas.EntityTypeTeam}
	if customerID := string(ctx.QueryArgs().Peek("customer_id")); customerID != "" {
		params.ParentType, params.ParentID = schemas.EntityTypeCustomer, customerID
	}
	limit, offset := ClampPaginationParams(pageArgs(ctx))
	sendRetiredList(h, ctx, params, limit, offset, "teams", teamSortValues,
		func(records []configstoreTables.TableEntity, _ bool) ([]configstoreTables.TeamView, error) {
			return h.teamViews(ctx, records)
		},
		func([]configstoreTables.TableEntity) (map[string]int, error) { return nil, nil })
}

// getCustomers handles GET /api/governance/customers. Only the unpaged list nests each customer's
// teams and keys.
func (h *GovernanceHandler) getCustomers(ctx *fasthttp.RequestCtx) {
	limit, offset := ClampPaginationParams(pageArgs(ctx))
	sendRetiredList(h, ctx, configstore.EntitiesQueryParams{EntityType: schemas.EntityTypeCustomer}, limit, offset, "customers", customerSortValues,
		func(records []configstoreTables.TableEntity, paged bool) ([]configstoreTables.CustomerView, error) {
			return h.customerViews(ctx, records, !paged, !paged)
		},
		func(records []configstoreTables.TableEntity) (map[string]int, error) {
			teams, err := h.teamIDsByCustomer(ctx, recordIDs(records))
			counts := make(map[string]int, len(teams))
			for id, ids := range teams {
				counts[id] = len(ids)
			}
			return counts, err
		})
}

// pageArgs reads the limit and offset query parameters, zero for one that is missing or not a number.
func pageArgs(ctx *fasthttp.RequestCtx) (limit, offset int) {
	limit, _ = strconv.Atoi(string(ctx.QueryArgs().Peek("limit")))
	offset, _ = strconv.Atoi(string(ctx.QueryArgs().Peek("offset")))
	return limit, offset
}

// sendRetiredList answers a list under key in the envelope the older routes use. It is paged, by limit
// and offset, once the request gives limit, offset, search or sort_by, and holds every record
// otherwise. teamCounts is read only for a sort by it.
func sendRetiredList[V any](h *GovernanceHandler, ctx *fasthttp.RequestCtx, params configstore.EntitiesQueryParams, limit, offset int, key string, sortValues []string,
	views func(records []configstoreTables.TableEntity, paged bool) ([]V, error), teamCounts func([]configstoreTables.TableEntity) (map[string]int, error)) {
	args := ctx.QueryArgs()
	params.Search = string(args.Peek("search"))
	sortBy, desc, ok := ListSortParams(ctx, "order", sortValues...)
	if !ok {
		return
	}
	paged := len(args.Peek("limit")) > 0 || len(args.Peek("offset")) > 0 || params.Search != "" || sortBy != ""
	params.WithLimits, params.WithCounts = true, true
	fetch := func(offset, limit int) ([]configstoreTables.TableEntity, int64, error) {
		params.Offset, params.Limit = offset, limit
		return h.configStore.GetEntities(ctx, params)
	}
	if !paged {
		limit, offset = 0, 0
	}
	records, out, total, err := func() (records []configstoreTables.TableEntity, out []V, total int64, err error) {
		if sortBy == "" {
			records, total, err = fetch(offset, limit)
		} else if records, total, err = LoadAllPages(fetch); err == nil {
			if sortBy == "team_count" {
				counts, countErr := teamCounts(records)
				if countErr != nil {
					return nil, nil, 0, countErr
				}
				SortListRows(records, func(e *configstoreTables.TableEntity) ListSortKey { return NumberSortKey(float64(counts[e.ID])) },
					func(e *configstoreTables.TableEntity) string { return e.ID }, desc)
			} else {
				h.SortRecords(ctx, params.EntityType, records, sortBy, desc)
			}
			records = PageOf(records, offset, limit)
		}
		if err == nil {
			out, err = views(records, paged)
		}
		return records, out, total, err
	}()
	if err != nil {
		logger.Error("failed to retrieve %s: %v", key, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to retrieve "+key)
		return
	}
	if !paged {
		limit = len(records)
	}
	SendJSON(ctx, map[string]any{key: out, "count": len(records), "total_count": total, "limit": limit, "offset": offset})
}

// retiredPathID reads a team or customer ID from the path. Synced IDs may hold characters a client escapes.
func retiredPathID(ctx *fasthttp.RequestCtx, param, kind string) (string, bool) {
	return PathRecordID(ctx, param, "Invalid "+kind+" ID encoding")
}

// getTeam handles GET /api/governance/teams/{team_id}.
func (h *GovernanceHandler) getTeam(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "team_id", "team")
	if !ok {
		return
	}
	answers := RetiredRecordAnswers("team")
	record, err := h.configStore.GetEntity(ctx, schemas.EntityTypeTeam, id)
	if err != nil {
		answers.sendStoreError(ctx, err, answers.ReadFailed)
		return
	}
	views, err := h.teamViews(ctx, []configstoreTables.TableEntity{*record})
	if err != nil {
		answers.sendStoreError(ctx, err, answers.ReadFailed)
		return
	}
	SendJSON(ctx, map[string]any{"team": views[0]})
}

// getCustomer handles GET /api/governance/customers/{customer_id}, with its teams and keys.
func (h *GovernanceHandler) getCustomer(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "customer_id", "customer")
	if !ok {
		return
	}
	answers := RetiredRecordAnswers("customer")
	record, err := h.configStore.GetEntity(ctx, schemas.EntityTypeCustomer, id)
	if err != nil {
		answers.sendStoreError(ctx, err, answers.ReadFailed)
		return
	}
	views, err := h.customerViews(ctx, []configstoreTables.TableEntity{*record}, true, true)
	if err != nil {
		answers.sendStoreError(ctx, err, answers.ReadFailed)
		return
	}
	SendJSON(ctx, map[string]any{"customer": views[0]})
}

// CheckRetiredCreate refuses a create without a name or with a rate limit that cannot hold, in the
// older routes' words.
func CheckRetiredCreate(req *EntityRequest, nameRequired string) error {
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		return errors.New(nameRequired)
	}
	if req.Budgets != nil && len(*req.Budgets) > 0 && req.Budget != nil {
		return errors.New("only one of 'budget' or 'budgets' may be set")
	}
	if req.RateLimit == nil {
		return nil
	}
	if err := validateRateLimit(&configstoreTables.TableRateLimit{
		TokenMaxLimit: req.RateLimit.TokenMaxLimit, TokenResetDuration: req.RateLimit.TokenResetDuration,
		RequestMaxLimit: req.RateLimit.RequestMaxLimit, RequestResetDuration: req.RateLimit.RequestResetDuration,
	}); err != nil {
		return fmt.Errorf("Invalid rate limit: %w", err)
	}
	return nil
}

// decodeTeamRequest reads a team body, keeping only the fields these routes take.
func decodeTeamRequest(ctx *fasthttp.RequestCtx) (*EntityRequest, bool) {
	var req teamRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return nil, false
	}
	// A team takes only the budgets list, and its ID and source are never the client's to choose here.
	req.ID, req.SourceID, req.Budget = "", nil, nil
	if req.CustomerID != nil {
		req.PrimaryParent = &EntityPrimaryParent{Type: schemas.EntityTypeCustomer, ID: strings.TrimSpace(*req.CustomerID)}
	}
	return &req.EntityRequest, true
}

// decodeCustomerRequest reads a customer body, keeping only the fields these routes take.
func decodeCustomerRequest(ctx *fasthttp.RequestCtx) (*EntityRequest, bool) {
	var req EntityRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return nil, false
	}
	// Nothing reads a customer's content-logging decision, so one sent here is ignored.
	req.ID, req.SourceID, req.DisableContentLogging = "", nil, schemas.OptionalJSON[bool]{}
	return &req, true
}

// createTeam handles POST /api/governance/teams.
func (h *GovernanceHandler) createTeam(ctx *fasthttp.RequestCtx) {
	req, ok := decodeTeamRequest(ctx)
	if !ok {
		return
	}
	if err := CheckRetiredCreate(req, "Team name is required"); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeTeam); ok {
		h.CreateRecord(ctx, t, req, h.TeamAnswers())
	}
}

// updateTeam handles PUT /api/governance/teams/{team_id}. Moving the team to another customer deletes
// the link to the one it leaves.
func (h *GovernanceHandler) updateTeam(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "team_id", "team")
	if !ok {
		return
	}
	req, ok := decodeTeamRequest(ctx)
	if !ok {
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeTeam); ok {
		h.UpdateRecord(ctx, t, id, req, h.TeamAnswers())
	}
}

// deleteTeam handles DELETE /api/governance/teams/{team_id}.
func (h *GovernanceHandler) deleteTeam(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "team_id", "team")
	if !ok {
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeTeam); ok {
		h.DeleteRecord(ctx, t, id, h.TeamAnswers())
	}
}

// createCustomer handles POST /api/governance/customers.
func (h *GovernanceHandler) createCustomer(ctx *fasthttp.RequestCtx) {
	req, ok := decodeCustomerRequest(ctx)
	if !ok {
		return
	}
	if err := CheckRetiredCreate(req, "Customer name is required"); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeCustomer); ok {
		h.CreateRecord(ctx, t, req, h.customerAnswers())
	}
}

// updateCustomer handles PUT /api/governance/customers/{customer_id}.
func (h *GovernanceHandler) updateCustomer(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "customer_id", "customer")
	if !ok {
		return
	}
	req, ok := decodeCustomerRequest(ctx)
	if !ok {
		return
	}
	if req.Budgets != nil && req.Budget != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "only one of 'budget' or 'budgets' may be set")
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeCustomer); ok {
		h.UpdateRecord(ctx, t, id, req, h.customerAnswers())
	}
}

// deleteCustomer handles DELETE /api/governance/customers/{customer_id}.
func (h *GovernanceHandler) deleteCustomer(ctx *fasthttp.RequestCtx) {
	id, ok := retiredPathID(ctx, "customer_id", "customer")
	if !ok {
		return
	}
	if t, ok := h.entityTypeNamed(ctx, schemas.EntityTypeCustomer); ok {
		h.DeleteRecord(ctx, t, id, h.customerAnswers())
	}
}

// recordIDs returns the records' IDs.
func recordIDs(records []configstoreTables.TableEntity) []string {
	ids := make([]string, len(records))
	for i := range records {
		ids[i] = records[i].ID
	}
	return ids
}

// recordsByID reads records of one type through the caller's scope, in batches.
func (h *GovernanceHandler) recordsByID(ctx context.Context, entityType string, ids []string, withLimits bool) ([]configstoreTables.TableEntity, error) {
	var out []configstoreTables.TableEntity
	for chunk := range slices.Chunk(ids, 500) {
		rows, _, err := h.configStore.GetEntities(ctx, configstore.EntitiesQueryParams{EntityType: entityType, IDs: chunk, WithLimits: withLimits, WithCounts: true})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// teamViews shapes team records with the customer each is primarily linked to. A customer the caller
// cannot see is left out.
func (h *GovernanceHandler) teamViews(ctx context.Context, records []configstoreTables.TableEntity) ([]configstoreTables.TeamView, error) {
	customerOf := map[string]string{}
	customerIDs := map[string]bool{}
	for chunk := range slices.Chunk(recordIDs(records), 500) {
		links, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: schemas.EntityTypeTeam, ChildIDs: chunk, ParentType: schemas.EntityTypeCustomer})
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			if l.IsPrimary {
				customerOf[l.ChildID], customerIDs[l.ParentID] = l.ParentID, true
			}
		}
	}
	rows, err := h.recordsByID(ctx, schemas.EntityTypeCustomer, slices.Collect(maps.Keys(customerIDs)), false)
	if err != nil {
		return nil, err
	}
	customers := make(map[string]*configstoreTables.CustomerView, len(rows))
	for i := range rows {
		customers[rows[i].ID] = new(configstoreTables.NewCustomerView(&rows[i]))
	}
	views := make([]configstoreTables.TeamView, len(records))
	for i := range records {
		views[i] = configstoreTables.NewTeamView(&records[i])
		if customer := customers[customerOf[records[i].ID]]; customer != nil {
			views[i].SetCustomer(customer)
		}
	}
	return views, nil
}

// teamIDsByCustomer returns the IDs of the teams linked into each customer.
func (h *GovernanceHandler) teamIDsByCustomer(ctx context.Context, customerIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	for chunk := range slices.Chunk(customerIDs, 500) {
		links, err := h.configStore.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: schemas.EntityTypeTeam, ParentType: schemas.EntityTypeCustomer, ParentIDs: chunk})
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			out[l.ParentID] = append(out[l.ParentID], l.ChildID)
		}
	}
	return out, nil
}

// customerViews shapes customer records with their team counts, nesting their teams and the keys they
// own when asked. Only teams and keys the caller can see are nested.
func (h *GovernanceHandler) customerViews(ctx context.Context, records []configstoreTables.TableEntity, withTeams, withKeys bool) ([]configstoreTables.CustomerView, error) {
	teamIDs, err := h.teamIDsByCustomer(ctx, recordIDs(records))
	if err != nil {
		return nil, err
	}
	teams := map[string]configstoreTables.TeamView{}
	if withTeams {
		all := map[string]bool{}
		for _, ids := range teamIDs {
			for _, id := range ids {
				all[id] = true
			}
		}
		rows, err := h.recordsByID(ctx, schemas.EntityTypeTeam, slices.Collect(maps.Keys(all)), true)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			teams[rows[i].ID] = configstoreTables.NewTeamView(&rows[i])
		}
	}
	keys := map[string][]configstoreTables.TableVirtualKey{}
	if withKeys {
		if keys, err = h.keysByCustomer(ctx, recordIDs(records)); err != nil {
			return nil, err
		}
	}
	views := make([]configstoreTables.CustomerView, len(records))
	for i := range records {
		view := configstoreTables.NewCustomerView(&records[i])
		view.TeamCount = len(teamIDs[view.ID])
		if withTeams {
			view.Teams = []configstoreTables.TeamView{}
			for _, id := range teamIDs[view.ID] {
				if team, ok := teams[id]; ok {
					team.CustomerID = new(view.ID)
					view.Teams = append(view.Teams, team)
				}
			}
		}
		if withKeys {
			view.VirtualKeys = append([]configstoreTables.TableVirtualKey{}, keys[view.ID]...)
		}
		views[i] = view
	}
	return views, nil
}

// keysByCustomer returns the key rows each customer owns, without their budgets or provider configs.
func (h *GovernanceHandler) keysByCustomer(ctx context.Context, customerIDs []string) (map[string][]configstoreTables.TableVirtualKey, error) {
	const pageSize = 1000
	out := map[string][]configstoreTables.TableVirtualKey{}
	for chunk := range slices.Chunk(customerIDs, 500) {
		owners := make([]configstore.OwnerRef, len(chunk))
		for i, id := range chunk {
			owners[i] = configstore.OwnerRef{Type: schemas.EntityTypeCustomer, ID: id}
		}
		for offset := 0; ; offset += pageSize {
			keys, _, err := h.configStore.GetVirtualKeysPaginated(ctx, configstore.VirtualKeyQueryParams{Owners: owners, Export: true, SkipRelations: true, Limit: pageSize, Offset: offset})
			if err != nil {
				return nil, err
			}
			for _, vk := range keys {
				out[*vk.OwnerID] = append(out[*vk.OwnerID], vk)
			}
			if len(keys) < pageSize {
				break
			}
		}
	}
	return out, nil
}

// teamViewsByID shapes the teams with these IDs the caller can see, by ID.
func (h *GovernanceHandler) teamViewsByID(ctx context.Context, ids map[string]bool) (map[string]*configstoreTables.TeamView, error) {
	rows, err := h.recordsByID(ctx, schemas.EntityTypeTeam, slices.Collect(maps.Keys(ids)), true)
	if err != nil {
		return nil, err
	}
	views, err := h.teamViews(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*configstoreTables.TeamView, len(views))
	for i := range views {
		out[views[i].ID] = &views[i]
	}
	return out, nil
}

// customerViewsByID shapes the customers with these IDs the caller can see, by ID, without their teams.
func (h *GovernanceHandler) customerViewsByID(ctx context.Context, ids map[string]bool) (map[string]*configstoreTables.CustomerView, error) {
	rows, err := h.recordsByID(ctx, schemas.EntityTypeCustomer, slices.Collect(maps.Keys(ids)), true)
	if err != nil {
		return nil, err
	}
	views, err := h.customerViews(ctx, rows, false, false)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*configstoreTables.CustomerView, len(views))
	for i := range views {
		out[views[i].ID] = &views[i]
	}
	return out, nil
}
