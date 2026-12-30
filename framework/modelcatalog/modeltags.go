package modelcatalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// Operator-assigned model tags live in the live store's ModelTags collection (one record per
// tagged config_models row), not in the catalog: the catalog only reads them to enrich its model
// listings. A tag write is followed by a refresh of that kind, which publishes the whole listing
// at once, so a reader sees either every tag of a write or none of it, and a failed refresh keeps
// the records memory already holds.

// tagStore is the live store the model tags are read from: the gateway's, or the one a test
// catalog owns. Nil on a catalog built without either.
func (mc *ModelCatalog) tagStore() *livestore.Store {
	if mc == nil {
		return nil
	}
	if mc.store != nil {
		return mc.store
	}
	return mc.ownedStore
}

// RefreshModelTags re-reads every tagged model from the config store into the live store. Tag
// writes call it once the transaction has committed, and ReloadFromDB calls it on peers. Without
// a config store there are no tags, so it is a no-op.
func (mc *ModelCatalog) RefreshModelTags(ctx context.Context) error {
	store := mc.tagStore()
	if store == nil || mc.configStore == nil {
		return nil
	}
	if err := store.RefreshKind(ctx, livestore.KindModelTag); err != nil {
		return fmt.Errorf("failed to refresh model tags: %w", err)
	}
	return nil
}

// GetModelTags returns the operator-assigned tags of a model, or nil when it has none. The
// returned slice is a copy owned by the caller.
func (mc *ModelCatalog) GetModelTags(provider schemas.ModelProvider, model string) []string {
	rec := mc.modelTagRecord(provider, model)
	if rec == nil {
		return nil
	}
	return slices.Clone(rec.Tags)
}

// modelTagRecord is the shared record holding a model's tags, or nil. Records are never changed
// after they are published, so a caller may read it in place.
func (mc *ModelCatalog) modelTagRecord(provider schemas.ModelProvider, model string) *registry.ModelTag {
	store := mc.tagStore()
	if store == nil {
		return nil
	}
	rec, ok := store.Collections.ModelTags.GetBy(registry.ModelTagByName, registry.ModelTagKey(string(provider), model))
	if !ok {
		return nil
	}
	return rec
}

// ApplyModelTags sets model.Tags from the stored tags, looking the model up by the name in its
// "provider/model" ID and then by its alias. Tags are owned by the gateway: whatever the field
// held before (for example something decoded from an upstream list-models body) is replaced.
func (mc *ModelCatalog) ApplyModelTags(model *schemas.Model) {
	if model == nil {
		return
	}
	provider, name := schemas.ParseModelString(model.ID, "")
	model.Tags = mc.ModelTagsFor(provider, name, model.Alias)
}

// HasModelTags reports whether any model carries tags, so a listing with none configured can skip
// the per-model lookup entirely.
func (mc *ModelCatalog) HasModelTags() bool {
	store := mc.tagStore()
	if store == nil {
		return false
	}
	found := false
	store.Collections.ModelTags.Range(func(*registry.ModelTag) bool {
		found = true
		return false
	})
	return found
}

// ModelTagsFor returns the tags of a model already split into provider and name, falling back to
// its alias when the name has none, as a caller-owned copy (nil when untagged). Callers that have
// parsed the model ID already use this to avoid parsing it again.
func (mc *ModelCatalog) ModelTagsFor(provider schemas.ModelProvider, name string, alias *string) []string {
	tags := mc.GetModelTags(provider, name)
	if tags == nil && alias != nil {
		tags = mc.GetModelTags(provider, *alias)
	}
	return tags
}

// ModelHasAllTags reports whether the model carries every tag in want, without copying the stored
// slice: the published record is immutable, so reading it in place is safe.
func (mc *ModelCatalog) ModelHasAllTags(provider schemas.ModelProvider, model string, want []string) bool {
	rec := mc.modelTagRecord(provider, model)
	if rec == nil {
		return len(want) == 0
	}
	return tables.HasAllTags(rec.Tags, want)
}

// NewTestCatalogOnStore is NewTestCatalog reading its model tags from live, the live store of a
// gateway under test, so tests in other packages can serve tags the way a catalog from Init does
// without Init's pricing sync over the network. configStore, which may be nil, backs
// RefreshModelTags.
func NewTestCatalogOnStore(live *livestore.Store, configStore configstore.ConfigStore) (*ModelCatalog, error) {
	mc, err := NewTestCatalog(nil)
	if err != nil {
		return nil, err
	}
	mc.store = live
	mc.configStore = configStore
	return mc, nil
}
