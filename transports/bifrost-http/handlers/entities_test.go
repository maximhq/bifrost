package handlers

import (
	"context"
	"errors"
	"github.com/maximhq/bifrost/framework/livestore"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// entityLinkReloadManager counts link reloads and fails them when told to.
type entityLinkReloadManager struct {
	GovernanceManager
	reloads int
	fail    error
}

// ReloadEntity records the reload, which re-reads the record's links, and returns the configured failure.
func (m *entityLinkReloadManager) ReloadEntity(context.Context, string, string, ...livestore.RefreshOption) (*configstoreTables.TableEntity, error) {
	m.reloads++
	return nil, m.fail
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
