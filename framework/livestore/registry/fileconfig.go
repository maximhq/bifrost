package registry

import (
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// FileInput is what config.json declares for the live store, as lib assembles it for a gateway
// without a config store. Each domain that moves into the live store adds its part here.
type FileInput struct {
	Providers map[schemas.ModelProvider]configstore.ProviderConfig
	// ProviderKeys is each provider's keys in config.json order, keyed as Providers is.
	ProviderKeys map[schemas.ModelProvider][]schemas.Key
	Governance   *configstore.GovernanceConfig
	Plugins      []*schemas.PluginConfig // config.json's plugins, as loadPlugins merged them
}

// FileRecords holds the records a gateway without a config store loads, built from config.json.
type FileRecords struct {
	Providers    []*Provider    // settings only; keys are ProviderKeys
	ProviderKeys []*ProviderKey // each provider's keys, Order their position in config.json
	VirtualKeys  []*VirtualKey
	// EntityTypes are the built-in types and the ones config.json declares; Entities and EntityLinks
	// the records and links it declares, as GovernanceConfig.Records and RecordLinks carry them.
	EntityTypes  []*EntityType
	Entities     []*Entity
	EntityLinks  []*EntityLink
	Budgets      []*Budget
	RateLimits   []*RateLimit
	ModelConfigs []*ModelConfig
	// PricingOverrides are the pricing overrides governance lists.
	PricingOverrides []*PricingOverride
	Plugins          []*Plugin
}

// FromConfig builds the records config.json declares, for a gateway without a config store: a
// settings-only provider record for each provider in.Providers holds, naming the budget and rate
// limit governance gives it, a key record for each of its keys, ordered by the key's position in
// config.json, the governance records, and a record for each plugin. Governance is joined the way such a gateway has always joined
// it: a key's, provider config's and entity record's budgets are the ones nested under it (lib has
// already joined the listed budgets a record's owner pair names into its list); a model config's are
// those nested under it, or else the listed budgets naming it. A holder's rate limit is the one its rate_limit_id
// names, listed or nested under it. A listed budget or rate limit replaces a nested one with the
// same ID, and a listed one nothing holds is still loaded, with no holder. Providers come in name
// order.
func FromConfig(in FileInput) *FileRecords {
	g := &FileRecords{}
	providerBudget, providerRateLimit := governanceRecords(g, in.Governance)
	if in.Governance != nil {
		for i := range in.Governance.PricingOverrides {
			g.PricingOverrides = append(g.PricingOverrides, &PricingOverride{TablePricingOverride: in.Governance.PricingOverrides[i]})
		}
	}
	names := make([]schemas.ModelProvider, 0, len(in.Providers))
	for name := range in.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		cfg := in.Providers[name]
		g.Providers = append(g.Providers, &Provider{
			Name: name, Config: cfg,
			BudgetID: providerBudget[string(name)], RateLimitID: providerRateLimit[string(name)],
		})
		for i, key := range in.ProviderKeys[name] {
			g.ProviderKeys = append(g.ProviderKeys, &ProviderKey{Provider: name, Order: int64(i), Key: key})
		}
	}
	for i, p := range in.Plugins {
		if p != nil {
			g.Plugins = append(g.Plugins, PluginFromConfig(p, int64(i+1)))
		}
	}
	return g
}

// governanceRecords adds cfg's governance records to g, joined as FromConfig describes, and
// returns each provider's budget and rate limit IDs by provider name.
func governanceRecords(g *FileRecords, cfg *configstore.GovernanceConfig) (providerBudget, providerRateLimit map[string]string) {
	providerBudget, providerRateLimit = map[string]string{}, map[string]string{}
	if cfg == nil {
		// The built-in types exist with or without a governance section, as migrations create them
		// on a gateway with a config store.
		g.EntityTypes = fileEntityTypes(nil)
		return providerBudget, providerRateLimit
	}
	listedBudgets := make(map[string]tables.TableBudget, len(cfg.Budgets))
	for _, b := range cfg.Budgets {
		listedBudgets[b.ID] = b
	}
	listedRateLimits := make(map[string]tables.TableRateLimit, len(cfg.RateLimits))
	for _, r := range cfg.RateLimits {
		listedRateLimits[r.ID] = r
	}
	budgets := make(map[string]*Budget)
	rateLimits := make(map[string]*RateLimit)
	// holdBudgets records the budgets one holder holds, with the holder's calendar flag, and
	// returns their IDs.
	holdBudgets := func(nested []tables.TableBudget, calendar bool, set func(*Budget)) []string {
		ids := make([]string, 0, len(nested))
		for _, b := range nested {
			if listed, ok := listedBudgets[b.ID]; ok {
				b = listed
			}
			b.IsCalendarAligned = calendar
			rec := &Budget{TableBudget: b}
			set(rec)
			budgets[b.ID] = rec
			ids = append(ids, b.ID)
		}
		return ids
	}
	// holdRateLimit records the rate limit one holder names, nested or listed, and returns its ID.
	holdRateLimit := func(id *string, nested *tables.TableRateLimit, calendar bool, set func(*RateLimit)) string {
		var row tables.TableRateLimit
		switch {
		case id != nil && *id != "":
			listed, ok := listedRateLimits[*id]
			if !ok && (nested == nil || nested.ID != *id) {
				return *id
			}
			if ok {
				row = listed
			} else {
				row = *nested
			}
		default:
			return ""
		}
		row.IsCalendarAligned = calendar
		rec := &RateLimit{TableRateLimit: row}
		set(rec)
		rateLimits[row.ID] = rec
		return row.ID
	}

	g.EntityTypes = fileEntityTypes(cfg.EntityTypes)
	for i := range cfg.Records {
		e := &cfg.Records[i]
		key := EntityKey(e.EntityType, e.ID)
		rec := &Entity{Key: key, Type: e.EntityType, ID: e.ID, Name: e.Name, CalendarAligned: e.CalendarAligned, DisableContentLogging: e.DisableContentLogging}
		rec.BudgetIDs = holdBudgets(e.Budgets, e.CalendarAligned, func(b *Budget) {
			b.EntityKey, b.OwnerType, b.OwnerID = key, &e.EntityType, &e.ID
		})
		var rateLimitID *string
		if e.RateLimit != nil {
			rateLimitID = &e.RateLimit.ID
		}
		rec.RateLimitID = holdRateLimit(rateLimitID, e.RateLimit, e.CalendarAligned, func(r *RateLimit) {
			r.EntityKey, r.OwnerType, r.OwnerID = key, &e.EntityType, &e.ID
		})
		g.Entities = append(g.Entities, rec)
	}
	for i := range cfg.RecordLinks {
		l := &cfg.RecordLinks[i]
		g.EntityLinks = append(g.EntityLinks, &EntityLink{ID: NumericID(uint(i + 1)), ChildType: l.ChildType, ChildID: l.ChildID,
			ParentType: l.ParentType, ParentID: l.ParentID, Primary: l.IsPrimary})
	}
	for i := range cfg.ModelConfigs {
		mc := &cfg.ModelConfigs[i]
		nested := mc.Budgets
		if len(nested) == 0 {
			for _, b := range cfg.Budgets {
				if b.ModelConfigID != nil && *b.ModelConfigID == mc.ID {
					nested = append(nested, b)
				}
			}
		}
		ids := holdBudgets(nested, mc.CalendarAligned, func(b *Budget) { b.ModelConfigID = &mc.ID })
		rec := ModelConfigFromTable(mc, ids)
		rec.RateLimitID = holdRateLimit(mc.RateLimitID, mc.RateLimit, mc.CalendarAligned, func(r *RateLimit) { r.ModelConfigID = mc.ID })
		g.ModelConfigs = append(g.ModelConfigs, rec)
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.BudgetID != nil && *p.BudgetID != "" {
			var nested []tables.TableBudget
			if b, ok := listedBudgets[*p.BudgetID]; ok {
				nested = append(nested, b)
			} else if p.Budget != nil && p.Budget.ID == *p.BudgetID {
				nested = append(nested, *p.Budget)
			}
			holdBudgets(nested, false, func(b *Budget) { b.Provider = p.Name })
			providerBudget[p.Name] = *p.BudgetID
		}
		if id := holdRateLimit(p.RateLimitID, p.RateLimit, false, func(r *RateLimit) { r.Provider = p.Name }); id != "" {
			providerRateLimit[p.Name] = id
		}
	}
	for i := range cfg.VirtualKeys {
		vk := cfg.VirtualKeys[i]
		keyID := vk.ID
		ids := holdBudgets(vk.Budgets, vk.CalendarAligned, func(b *Budget) { b.VirtualKeyID = &keyID; b.KeyID = keyID })
		rateLimitID := holdRateLimit(vk.RateLimitID, vk.RateLimit, vk.CalendarAligned, func(r *RateLimit) { r.KeyID = keyID })
		configs := make([]tables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
		for j := range vk.ProviderConfigs {
			pc := vk.ProviderConfigs[j]
			configID := pc.ID
			pcIDs := holdBudgets(pc.Budgets, vk.CalendarAligned, func(b *Budget) { b.ProviderConfigID = &configID; b.KeyID = keyID })
			pc.Budgets = make([]tables.TableBudget, 0, len(pcIDs))
			for _, id := range pcIDs {
				pc.Budgets = append(pc.Budgets, tables.TableBudget{ID: id})
			}
			if id := holdRateLimit(pc.RateLimitID, pc.RateLimit, vk.CalendarAligned, func(r *RateLimit) { r.KeyID = keyID }); id != "" {
				pc.RateLimitID = &id
			}
			configs[j] = pc
		}
		vk.ProviderConfigs = configs
		rec := VirtualKeyFromTable(&vk, ids, nil)
		rec.RateLimitID = rateLimitID
		g.VirtualKeys = append(g.VirtualKeys, rec)
	}
	// Every listed limit is loaded, as every listed limit always has been: the ones no holder above
	// takes come with no holder and the calendar flag off.
	for _, b := range cfg.Budgets {
		if _, held := budgets[b.ID]; !held {
			b.IsCalendarAligned = false
			budgets[b.ID] = &Budget{TableBudget: b}
		}
	}
	for _, r := range cfg.RateLimits {
		if _, held := rateLimits[r.ID]; !held {
			r.IsCalendarAligned = false
			rateLimits[r.ID] = &RateLimit{TableRateLimit: r}
		}
	}
	for _, b := range budgets {
		g.Budgets = append(g.Budgets, b)
	}
	for _, r := range rateLimits {
		g.RateLimits = append(g.RateLimits, r)
	}
	return providerBudget, providerRateLimit
}

// fileEntityTypes is the built-in types with the ones config.json declares laid over them: a declared
// built-in keeps its built-in mark, and a declared type without a position goes last.
func fileEntityTypes(declared []configstore.EntityTypeConfig) []*EntityType {
	types := []*EntityType{
		{Slug: tables.EntityTypeTeam, Name: "Team", Attachment: tables.EntityAttachmentUsers, BuiltIn: true},
		{Slug: tables.EntityTypeCustomer, Name: "Customer", Attachment: tables.EntityAttachmentEntities, MemberTypes: []string{tables.EntityTypeTeam}, BuiltIn: true, DisplayOrder: 100},
	}
	for _, d := range declared {
		idx := slices.IndexFunc(types, func(t *EntityType) bool { return t.Slug == d.Slug })
		t := &EntityType{Slug: d.Slug, DisplayOrder: len(types) * 100}
		if idx >= 0 {
			t = types[idx]
		} else {
			types = append(types, t)
		}
		t.Name, t.Attachment, t.MemberTypes = d.Name, d.Attachment, slices.Clone(d.MemberTypes)
		if d.DisplayOrder != nil {
			t.DisplayOrder = *d.DisplayOrder
		}
	}
	return types
}
