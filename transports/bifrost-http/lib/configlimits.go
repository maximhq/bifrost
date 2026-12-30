package lib

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// fileLimit is the limit config.json gives one place of an owner. ID is its model config's, or derived from the
// place when none is declared; a limit already stored at the place keeps its own. Config is its windows and
// switches by the rule the upgrade merges by (LimitFromV2). Rows are the entries it was made from, with
// Kind, V2ID, Link and the ConfigHash the sync gave the entry; the rest depends on the saved limit.
type fileLimit struct {
	configstoreTables.LimitPlace
	ID     string
	Config configstoreTables.LimitConfig
	Rows   []configstoreTables.TableLimitV2Row
	// Sources are what Config was merged from, the model config's first, for a save that adds caps the file does not state.
	Sources []configstoreTables.V2LimitSource
}

// fileLimitSet is what config.json says about the limits of model configs, providers and the owners limitOwners describes:
// Limits are those it declares, at most one a place, in the order of LimitPlace.Compare; keeps
// answers for what is stored and in none of them, and movedWindows for what is stored at another place.
type fileLimitSet struct {
	Limits []fileLimit

	section     func(string) bool                // whether the governance section has this key, even empty
	fileDecides bool                             // source_of_truth is config.json
	protected   map[string]bool                  // virtual keys that stay though the file leaves them out
	governed    func(scope, scopeID string) bool // owners whose limits an access profile replaces
	sources     map[fileLimitSourceKey]*fileLimitSource
	budgets     map[string]bool       // governance.budgets, by ID
	rateLimits  map[string]bool       // governance.rate_limits, by ID
	owners      map[ownerID]fileOwner // the owners of limitOwners there are

	// budgetPlaces and rateLimitPlaces are the place that has each budget and rate limit an entry names.
	budgetPlaces, rateLimitPlaces map[string]configstoreTables.LimitPlace
}

// fileLimitSourceKey names an entry that holds limits: its place, and the v2 link it holds them through.
type fileLimitSourceKey struct {
	configstoreTables.LimitPlace
	link string
}

// fileLimitSource is what the entries of one link say about one place. modelConfig is the governance.model_configs
// entry, nil when there is none. entry is whether the file has the provider, team or customer itself, and stated
// whether a virtual key's entry, or a budget that names the key, sets a cap here.
type fileLimitSource struct {
	aligned     bool
	rateLimitID string
	rateLimit   *configstoreTables.TableRateLimit // the one an entry states itself
	unnamed     []configstoreTables.TableBudget   // budgets without an ID, which nothing else can name
	modelConfig *configstoreTables.TableModelConfig
	storedID    string // the stored model config a budget of the file names, when the file does not have it
	entry       bool
	stated      bool
}

// fileLimitReader collects the entries of the file on the way to a fileLimitSet. Its rows are what an entry can name,
// the file's before the stored: budgets and rate limits by ID, the places of provider configs by number, and
// the names of the providers there are. budgetOwner is the entry that has each budget the file places.
type fileLimitReader struct {
	*fileLimitSet
	file, stored    *configstore.GovernanceConfig
	budgetRows      map[string]*configstoreTables.TableBudget
	rateLimitRows   map[string]*configstoreTables.TableRateLimit
	providerConfigs map[uint]configstoreTables.LimitPlace
	providers       map[string]bool
	budgetOwner     map[string]fileLimitSourceKey
	unmoved         func(b *configstoreTables.TableBudget, to configstoreTables.LimitPlace) bool
	warn, fail      func(string, ...any)
}

// declaredLimits works out the limit config.json declares at each place, from the governance section as version 2
// writes it. It reads configData after prepareGovernance and after the sync compared the entries with the
// database, which gives an entry without an ID the ID it is stored under, a virtual key tier's model config the
// stored one's, and every entry its hash; and before any write. stored is the database before that comparison: it
// supplies what an entry names and the file does not declare, the providers there are and the virtual key
// of a provider config's number. protected are the virtual keys the prune guard keeps, governed
// reports an owner whose limits an access profile replaces, which gets none here, and unmoved a row of
// governance.budgets that stays where it is stored though it names the limit at to (nil for none of either).
//
// What the entries mean:
//   - A key has its own budgets and those of governance.budgets that name it or its provider config, and one
//     rate limit: its model config's for that place, else its own. The model config also decides the
//     calendar.
//   - A model config's budget_ids is the whole list; without it, it has the budgets that name it. Its budget_id
//     and a provider config's model_budgets limit nothing.
//   - A provider's budget_id and rate_limit_id join the limit of its model config for every model.
//   - Of two model configs at one place the higher ID counts. A budget that entries of two places name goes to the one that
//     is written last, which fail is told, since the other then has one cap less than the file says. A rate limit goes to the
//     first place in the order of LimitPlace.Compare, with a warning.
//   - A limit on a provider that is not configured is left out with a warning, as it could refuse nothing.
//
// An entry that names a budget, rate limit or owner that does not exist is an error, but for three that fail is told of and
// that limit nothing: the model config of an owner there is none of, the budget of a provider config there is none of, and,
// when the file decides, the link to a budget or rate limit its section leaves out. That one does not exist then, stored or
// not, as a model config its section leaves out does not, but for a rate limit a key names.
func declaredLimits(configData *ConfigData, stored *configstore.GovernanceConfig, protected map[string]bool, governed func(scope, scopeID string) bool,
	unmoved func(b *configstoreTables.TableBudget, to configstoreTables.LimitPlace) bool, warn, fail func(string, ...any)) (*fileLimitSet, error) {
	if configData == nil || configData.Governance == nil || stored == nil {
		return nil, fmt.Errorf("working out the limits of config.json needs its governance section and the stored one")
	}
	r := &fileLimitReader{
		fileLimitSet: &fileLimitSet{
			section: configData.governanceSectionPresent, fileDecides: configData.isConfigJSONSourceOfTruth(),
			protected: protected, governed: governed, sources: map[fileLimitSourceKey]*fileLimitSource{},
			budgets: map[string]bool{}, rateLimits: map[string]bool{},
			owners: map[ownerID]fileOwner{},
		},
		file: configData.Governance, stored: stored, unmoved: unmoved, warn: warn, fail: fail,
		budgetRows: map[string]*configstoreTables.TableBudget{}, rateLimitRows: map[string]*configstoreTables.TableRateLimit{},
		providerConfigs: map[uint]configstoreTables.LimitPlace{}, providers: map[string]bool{},
		budgetOwner: map[string]fileLimitSourceKey{},
	}
	r.index()
	// In the order the sync writes them, since a later entry takes a budget from an earlier one. Both a key, which
	// shares its places with model configs, and governance.budgets can declare a key's budget: the key's entry is read
	// last when the file decides, and first when it does not.
	r.readProviders()
	r.readOwners(false)
	steps := []func() error{r.readModelConfigs, r.readBudgetOwners, func() error { r.readOwners(true); return nil }}
	if !r.fileDecides {
		steps[1], steps[2] = steps[2], steps[1]
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	if err := r.build(); err != nil {
		return nil, err
	}
	return r.fileLimitSet, nil
}

// index fills the maps the entries are looked up in. A budget or rate limit that is stored but not in its section is
// left out when the file decides, since the start removes it, but for one of an owner of a kind a build adds, which keeps it.
// A provider config's number is the stored row's, else that of the entry about to be stored under it.
func (r *fileLimitReader) index() {
	ofRegistered := map[string]bool{} // the rate limits
	for i := range r.stored.RegisteredOwners {
		if id := r.stored.RegisteredOwners[i].RateLimitID; id != nil {
			ofRegistered[*id] = true
		}
	}
	for _, governance := range []*configstore.GovernanceConfig{r.stored, r.file} {
		for i := range governance.Budgets {
			b := &governance.Budgets[i]
			if o := budgetNames(b); governance == r.file || !r.speaksFor("budgets") || o != nil && o.write != nil {
				r.budgetRows[b.ID] = b
			}
		}
		for i := range governance.RateLimits {
			rl := &governance.RateLimits[i]
			if governance == r.file || !r.speaksFor("rate_limits") || ofRegistered[rl.ID] {
				r.rateLimitRows[rl.ID] = rl
			}
		}
	}
	for _, o := range limitOwners {
		for _, governance := range []*configstore.GovernanceConfig{r.stored, r.file} {
			entries := o.entries(governance)
			for j := range entries {
				e := &entries[j]
				id := ownerID{o.scope, e.id}
				owner := r.owners[id]
				if governance == r.file {
					owner.file = e
				} else {
					owner.stored = e
				}
				r.owners[id] = owner
				for _, l := range e.limits {
					if _, taken := r.providerConfigs[l.number]; l.number != 0 && !taken {
						r.providerConfigs[l.number] = l.place(o, e.id)
					}
				}
			}
		}
	}
	for i := range r.file.Budgets {
		r.budgets[r.file.Budgets[i].ID] = true
	}
	for i := range r.file.RateLimits {
		r.rateLimits[r.file.RateLimits[i].ID] = true
	}
	for i := range r.stored.Providers {
		r.providers[r.stored.Providers[i].Name] = true
	}
}

// source returns what the file says about a place through link, nil when the file cannot set a limit there: the
// owner is governed, or one the start removes.
func (r *fileLimitReader) source(place configstoreTables.LimitPlace, link string) *fileLimitSource {
	if r.governed != nil && r.governed(place.Scope, place.ScopeID) || r.removes(place) {
		return nil
	}
	key := fileLimitSourceKey{place, link}
	if r.sources[key] == nil {
		r.sources[key] = &fileLimitSource{}
	}
	return r.sources[key]
}

// take gives the budgets with these IDs to the entry at place, from whichever entry named them before.
func (r *fileLimitReader) take(place configstoreTables.LimitPlace, link string, ids ...string) {
	key := fileLimitSourceKey{place, link}
	for _, id := range ids {
		if held, ok := r.budgetOwner[id]; ok && held.LimitPlace != place {
			r.fail("config.json names budget %q for more than one owner: %s has it, and %s has no budget from it", id, place, held.LimitPlace)
		}
		r.budgetOwner[id] = key
	}
}

// inline gives the entry at place the budgets it declares itself. Of a budget governance.budgets lists too, that
// row's cap counts, or the entry's with overrides; the hash is that row's either way, as its entry is the one compared, and
// says when the cap is the entry's (entryDecides). An entry that is not applied has the stored hash.
func (r *fileLimitReader) inline(place configstoreTables.LimitPlace, link string, s *fileLimitSource, budgets []configstoreTables.TableBudget, overrides bool) {
	for i := range budgets {
		b := &budgets[i]
		if b.ID == "" {
			s.unnamed = append(s.unnamed, *b)
			continue
		}
		if listed := r.budgets[b.ID]; overrides || !listed {
			row := *b
			if listed && row.ConfigHash == "" {
				row.ConfigHash = entryDecides(r.budgetRows[b.ID].ConfigHash)
			}
			r.budgetRows[b.ID] = &row
		}
		r.take(place, link, b.ID)
	}
}

// decidedByEntry starts the hash of a budget of governance.budgets whose cap and period are the ones its owner's entry states.
const decidedByEntry = "entry:"

// entryDecides is the hash such a budget is stored with, from the hash of its row in governance.budgets.
func entryDecides(listedHash string) string {
	if strings.HasPrefix(listedHash, decidedByEntry) {
		return listedHash
	}
	return decidedByEntry + listedHash
}

// listedBudgetIsAsApplied reports whether a row of governance.budgets, with the hash listed, is as the store has it. One
// whose cap an owner's entry decided is not once no entry states it (stated): the row's own cap counts again.
func listedBudgetIsAsApplied(stored, listed string, stated bool) bool {
	return stored == listed || stated && stored == entryDecides(listed)
}

// budgetsEntriesDecide are the IDs of the budgets that entries of owners state whose caps count before those governance.budgets
// has for them.
func budgetsEntriesDecide(governance *configstore.GovernanceConfig) map[string]bool {
	ids := map[string]bool{}
	for _, o := range limitOwners {
		if o.keepsBudgets {
			continue
		}
		for _, e := range o.entries(governance) {
			for _, l := range e.limits {
				for i := range *l.budgets {
					ids[(*l.budgets)[i].ID] = true
				}
			}
		}
	}
	return ids
}

// rateLimit returns the ID of the rate limit an entry names, or of the one it declares itself, which s keeps.
func (r *fileLimitReader) rateLimit(s *fileLimitSource, id *string, inline *configstoreTables.TableRateLimit) string {
	if id != nil && *id != "" {
		return *id
	}
	if inline == nil {
		return ""
	}
	if !r.rateLimits[inline.ID] {
		r.rateLimitRows[inline.ID], s.rateLimit = inline, inline
	}
	return inline.ID
}

// readProviders reads the budget and rate limit governance.providers links to each provider.
func (r *fileLimitReader) readProviders() {
	for i := range r.file.Providers {
		p := &r.file.Providers[i]
		place := configstoreTables.LimitPlace{Scope: configstoreTables.ModelConfigScopeGlobal, Provider: p.Name, Model: configstoreTables.ModelConfigAllModels}
		s := r.source(place, configstoreTables.V2LinkConfigProvider)
		if s == nil {
			continue
		}
		s.rateLimitID, s.entry = r.rateLimit(s, p.RateLimitID, nil), true
		if p.BudgetID != nil && *p.BudgetID != "" {
			r.take(place, configstoreTables.V2LinkConfigProvider, *p.BudgetID)
		}
	}
}

// readOwners reads the limits that the entries of the owners state: of the kinds that share their places with model
// configs, or of the others.
func (r *fileLimitReader) readOwners(withModelConfigs bool) {
	for _, o := range limitOwners {
		if (o.link == configstoreTables.V2LinkModelConfig) != withModelConfigs {
			continue
		}
		for _, e := range o.entries(r.file) {
			for _, l := range e.limits {
				place := l.place(o, e.id)
				s := r.source(place, o.link)
				if s == nil || e.wrong {
					continue
				}
				if withModelConfigs {
					r.readSharedPlace(place, s, *e.aligned, *l.budgets, r.rateLimit(s, *l.rateLimitID, *l.rateLimit))
					continue
				}
				s.aligned, s.rateLimitID, s.entry = *e.aligned, r.rateLimit(s, *l.rateLimitID, *l.rateLimit), true
				r.inline(place, o.link, s, *l.budgets, !o.keepsBudgets)
				if l.budgetID != nil && *l.budgetID != nil && **l.budgetID != "" {
					r.take(place, o.link, **l.budgetID)
				}
			}
		}
	}
}

// readSharedPlace reads what an owner's entry states at a place it shares with a model config, whose own rate limit and
// calendar setting count first.
func (r *fileLimitReader) readSharedPlace(place configstoreTables.LimitPlace, s *fileLimitSource, aligned bool, budgets []configstoreTables.TableBudget, rateLimitID string) {
	if s.modelConfig == nil {
		s.aligned = aligned
	}
	if s.modelConfig == nil || r.rateLimit(s, s.modelConfig.RateLimitID, s.modelConfig.RateLimit) == "" {
		s.rateLimitID = rateLimitID
		if r.rateLimitRows[rateLimitID] == nil {
			// The start keeps a stored rate limit such an entry names, whether its section lists it or not.
			if i := slices.IndexFunc(r.stored.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return rl.ID == rateLimitID }); i >= 0 {
				r.rateLimitRows[rateLimitID] = &r.stored.RateLimits[i]
			}
		}
	}
	// A budget without an ID is not read here.
	budgets = slices.DeleteFunc(slices.Clone(budgets), func(b configstoreTables.TableBudget) bool { return b.ID == "" })
	s.stated = s.stated || len(budgets) > 0 || rateLimitID != ""
	r.inline(place, configstoreTables.V2LinkModelConfig, s, budgets, true)
}

// place is the place of the limit l states about the owner id.
func (l *ownerLimits) place(o *limitOwner, id string) configstoreTables.LimitPlace {
	place := ownerPlace(o.scope, id)
	place.Provider = l.provider
	return place
}

// readModelConfigs reads governance.model_configs, the entry with the higher ID of two at one place.
func (r *fileLimitReader) readModelConfigs() error {
	for i := range r.file.ModelConfigs {
		mc := &r.file.ModelConfigs[i]
		place := modelConfigPlace(mc)
		if o := limitOwnerOf(place.Scope); o != nil && (r.owners[ownerID{place.Scope, place.ScopeID}].entry() == nil || r.removes(place)) {
			r.fail("config.json: model config %q names %s %q, which does not exist, and limits nothing", mc.ID, o.noun, place.ScopeID)
			continue
		}
		s := r.source(place, configstoreTables.V2LinkModelConfig)
		if s == nil {
			continue
		}
		if held := s.modelConfig; held != nil {
			shadowed := held
			if mc.ID < held.ID {
				shadowed = mc
			}
			r.warn("config.json has two model configs for %s: %q limits nothing", place, shadowed.ID)
			if shadowed == mc {
				continue
			}
			s.unnamed = nil
			maps.DeleteFunc(r.budgetOwner, func(_ string, key fileLimitSourceKey) bool {
				return key == fileLimitSourceKey{place, configstoreTables.V2LinkModelConfig}
			})
		}
		s.modelConfig, s.aligned, s.rateLimitID = mc, mc.CalendarAligned, r.rateLimit(s, mc.RateLimitID, mc.RateLimit)
		if ids := budgetIDsOf(mc); len(ids) > 0 {
			r.take(place, configstoreTables.V2LinkModelConfig, ids...)
			continue
		}
		r.inline(place, configstoreTables.V2LinkModelConfig, s, mc.Budgets, false)
	}
	return nil
}

// keeps reports whether the owner at place, whose entry states the budget id, has it still when governance.budgets gives it
// to another: where the file decides, an owner of a kind with keepsListed keeps the budget that is stored on it.
func (r *fileLimitReader) keeps(place configstoreTables.LimitPlace, id string) bool {
	return r.fileDecides && slices.ContainsFunc(r.stored.Budgets, func(b configstoreTables.TableBudget) bool {
		o := budgetNames(&b)
		return b.ID == id && o != nil && o.keepsListed && ownerPlace(o.scope, **o.budget(&b)) == place
	})
}

// readBudgetOwners reads the governance.budgets rows that name their owner.
func (r *fileLimitReader) readBudgetOwners() error {
	stated := maps.Clone(r.budgetOwner)
	for i := range r.file.Budgets {
		b := &r.file.Budgets[i]
		var place configstoreTables.LimitPlace
		var mc, stored *configstoreTables.TableModelConfig // the model config that has it, and the same when only the store does
		link := configstoreTables.V2LinkModelConfig
		o := budgetNames(b)
		switch {
		case o != nil:
			place, link = ownerPlace(o.scope, **o.budget(b)), o.link
		case b.ProviderConfigID != nil:
			var ok bool
			if place, ok = r.providerConfigs[*b.ProviderConfigID]; !ok {
				r.fail("config.json: budget %q names provider config %d, which does not exist, and limits nothing", b.ID, *b.ProviderConfigID)
				continue
			}
		case b.ModelConfigID != nil:
			mc = findModelConfig(r.file.ModelConfigs, *b.ModelConfigID)
			if mc != nil && len(budgetIDsOf(mc)) > 0 {
				continue // that list is the whole one
			}
			if mc == nil {
				stored = r.storedModelConfig(*b.ModelConfigID)
				mc = stored
			}
			if mc == nil {
				return fmt.Errorf("budget %q names model config %q, which does not exist", b.ID, *b.ModelConfigID)
			}
			place = modelConfigPlace(mc)
			if held := r.sources[fileLimitSourceKey{place, link}]; held != nil && held.modelConfig != nil && held.modelConfig.ID != mc.ID {
				continue // another model config answers for the place
			}
		default:
			continue
		}
		if r.unmoved != nil && r.unmoved(b, place) {
			continue
		}
		if held, taken := r.budgetOwner[b.ID]; taken && held.LimitPlace != place && r.keeps(held.LimitPlace, b.ID) {
			r.fail("config.json names budget %q for more than one owner: %s has it, and %s has no budget from it", b.ID, held.LimitPlace, place)
			continue
		}
		s, owner := r.source(place, link), r.owners[ownerID{place.Scope, place.ScopeID}].entry()
		if o := limitOwnerOf(place.Scope); o != nil && mc == nil && r.removes(place) {
			r.fail("config.json: budget %q names %s %q, which does not exist, and limits nothing", b.ID, o.noun, place.ScopeID)
			continue
		} else if o != nil && owner == nil && s != nil {
			if mc != nil {
				continue // the model config is left out too
			}
			return fmt.Errorf("budget %q names %s %q, which does not exist", b.ID, o.noun, place.ScopeID)
		}
		if s == nil {
			continue
		}
		if link == configstoreTables.V2LinkModelConfig && owner != nil && s.modelConfig == nil {
			s.aligned = *owner.aligned
		}
		if stored != nil && s.modelConfig == nil {
			s.storedID, s.aligned = stored.ID, stored.CalendarAligned
		}
		s.stated = s.stated || b.ModelConfigID == nil
		if link == configstoreTables.V2LinkModelConfig || stated[b.ID] != (fileLimitSourceKey{place, link}) {
			r.budgetRows[b.ID] = b // else the owner's entry states it, which inline read
		}
		r.take(place, link, b.ID)
	}
	return nil
}

// budgetNames is the kind of owner a row of governance.budgets names by a field of its own, nil for none.
func budgetNames(b *configstoreTables.TableBudget) *limitOwner {
	for _, o := range limitOwners {
		if *o.budget(b) != nil {
			return o
		}
	}
	return nil
}

// storedModelConfig returns the stored model config with this ID, nil for none and for one the start removes. The
// limit on every model of an owner stays while a budget names it, and one of a scope the file cannot declare always.
func (r *fileLimitReader) storedModelConfig(id string) *configstoreTables.TableModelConfig {
	mc := findModelConfig(r.stored.ModelConfigs, id)
	if mc == nil || !r.speaksFor("model_configs") || !fileManagedModelConfigScope(mc.Scope) || limitOwnerOf(mc.Scope) != nil && mc.ModelName == configstoreTables.ModelConfigAllModels {
		return mc
	}
	return nil
}

// entryName names the entry of key in a message, a model config by its ID too.
func (r *fileLimitReader) entryName(key fileLimitSourceKey) string {
	if s := r.sources[key]; s != nil && s.modelConfig != nil {
		return fmt.Sprintf("model config %q (%s)", s.modelConfig.ID, key.LimitPlace)
	}
	return key.LimitPlace.String()
}

// build merges the sources of each place into its limit.
func (r *fileLimitReader) build() error {
	budgetsOf := map[fileLimitSourceKey][]configstoreTables.TableBudget{}
	for _, id := range slices.Sorted(maps.Keys(r.budgetOwner)) {
		key := r.budgetOwner[id]
		b := r.budgetRows[id]
		if b == nil {
			// An owner of a kind a build adds can name a budget of an entry that was skipped since.
			if owner := limitOwnerOf(key.Scope); !r.speaksFor("budgets") && (owner == nil || owner.write == nil) {
				return fmt.Errorf("%s names budget %q, which does not exist", r.entryName(key), id)
			}
			r.fail("config.json: %s names budget %q, which does not exist, and gets no budget from it", r.entryName(key), id)
			delete(r.budgetOwner, id)
			continue
		}
		budgetsOf[key] = append(budgetsOf[key], *b)
	}
	// Both links sort with the model config's first, the order LimitFromV2 wants.
	keys := slices.SortedFunc(maps.Keys(r.sources), func(a, b fileLimitSourceKey) int {
		return cmp.Or(a.Compare(b.LimitPlace), -cmp.Compare(a.link, b.link))
	})
	r.budgetPlaces = make(map[string]configstoreTables.LimitPlace, len(r.budgetOwner))
	for id, key := range r.budgetOwner {
		r.budgetPlaces[id] = key.LimitPlace
	}
	keptBy := map[string]configstoreTables.LimitPlace{}
	r.rateLimitPlaces = keptBy
	unstated := map[string]configstoreTables.LimitPlace{} // the rate limits of the limits the file cannot state
	for i := range r.stored.ModelConfigs {
		mc := &r.stored.ModelConfigs[i]
		if mc.RateLimitID == nil || !configstore.ModelConfigsAreLimits(mc.Scope) || fileStatesLimitsOf(mc.Scope) {
			continue
		}
		if to := findModelConfig(r.file.ModelConfigs, mc.ID); to == nil || modelConfigPlace(to) == modelConfigPlace(mc) {
			unstated[*mc.RateLimitID] = modelConfigPlace(mc)
		}
	}
	for i, key := range keys {
		s := r.sources[key]
		if i == 0 || keys[i-1].LimitPlace != key.LimitPlace {
			r.Limits = append(r.Limits, fileLimit{LimitPlace: key.LimitPlace, ID: key.DerivedLimitID()})
		}
		limit := &r.Limits[len(r.Limits)-1]
		source := configstoreTables.V2LimitSource{CalendarAligned: s.aligned, Budgets: slices.Concat(s.unnamed, budgetsOf[key])}
		limit.ID = cmp.Or(s.storedID, limit.ID)
		if mc := s.modelConfig; mc != nil {
			limit.ID = cmp.Or(mc.ID, limit.ID)
			limit.Rows = append(limit.Rows, v2RowOf("model_config", mc.ID, key.link, mc.ConfigHash))
		}
		for _, b := range budgetsOf[key] {
			limit.Rows = append(limit.Rows, v2RowOf("budget", b.ID, key.link, b.ConfigHash))
		}
		if id := s.rateLimitID; id != "" && (key.Provider == "" || r.providers[key.Provider]) {
			row := r.rateLimitRows[id]
			if s.rateLimit != nil && s.rateLimit.ID == id {
				row = s.rateLimit // another entry can state the same ID with other caps
			}
			if row == nil && !r.speaksFor("rate_limits") {
				return fmt.Errorf("%s names rate limit %q, which does not exist", r.entryName(key), id)
			}
			held, named := keptBy[id]
			if !named && limitsHaveWindows(key.Scope) {
				held, named = unstated[id]
				named = named && held != key.LimitPlace
			}
			switch {
			case row == nil:
				r.fail("config.json: %s names rate limit %q, which governance.rate_limits does not have, and gets no rate limit from it", r.entryName(key), id)
			case !named:
				keptBy[id], source.RateLimit = key.LimitPlace, row
				limit.Rows = append(limit.Rows, v2RowOf("rate_limit", id, key.link, row.ConfigHash))
			case held != key.LimitPlace:
				r.warn("config.json names rate limit %q for more than one owner: %s has it, and %s has no rate limit from it", id, held, key.LimitPlace)
			}
		}
		limit.Sources = append(limit.Sources, source)
		limit.Config = configstoreTables.LimitFromV2(limit.Sources...)
	}
	r.Limits = slices.DeleteFunc(r.Limits, func(l fileLimit) bool {
		if l.Provider != "" && !r.providers[l.Provider] {
			stated := func(link string) bool {
				s := r.sources[fileLimitSourceKey{l.LimitPlace, link}]
				return s != nil && s.rateLimitID != ""
			}
			if len(l.Config.Windows) > 0 || stated(configstoreTables.V2LinkModelConfig) || stated(configstoreTables.V2LinkConfigProvider) {
				r.warn("config.json: limit %q (%s) is not applied, because provider %q is not configured. Requests to it are not limited until the gateway starts with the provider configured", l.ID, l.LimitPlace, l.Provider)
			}
			return true
		}
		return len(l.Config.Windows) == 0
	})
	return nil
}

// keeps reports whether a start leaves the caps a stored limit has at place from one v2 row when the file does not
// state them there: no limit of Limits has a row with its Kind and V2ID. row is a budget's or a rate limit's; caps set
// since the upgrade have none, so for them V2ID is empty and Link the model config's or the owner's.
// ownerEdited, modelConfigEdited and rowEdited say whether the start applies the entry of the place's owner, or provider, of
// its model config, and of the budget itself, because it changed in the file; when the file decides every entry it has is
// applied.
//
// When the file decides, a section it has names everything there is of its kind, and one it leaves out says nothing.
// Otherwise only an entry that is applied can remove a cap, and only those it lists as a whole: a model config's
// budget_ids, a rate limit, a provider's or customer's budget, and all limits on a provider a key no longer has. A budget of
// governance.budgets that is applied names its owner too, so one without an owner leaves the team or customer that had it.
// An owner of a kind a build adds keeps its limits as long as the file has no entry that speaks for them, also when it
// decides.
func (f *fileLimitSet) keeps(place configstoreTables.LimitPlace, row configstoreTables.TableLimitV2Row, ownerEdited, modelConfigEdited, rowEdited bool) bool {
	ownerEdited, modelConfigEdited, rowEdited = ownerEdited || f.fileDecides, modelConfigEdited || f.fileDecides, rowEdited || f.fileDecides
	if f.governed != nil && f.governed(place.Scope, place.ScopeID) {
		return true
	}
	if f.removes(place) {
		return false
	}
	cost := row.Kind == "budget"
	section, listed := "rate_limits", f.rateLimits[row.V2ID]
	if cost {
		section, listed = "budgets", f.budgets[row.V2ID]
	}
	// left is the answer when no entry speaks for the place: a section names all rows there are.
	left := listed || !f.speaksFor(section)
	key := fileLimitSourceKey{place, row.Link}
	switch row.Link {
	case "", configstoreTables.V2LinkVirtualKey, configstoreTables.V2LinkVirtualKeyProvider: // the file states them all as the model config's
		key.link = configstoreTables.V2LinkModelConfig
	}
	source := f.sources[key]
	switch key.link {
	case configstoreTables.V2LinkConfigProvider:
		if source != nil {
			return !ownerEdited
		}
		return left && !f.speaksFor("providers")
	}
	owner := limitOwnerOf(place.Scope)
	if owner != nil && key.link == owner.link && owner.link != configstoreTables.V2LinkModelConfig {
		if cost && listed && rowEdited && owner.write == nil { // no row names an owner of a kind a build adds
			return false
		}
		if source == nil || !source.entry {
			return left || owner.write != nil
		}
		return !ownerEdited || cost && left && !owner.allBudgets
	}
	var mc *configstoreTables.TableModelConfig
	if source != nil {
		mc = source.modelConfig
	}
	if !fileManagedModelConfigScope(place.Scope) && (mc == nil || cost && len(budgetIDsOf(mc)) == 0) {
		return true // whoever has the scope removes its limits
	}
	if mc != nil && modelConfigEdited && (!cost || len(budgetIDsOf(mc)) > 0) {
		return false
	}
	if owner == nil || place.Model != configstoreTables.ModelConfigAllModels {
		return left && (mc != nil || !f.speaksFor("model_configs"))
	}
	return f.keepsSharedPlace(owner, place, source, mc, cost, listed, left, ownerEdited)
}

// keepsSharedPlace is keeps for the limit on every model of an owner or of one of its providers, which the
// owner's entry speaks for beside the model config's.
func (f *fileLimitSet) keepsSharedPlace(o *limitOwner, place configstoreTables.LimitPlace, source *fileLimitSource, mc *configstoreTables.TableModelConfig, cost, listed, left, ownerEdited bool) bool {
	// Limits the file leaves alone: it does not speak for the owner's limits without both sections, or it states another here.
	spared := !f.section(o.section) || !f.section("budgets") || f.isProtected(place) || source != nil && source.stated
	left = left || spared
	if f.speaksFor("model_configs") && mc == nil && !spared {
		return false
	}
	owner := f.owners[ownerID{place.Scope, place.ScopeID}]
	if owner.file == nil || !ownerEdited {
		return left
	}
	hasProvider := func(e *ownerEntry) bool {
		return e != nil && slices.ContainsFunc(e.limits, func(l ownerLimits) bool { return l.provider == place.Provider })
	}
	if place.Provider != "" && !hasProvider(owner.file) {
		// A provider the owner's entry dropped takes its limit along, but for the budgets of one the file has a model config for.
		return left && (cost && mc != nil || !hasProvider(owner.stored))
	}
	if cost {
		return !f.fileDecides || listed
	}
	// The entry's rate limit replaces the stored one. Without one, only a rate limit the file declares goes.
	return left && !listed && (source == nil || source.rateLimitID == "")
}

// movedWindow is a stored window whose ID the file gives to a window at another place: To's limit in Limits has it, and
// the stored limit at From.
type movedWindow struct {
	ID       string
	From, To configstoreTables.LimitPlace
}

// movedWindows lists the stored windows to remove before the limits that take their IDs are saved, in the order of
// Limits: an ID is on one window at a time, whichever owner has it. This is a budget the file moved, from a key to one
// of its providers or to another owner. limits and windows are the stored ones. A window of the limit at the same
// place, or of the limit with the same ID, which is saved at its new place, stays and is not listed.
func (f *fileLimitSet) movedWindows(limits []configstoreTables.TableLimit, windows []configstoreTables.TableLimitWindow) []movedWindow {
	limitOf := make(map[string]string, len(windows))
	for i := range windows {
		limitOf[windows[i].ID] = windows[i].LimitID
	}
	placeOf := make(map[string]configstoreTables.LimitPlace, len(limits))
	for i := range limits {
		placeOf[limits[i].ID] = storedPlace(&limits[i])
	}
	var moved []movedWindow
	for i := range f.Limits {
		l := &f.Limits[i]
		for _, w := range l.Config.Windows {
			holder, stored := limitOf[w.ID]
			if from := placeOf[holder]; w.ID != "" && stored && holder != l.ID && from != l.LimitPlace {
				moved = append(moved, movedWindow{ID: w.ID, From: from, To: l.LimitPlace})
			}
		}
	}
	return moved
}

// speaksFor reports whether a section of the file names everything there is of its kind.
func (f *fileLimitSet) speaksFor(section string) bool { return f.fileDecides && f.section(section) }

// removes reports whether the start removes the owner of a place, because the file decides and leaves it out.
func (f *fileLimitSet) removes(place configstoreTables.LimitPlace) bool {
	o := limitOwnerOf(place.Scope)
	return o != nil && o.write == nil && f.speaksFor(o.section) && !f.isProtected(place) && f.owners[ownerID{place.Scope, place.ScopeID}].file == nil
}

// isProtected reports whether place is of a virtual key that stays though the file leaves it out.
func (f *fileLimitSet) isProtected(place configstoreTables.LimitPlace) bool {
	return place.Scope == configstoreTables.ModelConfigScopeVirtualKey && f.protected[place.ScopeID]
}

// ownerPlace is the place of an owner's limit on every provider and model.
func ownerPlace(scope, id string) configstoreTables.LimitPlace {
	return configstoreTables.LimitPlace{Scope: scope, ScopeID: id, Model: configstoreTables.ModelConfigAllModels}
}

// modelConfigPlace is the place a model config limits. An empty scope is the global one, which has no scope ID.
func modelConfigPlace(mc *configstoreTables.TableModelConfig) configstoreTables.LimitPlace {
	place := configstoreTables.LimitPlace{Scope: cmp.Or(strings.TrimSpace(mc.Scope), configstoreTables.ModelConfigScopeGlobal), Model: mc.ModelName}
	if mc.Provider != nil {
		place.Provider = *mc.Provider
	}
	if mc.ScopeID != nil && place.Scope != configstoreTables.ModelConfigScopeGlobal {
		place.ScopeID = *mc.ScopeID
	}
	return place
}

// budgetIDsOf returns the budget IDs a model config lists, trimmed and without empty ones.
func budgetIDsOf(mc *configstoreTables.TableModelConfig) []string {
	var ids []string
	for _, id := range mc.BudgetIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// findModelConfig returns the model config with this ID, nil for none.
func findModelConfig(configs []configstoreTables.TableModelConfig, id string) *configstoreTables.TableModelConfig {
	for i := range configs {
		if configs[i].ID == id {
			return &configs[i]
		}
	}
	return nil
}

// v2RowOf is the record of an entry a limit was made from.
func v2RowOf(kind, id, link, configHash string) configstoreTables.TableLimitV2Row {
	row := configstoreTables.TableLimitV2Row{Kind: kind, V2ID: id, Link: link}
	if configHash != "" {
		row.ConfigHash = &configHash
	}
	return row
}
