package registry

import (
	"cmp"
	"maps"
	"slices"
	"time"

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
	Teams        []*Team
	Customers    []*Customer
	Budgets      []*Budget
	RateLimits   []*RateLimit
	ModelConfigs []*ModelConfig
	Limits       []*Limit // what global model configs and providers are held to
	// PricingOverrides are the pricing overrides governance lists.
	PricingOverrides []*PricingOverride
	Plugins          []*Plugin
}

// FromConfig builds the records config.json declares, for a gateway without a config store: a
// settings-only provider record for each provider in.Providers holds, a key record for each of its keys, ordered by the key's position in
// config.json, the governance records, and a record for each plugin. Governance is joined the way such a gateway has always joined
// it: a key's, provider config's and customer's budgets are the ones nested under it; a team's are
// those nested under it and the listed budgets naming it; a model config's are those nested under
// it, or else the listed budgets naming it. Global model configs, and the budget and rate limit governance gives a
// provider, are one limit with windows per provider and model (globalLimits). A holder's rate limit is the one its rate_limit_id
// names, listed or nested under it. A listed budget or rate limit replaces a nested one with the
// same ID, and a listed one nothing holds is still loaded, with no holder. Providers come in name
// order.
func FromConfig(in FileInput) *FileRecords {
	g := &FileRecords{}
	governanceRecords(g, in.Governance)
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
		g.Providers = append(g.Providers, &Provider{Name: name, Config: cfg})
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

// globalLimits collects what config.json gives each place whose limits have windows.
type globalLimits struct {
	ids     map[tables.LimitPlace]string
	sources map[tables.LimitPlace][]tables.V2LimitSource
}

// records returns the limit of each place, by the rules the database's rows were converted by: a place's sources are
// merged, the first place in LimitPlace's order keeps a rate limit several name, and one without a cap is no limit.
func (l globalLimits) records(now time.Time) []*Limit {
	var out []*Limit
	taken := make(map[string]tables.LimitPlace)
	for _, place := range slices.SortedFunc(maps.Keys(l.sources), tables.LimitPlace.Compare) {
		sources := l.sources[place]
		for i := range sources {
			if r := sources[i].RateLimit; r != nil {
				if keeper, named := taken[r.ID]; named && keeper != place {
					sources[i].RateLimit = nil
				}
				taken[r.ID] = cmp.Or(taken[r.ID], place)
			}
		}
		config := tables.LimitFromV2(sources...)
		if len(config.Windows) == 0 {
			continue
		}
		rec := &Limit{TableLimit: tables.TableLimit{ID: l.ids[place], Scope: place.Scope, Model: place.Model, CalendarAligned: config.CalendarAligned,
			ExcludeCachedReadTokens: config.ExcludeCachedReadTokens, CreatedAt: now, UpdatedAt: now}}
		if place.Provider != "" {
			rec.Provider = &place.Provider
		}
		if place.ScopeID != "" {
			rec.ScopeID = &place.ScopeID
		}
		raised, stated := make(map[string]*tables.TableLimitOverride), make(map[string]*tables.TableLimitCounter)
		// use adds what the file says was used to the period's counter: the most one of its caps states.
		use := func(period *string, last time.Time, cost float64, tokens, requests int64) {
			if cost <= 0 && tokens <= 0 && requests <= 0 {
				return
			}
			c := stated[cmp.Or(deref(period), tables.ResetDurationNever)]
			if c == nil {
				last = cmp.Or(last, now)
				c = &tables.TableLimitCounter{WindowStart: &last}
				stated[cmp.Or(deref(period), tables.ResetDurationNever)] = c
			}
			c.Cost, c.Tokens, c.Requests = max(c.Cost, cost), max(c.Tokens, tokens), max(c.Requests, requests)
		}
		for _, source := range sources {
			if r := source.RateLimit; r != nil {
				if r.TokenMaxLimit != nil {
					use(r.TokenResetDuration, r.TokenLastReset, 0, r.TokenCurrentUsage, 0)
				}
				if r.RequestMaxLimit != nil {
					use(r.RequestResetDuration, r.RequestLastReset, 0, 0, r.RequestCurrentUsage)
				}
			}
			for _, b := range source.Budgets {
				use(&b.ResetDuration, b.LastReset, b.CurrentUsage, 0, 0)
				if b.OverrideMode != "" {
					raised[b.ID] = &tables.TableLimitOverride{WindowID: b.ID, Amount: b.OverrideAmount, Mode: b.OverrideMode, CyclesTotal: b.OverrideCyclesTotal, AnchorReset: b.OverrideAnchorReset}
				}
			}
		}
		for i, w := range config.Windows {
			id := cmp.Or(w.ID, tables.DerivedWindowID(rec.ID, w.Reset))
			rec.Windows = append(rec.Windows, LimitWindow{ParsedResetPeriod: tables.ResetLength(w.Reset), Override: raised[id], Stated: stated[w.Reset], TableLimitWindow: tables.TableLimitWindow{
				ID: id, LimitID: rec.ID, ResetPeriod: w.Reset, ResetConfig: w.ResetConfig, MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests,
				CreatedAt: now.Add(time.Duration(i) * time.Microsecond)}})
		}
		out = append(out, rec)
	}
	return out
}

// governanceRecords adds cfg's governance records to g, joined as FromConfig describes.
func governanceRecords(g *FileRecords, cfg *configstore.GovernanceConfig) {
	if cfg == nil {
		return
	}
	listedBudgets := make(map[string]tables.TableBudget, len(cfg.Budgets))
	for _, b := range cfg.Budgets {
		listedBudgets[b.ID] = b
	}
	listedRateLimits := make(map[string]tables.TableRateLimit, len(cfg.RateLimits))
	for _, r := range cfg.RateLimits {
		listedRateLimits[r.ID] = r
	}
	// The budgets and rate limits of global limits are no records, whoever else names them.
	inLimits := struct{ budgets, rateLimits map[string]bool }{map[string]bool{}, map[string]bool{}}
	global := globalLimits{ids: map[tables.LimitPlace]string{}, sources: map[tables.LimitPlace][]tables.V2LimitSource{}}
	source := func(aligned bool, budgets []tables.TableBudget, rateLimitID *string, nested *tables.TableRateLimit) tables.V2LimitSource {
		out := tables.V2LimitSource{CalendarAligned: aligned}
		for _, b := range budgets {
			if listed, ok := listedBudgets[b.ID]; ok {
				b = listed
			}
			inLimits.budgets[b.ID] = true
			out.Budgets = append(out.Budgets, b)
		}
		if id := deref(rateLimitID); id != "" {
			if listed, ok := listedRateLimits[id]; ok {
				nested = &listed
			}
			if nested != nil && nested.ID == id {
				inLimits.rateLimits[id], out.RateLimit = true, nested
			}
		}
		return out
	}
	budgetsOf := func(mc *tables.TableModelConfig) []tables.TableBudget {
		if len(mc.Budgets) > 0 {
			return mc.Budgets
		}
		var named []tables.TableBudget
		for _, b := range cfg.Budgets {
			if deref(b.ModelConfigID) == mc.ID {
				named = append(named, b)
			}
		}
		return named
	}
	for i := range cfg.ModelConfigs {
		mc := &cfg.ModelConfigs[i]
		if !configstore.ModelConfigsAreLimits(mc.Scope) {
			continue
		}
		place := tables.LimitPlace{Scope: cmp.Or(mc.Scope, tables.ModelConfigScopeGlobal), ScopeID: deref(mc.ScopeID), Provider: deref(mc.Provider), Model: mc.ModelName}
		held := source(mc.CalendarAligned, budgetsOf(mc), mc.RateLimitID, mc.RateLimit)
		if global.sources[place] == nil || mc.ID > global.ids[place] { // the higher ID answers for a place two configs have
			global.ids[place], global.sources[place] = mc.ID, []tables.V2LimitSource{held}
		}
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		var budgets []tables.TableBudget
		if id := deref(p.BudgetID); id != "" {
			if b, ok := listedBudgets[id]; ok {
				budgets = append(budgets, b)
			} else if p.Budget != nil && p.Budget.ID == id {
				budgets = append(budgets, *p.Budget)
			}
		}
		place := tables.LimitPlace{Scope: tables.ModelConfigScopeGlobal, Provider: p.Name, Model: tables.ModelConfigAllModels}
		if global.sources[place] == nil {
			global.ids[place] = place.DerivedLimitID()
		}
		global.sources[place] = append(global.sources[place], source(false, budgets, p.RateLimitID, p.RateLimit))
	}
	g.Limits = global.records(time.Now().UTC())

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
			if inLimits.budgets[b.ID] {
				continue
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
		case id != nil && *id != "" && !inLimits.rateLimits[*id]:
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

	for i := range cfg.Customers {
		c := &cfg.Customers[i]
		rec := &Customer{ID: c.ID, Name: c.Name, CalendarAligned: c.CalendarAligned}
		rec.BudgetIDs = holdBudgets(c.Budgets, c.CalendarAligned, func(b *Budget) { b.CustomerID = &c.ID })
		rec.RateLimitID = holdRateLimit(c.RateLimitID, c.RateLimit, c.CalendarAligned, func(r *RateLimit) { r.CustomerID = c.ID })
		g.Customers = append(g.Customers, rec)
	}
	for i := range cfg.Teams {
		t := &cfg.Teams[i]
		nested := append([]tables.TableBudget(nil), t.Budgets...)
		seen := make(map[string]bool, len(nested))
		for _, b := range nested {
			seen[b.ID] = true
		}
		for _, b := range cfg.Budgets {
			if b.TeamID != nil && *b.TeamID == t.ID && !seen[b.ID] {
				nested = append(nested, b)
			}
		}
		rec := &Team{ID: t.ID, Name: t.Name, CustomerID: deref(t.CustomerID), CalendarAligned: t.CalendarAligned, DisableContentLogging: t.DisableContentLogging}
		rec.BudgetIDs = holdBudgets(nested, t.CalendarAligned, func(b *Budget) { b.TeamID = &t.ID })
		rec.RateLimitID = holdRateLimit(t.RateLimitID, t.RateLimit, t.CalendarAligned, func(r *RateLimit) { r.TeamID = t.ID })
		g.Teams = append(g.Teams, rec)
	}
	for i := range cfg.ModelConfigs {
		mc := &cfg.ModelConfigs[i]
		if configstore.ModelConfigsAreLimits(mc.Scope) {
			continue
		}
		ids := holdBudgets(budgetsOf(mc), mc.CalendarAligned, func(b *Budget) { b.ModelConfigID = &mc.ID })
		rec := ModelConfigFromTable(mc, ids)
		rec.RateLimitID = holdRateLimit(mc.RateLimitID, mc.RateLimit, mc.CalendarAligned, func(r *RateLimit) { r.ModelConfigID = mc.ID })
		g.ModelConfigs = append(g.ModelConfigs, rec)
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
		if _, held := budgets[b.ID]; !held && !inLimits.budgets[b.ID] {
			b.IsCalendarAligned = false
			budgets[b.ID] = &Budget{TableBudget: b}
		}
	}
	for _, r := range cfg.RateLimits {
		if _, held := rateLimits[r.ID]; !held && !inLimits.rateLimits[r.ID] {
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
}
