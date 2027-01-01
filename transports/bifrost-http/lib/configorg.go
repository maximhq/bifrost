package lib

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"gorm.io/gorm"
)

// config.json declares the organization in governance.entity_types and governance.entities, and a
// key names its owner with owner {type, id}. These helpers validate those declarations and turn them
// into what is stored: entity types, records, links, and owner pairs.

// EntityTypeEnsurer registers the entity type a slug names, inside tx, when it is a built-in type the
// build ships and it is missing. It does nothing for any other type.
type EntityTypeEnsurer func(ctx context.Context, tx *gorm.DB, entityType string) error

var (
	entityTypeEnsurerMu sync.RWMutex
	entityTypeEnsurer   EntityTypeEnsurer
)

// RegisterConfigEntityTypes makes the config.json sync read entity types beyond team and customer, for
// a build that has them. Without it a file's other types are skipped with a warning and what the
// database holds of them is left alone. nil unregisters. Register before LoadConfig.
func RegisterConfigEntityTypes(ensure EntityTypeEnsurer) {
	entityTypeEnsurerMu.Lock()
	defer entityTypeEnsurerMu.Unlock()
	entityTypeEnsurer = ensure
}

// registeredEntityTypeEnsurer returns the registered ensurer, or nil.
func registeredEntityTypeEnsurer() EntityTypeEnsurer {
	entityTypeEnsurerMu.RLock()
	defer entityTypeEnsurerMu.RUnlock()
	return entityTypeEnsurer
}

// configReadsEntityType reports whether this build syncs records of the type from config.json.
func configReadsEntityType(entityType string) bool {
	switch entityType {
	case schemas.EntityTypeTeam, schemas.EntityTypeCustomer:
		return true
	}
	return registeredEntityTypeEnsurer() != nil
}

// ensureRecordType registers the record's type when it is a built-in type that is missing. Any other
// type must already exist, or be declared in entity_types.
func ensureRecordType(ctx context.Context, tx *gorm.DB, entityType string) error {
	switch entityType {
	case schemas.EntityTypeTeam, schemas.EntityTypeCustomer:
		return configstoreTables.EnsureBuiltInEntityTypes(tx.WithContext(ctx), entityType)
	}
	if ensure := registeredEntityTypeEnsurer(); ensure != nil {
		return ensure(ctx, tx.WithContext(ctx), entityType)
	}
	return nil
}

// dropUnreadEntityTypes removes, with one warning per type, the types this build does not read from
// config.json: their declarations, their records, the links the remaining records name to them, the
// listed limits they own, and their ownership of virtual keys.
func dropUnreadEntityTypes(gov *configstore.GovernanceConfig, warn func(string, ...any)) {
	if gov == nil || registeredEntityTypeEnsurer() != nil {
		return
	}
	warned := map[string]bool{}
	unread := func(entityType string) bool {
		// A missing type is reported by validateEntityConfigs.
		if entityType == "" || configReadsEntityType(entityType) {
			return false
		}
		if !warned[entityType] {
			warned[entityType] = true
			warn("config.json uses entity type %q, which this build does not have: only teams and customers are read, so it is skipped", entityType)
		}
		return true
	}
	gov.EntityTypes = slices.DeleteFunc(gov.EntityTypes, func(t configstore.EntityTypeConfig) bool { return unread(t.Slug) })
	for i := range gov.EntityTypes {
		gov.EntityTypes[i].MemberTypes = slices.DeleteFunc(gov.EntityTypes[i].MemberTypes, unread)
	}
	gov.Entities = slices.DeleteFunc(gov.Entities, func(e configstore.EntityConfig) bool { return unread(e.Type) })
	for i := range gov.Entities {
		gov.Entities[i].Parents = slices.DeleteFunc(gov.Entities[i].Parents, func(p configstore.EntityParentConfig) bool { return unread(p.Type) })
	}
	unreadOwner := func(ownerType *string) bool {
		return ownerType != nil && configstoreTables.IsEntityOwnerType(*ownerType) && unread(*ownerType)
	}
	gov.Budgets = slices.DeleteFunc(gov.Budgets, func(b configstoreTables.TableBudget) bool { return unreadOwner(b.OwnerType) })
	gov.RateLimits = slices.DeleteFunc(gov.RateLimits, func(r configstoreTables.TableRateLimit) bool { return unreadOwner(r.OwnerType) })
	for i := range gov.VirtualKeys {
		if unreadOwner(gov.VirtualKeys[i].OwnerType) {
			gov.VirtualKeys[i].OwnerType, gov.VirtualKeys[i].OwnerID = nil, nil
		}
	}
}

// translateConfigOwners turns the owner {type, id} of config.json keys into the owner pair the store
// keeps, and gives a record that names no rate limit the governance.rate_limits row naming it as owner,
// in place, so every mode loads the same holder.
func translateConfigOwners(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if vk.Owner != nil && vk.Owner.Type != "" && vk.Owner.ID != "" {
			ownerType, ownerID := vk.Owner.Type, vk.Owner.ID
			vk.OwnerType, vk.OwnerID = &ownerType, &ownerID
		}
		vk.Owner = nil
	}
	ownedRateLimit := map[string]string{}
	for _, rl := range gov.RateLimits {
		if rl.OwnerType != nil && rl.OwnerID != nil && rl.ID != "" {
			key := *rl.OwnerType + ":" + *rl.OwnerID
			if _, taken := ownedRateLimit[key]; !taken {
				ownedRateLimit[key] = rl.ID
			}
		}
	}
	for i := range gov.Entities {
		e := &gov.Entities[i]
		if e.RateLimitRef() != nil {
			continue
		}
		if id, ok := ownedRateLimit[e.Key()]; ok {
			e.RateLimitID = &id
		}
	}
}

// validateEntityConfigs drops, with a warning, the declarations config.json cannot apply: a type
// without a slug or attachment, a record without a type or name, a record declared twice, and a parent
// without a type or id. An inline budget belongs to one record: a budget id two records declare stays
// with the first, in file order.
func validateEntityConfigs(gov *configstore.GovernanceConfig, warn func(string, ...any)) {
	if gov == nil {
		return
	}
	types := gov.EntityTypes[:0]
	seenTypes := map[string]bool{}
	for _, t := range gov.EntityTypes {
		switch {
		case configstoreTables.ValidateEntityTypeSlug(t.Slug) != nil:
			warn("config.json declares entity type %q, which is not a valid slug: skipped", t.Slug)
		case t.Attachment != configstoreTables.EntityAttachmentUsers && t.Attachment != configstoreTables.EntityAttachmentEntities:
			warn("config.json declares entity type %q with attachment %q; it must be users or entities: skipped", t.Slug, t.Attachment)
		case t.Attachment == configstoreTables.EntityAttachmentUsers && len(t.MemberTypes) > 0:
			warn("config.json declares entity type %q, which takes users, with member types: skipped", t.Slug)
		case seenTypes[t.Slug]:
			warn("config.json declares entity type %q twice: the second is skipped", t.Slug)
		case t.Name == "":
			warn("config.json declares entity type %q without a name: skipped", t.Slug)
		default:
			seenTypes[t.Slug] = true
			types = append(types, t)
		}
	}
	gov.EntityTypes = types

	records := gov.Entities[:0]
	seenRecords := map[string]bool{}
	budgetHolder := map[string]string{}
	for _, e := range gov.Entities {
		label := e.Type + " " + e.ID
		switch {
		case e.Type == "" || e.Name == "":
			warn("config.json declares a record without a type or name (%q %q): skipped", e.Type, e.ID)
			continue
		case e.ID != "" && seenRecords[e.Key()]:
			warn("config.json declares %s twice: the second is skipped", label)
			continue
		}
		if e.ID != "" {
			seenRecords[e.Key()] = true
		}
		parents := e.Parents[:0]
		for _, p := range e.Parents {
			if p.Type == "" || p.ID == "" {
				warn("config.json declares a parent without a type or id on %s: skipped", label)
				continue
			}
			parents = append(parents, p)
		}
		e.Parents = parents
		budgets := e.Budgets[:0]
		for _, b := range e.Budgets {
			if holder, taken := budgetHolder[b.ID]; taken && b.ID != "" {
				warn("budget %q is declared on both %s and %s; a budget has one owner, so %s keeps it", b.ID, holder, label, holder)
				continue
			}
			if b.ID != "" {
				budgetHolder[b.ID] = label
			}
			budgets = append(budgets, b)
		}
		if e.Budgets != nil {
			e.Budgets = budgets
		}
		records = append(records, e)
	}
	gov.Entities = records
}

// splitSharedRateLimits gives each record its own copy of a governance.rate_limits entry that something
// declared before it also names. A rate limit has one holder, so without a copy the others would be
// left with no limit.
func splitSharedRateLimits(gov *configstore.GovernanceConfig, warn func(string, ...any)) {
	if gov == nil {
		return
	}
	declared := make(map[string]configstoreTables.TableRateLimit, len(gov.RateLimits))
	for _, rl := range gov.RateLimits {
		declared[rl.ID] = rl
	}
	holderOf := map[string]string{}
	hold := func(id *string, holder string) {
		if id != nil && *id != "" && holderOf[*id] == "" {
			holderOf[*id] = holder
		}
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		hold(vk.RateLimitID, "virtual key "+vk.ID)
		for j := range vk.ProviderConfigs {
			hold(vk.ProviderConfigs[j].RateLimitID, "virtual key "+vk.ID)
		}
	}
	for i := range gov.ModelConfigs {
		hold(gov.ModelConfigs[i].RateLimitID, "model config "+gov.ModelConfigs[i].ID)
	}
	for i := range gov.Providers {
		hold(gov.Providers[i].RateLimitID, "provider "+gov.Providers[i].Name)
	}
	for i := range gov.Entities {
		e := &gov.Entities[i]
		ref := e.RateLimitRef()
		if ref == nil || *ref == "" {
			continue
		}
		holder, label := holderOf[*ref], e.Type+" "+e.ID
		if holder == "" {
			holderOf[*ref] = label
			continue
		}
		row, ok := declared[*ref]
		if e.RateLimit != nil {
			row, ok = *e.RateLimit, true
		}
		if !ok {
			continue
		}
		warn("rate limit %q is named by both %s and %s; a rate limit has one holder, so %s gets a copy of its own", *ref, holder, label, label)
		row.ID = configstoreTables.RateLimitCopyID(*ref, e.Type, e.ID)
		row.OwnerType, row.OwnerID = nil, nil
		e.RateLimitID, e.RateLimit = nil, &row
	}
}

// entitySectionPresent reports whether governance.entities has a section for the type. A present
// section, empty included, speaks for every record of its type; a missing one leaves the type alone.
// It is false for a type this build does not read.
func (cd *ConfigData) entitySectionPresent(entityType string) bool {
	if cd == nil || cd.Governance == nil || !configReadsEntityType(entityType) {
		return false
	}
	if cd.presentEntitySections != nil {
		return cd.presentEntitySections[entityType]
	}
	return slices.ContainsFunc(cd.Governance.Entities, func(e configstore.EntityConfig) bool { return e.Type == entityType })
}

// limitHolder names what holds a budget or a rate limit; the zero value is nothing.
type limitHolder struct{ kind, id string }

const (
	limitHolderVirtualKey  = "virtual_key"
	limitHolderModelConfig = "model_config"
	limitHolderProvider    = "provider"
)

// fileLimitHolders answers whether config.json speaks for the holder of a limit, so a record the file
// declares never takes a limit that belongs to something outside it.
type fileLimitHolders struct {
	data      *ConfigData
	forceFile bool
	// declared is keyed by kind and ID, as limitHolder is.
	declared map[limitHolder]bool
}

// newFileLimitHolders indexes the holders config.json declares. forceFile is source_of_truth
// config.json, where a holder missing from a present section is about to be deleted.
func newFileLimitHolders(data *ConfigData, forceFile bool) *fileLimitHolders {
	h := &fileLimitHolders{data: data, forceFile: forceFile, declared: map[limitHolder]bool{}}
	if data == nil || data.Governance == nil {
		return h
	}
	for _, e := range data.Governance.Entities {
		h.declared[limitHolder{e.Type, e.ID}] = true
	}
	for i := range data.Governance.VirtualKeys {
		h.declared[limitHolder{limitHolderVirtualKey, data.Governance.VirtualKeys[i].ID}] = true
	}
	for i := range data.Governance.ModelConfigs {
		h.declared[limitHolder{limitHolderModelConfig, data.Governance.ModelConfigs[i].ID}] = true
	}
	for i := range data.Governance.Providers {
		h.declared[limitHolder{limitHolderProvider, data.Governance.Providers[i].Name}] = true
	}
	return h
}

// speaksFor reports whether the file declares the holder, or lets go of it in this sync.
func (h *fileLimitHolders) speaksFor(holder limitHolder) bool {
	if h.declared[holder] {
		return true
	}
	if !h.forceFile {
		return false
	}
	switch holder.kind {
	case limitHolderVirtualKey:
		return h.data.governanceSectionPresent("virtual_keys")
	case limitHolderModelConfig:
		return h.data.governanceSectionPresent("model_configs")
	case limitHolderProvider:
		return h.data.governanceSectionPresent("providers")
	}
	return h.data.entitySectionPresent(holder.kind)
}

// refuses reports whether a record may not take a limit its current holder has, and says so. The sync
// goes on without the limit.
func (h *fileLimitHolders) refuses(limit, limitID string, holder limitHolder, entityType, id string) bool {
	if h == nil || holder == (limitHolder{}) || holder == (limitHolder{entityType, id}) || h.speaksFor(holder) {
		return false
	}
	logger.Warn("%s %q belongs to %s %q, which config.json does not declare, so %s %q does not take it: give the %s another id in config.json, or remove it from its owner first",
		limit, limitID, holder.kind, holder.id, entityType, id, limit)
	return true
}

// ownerPairHolder reads an owner pair as a holder, answering with the key for a provider config, or for
// a model config scoped to one.
func ownerPairHolder(tx *gorm.DB, ownerType, ownerID string) (limitHolder, error) {
	switch ownerType {
	case "provider_config":
		return firstLimitHolder(tx, limitHolderVirtualKey, &configstoreTables.TableVirtualKeyProviderConfig{}, "virtual_key_id", "id = ?", ownerID)
	case limitHolderModelConfig:
		return modelConfigHolder(tx, "id = ?", ownerID)
	}
	return limitHolder{ownerType, ownerID}, nil
}

// budgetHolderOf returns what holds a stored budget. A provider config, or a model config scoped to a
// key, answers with the key.
func budgetHolderOf(tx *gorm.DB, b *configstoreTables.TableBudget) (limitHolder, error) {
	switch {
	case b.OwnerType != nil && b.OwnerID != nil && *b.OwnerType != "" && *b.OwnerID != "":
		return ownerPairHolder(tx, *b.OwnerType, *b.OwnerID)
	case b.VirtualKeyID != nil:
		return limitHolder{limitHolderVirtualKey, *b.VirtualKeyID}, nil
	case b.ProviderConfigID != nil:
		return firstLimitHolder(tx, limitHolderVirtualKey, &configstoreTables.TableVirtualKeyProviderConfig{}, "virtual_key_id", "id = ?", *b.ProviderConfigID)
	case b.ModelConfigID != nil:
		return modelConfigHolder(tx, "id = ?", *b.ModelConfigID)
	}
	holder, err := modelConfigHolder(tx, "budget_id = ?", b.ID)
	if err != nil || holder != (limitHolder{}) {
		return holder, err
	}
	return firstLimitHolder(tx, limitHolderProvider, &configstoreTables.TableProvider{}, "name", "budget_id = ?", b.ID)
}

// rateLimitHolderOf returns what holds a stored rate limit: its owner pair, or the key, model config or
// provider whose row links it.
func rateLimitHolderOf(tx *gorm.DB, id string) (limitHolder, error) {
	var rows []configstoreTables.TableRateLimit
	if err := tx.Select("id", "owner_type", "owner_id").Where("id = ?", id).Limit(1).Find(&rows).Error; err != nil {
		return limitHolder{}, err
	}
	if len(rows) == 0 {
		return limitHolder{}, nil
	}
	if r := rows[0]; r.OwnerType != nil && r.OwnerID != nil && *r.OwnerType != "" && *r.OwnerID != "" {
		return ownerPairHolder(tx, *r.OwnerType, *r.OwnerID)
	}
	holder, err := firstLimitHolder(tx, limitHolderVirtualKey, &configstoreTables.TableVirtualKey{}, "id", "rate_limit_id = ?", id)
	if err != nil || holder != (limitHolder{}) {
		return holder, err
	}
	holder, err = firstLimitHolder(tx, limitHolderVirtualKey, &configstoreTables.TableVirtualKeyProviderConfig{}, "virtual_key_id", "rate_limit_id = ?", id)
	if err != nil || holder != (limitHolder{}) {
		return holder, err
	}
	holder, err = modelConfigHolder(tx, "rate_limit_id = ?", id)
	if err != nil || holder != (limitHolder{}) {
		return holder, err
	}
	return firstLimitHolder(tx, limitHolderProvider, &configstoreTables.TableProvider{}, "name", "rate_limit_id = ?", id)
}

// releaseBudgetFromHolder clears what ties a budget to a key, model config or provider, so deleting that
// holder leaves the budget, and its usage, with the record that takes it.
func releaseBudgetFromHolder(tx *gorm.DB, id string) error {
	if err := tx.Model(&configstoreTables.TableBudget{}).Where("id = ?", id).
		UpdateColumns(map[string]any{"virtual_key_id": nil, "provider_config_id": nil, "model_config_id": nil}).Error; err != nil {
		return err
	}
	for _, holder := range []any{&configstoreTables.TableModelConfig{}, &configstoreTables.TableProvider{}} {
		if err := tx.Model(holder).Where("budget_id = ?", id).UpdateColumn("budget_id", nil).Error; err != nil {
			return err
		}
	}
	return nil
}

// releaseRateLimitFromHolder does the same for a rate limit, which its holder links.
func releaseRateLimitFromHolder(tx *gorm.DB, id string) error {
	for _, holder := range []any{
		&configstoreTables.TableVirtualKey{}, &configstoreTables.TableVirtualKeyProviderConfig{},
		&configstoreTables.TableModelConfig{}, &configstoreTables.TableProvider{},
	} {
		if err := tx.Model(holder).Where("rate_limit_id = ?", id).UpdateColumn("rate_limit_id", nil).Error; err != nil {
			return err
		}
	}
	return nil
}

// firstLimitHolder reads one holder ID of a kind from a column of model's table.
func firstLimitHolder(tx *gorm.DB, kind string, model any, column, where string, arg any) (limitHolder, error) {
	var ids []string
	if err := tx.Model(model).Where(where, arg).Limit(1).Pluck(column, &ids).Error; err != nil {
		return limitHolder{}, err
	}
	if len(ids) == 0 || ids[0] == "" {
		return limitHolder{}, nil
	}
	return limitHolder{kind, ids[0]}, nil
}

// modelConfigHolder returns the key a model config holds limits for, or the model config itself.
func modelConfigHolder(tx *gorm.DB, where string, arg any) (limitHolder, error) {
	var rows []configstoreTables.TableModelConfig
	if err := tx.Select("id", "scope", "scope_id").Where(where, arg).Limit(1).Find(&rows).Error; err != nil {
		return limitHolder{}, err
	}
	if len(rows) == 0 {
		return limitHolder{}, nil
	}
	if rows[0].Scope == configstoreTables.ModelConfigScopeVirtualKey && rows[0].ScopeID != nil {
		return limitHolder{limitHolderVirtualKey, *rows[0].ScopeID}, nil
	}
	return limitHolder{limitHolderModelConfig, rows[0].ID}, nil
}

// clearRecordHash makes the next sync read the record's declaration again, whatever its hash says.
func clearRecordHash(tx *gorm.DB, entityType, id string) error {
	return tx.Model(&configstoreTables.TableEntity{}).Where("entity_type = ? AND id = ?", entityType, id).
		UpdateColumn("config_hash", "").Error
}

// recordOwnerOf returns the entity type of the record a budget names as its owner, or "".
func recordOwnerOf(b *configstoreTables.TableBudget) string {
	if b == nil || b.OwnerType == nil || b.OwnerID == nil || *b.OwnerID == "" || !configstoreTables.IsEntityOwnerType(*b.OwnerType) {
		return ""
	}
	return *b.OwnerType
}

// ownBudget makes a record the owner of a budget about to be written.
func ownBudget(b *configstoreTables.TableBudget, entityType, id string) {
	b.OwnerType, b.OwnerID = &entityType, &id
	b.VirtualKeyID, b.ProviderConfigID, b.ModelConfigID = nil, nil, nil
}

// recordInlineBudgets returns a record's inline budgets owned by the record. One without an id is
// skipped: it could never be matched to its stored row on the next load.
func recordInlineBudgets(record configstore.EntityConfig) []configstoreTables.TableBudget {
	out := make([]configstoreTables.TableBudget, 0, len(record.Budgets))
	for _, b := range record.Budgets {
		if b.ID == "" {
			logger.Warn("config.json declares an inline budget without an id on %s %s: it is skipped", record.Type, record.ID)
			continue
		}
		ownBudget(&b, record.Type, record.ID)
		out = append(out, b)
	}
	return out
}

// deleteDroppedRecordBudgets deletes the budgets a record holds that its declaration no longer names
// and the file does not keep elsewhere (listed in governance.budgets, or inline on another record).
func deleteDroppedRecordBudgets(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, record configstore.EntityConfig, inline []configstoreTables.TableBudget, listed map[string]bool) error {
	var held []string
	if err := tx.Model(&configstoreTables.TableBudget{}).Where("owner_type = ? AND owner_id = ?", record.Type, record.ID).
		Pluck("id", &held).Error; err != nil {
		return fmt.Errorf("failed to read the budgets of %s %s: %w", record.Type, record.ID, err)
	}
	declared := make(map[string]bool, len(inline))
	for _, b := range inline {
		declared[b.ID] = true
	}
	for _, id := range held {
		if declared[id] || listed[id] {
			continue
		}
		if err := store.DeleteBudget(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to delete stale budget %s of %s %s: %w", id, record.Type, record.ID, err)
		}
	}
	return nil
}

// saveEntityTypeConfigs writes the entity types config.json declares, creating new ones and updating
// the shape of existing ones; a type keeps its built-in mark and its creation time. A declaration
// that changes a stored type's attachment, drops a member type its links still use, or leaves the
// types inconsistent (a loop, a member type that does not exist) is refused with an error log and
// skipped, since applying it would break records already stored.
func saveEntityTypeConfigs(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, declared []configstore.EntityTypeConfig) error {
	if len(declared) == 0 {
		return nil
	}
	for _, d := range declared {
		if err := ensureRecordType(ctx, tx, d.Slug); err != nil {
			return fmt.Errorf("failed to register entity type %s: %w", d.Slug, err)
		}
	}
	stored, err := store.GetEntityTypes(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to read entity types: %w", err)
	}
	now := time.Now()
	next := slices.Clone(stored)
	var changed []configstoreTables.TableEntityType
	// Declarations may name each other as member types in any order, so each pass applies the ones
	// that leave the types consistent, until a pass applies none.
	pending := slices.Clone(declared)
	for len(pending) > 0 {
		var retry []configstore.EntityTypeConfig
		var lastErr error
		for _, d := range pending {
			idx := slices.IndexFunc(next, func(t configstoreTables.TableEntityType) bool { return t.Slug == d.Slug })
			row := configstoreTables.TableEntityType{Slug: d.Slug, CreatedAt: now, DisplayOrder: len(next) * 100}
			if idx >= 0 {
				row = next[idx]
				if row.Attachment != d.Attachment {
					logger.Error("config.json declares entity type %s with attachment %s, but it is stored with %s: the declaration is skipped. Change how a type attaches from the dashboard, which shows what moves.", d.Slug, d.Attachment, row.Attachment)
					continue
				}
				var dropped []string
				for _, m := range row.ParsedMemberTypes {
					if !slices.Contains(d.MemberTypes, m) {
						dropped = append(dropped, m)
					}
				}
				if len(dropped) > 0 {
					var links int64
					if err := tx.Model(&configstoreTables.TableEntityLink{}).Where("parent_type = ? AND child_type IN ?", d.Slug, dropped).Count(&links).Error; err != nil {
						return fmt.Errorf("failed to count the links of entity type %s: %w", d.Slug, err)
					}
					if links > 0 {
						logger.Error("config.json declares entity type %s without member types %v, which %d links still use: the declaration is skipped", d.Slug, dropped, links)
						continue
					}
				}
			}
			row.Name, row.Icon, row.Attachment, row.ParsedMemberTypes = d.Name, d.Icon, d.Attachment, slices.Clone(d.MemberTypes)
			if d.DisplayOrder != nil {
				row.DisplayOrder = *d.DisplayOrder
			}
			row.ConfigHash, row.UpdatedAt = d.ConfigHash, now
			trial := slices.Clone(next)
			if idx >= 0 {
				trial[idx] = row
			} else {
				trial = append(trial, row)
			}
			if err := entitygraph.ValidateTypes(entityTypeDefs(trial)); err != nil {
				retry, lastErr = append(retry, d), err
				continue
			}
			next = trial
			changed = append(changed, row)
		}
		if len(retry) == len(pending) {
			for _, d := range retry {
				logger.Error("config.json declares entity type %s in a shape the organization cannot take (%v): the declaration is skipped", d.Slug, lastErr)
			}
			break
		}
		pending = retry
	}
	for i := range changed {
		if err := store.UpsertEntityType(ctx, &changed[i], tx); err != nil {
			return fmt.Errorf("failed to save entity type %s: %w", changed[i].Slug, err)
		}
	}
	return nil
}

// entityTypeDefs reads stored types as the graph library's type definitions.
func entityTypeDefs(types []configstoreTables.TableEntityType) []entitygraph.TypeDef {
	defs := make([]entitygraph.TypeDef, 0, len(types))
	for _, t := range types {
		defs = append(defs, entitygraph.TypeDef{Slug: t.Slug, Attachment: t.Attachment, MemberTypes: t.ParsedMemberTypes, Order: t.DisplayOrder})
	}
	return defs
}

// saveEntityConfig writes a config.json record and the rate limit it holds. Inline budgets are written
// by the caller once the record exists, and parents once every record exists. A rate limit that belongs
// to something the file does not declare is left with it, and the record keeps the one it has.
func saveEntityConfig(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, e configstore.EntityConfig, holders *fileLimitHolders) error {
	// The type may have been deleted; declaring a record of a built-in type brings it back.
	if err := ensureRecordType(ctx, tx, e.Type); err != nil {
		return err
	}
	record := &configstoreTables.TableEntity{EntityType: e.Type, ID: e.ID, Name: e.Name, SourceID: e.SourceID,
		CalendarAligned: e.CalendarAligned, ParsedProfile: e.ParsedProfile, ParsedConfig: e.ParsedConfig,
		ParsedClaims: e.ParsedClaims, DisableContentLogging: e.DisableContentLogging, ConfigHash: e.ConfigHash}
	if err := saveRecord(ctx, store, tx, record); err != nil {
		return err
	}
	if ref := e.RateLimitRef(); ref != nil && *ref != "" {
		holder, err := rateLimitHolderOf(tx, *ref)
		if err != nil {
			return fmt.Errorf("failed to read who holds rate limit %s: %w", *ref, err)
		}
		if holders.refuses("rate limit", *ref, holder, e.Type, e.ID) {
			return clearRecordHash(tx, e.Type, e.ID)
		}
		if holder != (limitHolder{}) && holder != (limitHolder{e.Type, e.ID}) {
			if err := releaseRateLimitFromHolder(tx, *ref); err != nil {
				return fmt.Errorf("failed to release rate limit %s from %s %s: %w", *ref, holder.kind, holder.id, err)
			}
		}
	}
	rateLimitID, err := writeInlineRateLimit(ctx, store, tx, e.RateLimitID, e.RateLimit)
	if err != nil {
		return err
	}
	return setRateLimitOwner(tx, e.Type, e.ID, rateLimitID)
}

// saveRecord creates a record, or updates the stored one keeping when it was created and who created
// it.
func saveRecord(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, record *configstoreTables.TableEntity) error {
	now := time.Now()
	record.UpdatedAt = now
	existing, err := store.GetEntity(ctx, record.EntityType, record.ID, tx)
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		record.CreatedAt = now
		return store.CreateEntity(ctx, record, tx)
	case err != nil:
		return err
	}
	record.CreatedAt, record.CreatedByUserID = existing.CreatedAt, existing.CreatedByUserID
	return store.UpdateEntity(ctx, record, tx)
}

// setRecordParents makes the record's declared parents its links. A declared primary parent replaces
// the record's primary link of that type. A link the file declared before, or a primary one, is removed
// once no declaration names it. Parents attached elsewhere, or by an identity sync, are left alone.
func setRecordParents(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, e configstore.EntityConfig) error {
	links, err := store.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: e.Type, ChildID: e.ID}, tx)
	if err != nil {
		return err
	}
	declared := func(parentType, parentID string) bool {
		return slices.ContainsFunc(e.Parents, func(p configstore.EntityParentConfig) bool { return p.Type == parentType && p.ID == parentID })
	}
	for _, l := range links {
		fromFile := l.Source == configstoreTables.EntityLinkSourceConfig || l.IsPrimary && l.Source == configstoreTables.EntityLinkSourceManual
		if fromFile && !declared(l.ParentType, l.ParentID) {
			if err := store.DeleteEntityLink(ctx, e.Type, e.ID, l.ParentType, l.ParentID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return err
			}
		}
	}
	// Secondary parents first, so a type's primary parent is marked last and wins.
	ordered := slices.Clone(e.Parents)
	slices.SortStableFunc(ordered, func(a, b configstore.EntityParentConfig) int {
		switch {
		case a.Primary == b.Primary:
			return 0
		case b.Primary:
			return -1
		default:
			return 1
		}
	})
	for _, p := range ordered {
		if err := store.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{
			ChildType: e.Type, ChildID: e.ID, ParentType: p.Type, ParentID: p.ID,
			IsPrimary: p.Primary, Source: configstoreTables.EntityLinkSourceConfig, CreatedAt: time.Now(),
		}, tx); err != nil {
			return fmt.Errorf("parent %s %s: %w", p.Type, p.ID, err)
		}
	}
	return nil
}

// writeInlineRateLimit saves a rate limit config.json declares inline on a record, creating the row or
// updating its settings (usage stays with the row), and returns the id the record holds: the inline
// one's, or rateLimitID when nothing is inline. An inline rate limit without an id takes rateLimitID,
// or a new one.
func writeInlineRateLimit(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, rateLimitID *string, inline *configstoreTables.TableRateLimit) (*string, error) {
	if inline == nil {
		return rateLimitID, nil
	}
	row := *inline
	if row.ID == "" {
		if rateLimitID != nil && *rateLimitID != "" {
			row.ID = *rateLimitID
		} else {
			row.ID = uuid.NewString()
		}
	}
	var count int64
	if err := tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", row.ID).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		if err := store.UpdateRateLimit(ctx, &row, tx); err != nil {
			return nil, err
		}
	} else if err := store.CreateRateLimit(ctx, &row, tx); err != nil {
		return nil, err
	}
	return &row.ID, nil
}

// setRateLimitOwner makes a record the holder of the rate limit rateLimitID names, and lets go of any
// other rate limit it held; nil leaves it holding none.
func setRateLimitOwner(tx *gorm.DB, ownerType, ownerID string, rateLimitID *string) error {
	release := tx.Model(&configstoreTables.TableRateLimit{}).Where("owner_type = ? AND owner_id = ?", ownerType, ownerID)
	if rateLimitID != nil && *rateLimitID != "" {
		release = release.Where("id <> ?", *rateLimitID)
	}
	if err := release.UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
		return err
	}
	if rateLimitID == nil || *rateLimitID == "" {
		return nil
	}
	return tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *rateLimitID).
		UpdateColumns(map[string]any{"owner_type": ownerType, "owner_id": ownerID}).Error
}

// orgSnapshotFromConfigs builds the records and links the live store loads from the config-shaped
// records, for a deployment without a config store.
func orgSnapshotFromConfigs(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	rateLimits := map[string]*configstoreTables.TableRateLimit{}
	for i := range gov.RateLimits {
		rateLimits[gov.RateLimits[i].ID] = &gov.RateLimits[i]
	}
	records := make([]configstoreTables.TableEntity, 0, len(gov.Entities))
	var links []configstoreTables.TableEntityLink
	for _, e := range gov.Entities {
		record := configstoreTables.TableEntity{EntityType: e.Type, ID: e.ID, Name: e.Name, CalendarAligned: e.CalendarAligned,
			DisableContentLogging: e.DisableContentLogging, Budgets: e.Budgets}
		switch {
		case e.RateLimit != nil:
			record.RateLimit = e.RateLimit
		case e.RateLimitID != nil:
			record.RateLimit = rateLimits[*e.RateLimitID]
		}
		records = append(records, record)
		for _, p := range e.Parents {
			links = append(links, configstoreTables.TableEntityLink{ChildType: e.Type, ChildID: e.ID,
				ParentType: p.Type, ParentID: p.ID, IsPrimary: p.Primary})
		}
	}
	// Budgets declared in governance.budgets that name a record as owner join its list.
	for i := range gov.Budgets {
		b := gov.Budgets[i]
		if b.OwnerType == nil || b.OwnerID == nil {
			continue
		}
		for j := range records {
			if records[j].EntityType == *b.OwnerType && records[j].ID == *b.OwnerID {
				records[j].Budgets = append(records[j].Budgets, b)
			}
		}
	}
	gov.Records, gov.RecordLinks = records, links
}
