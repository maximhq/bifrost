package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// entityLinkReloadManager counts link reloads and fails them when told to.
type entityLinkReloadManager struct {
	GovernanceManager
	reloads         int
	removed         []string
	removedChildren []string
	fail            error
	records         []configstoreTables.TableEntity
	links           []configstoreTables.TableEntityLink
}

// EntitiesInMemory returns the records and links the test put in memory.
func (m *entityLinkReloadManager) EntitiesInMemory(context.Context, string) ([]configstoreTables.TableEntity, []configstoreTables.TableEntityLink, bool) {
	return slices.Clone(m.records), slices.Clone(m.links), m.records != nil
}

// RemoveEntityLink records the removed link and the child it placed, and returns the configured failure.
func (m *entityLinkReloadManager) RemoveEntityLink(_ context.Context, linkID, childType, childID string) error {
	m.removed = append(m.removed, linkID)
	m.removedChildren = append(m.removedChildren, childType+":"+childID)
	return m.fail
}

// ReloadEntity records the reload, which re-reads the record's links, and returns the configured failure.
func (m *entityLinkReloadManager) ReloadEntity(context.Context, string, string, ...livestore.RefreshOption) error {
	m.reloads++
	return m.fail
}

// newEntityLinkHandler stores two custom types, one containing the other, and a record of each.
func newEntityLinkHandler(t *testing.T) (*GovernanceHandler, *entityLinkReloadManager, configstore.ConfigStore) {
	t.Helper()
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	require.NoError(t, store.UpsertEntityType(ctx, &configstoreTables.TableEntityType{Slug: "region", Name: "Region", Attachment: configstoreTables.EntityAttachmentUsers}))
	require.NoError(t, store.UpsertEntityType(ctx, &configstoreTables.TableEntityType{Slug: "area", Name: "Area", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{"region"}}))
	require.NoError(t, store.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: "region", ID: "emea", Name: "EMEA"}))
	require.NoError(t, store.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: "area", ID: "eu", Name: "EU"}))
	manager := &entityLinkReloadManager{}
	return &GovernanceHandler{configStore: store, manager: manager}, manager, store
}

// linkRequest is a request linking region emea into area eu.
func linkRequest() *fasthttp.RequestCtx {
	ctx := newTestRequestCtx(`{"parent_type":"area","parent_id":"eu"}`)
	ctx.SetUserValue("entity_type", "region")
	ctx.SetUserValue("entity_id", "emea")
	return ctx
}

// A link write reloads the stored links, so the organization graph follows it.
func TestEntityLinkWriteReloadsTheLinks(t *testing.T) {
	handler, manager, store := newEntityLinkHandler(t)
	ctx := linkRequest()
	handler.putEntityLink(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, 1, manager.reloads)
	links, err := store.GetEntityLinks(context.Background(), configstore.EntityLinksQueryParams{ChildType: "region", ChildID: "emea"})
	require.NoError(t, err)
	assert.Len(t, links, 1)
}

// A link saved but not reloaded is answered with a 500 that says so.
func TestEntityLinkWriteAnswers500WhenTheReloadFails(t *testing.T) {
	handler, manager, store := newEntityLinkHandler(t)
	manager.fail = errors.New("database unavailable")
	ctx := linkRequest()
	handler.putEntityLink(ctx)
	assert.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	assert.Contains(t, string(ctx.Response.Body()), "saved in database but failed to reload in-memory state")
	links, err := store.GetEntityLinks(context.Background(), configstore.EntityLinksQueryParams{ChildType: "region", ChildID: "emea"})
	require.NoError(t, err)
	assert.Len(t, links, 1, "the link stays saved")
}

// scopedEntityStore hides records from the caller, as a store with a data scope does: its reads of a
// hidden record answer not found, and its name reads leave the record out.
type scopedEntityStore struct {
	configstore.ConfigStore
	hidden map[string]bool
}

// GetEntity answers not found for a hidden record.
func (s scopedEntityStore) GetEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) (*configstoreTables.TableEntity, error) {
	if s.hidden[id] {
		return nil, configstore.ErrNotFound
	}
	return s.ConfigStore.GetEntity(ctx, entityType, id, tx...)
}

// GetEntityNames leaves hidden records out.
func (s scopedEntityStore) GetEntityNames(ctx context.Context, entityType string, ids []string) ([]configstoreTables.TableEntity, error) {
	rows, err := s.ConfigStore.GetEntityNames(ctx, entityType, ids)
	return slices.DeleteFunc(rows, func(r configstoreTables.TableEntity) bool { return s.hidden[r.ID] }), err
}

// linkPathRequest is a request on the link of region emea to area eu.
func linkPathRequest() *fasthttp.RequestCtx {
	ctx := newTestRequestCtx("")
	ctx.SetUserValue("entity_type", "region")
	ctx.SetUserValue("entity_id", "emea")
	ctx.SetUserValue("parent_type", "area")
	ctx.SetUserValue("parent_id", "eu")
	return ctx
}

// Reading a record's links answers 404 for a record outside the caller's scope and leaves out the
// linked records it cannot see.
func TestEntityLinksListOnlyVisibleRecords(t *testing.T) {
	handler, _, store := newEntityLinkHandler(t)
	link := linkRequest()
	handler.putEntityLink(link)
	require.Equal(t, fasthttp.StatusOK, link.Response.StatusCode(), string(link.Response.Body()))
	list := func(hidden ...string) (int, []configstoreTables.TableEntityLink) {
		scoped := scopedEntityStore{ConfigStore: store, hidden: map[string]bool{}}
		for _, id := range hidden {
			scoped.hidden[id] = true
		}
		handler.configStore = scoped
		ctx := linkPathRequest()
		handler.getEntityLinks(ctx)
		var body struct {
			Parents []configstoreTables.TableEntityLink `json:"parents"`
		}
		_ = json.Unmarshal(ctx.Response.Body(), &body)
		return ctx.Response.StatusCode(), body.Parents
	}
	status, parents := list()
	require.Equal(t, fasthttp.StatusOK, status)
	require.Len(t, parents, 1)
	status, parents = list("eu")
	require.Equal(t, fasthttp.StatusOK, status)
	require.Empty(t, parents, "a parent the caller cannot see is not named")
	status, _ = list("emea")
	require.Equal(t, fasthttp.StatusNotFound, status)
}

// Removing a link needs both records in the caller's scope; a refused removal keeps the link.
func TestEntityLinkRemovalReadsBothEndsThroughTheScope(t *testing.T) {
	handler, manager, store := newEntityLinkHandler(t)
	handler.putEntityLink(linkRequest())
	for _, hidden := range []string{"emea", "eu"} {
		handler.configStore = scopedEntityStore{ConfigStore: store, hidden: map[string]bool{hidden: true}}
		ctx := linkPathRequest()
		handler.deleteEntityLink(ctx)
		require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), hidden)
	}
	require.Empty(t, manager.removed)
	handler.configStore = store
	ctx := linkPathRequest()
	handler.deleteEntityLink(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Len(t, manager.removed, 1)
	require.Equal(t, []string{"region:emea"}, manager.removedChildren)
}

// from_memory=true serves the records memory holds, not the stored ones, so it shows whether a write
// reached the node.
func TestEntityReadsFromMemory(t *testing.T) {
	handler, manager, _ := newEntityLinkHandler(t)
	read := func(handle func(*fasthttp.RequestCtx), id, query string) (int, map[string]any) {
		ctx := newTestRequestCtx("")
		ctx.Request.SetRequestURI("/api/governance/entities/region" + query)
		ctx.SetUserValue("entity_type", "region")
		ctx.SetUserValue("entity_id", id)
		handle(ctx)
		body := map[string]any{}
		_ = json.Unmarshal(ctx.Response.Body(), &body)
		return ctx.Response.StatusCode(), body
	}
	status, _ := read(handler.getEntity, "emea", "?from_memory=true")
	require.Equal(t, fasthttp.StatusInternalServerError, status, "no memory to read")

	manager.records = []configstoreTables.TableEntity{{EntityType: "region", ID: "apac", Name: "APAC"}, {EntityType: "region", ID: "emea", Name: "Old name"}}
	manager.links = []configstoreTables.TableEntityLink{{ChildType: "region", ChildID: "emea", ParentType: "area", ParentID: "eu"}}
	status, body := read(handler.getEntity, "emea", "?from_memory=true")
	require.Equal(t, fasthttp.StatusOK, status)
	entity := body["entity"].(map[string]any)
	require.Equal(t, "Old name", entity["name"], "the name memory holds")
	require.Len(t, entity["parents"], 1)
	status, body = read(handler.getEntity, "emea", "")
	require.Equal(t, fasthttp.StatusOK, status)
	require.Equal(t, "EMEA", body["entity"].(map[string]any)["name"], "the stored name")

	_, body = read(handler.listEntities, "", "?from_memory=true&limit=1")
	require.Len(t, body["entities"], 1)
	require.EqualValues(t, 2, body["total_count"])
	_, body = read(handler.listEntities, "", "?from_memory=true&parent_type=area&parent_id=eu")
	require.Len(t, body["entities"], 1)
	_, body = read(handler.listEntities, "", "?from_memory=true&search=apa")
	require.EqualValues(t, 1, body["total_count"])
}

// A record's limits accept a reset duration of never and refuse one that is not positive.
func TestEntityLimitResetDurations(t *testing.T) {
	handler, _, _ := newEntityLinkHandler(t)
	handler.manager = pricingOverrideTestGovernanceManager{}
	create := func(body string) *fasthttp.RequestCtx {
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("entity_type", "region")
		handler.createEntity(ctx)
		return ctx
	}
	ctx := create(`{"name":"one-time","budgets":[{"max_limit":5,"reset_duration":"never"}],"rate_limit":{"token_max_limit":10,"token_reset_duration":"never"}}`)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	for name, body := range map[string]string{
		"budget":     `{"name":"bad-budget","budgets":[{"max_limit":5,"reset_duration":"0h"}]}`,
		"rate limit": `{"name":"bad-rate","rate_limit":{"token_max_limit":10,"token_reset_duration":"0h"}}`,
	} {
		ctx := create(body)
		require.Contains(t, string(ctx.Response.Body()), "(must be a positive duration or 'never')", name)
	}
}

// Only records of types that hold people take a content-logging decision; null clears one on any type.
func TestEntityContentLoggingNeedsAPeopleHoldingType(t *testing.T) {
	handler, _, _ := newEntityLinkHandler(t)
	handler.manager = pricingOverrideTestGovernanceManager{}
	send := func(route fasthttp.RequestHandler, entityType, id, body string) int {
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("entity_type", entityType)
		ctx.SetUserValue("entity_id", id)
		route(ctx)
		return ctx.Response.StatusCode()
	}
	for _, value := range []string{"true", "false"} {
		body := `{"name":"n-` + value + `","disable_content_logging":` + value + `}`
		require.Equal(t, fasthttp.StatusCreated, send(handler.createEntity, "region", "", body))
		require.Equal(t, fasthttp.StatusBadRequest, send(handler.createEntity, "area", "", body))
		require.Equal(t, fasthttp.StatusBadRequest, send(handler.updateEntity, "area", "eu", `{"disable_content_logging":`+value+`}`))
	}
	require.Equal(t, fasthttp.StatusOK, send(handler.updateEntity, "area", "eu", `{"disable_content_logging":null}`))
}

// A record lists only the parents the caller sees, and editing it leaves the link to a hidden parent
// in place.
func TestEntityParentsLeaveOutHiddenRecords(t *testing.T) {
	handler, _, store := newEntityLinkHandler(t)
	handler.manager = pricingOverrideTestGovernanceManager{}
	background := context.Background()
	require.NoError(t, store.CreateEntity(background, &configstoreTables.TableEntity{EntityType: "area", ID: "global", Name: "Global"}))
	for _, parent := range []string{"eu", "global"} {
		require.NoError(t, store.UpsertEntityLink(background, &configstoreTables.TableEntityLink{ChildType: "region", ChildID: "emea", ParentType: "area", ParentID: parent}))
	}
	handler.configStore = scopedEntityStore{ConfigStore: store, hidden: map[string]bool{"global": true}}
	call := func(route fasthttp.RequestHandler, body string) []entityParent {
		ctx := newTestRequestCtx(body)
		ctx.SetUserValue("entity_type", "region")
		ctx.SetUserValue("entity_id", "emea")
		route(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.NotContains(t, string(ctx.Response.Body()), "global")
		var answer struct {
			Entity struct {
				Parents []entityParent `json:"parents"`
			} `json:"entity"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &answer))
		return answer.Entity.Parents
	}
	want := []entityParent{{EntityType: "area", ID: "eu", Name: "EU", IsPrimary: true}}
	require.Equal(t, want, call(handler.getEntity, ""))
	call(handler.updateEntity, `{"name":"Europe and more"}`)
	require.Equal(t, want, call(handler.getEntity, ""))

	links, err := store.GetEntityLinks(background, configstore.EntityLinksQueryParams{ChildType: "region", ChildID: "emea"})
	require.NoError(t, err)
	require.Len(t, links, 2)
}
