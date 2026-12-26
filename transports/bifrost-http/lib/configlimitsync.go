package lib

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// limitSync is the part of one governance sync that keeps the limits stored with windows: those of models, providers and
// the owners limitOwners describes (limitsHaveWindows). config.json states them as model configs, budgets
// and rate limits, on their own or on a provider or owner, so the sync compares its entries with the stored limits shown
// that way (newLimitSync), takes what those limits have out of the rows it writes (split), and saves the limits
// themselves (save).
//
// An entry that did not change in the file keeps what is stored, a dashboard's edit included, one that did replaces
// it, and fileLimitSet.keeps decides about the caps no entry states. A window has one cap for all the entries that feed
// it, the lowest, so an entry whose window loses or changes another one goes by the file again (findUnsettled).
//
// The limits of a scope a build registers (configstore.RegisterLimitModelConfigScope) are kept beside them. A model config
// that the file has of such a scope is applied like any other, one that would be its owner's own limit left out
// (leaveOutOwnersOwn), and nothing is taken away because the file leaves it out, but for a budget that a file which
// decides gives to another owner. A scope the build takes from no caller is one config.json cannot declare
// (fileStatesLimitsOf), so a model config of it that is new or changed is refused. One an earlier version took from the
// file may still be there as it was, and the budgets and rate limits the file has of such a limit are applied to it.
type limitSync struct {
	stored []configstore.StoredLimit
	before *configstore.GovernanceConfig // the store as config.json would state it, before the comparison replaces entries
	now    *configstore.GovernanceConfig // the file as this start applies it (effective)
	file   *fileLimitSet
	steps  []limitStep

	limitIDs             map[string]bool                         // the stored limits
	onLimits             map[limitEntryID]bool                   // the stored budgets and rate limits: whether a stored limit has it
	configsAt, budgetsAt map[string]configstoreTables.LimitPlace // where the stored model configs and budgets are (storedPlaces)

	budgets, rateLimits     map[string]bool // the entries this sync applies, by ID
	modelConfigs, providers map[configstoreTables.LimitPlace]bool
	owners                  map[ownerID]bool
	unsettled               map[limitEntryID]bool                 // the entries that shared a window this start changes
	arrived                 map[configstoreTables.LimitPlace]bool // the limits of unchanged entries whose provider is new
	left                    map[string]bool                       // the limits whose model config is a step's from, by ID

	raises map[string][]configstoreTables.TableLimitOverride // the raised caps on the windows of each step's from, by window, as they were stored

	takenBudgets, takenRateLimits []string // the stored rows whose budget or rate limit a limit has from this start on
}

// limitEntryID names a budget or rate limit of config.json: a TableLimitV2Row's Kind and V2ID.
type limitEntryID struct{ kind, id string }

// limitStep is what a start makes of one limit: what the file declares at place, nil for nothing, the stored limit it is
// saved over, nil for a new one, and the caps of that one that stay though the file does not state them there.
//
// A model config that leaves the place of a provider's or an owner's own caps makes two of the limit stored there
// (splitLimit). stored is then one of the parts and whole the limit both were, which has what they counted; staying is the
// part that stays, on the step of the one that goes. from is the limit the place's model config had elsewhere, when a stored limit
// is in its way here: that one is saved over, and the config's caps and usage are taken from from.
type limitStep struct {
	place          configstoreTables.LimitPlace
	file           *fileLimit
	stored         *configstore.StoredLimit
	kept           []keptCap
	whole, staying *configstore.StoredLimit
	from           *configstore.StoredLimit
}

// governanceChanges are the entries of config.json a sync writes: those the store has none of, and those that changed.
type governanceChanges struct {
	budgetsToAdd, budgetsToUpdate           []configstoreTables.TableBudget
	rateLimitsToAdd, rateLimitsToUpdate     []configstoreTables.TableRateLimit
	customersToAdd, customersToUpdate       []configstoreTables.TableCustomer
	teamsToAdd, teamsToUpdate               []configstoreTables.TableTeam
	virtualKeysToAdd, virtualKeysToUpdate   []configstoreTables.TableVirtualKey
	modelConfigsToAdd, modelConfigsToUpdate []configstoreTables.TableModelConfig
	providersToAdd, providersToUpdate       []configstoreTables.TableProvider
	registered                              []configstore.RegisteredOwner // new or changed, of the kinds a build adds
}

// ownerRows are the changed owners as two configs, whose rows are the ones c has: the added and the updated. The owners of
// the kinds a build adds are all in the first.
func (c *governanceChanges) ownerRows() []*configstore.GovernanceConfig {
	return []*configstore.GovernanceConfig{
		{Customers: c.customersToAdd, Teams: c.teamsToAdd, VirtualKeys: c.virtualKeysToAdd, RegisteredOwners: c.registered},
		{Customers: c.customersToUpdate, Teams: c.teamsToUpdate, VirtualKeys: c.virtualKeysToUpdate},
	}
}

// newLimitSync locks the stored limits file can change and shows them in snapshot as config.json states them: each model
// config, budget and rate limit under the ID its entry has, with the hash the entry had when it was applied. Of the
// owners those are the ones file names, or all of them with every, for a start that also removes. Another owner's
// limits stay in snapshot as they were read.
func newLimitSync(ctx context.Context, tx *gorm.DB, snapshot, file *configstore.GovernanceConfig, every bool) (*limitSync, error) {
	if err := readRegisteredOwners(ctx, tx, snapshot, file); err != nil {
		return nil, err
	}
	owners, err := lockLimitOwners(ctx, tx, snapshot, file, every)
	if err != nil {
		return nil, err
	}
	scopes := slices.DeleteFunc(slices.Clone(configstore.LimitModelConfigScopes()), func(scope string) bool { return limitOwnerOf(scope) != nil })
	stored, err := configstore.LockScopeLimits(ctx, tx, nil, scopes...)
	if err != nil {
		return nil, fmt.Errorf("failed to read the limits of the deployment: %w", err)
	}
	for _, o := range limitOwners {
		limits, err := configstore.LockScopeLimits(ctx, tx, owners[o.scope], o.scope)
		if err != nil {
			return nil, fmt.Errorf("failed to read the limits of %ss: %w", o.noun, err)
		}
		stored = append(stored, limits...)
	}
	nameBudgets(stored, statedBudgets(file))
	limitIDs, windowIDs := map[string]bool{}, map[string]bool{}
	for i := range stored {
		limitIDs[stored[i].ID] = true
		for _, w := range stored[i].Windows {
			windowIDs[w.ID] = true
		}
	}
	snapshot.ModelConfigs = slices.DeleteFunc(snapshot.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return limitIDs[mc.ID] })
	snapshot.RateLimits = slices.DeleteFunc(snapshot.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return limitIDs[rl.ID] })
	snapshot.Budgets = slices.DeleteFunc(snapshot.Budgets, func(b configstoreTables.TableBudget) bool {
		return b.ModelConfigID != nil && limitIDs[*b.ModelConfigID] || budgetNames(&b) != nil && windowIDs[b.ID]
	})
	entries := map[ownerID]*ownerEntry{}
	for _, o := range limitOwners {
		of := o.entries(snapshot)
		for j := range of {
			entries[ownerID{o.scope, of[j].id}] = &of[j]
		}
	}
	onLimits, others := map[limitEntryID]bool{}, len(snapshot.Budgets)
	for i := range stored {
		showStoredLimit(&stored[i], snapshot, entries)
		for _, row := range rateLimitRows(&stored[i]) {
			onLimits[limitEntryID{row.Kind, row.V2ID}] = true
		}
	}
	for i := range snapshot.Budgets {
		onLimits[limitEntryID{configstoreTables.V2KindBudget, snapshot.Budgets[i].ID}] = i >= others
	}
	for i := range snapshot.RateLimits {
		entry := limitEntryID{configstoreTables.V2KindRateLimit, snapshot.RateLimits[i].ID}
		onLimits[entry] = onLimits[entry]
	}
	before := *snapshot
	before.Budgets, before.RateLimits, before.ModelConfigs = slices.Clone(snapshot.Budgets), slices.Clone(snapshot.RateLimits), slices.Clone(snapshot.ModelConfigs)
	before.Providers = slices.Clone(snapshot.Providers)
	for _, o := range limitOwners {
		o.detach(&before)
	}
	configsAt, budgetsAt := storedPlaces(&before)
	return &limitSync{stored: stored, before: &before, limitIDs: limitIDs, onLimits: onLimits, configsAt: configsAt, budgetsAt: budgetsAt,
		budgets: map[string]bool{}, rateLimits: map[string]bool{}, owners: map[ownerID]bool{},
		modelConfigs: map[configstoreTables.LimitPlace]bool{}, providers: map[configstoreTables.LimitPlace]bool{}, unsettled: map[limitEntryID]bool{}, arrived: map[configstoreTables.LimitPlace]bool{}}, nil
}

// readRegisteredOwners puts the owners of the kinds a build adds into both configs: the stored ones into snapshot and a
// copy of the entries of the file, which the sync changes, into file.
func readRegisteredOwners(ctx context.Context, tx *gorm.DB, snapshot, file *configstore.GovernanceConfig) error {
	snapshot.RegisteredOwners, file.RegisteredOwners = nil, nil
	for _, o := range limitOwners {
		if o.write == nil {
			continue
		}
		var stored []configstore.RegisteredOwner
		if err := tx.WithContext(ctx).Table(o.table).Select("id", "name", "calendar_aligned", "config_hash").Find(&stored).Error; err != nil {
			return fmt.Errorf("failed to read the stored %ss: %w", o.noun, err)
		}
		for _, e := range stored {
			e.Scope = o.scope
			snapshot.RegisteredOwners = append(snapshot.RegisteredOwners, e)
		}
		for _, e := range o.fileEntries {
			e.Scope, e.Budgets = o.scope, slices.Clone(e.Budgets)
			file.RegisteredOwners = append(file.RegisteredOwners, e)
		}
	}
	return nil
}

// registeredOwner is the one of owners that id names, nil for none.
func registeredOwner(owners []configstore.RegisteredOwner, id ownerID) *configstore.RegisteredOwner {
	if i := slices.IndexFunc(owners, func(e configstore.RegisteredOwner) bool { return ownerID{e.Scope, e.ID} == id }); i >= 0 {
		return &owners[i]
	}
	return nil
}

// compareRegistered lists in changes the entries of the kinds a build adds that are new or changed, or every one with every.
// One that cannot be applied is left out, with a warning that names it and what is wrong with it.
func (g *limitSync) compareRegistered(configData *ConfigData, changes *governanceChanges, every bool) {
	file := configData.Governance
	seen, known := map[ownerID]bool{}, g.knownLimits(configData)
	file.RegisteredOwners = slices.DeleteFunc(file.RegisteredOwners, func(e configstore.RegisteredOwner) bool {
		id, noun := ownerID{e.Scope, e.ID}, limitOwnerOf(e.Scope).noun
		again := seen[id]
		seen[id] = true
		if e.ID == "" {
			logger.Warn("config.json: a %s (%q) is skipped, because it has no ID", noun, e.Name)
		} else if again {
			logger.Warn("config.json has %s %q twice, and the second entry is skipped", noun, e.ID)
		}
		return e.ID == "" || again
	})
	for i := range file.RegisteredOwners {
		e := &file.RegisteredOwners[i]
		stored := registeredOwner(g.before.RegisteredOwners, ownerID{e.Scope, e.ID})
		if stored != nil && stored.ConfigHash == e.ConfigHash && !every {
			continue
		}
		if wrong := wrongEntry(e, known); wrong != "" {
			g.leaveOut(file, changes, ownerID{e.Scope, e.ID}, wrong)
			continue
		}
		e.Budgets = slices.DeleteFunc(e.Budgets, func(b configstoreTables.TableBudget) bool {
			if b.ID == "" {
				logger.Warn("config.json: a budget of %s %q on %q is left out, because it has no ID", limitOwnerOf(e.Scope).noun, e.ID, b.ResetDuration)
			}
			return b.ID == ""
		})
		changes.registered = append(changes.registered, *e)
	}
}

// longestID is how long an ID in the config store can be.
const longestID = 255

// wrongEntry says why e cannot be applied, "" when it can. known are the budgets and rate limits an entry can name.
func wrongEntry(e *configstore.RegisteredOwner, known map[limitEntryID]bool) string {
	if e.Name == "" {
		return "it has no name"
	}
	for i := range e.Budgets {
		b := &e.Budgets[i]
		if len(b.ID) > longestID {
			return fmt.Sprintf("the ID of its budget %q is longer than %d characters", b.ID, longestID)
		}
		if err := checkBudgetCap(b); err != nil && b.ID != "" {
			return fmt.Sprintf("its budget %q: %v", b.ID, err)
		}
	}
	if id := e.BudgetID; id != nil && *id != "" && !known[limitEntryID{configstoreTables.V2KindBudget, *id}] {
		return fmt.Sprintf("budget %q, which it names, does not exist", *id)
	}
	if id := e.RateLimitID; id != nil && !known[limitEntryID{configstoreTables.V2KindRateLimit, *id}] {
		return fmt.Sprintf("rate limit %q, which it names, does not exist", *id)
	}
	return ""
}

// knownLimits are the budgets and rate limits an entry can name: those the file states, anywhere, and the stored ones, but
// for those the start removes because their section leaves them out and nobody has them.
func (g *limitSync) knownLimits(configData *ConfigData) map[limitEntryID]bool {
	known, file := map[limitEntryID]bool{}, configData.Governance
	stays := func(section string, entry limitEntryID, held bool) {
		if held || g.onLimits[entry] || !configData.isConfigJSONSourceOfTruth() || !configData.governanceSectionPresent(section) {
			known[entry] = true
		}
	}
	for i := range g.before.Budgets {
		b := &g.before.Budgets[i]
		stays("budgets", limitEntryID{configstoreTables.V2KindBudget, b.ID}, budgetNames(b) != nil || b.ModelConfigID != nil || b.ProviderConfigID != nil)
	}
	for i := range g.before.RateLimits {
		stays("rate_limits", limitEntryID{configstoreTables.V2KindRateLimit, g.before.RateLimits[i].ID}, false)
	}
	for id := range statedBudgets(file) {
		known[limitEntryID{configstoreTables.V2KindBudget, id}] = true
	}
	stated := func(rl *configstoreTables.TableRateLimit) {
		if rl != nil {
			known[limitEntryID{configstoreTables.V2KindRateLimit, rl.ID}] = true
		}
	}
	for i := range file.RateLimits {
		stated(&file.RateLimits[i])
	}
	for i := range file.ModelConfigs {
		stated(file.ModelConfigs[i].RateLimit)
	}
	for _, o := range limitOwners {
		for _, e := range o.entries(file) {
			for _, l := range e.limits {
				stated(*l.rateLimit)
			}
		}
	}
	return known
}

// leaveOut takes the entry of id out of what this sync applies, says so with reason, and leaves in file only that the owner is
// there. Its limits follow the budgets and rate limits config.json lists, as those of an owner whose entry did not change.
func (g *limitSync) leaveOut(file *configstore.GovernanceConfig, changes *governanceChanges, id ownerID, reason string) {
	e := registeredOwner(file.RegisteredOwners, id)
	e.Wrong, e.Budgets, e.BudgetID, e.RateLimitID = true, nil, nil, nil
	changes.registered = slices.DeleteFunc(changes.registered, func(c configstore.RegisteredOwner) bool { return ownerID{c.Scope, c.ID} == id })
	stays := ""
	if registeredOwner(g.before.RegisteredOwners, id) != nil {
		stays = " and stays as it is stored"
	}
	logger.Warn("config.json: %s %q (%q) is skipped%s, because %s", limitOwnerOf(id.scope).noun, id.id, e.Name, stays, reason)
}

// writeRegistered saves the rows of the owners in changes.registered, each in a savepoint, so that one the store refuses is
// left out and the others go on.
func (g *limitSync) writeRegistered(ctx context.Context, tx *gorm.DB, file *configstore.GovernanceConfig, changes *governanceChanges, governed *governedConfigEntities) error {
	for _, e := range slices.Clone(changes.registered) {
		id, o := ownerID{e.Scope, e.ID}, limitOwnerOf(e.Scope)
		how := LimitOwnerWrite{New: registeredOwner(g.before.RegisteredOwners, id) == nil, ConfigHash: e.ConfigHash,
			KeepsLimits: governed.registered[id] && statesLimits(&e)}
		if governed.limitsUnknown[e.Scope+":"+e.ID] {
			how.ConfigHash = ""
		}
		err := configstore.RunInSavepoint(ctx, tx, "bifrost_limit_owner", func() error { return o.write(ctx, tx, e.ID, how) })
		switch {
		case err == nil:
		case configstore.IsRefusedRow(err):
			g.leaveOut(file, changes, id, err.Error())
		case errors.Is(err, configstore.ErrNotFound):
			return fmt.Errorf("%w: %s %q is gone: %w", errGovernanceStoreChanged, o.noun, e.ID, err)
		default:
			return fmt.Errorf("failed to save %s %q: %w", o.noun, e.ID, err)
		}
	}
	return nil
}

// statesLimits reports whether e gives its owner a budget or a rate limit.
func statesLimits(e *configstore.RegisteredOwner) bool {
	return len(e.Budgets) > 0 || e.BudgetID != nil || e.RateLimitID != nil
}

// statedBudgets are the IDs of the budgets governance states, in its list of them or in the entry of their owner.
func statedBudgets(governance *configstore.GovernanceConfig) map[string]bool {
	ids := map[string]bool{}
	add := func(budgets []configstoreTables.TableBudget) {
		for i := range budgets {
			ids[budgets[i].ID] = true
		}
	}
	add(governance.Budgets)
	for i := range governance.ModelConfigs {
		add(governance.ModelConfigs[i].Budgets)
	}
	for _, o := range limitOwners {
		for _, e := range o.entries(governance) {
			for _, l := range e.limits {
				add(*l.budgets)
			}
		}
	}
	return ids
}

// nameBudgets gives each window of limits that has the ID of a budget in stated and no entry's row a row for that budget:
// the upgrade writes none for a budget without a hash whose window has its ID, as those an owner's entry states are.
func nameBudgets(limits []configstore.StoredLimit, stated map[string]bool) {
	known := map[string]bool{} // the budgets that have a row, and the windows those feed
	for i := range limits {
		for _, row := range limits[i].V2Rows {
			if row.Kind != configstoreTables.V2KindBudget {
				continue
			}
			known[row.V2ID] = true
			if row.WindowID != nil {
				known[*row.WindowID] = true
			}
		}
	}
	for i := range limits {
		l := &limits[i]
		for j := range l.Windows {
			if w := &l.Windows[j]; w.MaxCost != nil && stated[w.ID] && !known[w.ID] {
				l.V2Rows = append(l.V2Rows, configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindBudget, V2ID: w.ID, LimitID: l.ID, WindowID: &w.ID, Link: limitLinkOf(l.Scope)})
			}
		}
	}
}

// lockLimitOwners locks the owners the sync may write, before any limit, and returns by scope the ones whose limits with
// windows it may change: those file has or names, and those that have a budget or rate limit file lists. With every it is
// all of them.
func lockLimitOwners(ctx context.Context, tx *gorm.DB, snapshot, file *configstore.GovernanceConfig, every bool) (map[string][]string, error) {
	ids := slices.Collect(maps.Keys(statedBudgets(file))) // with the rate limits and model configs file states
	rateLimits := map[string]bool{}
	for i := range file.RateLimits {
		ids, rateLimits[file.RateLimits[i].ID] = append(ids, file.RateLimits[i].ID), true
	}
	for i := range file.Budgets {
		if id := file.Budgets[i].ModelConfigID; id != nil {
			ids = append(ids, *id)
		}
	}
	for i := range file.ModelConfigs {
		mc := &file.ModelConfigs[i]
		ids = append(ids, mc.ID, (&ownerLimits{rateLimitID: &mc.RateLimitID, rateLimit: &mc.RateLimit}).rateLimitName())
	}
	concerned := map[string]map[string]bool{}
	for _, o := range limitOwners {
		owners, named := map[string]bool{}, map[string]bool{}
		concerned[o.scope] = owners
		for _, e := range o.entries(file) {
			owners[e.id] = true
			if e.id == "" {
				named[e.name] = true // it is the stored owner of that name
			}
			for _, l := range e.limits {
				ids = append(ids, l.rateLimitName())
			}
		}
		ownerOf := map[uint]string{} // by the number of a provider config
		for _, e := range o.entries(snapshot) {
			if every || named[e.name] {
				owners[e.id] = true
			}
			for _, l := range e.limits {
				ownerOf[l.number] = e.id
				if id := *l.rateLimitID; id != nil && rateLimits[*id] {
					owners[e.id] = true
				}
			}
		}
		for i := range file.ModelConfigs {
			if mc := &file.ModelConfigs[i]; mc.Scope == o.scope && mc.ScopeID != nil {
				owners[*mc.ScopeID] = true
			}
		}
		for i := range file.Budgets {
			b := &file.Budgets[i]
			if id := *o.budget(b); id != nil {
				owners[*id] = true
			}
			if b.ProviderConfigID != nil {
				owners[ownerOf[*b.ProviderConfigID]] = true
			}
		}
	}
	order := slices.SortedFunc(slices.Values(limitOwners), func(a, b *limitOwner) int { return cmp.Compare(a.lockedAt, b.lockedAt) })
	out := map[string][]string{}
	for _, o := range order {
		owners := concerned[o.scope]
		having, err := configstore.LimitScopeIDsOf(ctx, tx, o.scope, ids)
		if err != nil {
			return nil, fmt.Errorf("failed to find the %ss that have a limit of config.json: %w", o.noun, err)
		}
		for _, id := range having {
			owners[id] = true
		}
		delete(owners, "")
		out[o.scope] = append([]string{}, slices.Sorted(maps.Keys(owners))...) // not nil, which would be every owner's
		if err := lockGovernedOwnerCandidates(ctx, tx, o.table, out[o.scope]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// showStoredLimit adds limit to snapshot as the entries of config.json it was made from, and as the model config the
// dashboard shows when no entry declared that one. The limit of an owner that has no model configs is shown on its entry,
// which owners has by the owner, and its budgets name the owner. A cap that is gone since has no entry left.
func showStoredLimit(limit *configstore.StoredLimit, snapshot *configstore.GovernanceConfig, owners map[ownerID]*ownerEntry) {
	place, link := storedPlace(&limit.TableLimit), limitLinkOf(limit.Scope)
	owner := owners[ownerID{place.Scope, place.ScopeID}]
	mc := configstoreTables.TableModelConfig{ID: limit.ID, ModelName: limit.Model, Provider: limit.Provider, Scope: limit.Scope, ScopeID: limit.ScopeID, CalendarAligned: limit.CalendarAligned}
	named := false
	shown := map[string]bool{}
	var modelConfigs []configstoreTables.TableModelConfig
	addBudget := func(id string, w *configstoreTables.TableLimitWindow, hash string) {
		shown[w.ID] = true
		b := configstoreTables.TableBudget{ID: id, MaxLimit: *w.MaxCost, ResetDuration: w.ResetPeriod, ResetConfig: w.ResetConfig, ConfigHash: hash}
		if link == configstoreTables.V2LinkModelConfig {
			b.ModelConfigID = &limit.ID
		} else {
			*limitOwnerOf(place.Scope).budget(&b) = &place.ScopeID
		}
		snapshot.Budgets = append(snapshot.Budgets, b)
	}
	toProvider := func(row *configstoreTables.TableLimitV2Row, set func(*configstoreTables.TableProvider)) {
		if row.Link != configstoreTables.V2LinkConfigProvider || limit.Provider == nil {
			return
		}
		if i := slices.IndexFunc(snapshot.Providers, func(p configstoreTables.TableProvider) bool { return p.Name == *limit.Provider }); i >= 0 {
			set(&snapshot.Providers[i])
		}
	}
	for i := range limit.V2Rows {
		row := &limit.V2Rows[i]
		hash := ""
		if row.ConfigHash != nil {
			hash = *row.ConfigHash
		}
		switch row.Kind {
		case configstoreTables.V2KindModelConfig:
			entry := mc
			entry.ID, entry.ConfigHash = row.V2ID, hash
			modelConfigs, named = append(modelConfigs, entry), named || row.V2ID == limit.ID
		case configstoreTables.V2KindBudget:
			if w := windowOf(limit, row.WindowID); w != nil && w.MaxCost != nil {
				addBudget(row.V2ID, w, hash)
				toProvider(row, func(p *configstoreTables.TableProvider) { p.BudgetID = &row.V2ID })
			}
		case configstoreTables.V2KindRateLimit:
			rl := rateLimitOf(limit, row)
			if rl == nil {
				continue
			}
			rl.ConfigHash = hash
			// A row another owner still names under this ID is not the entry's: the limit has that.
			snapshot.RateLimits = slices.DeleteFunc(snapshot.RateLimits, func(row configstoreTables.TableRateLimit) bool { return row.ID == rl.ID })
			snapshot.RateLimits = append(snapshot.RateLimits, *rl)
			toProvider(row, func(p *configstoreTables.TableProvider) { p.RateLimitID = &row.V2ID })
			if row.Link == link {
				mc.RateLimitID = &row.V2ID
			}
		}
	}
	if link == configstoreTables.V2LinkModelConfig {
		for i := range modelConfigs {
			modelConfigs[i].RateLimitID = mc.RateLimitID
		}
		if !named {
			if len(modelConfigs) > 0 {
				mc.RateLimitID = nil // the entry has it, under its own ID
			}
			modelConfigs = append(modelConfigs, mc)
		}
		snapshot.ModelConfigs = append(snapshot.ModelConfigs, modelConfigs...)
	} else if owner != nil {
		for _, l := range owner.limits {
			if l.provider == place.Provider {
				*l.rateLimitID = mc.RateLimitID
			}
		}
	}
	for i := range limit.Windows {
		if w := &limit.Windows[i]; w.MaxCost != nil && !shown[w.ID] {
			addBudget(w.ID, w, "")
		}
	}
}

// windowOf is the window of limit with this ID, nil for none.
func windowOf(limit *configstore.StoredLimit, id *string) *configstoreTables.TableLimitWindow {
	if id == nil {
		return nil
	}
	if i := slices.IndexFunc(limit.Windows, func(w configstoreTables.TableLimitWindow) bool { return w.ID == *id }); i >= 0 {
		return &limit.Windows[i]
	}
	return nil
}

// rateLimitRows lists the rate limits limit was made from.
func rateLimitRows(limit *configstore.StoredLimit) []configstoreTables.TableLimitV2Row {
	return slices.DeleteFunc(slices.Clone(limit.V2Rows), func(row configstoreTables.TableLimitV2Row) bool { return row.Kind != configstoreTables.V2KindRateLimit })
}

// rateLimitOf shows the rate limit row stands for with the caps limit has now, nil when it has none of it left. The only
// rate limit of a limit is all its token and request caps, whatever window an edit moved them to.
func rateLimitOf(limit *configstore.StoredLimit, row *configstoreTables.TableLimitV2Row) *configstoreTables.TableRateLimit {
	uses := make([]configstoreTables.LimitWindowUse, len(limit.Windows))
	for i := range limit.Windows {
		uses[i].TableLimitWindow = limit.Windows[i]
	}
	if len(rateLimitRows(limit)) > 1 {
		tokens, requests := windowOf(limit, row.TokenWindowID), windowOf(limit, row.RequestWindowID)
		uses = uses[:0]
		if tokens != nil && tokens.MaxTokens != nil {
			w := *tokens
			w.MaxRequests = nil
			uses = append(uses, configstoreTables.LimitWindowUse{TableLimitWindow: w})
		}
		if requests != nil && requests.MaxRequests != nil {
			w := *requests
			w.MaxTokens = nil
			uses = append(uses, configstoreTables.LimitWindowUse{TableLimitWindow: w})
		}
	}
	shown := configstoreTables.V2FromLimit(&limit.TableLimit, uses).RateLimit
	if shown != nil {
		shown.ID = row.V2ID
	}
	return shown
}

// split works out the limits config.json declares and takes those with windows out of changes and
// file, so that what is left is written as rows: the model configs and the links of providers and owners go, with the
// budgets and rate limits those limits have. A budget or rate limit the file gave to another owner since is written as a
// row again. protected are the virtual keys the prune guard keeps, and governed reports an owner whose limits
// the file does not decide, and is asked only about those with windows.
func (g *limitSync) split(ctx context.Context, tx *gorm.DB, configData *ConfigData, protected map[string]bool, governed func(scope, scopeID string) bool, changes *governanceChanges) error {
	file := configData.Governance
	if err := refuseUndeclarable(ctx, tx, configData, changes); err != nil {
		return err
	}
	leaveOutOwnersOwn(configData, changes)
	g.note(changes)
	outside := func(place configstoreTables.LimitPlace) bool {
		return limitOwnerOf(place.Scope) != nil && governed(place.Scope, place.ScopeID)
	}
	if err := g.checkCaps(ctx, tx, file, changes, outside); err != nil {
		return err
	}
	if err := g.validateLinks(configData, changes); err != nil {
		return err
	}
	for {
		effective := *configData
		effective.Governance = g.effective(file)
		var warnings, failures []string
		limits, err := declaredLimits(&effective, g.before, protected, func(scope, scopeID string) bool {
			return outside(ownerPlace(scope, scopeID))
		}, g.unmoved, func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
			func(format string, args ...any) { failures = append(failures, fmt.Sprintf(format, args...)) })
		if err != nil {
			return err
		}
		g.now, g.file = effective.Governance, limits
		if g.pair(); !g.findUnsettled() {
			for _, warning := range warnings {
				logger.Warn("%s", warning)
			}
			for _, failure := range failures {
				logger.Error("%s", failure)
			}
			break
		}
	}

	if err := g.checkListedCaps(changes); err != nil {
		return err
	}

	asLimit, skipped := map[string]bool{}, map[string]bool{} // the model configs that are limits, and those of a governed owner, by ID
	for _, configs := range [][]configstoreTables.TableModelConfig{g.before.ModelConfigs, file.ModelConfigs} {
		for i := range configs {
			place := modelConfigPlace(&configs[i])
			asLimit[configs[i].ID] = configstore.ModelConfigsAreLimits(place.Scope)
			skipped[configs[i].ID] = outside(place)
		}
	}
	budgetTaken := func(id string) bool { return g.has(configstoreTables.V2KindBudget, id) }
	rateLimitTaken := func(id string) bool { return g.has(configstoreTables.V2KindRateLimit, id) }

	storedAsLimit := func(modelConfigID *string) bool { return modelConfigID != nil && asLimit[*modelConfigID] }
	onLimit := func(kind, id string) bool { return g.onLimits[limitEntryID{kind, id}] }
	// left is an owner's budget that no limit has: the owner is governed, or not there to have it.
	left := func(b configstoreTables.TableBudget) bool {
		if budgetTaken(b.ID) {
			return false
		}
		return budgetNames(&b) != nil || b.ProviderConfigID != nil || b.ModelConfigID != nil && skipped[*b.ModelConfigID]
	}
	var budgets []configstoreTables.TableBudget
	for i := range file.Budgets {
		b := &file.Budgets[i]
		if left(*b) {
			if !onLimit(configstoreTables.V2KindBudget, b.ID) || g.budgets[b.ID] || b.ModelConfigID != nil {
				continue
			}
			// Its limit gave it up, and its new owner does not get it (unmoved): it stays, without an owner.
			if o := budgetNames(b); o != nil {
				*o.budget(b) = nil
			}
			b.ProviderConfigID = nil
		}
		if storedAsLimit(b.ModelConfigID) && !budgetTaken(b.ID) {
			b.ModelConfigID = nil // the config's own list leaves it out
		}
		if !budgetTaken(b.ID) && onLimit(configstoreTables.V2KindBudget, b.ID) {
			budgets = append(budgets, *b)
		}
	}
	var rateLimits []configstoreTables.TableRateLimit
	for i := range file.RateLimits {
		if rl := &file.RateLimits[i]; !rateLimitTaken(rl.ID) && onLimit(configstoreTables.V2KindRateLimit, rl.ID) {
			rateLimits = append(rateLimits, *rl)
		}
	}
	moved := func(b configstoreTables.TableBudget) bool {
		return budgetTaken(b.ID) || onLimit(configstoreTables.V2KindBudget, b.ID) || left(b)
	}
	for _, set := range []*[]configstoreTables.TableBudget{&changes.budgetsToAdd, &changes.budgetsToUpdate} {
		*set = slices.DeleteFunc(*set, moved)
		for i := range *set {
			if storedAsLimit((*set)[i].ModelConfigID) {
				(*set)[i].ModelConfigID = nil
			}
		}
	}
	movedRateLimit := func(rl configstoreTables.TableRateLimit) bool {
		return rateLimitTaken(rl.ID) || onLimit(configstoreTables.V2KindRateLimit, rl.ID)
	}
	changes.rateLimitsToAdd = slices.DeleteFunc(changes.rateLimitsToAdd, movedRateLimit)
	changes.rateLimitsToUpdate = slices.DeleteFunc(changes.rateLimitsToUpdate, movedRateLimit)
	if err := writeAsRows(ctx, tx, budgets, rateLimits, changes); err != nil {
		return err
	}
	if err := g.findTakenRows(ctx, tx); err != nil {
		return err
	}

	isLimit := func(mc configstoreTables.TableModelConfig) bool { return configstore.ModelConfigsAreLimits(mc.Scope) }
	changes.modelConfigsToAdd = slices.DeleteFunc(changes.modelConfigsToAdd, isLimit)
	changes.modelConfigsToUpdate = slices.DeleteFunc(changes.modelConfigsToUpdate, isLimit)
	changes.providersToAdd, changes.providersToUpdate = nil, nil
	written := changes.ownerRows()
	for _, config := range append(written, file) {
		for _, o := range limitOwners {
			for _, e := range o.entries(config) {
				for j := range e.limits {
					e.limits[j].clear()
				}
			}
		}
	}

	// The other owners' entries no longer name what these limits have.
	drop := func(id **string) {
		if *id != nil && rateLimitTaken(**id) {
			*id = nil
		}
	}
	own := func(budgets []configstoreTables.TableBudget) []configstoreTables.TableBudget {
		return slices.DeleteFunc(budgets, func(b configstoreTables.TableBudget) bool { return budgetTaken(b.ID) })
	}
	for _, configs := range [][]configstoreTables.TableModelConfig{file.ModelConfigs, changes.modelConfigsToAdd, changes.modelConfigsToUpdate} {
		for i := range configs {
			drop(&configs[i].RateLimitID)
			configs[i].BudgetIDs = slices.DeleteFunc(slices.Clone(configs[i].BudgetIDs), func(id string) bool { return budgetTaken(strings.TrimSpace(id)) })
		}
	}
	for _, config := range written {
		for _, o := range limitOwners {
			for _, e := range o.entries(config) {
				for _, l := range e.limits {
					drop(l.rateLimitID)
					if rl := *l.rateLimit; rl != nil && rateLimitTaken(rl.ID) {
						*l.rateLimit = nil
					}
					*l.budgets = own(*l.budgets)
					if l.budgetID != nil && *l.budgetID != nil && budgetTaken(**l.budgetID) {
						*l.budgetID = nil
					}
				}
			}
		}
	}
	return nil
}

// refuseUndeclarable refuses a model config the file adds or changes in a scope config.json cannot declare, which the
// check of its row would refuse, were it still one. An entry that is as its kept row was applied is neither: its limit is
// gone, or it never had a cap. Unless the file decides, it is taken out of the file and changes, since it states nothing.
func refuseUndeclarable(ctx context.Context, tx *gorm.DB, configData *ConfigData, changes *governanceChanges) error {
	undeclarable := func(mc configstoreTables.TableModelConfig) bool {
		return configstore.ModelConfigsAreLimits(mc.Scope) && !fileStatesLimitsOf(mc.Scope)
	}
	refuse := func(verb string, mc *configstoreTables.TableModelConfig) error {
		return fmt.Errorf("failed to %s model config %s: invalid scope %q for model config", verb, mc.ID, mc.Scope)
	}
	if i := slices.IndexFunc(changes.modelConfigsToUpdate, undeclarable); i >= 0 {
		return refuse("update", &changes.modelConfigsToUpdate[i])
	}
	var ids []string
	for i := range changes.modelConfigsToAdd {
		if mc := &changes.modelConfigsToAdd[i]; undeclarable(*mc) {
			ids = append(ids, mc.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var kept []configstoreTables.TableModelConfig
	if !configData.isConfigJSONSourceOfTruth() {
		if err := tx.WithContext(ctx).Select("id", "config_hash").Where("id IN ?", ids).Find(&kept).Error; err != nil {
			return err
		}
	}
	asApplied := map[string]bool{}
	for i := range changes.modelConfigsToAdd {
		if mc := &changes.modelConfigsToAdd[i]; undeclarable(*mc) {
			if row := findModelConfig(kept, mc.ID); row == nil || row.ConfigHash != mc.ConfigHash {
				return refuse("create", mc)
			}
			asApplied[mc.ID] = true
		}
	}
	leaveOutModelConfigs(configData.Governance, changes, asApplied)
	return nil
}

// leaveOutOwnersOwn takes out of the file and changes the model configs that are no model config to callers but the own
// limit of the owner they name (configstore.LimitIsModelConfig), as one on every model of a project: that limit is set
// with the owner, and a second one would replace it. Each is an ERROR on every start that finds it, and the rest of the
// file is applied.
func leaveOutOwnersOwn(configData *ConfigData, changes *governanceChanges) {
	left := map[string]bool{}
	for i := range configData.Governance.ModelConfigs {
		mc := &configData.Governance.ModelConfigs[i]
		if mc.ScopeID == nil || !configstore.ModelConfigsAreLimits(mc.Scope) || configstore.LimitIsModelConfig(mc.Scope, mc.ModelName) {
			continue
		}
		left[mc.ID] = true
		logger.Error("config.json: model config %q on model %q of %s %q is not applied: a limit on every model is the %s's own and is set with the %s",
			mc.ID, mc.ModelName, mc.Scope, *mc.ScopeID, mc.Scope, mc.Scope)
	}
	leaveOutModelConfigs(configData.Governance, changes, left)
}

// leaveOutModelConfigs takes the model configs with these IDs out of the file and changes. Their budgets stay, without an
// owner.
func leaveOutModelConfigs(file *configstore.GovernanceConfig, changes *governanceChanges, ids map[string]bool) {
	for _, configs := range []*[]configstoreTables.TableModelConfig{&file.ModelConfigs, &changes.modelConfigsToAdd, &changes.modelConfigsToUpdate} {
		*configs = slices.DeleteFunc(*configs, func(mc configstoreTables.TableModelConfig) bool { return ids[mc.ID] })
	}
	for _, budgets := range [][]configstoreTables.TableBudget{file.Budgets, changes.budgetsToAdd, changes.budgetsToUpdate} {
		for i := range budgets {
			if b := &budgets[i]; b.ModelConfigID != nil && ids[*b.ModelConfigID] {
				b.ModelConfigID = nil
			}
		}
	}
}

// writeAsRows adds to changes the budgets and rate limits the file took from a limit for another owner, and makes
// an update of each addition whose ID a kept row still has.
func writeAsRows(ctx context.Context, tx *gorm.DB, budgets []configstoreTables.TableBudget, rateLimits []configstoreTables.TableRateLimit, changes *governanceChanges) error {
	budgets, rateLimits = slices.Concat(changes.budgetsToAdd, budgets), slices.Concat(changes.rateLimitsToAdd, rateLimits)
	changes.budgetsToAdd, changes.rateLimitsToAdd = nil, nil
	var ids []string
	for i := range budgets {
		ids = append(ids, budgets[i].ID)
	}
	there, err := storedRowIDs(tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}), ids)
	if err != nil {
		return err
	}
	for _, b := range budgets {
		if there[b.ID] {
			changes.budgetsToUpdate = append(changes.budgetsToUpdate, b)
		} else {
			changes.budgetsToAdd = append(changes.budgetsToAdd, b)
		}
	}
	ids = nil
	for i := range rateLimits {
		ids = append(ids, rateLimits[i].ID)
	}
	if there, err = storedRowIDs(tx.WithContext(ctx).Model(&configstoreTables.TableRateLimit{}), ids); err != nil {
		return err
	}
	for _, rl := range rateLimits {
		if there[rl.ID] {
			changes.rateLimitsToUpdate = append(changes.rateLimitsToUpdate, rl)
		} else {
			changes.rateLimitsToAdd = append(changes.rateLimitsToAdd, rl)
		}
	}
	return nil
}

// findTakenRows notes the budgets and rate limits that are rows now and that a limit of the file has.
func (g *limitSync) findTakenRows(ctx context.Context, tx *gorm.DB) error {
	var budgets, rateLimits []string
	for i := range g.steps {
		for _, row := range g.steps[i].rows() {
			switch row.Kind {
			case configstoreTables.V2KindBudget:
				budgets = append(budgets, row.V2ID)
			case configstoreTables.V2KindRateLimit:
				rateLimits = append(rateLimits, row.V2ID)
			}
		}
	}
	db := tx.WithContext(ctx)
	rows, err := storedRowIDs(configstore.WithoutKeptBudgets(db.Model(&configstoreTables.TableBudget{})), budgets)
	if err != nil {
		return err
	}
	g.takenBudgets = slices.Sorted(maps.Keys(rows))
	if rows, err = storedRowIDs(configstore.WithoutKeptRateLimits(db.Model(&configstoreTables.TableRateLimit{})), rateLimits); err != nil {
		return err
	}
	g.takenRateLimits = slices.Sorted(maps.Keys(rows))
	return nil
}

// removeTakenRows deletes the rows findTakenRows noted, once their owners are written without them. A rate limit that
// an owner this sync does not write still names stays as that owner's.
func (g *limitSync) removeTakenRows(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, locks *governanceLimitLocks) error {
	if err := lockGovernanceLimits(ctx, tx, locks, g.takenBudgets, g.takenRateLimits); err != nil {
		return err
	}
	for _, id := range g.takenBudgets {
		if err := store.DeleteBudget(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to remove budget %s, which a limit has now: %w", id, err)
		}
	}
	for _, id := range g.takenRateLimits {
		err := configstore.RunInSavepoint(ctx, tx, "bifrost_taken_rate_limit", func() error { return store.DeleteRateLimit(ctx, id, tx) })
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			logger.Warn("rate limit %s is part of a limit of %s now and another owner still names it, which keeps its own: %v", id, g.file.rateLimitPlaces[id], err)
		}
	}
	return nil
}

// storedRowIDs says which of ids the query rows has a row for.
func storedRowIDs(rows *gorm.DB, ids []string) (map[string]bool, error) {
	rows = rows.Session(&gorm.Session{})
	there := map[string]bool{}
	for page := range slices.Chunk(ids, 500) {
		var found []string
		if err := rows.Where("id IN ?", page).Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			there[id] = true
		}
	}
	return there, nil
}

// checkBudgetCap refuses a budget no row could hold: as a window, a cap without a period would never reset.
func checkBudgetCap(b *configstoreTables.TableBudget) error {
	caps := configstoreTables.TableBudget{MaxLimit: b.MaxLimit, ResetDuration: b.ResetDuration, ResetConfig: b.ResetConfig}
	return caps.BeforeSave(nil)
}

// checkListedCaps refuses a budget of governance.budgets, or a rate limit of governance.rate_limits, that this sync applies
// to a limit and that no row could hold. One that no limit gets from the file is not a cap: a row refuses its own.
func (g *limitSync) checkListedCaps(changes *governanceChanges) error {
	for _, b := range slices.Concat(changes.budgetsToAdd, changes.budgetsToUpdate) {
		if _, given := g.file.budgetPlaces[b.ID]; given {
			if err := checkBudgetCap(&b); err != nil {
				return fmt.Errorf("budget %q: %w", b.ID, err)
			}
		}
	}
	for _, rl := range slices.Concat(changes.rateLimitsToAdd, changes.rateLimitsToUpdate) {
		if _, given := g.file.rateLimitPlaces[rl.ID]; given {
			if err := rl.BeforeSave(nil); err != nil {
				return fmt.Errorf("rate limit %q: %w", rl.ID, err)
			}
		}
	}
	return nil
}

// checkCaps refuses an entry this sync applies that states such a budget or rate limit itself. In an entry that was there
// before, a model config's own caps and the own rate limit of a virtual key or of its provider config do not stop the start:
// what is stored stays in place of such a cap, and a line says so. An owner that outside reports has no limit from the file.
func (g *limitSync) checkCaps(ctx context.Context, tx *gorm.DB, file *configstore.GovernanceConfig, changes *governanceChanges, outside func(configstoreTables.LimitPlace) bool) error {
	// own checks the rate limit an entry states itself, in place of which stored stays when the entry is not new.
	own := func(entry string, isNew func() (bool, error), rateLimit **configstoreTables.TableRateLimit, stored string) error {
		if *rateLimit == nil {
			return nil
		}
		err := (*rateLimit).BeforeSave(nil)
		if err == nil {
			return nil
		}
		if added, lookupErr := isNew(); lookupErr != nil {
			return lookupErr
		} else if added {
			return fmt.Errorf("the rate limit of %s: %w", entry, err)
		}
		*rateLimit = nil
		if i := slices.IndexFunc(g.before.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return rl.ID == stored }); i >= 0 {
			kept := g.before.RateLimits[i]
			*rateLimit = &kept
			logger.Error("config.json: the rate limit of %s stays as it was: %v", entry, err)
		} else {
			logger.Error("config.json: the rate limit of %s is left out: %v", entry, err)
		}
		return nil
	}
	// isNew reports a model config there was none of. One without a cap is no limit, and when the upgrade made the limits,
	// only its old row says that it was there.
	isNew := func(mc *configstoreTables.TableModelConfig) (bool, error) {
		if known := findModelConfig(g.before.ModelConfigs, mc.ID) != nil; known || tx == nil {
			return !known, nil
		}
		var rows int64
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).Where("id = ?", mc.ID).Count(&rows).Error; err != nil {
			return false, fmt.Errorf("failed to look up model config %q: %w", mc.ID, err)
		}
		return rows == 0, nil
	}
	for i := range file.ModelConfigs {
		mc := &file.ModelConfigs[i]
		if !configstore.ModelConfigsAreLimits(mc.Scope) || !g.modelConfigs[modelConfigPlace(mc)] {
			continue
		}
		entry, stored := fmt.Sprintf("model config %q", mc.ID), findModelConfig(g.before.ModelConfigs, mc.ID)
		var budgets []configstoreTables.TableBudget
		for _, b := range mc.Budgets {
			err := checkBudgetCap(&b)
			if err != nil {
				if added, lookupErr := isNew(mc); lookupErr != nil {
					return lookupErr
				} else if added {
					return fmt.Errorf("budget %q of %s: %w", b.ID, entry, err)
				}
				held := slices.IndexFunc(g.before.Budgets, func(s configstoreTables.TableBudget) bool { return s.ID == b.ID })
				if held < 0 {
					logger.Error("config.json: budget %q of %s is left out: %v", b.ID, entry, err)
					continue
				}
				logger.Error("config.json: budget %q of %s stays as it was: %v", b.ID, entry, err)
				b = g.before.Budgets[held]
			}
			budgets = append(budgets, b)
		}
		mc.Budgets = budgets
		var rateLimitID string
		if stored != nil && stored.RateLimitID != nil {
			rateLimitID = *stored.RateLimitID
		}
		if err := own(entry, func() (bool, error) { return isNew(mc) }, &mc.RateLimit, rateLimitID); err != nil {
			return err
		}
	}
	for _, o := range limitOwners {
		stored := map[string][]ownerLimits{} // by the ID of the owner
		for _, e := range o.entries(g.before) {
			stored[e.id] = e.limits
		}
		for _, e := range o.entries(file) {
			if !g.owners[ownerID{o.scope, e.id}] || outside(ownerPlace(o.scope, e.id)) {
				continue
			}
			for _, l := range e.limits {
				entry := fmt.Sprintf("%s %q", o.noun, e.id)
				if l.provider != "" {
					entry += " on provider " + l.provider
				}
				for j := range *l.budgets {
					if err := checkBudgetCap(&(*l.budgets)[j]); err != nil {
						return fmt.Errorf("budget %q of %s: %w", (*l.budgets)[j].ID, entry, err)
					}
				}
				added, rateLimitID := true, ""
				for _, s := range stored[e.id] {
					if s.provider == l.provider {
						added, rateLimitID = o.link != configstoreTables.V2LinkModelConfig, s.rateLimitName()
					}
				}
				place := ownerPlace(o.scope, e.id)
				place.Provider = l.provider
				for j := range g.before.ModelConfigs { // the limit of an owner that has model configs is shown as one of them
					if mc := &g.before.ModelConfigs[j]; rateLimitID == "" && mc.RateLimitID != nil && modelConfigPlace(mc) == place {
						rateLimitID = *mc.RateLimitID
					}
				}
				if err := own(entry, func() (bool, error) { return added, nil }, l.rateLimit, rateLimitID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// note records which entries this sync applies. A model config without a cap that the store knows nothing of is none of
// them: no limit keeps its hash, so it would look new at every start and clear what the dashboard gave its place.
func (g *limitSync) note(changes *governanceChanges) {
	for _, set := range [][]configstoreTables.TableBudget{changes.budgetsToAdd, changes.budgetsToUpdate} {
		for i := range set {
			g.budgets[set[i].ID] = true
		}
	}
	for _, set := range [][]configstoreTables.TableRateLimit{changes.rateLimitsToAdd, changes.rateLimitsToUpdate} {
		for i := range set {
			g.rateLimits[set[i].ID] = true
		}
	}
	for _, config := range changes.ownerRows() {
		for _, o := range limitOwners {
			for _, e := range o.entries(config) {
				g.owners[ownerID{o.scope, e.id}] = true
				for _, l := range e.limits {
					for _, b := range *l.budgets {
						if !o.keepsBudgets && b.ID != "" {
							g.budgets[b.ID] = true
						}
					}
				}
			}
		}
	}
	for i := range changes.modelConfigsToUpdate {
		g.modelConfigs[modelConfigPlace(&changes.modelConfigsToUpdate[i])] = true
	}
	for i := range changes.modelConfigsToAdd {
		if mc := &changes.modelConfigsToAdd[i]; len(budgetIDsOf(mc)) > 0 || len(mc.Budgets) > 0 || mc.RateLimitID != nil || mc.RateLimit != nil {
			g.modelConfigs[modelConfigPlace(mc)] = true
		}
	}
	for _, set := range [][]configstoreTables.TableProvider{changes.providersToAdd, changes.providersToUpdate} {
		for i := range set {
			g.providers[providerPlace(set[i].Name)] = true
		}
	}
}

// providerPlace is the place of a provider's own limit.
func providerPlace(name string) configstoreTables.LimitPlace {
	return configstoreTables.LimitPlace{Scope: configstoreTables.ModelConfigScopeGlobal, Provider: name, Model: configstoreTables.ModelConfigAllModels}
}

// effective is the file's governance section with what the store has now in place of each entry that is a limit and that
// this sync does not apply, so a limit made from both has the file's caps of one and the stored caps of the other. An
// unsettled entry's stored cap is its window's, which another entry may have lowered, so the file's counts when it is
// higher; a window above it was raised in the dashboard.
func (g *limitSync) effective(file *configstore.GovernanceConfig) *configstore.GovernanceConfig {
	out := *file
	out.Budgets, out.RateLimits, out.ModelConfigs = slices.Clone(file.Budgets), slices.Clone(file.RateLimits), slices.Clone(file.ModelConfigs)
	held, heldRateLimits := map[string]*configstoreTables.TableBudget{}, map[string]*configstoreTables.TableRateLimit{}
	for i := range g.before.Budgets {
		held[g.before.Budgets[i].ID] = &g.before.Budgets[i]
	}
	for i := range g.before.RateLimits {
		heldRateLimits[g.before.RateLimits[i].ID] = &g.before.RateLimits[i]
	}
	storedBudget := func(b *configstoreTables.TableBudget) {
		if s := held[b.ID]; s != nil && !g.budgets[b.ID] {
			if !g.unsettled[limitEntryID{configstoreTables.V2KindBudget, b.ID}] || s.MaxLimit > b.MaxLimit {
				b.MaxLimit = s.MaxLimit
			}
			b.ResetDuration, b.ResetConfig, b.ConfigHash = s.ResetDuration, s.ResetConfig, s.ConfigHash
		}
	}
	storedRateLimit := func(rl *configstoreTables.TableRateLimit) {
		if s := heldRateLimits[rl.ID]; s != nil && !g.rateLimits[rl.ID] {
			stored := *s
			if g.unsettled[limitEntryID{configstoreTables.V2KindRateLimit, rl.ID}] {
				stored.TokenMaxLimit, stored.RequestMaxLimit = higherCap(stored.TokenMaxLimit, rl.TokenMaxLimit), higherCap(stored.RequestMaxLimit, rl.RequestMaxLimit)
			}
			*rl = stored
		}
	}
	listed := map[string]bool{}
	for i := range out.Budgets {
		storedBudget(&out.Budgets[i])
	}
	for i := range out.RateLimits {
		storedRateLimit(&out.RateLimits[i])
		listed[out.RateLimits[i].ID] = true
	}
	names := func(id *string) bool { return id == nil || listed[strings.TrimSpace(*id)] }
	var without []rateLimitClaim // of the entries this sync does not apply, which name a rate limit and are stored without it
	for i := range out.ModelConfigs {
		mc := &out.ModelConfigs[i]
		if !configstore.ModelConfigsAreLimits(mc.Scope) && !names(mc.RateLimitID) {
			mc.RateLimitID = nil // its own row keeps the stored rate limit, which none of these limits can have
		}
		stored := findModelConfig(g.before.ModelConfigs, mc.ID)
		if !configstore.ModelConfigsAreLimits(mc.Scope) || stored == nil || g.modelConfigs[modelConfigPlace(mc)] {
			continue
		}
		mc.ModelName, mc.Provider, mc.CalendarAligned = stored.ModelName, stored.Provider, stored.CalendarAligned
		if mc.RateLimitID != nil && (stored.RateLimitID == nil || *stored.RateLimitID != *mc.RateLimitID) {
			without = append(without, rateLimitClaim{ownerLimits{rateLimitID: &mc.RateLimitID, rateLimit: &mc.RateLimit}, mc.RateLimitID, mc.RateLimit})
			mc.RateLimitID = nil // the dashboard removed it, or another entry has it
		}
		if ids := budgetIDsOf(mc); len(ids) > 0 {
			mc.BudgetIDs = slices.DeleteFunc(ids, func(id string) bool { return held[id] == nil })
			if len(mc.BudgetIDs) == 0 {
				mc.BudgetIDs = []string{}
			}
		}
	}

	has := map[configstoreTables.LimitPlace][]string{} // the rate limits an owner's entry and its model config gave each stored limit
	onAny := map[string]bool{}                         // those some stored limit has
	placed := map[configstoreTables.LimitPlace]bool{}  // where the stored limits are
	for i := range g.stored {
		l := &g.stored[i]
		placed[storedPlace(&l.TableLimit)] = true
		for _, row := range rateLimitRows(l) {
			if rateLimitOf(l, &row) == nil {
				continue
			}
			onAny[row.V2ID] = true
			if row.Link == limitLinkOf(l.Scope) {
				place := storedPlace(&l.TableLimit)
				has[place] = append(has[place], row.V2ID)
			}
		}
	}
	for _, o := range limitOwners {
		o.detach(&out)
	}
	for _, o := range limitOwners {
		stored := map[string]*ownerEntry{}
		was := o.entries(g.before)
		for j := range was {
			stored[was[j].id] = &was[j]
		}
		for _, e := range o.entries(&out) {
			if g.owners[ownerID{o.scope, e.id}] || stored[e.id] == nil {
				for _, l := range e.limits {
					if o.keepsBudgets {
						*l.budgets = slices.Clone(*l.budgets)
						for j := range *l.budgets {
							storedBudget(&(*l.budgets)[j])
						}
					}
					if o.keepsRateLimit && *l.rateLimit != nil {
						rl := **l.rateLimit
						storedRateLimit(&rl)
						*l.rateLimit = &rl
					}
				}
				continue
			}
			// The stored caps of what the entry declares, without what the dashboard removed. A budget governance.budgets
			// lists too has the caps that row was edited to.
			*e.aligned = *stored[e.id].aligned
			for _, l := range e.limits {
				if place := l.place(o, e.id); !placed[place] && g.arrives(place, stored[e.id].savedAt) {
					g.arrived[place] = true // nothing of it was ever stored, so the dashboard removed nothing
					continue
				}
				*l.budgets = slices.DeleteFunc(slices.Clone(*l.budgets), func(b configstoreTables.TableBudget) bool { return held[b.ID] == nil })
				for j := range *l.budgets {
					b := &(*l.budgets)[j]
					if i := slices.IndexFunc(out.Budgets, func(row configstoreTables.TableBudget) bool { return row.ID == b.ID }); i >= 0 {
						b.MaxLimit, b.ResetDuration, b.ResetConfig, b.ConfigHash = out.Budgets[i].MaxLimit, out.Budgets[i].ResetDuration, out.Budgets[i].ResetConfig, out.Budgets[i].ConfigHash
					}
					storedBudget(b)
				}
				if l.budgetID != nil && *l.budgetID != nil && held[**l.budgetID] == nil {
					*l.budgetID = nil
				}
				if id := l.rateLimitName(); id == "" || !slices.Contains(has[l.place(o, e.id)], id) {
					without = append(without, rateLimitClaim{l, *l.rateLimitID, *l.rateLimit})
					*l.rateLimitID, *l.rateLimit = nil, nil
				} else if *l.rateLimit != nil {
					rl := **l.rateLimit
					storedRateLimit(&rl)
					*l.rateLimit = &rl
				}
			}
		}
	}
	giveRateLimits(&out, without, onAny)
	return &out
}

// arrives reports whether an unchanged entry's limit at place, where none is stored, is still to be: it is on a provider
// that was not configured when its owner was last saved, savedAt. Storing it saves the owner's row.
func (g *limitSync) arrives(place configstoreTables.LimitPlace, savedAt time.Time) bool {
	if place.Provider == "" || savedAt.IsZero() {
		return false
	}
	return slices.ContainsFunc(g.before.Providers, func(p configstoreTables.TableProvider) bool {
		return p.Name == place.Provider && p.CreatedAt.After(savedAt)
	})
}

// rateLimitClaim is what an entry of config.json said about its rate limit: the one it names or states itself.
type rateLimitClaim struct {
	limits ownerLimits
	id     *string
	own    *configstoreTables.TableRateLimit
}

// giveRateLimits gives each rate limit that a stored limit has and no entry of file names any more to the entries of claims
// that name it, so it does not stay with an owner the file took it from, or with nobody, only because nothing in their
// hashes shows the change. One that no stored limit has does not come back: the dashboard removed it.
func giveRateLimits(file *configstore.GovernanceConfig, claims []rateLimitClaim, stored map[string]bool) {
	named := map[string]bool{}
	for i := range file.ModelConfigs {
		if mc := &file.ModelConfigs[i]; configstore.ModelConfigsAreLimits(mc.Scope) {
			named[(&ownerLimits{rateLimitID: &mc.RateLimitID, rateLimit: &mc.RateLimit}).rateLimitName()] = true
		}
	}
	for _, o := range limitOwners {
		for _, e := range o.entries(file) {
			for _, l := range e.limits {
				named[l.rateLimitName()] = true
			}
		}
	}
	for _, c := range claims {
		if id := (&ownerLimits{rateLimitID: &c.id, rateLimit: &c.own}).rateLimitName(); stored[id] && !named[id] {
			*c.limits.rateLimitID, *c.limits.rateLimit = c.id, c.own
		}
	}
}

// higherCap is the higher of a stored cap and the file's, nil when none is stored.
func higherCap(stored, file *int64) *int64 {
	if stored == nil || file == nil || *stored >= *file {
		return stored
	}
	return file
}

// limitLinker is a model config or provider that names budgets and a rate limit, for validateLinks. applied is whether
// this sync applies its entry.
type limitLinker struct {
	kind, id              string
	budgetID, rateLimitID *string
	budgetIDs             []string
	asLimit, applied      bool
}

// limitLinkers lists the model configs and providers there are after this start: the file's, and the stored ones it
// neither has nor removes. A rate limit that the entry of an owner in the file names is that entry's and none of a stored
// model config's, as which the owner's limit is shown: declaredLimits settles who has one that two entries name.
func (g *limitSync) limitLinkers(configData *ConfigData, changes *governanceChanges) ([]limitLinker, error) {
	file := configData.Governance
	removes := func(section string) bool {
		return configData.isConfigJSONSourceOfTruth() && configData.governanceSectionPresent(section)
	}
	applied := map[string]bool{}
	for _, set := range [][]configstoreTables.TableModelConfig{changes.modelConfigsToAdd, changes.modelConfigsToUpdate} {
		for i := range set {
			applied[set[i].ID] = true
		}
	}
	ofOwners := map[string]bool{}
	for _, o := range limitOwners {
		for _, e := range o.entries(file) {
			for _, l := range e.limits {
				ofOwners[strings.TrimSpace(l.rateLimitName())] = true
			}
		}
	}
	var linkers []limitLinker
	inFile := map[string]bool{}
	for i := range file.ModelConfigs {
		mc := &file.ModelConfigs[i]
		inFile[mc.ID] = true
		linkers = append(linkers, limitLinker{kind: "model config", id: mc.ID, budgetID: mc.BudgetID, rateLimitID: mc.RateLimitID, budgetIDs: mc.BudgetIDs,
			asLimit: configstore.ModelConfigsAreLimits(mc.Scope), applied: applied[mc.ID]})
	}
	for i := range g.before.ModelConfigs {
		if mc := &g.before.ModelConfigs[i]; !inFile[mc.ID] && !(removes("model_configs") && fileManagedModelConfigScope(mc.Scope)) {
			l := limitLinker{kind: "model config", id: mc.ID, rateLimitID: mc.RateLimitID, asLimit: configstore.ModelConfigsAreLimits(mc.Scope)}
			if l.rateLimitID != nil && ofOwners[*l.rateLimitID] {
				l.rateLimitID = nil
			}
			linkers = append(linkers, l)
		}
	}
	stored, listed := map[string]bool{}, map[string]bool{}
	for i := range g.before.Providers {
		stored[g.before.Providers[i].Name] = true
	}
	for i := range file.Providers {
		p := &file.Providers[i]
		if p.Name == "" {
			continue
		}
		listed[p.Name] = true
		if !stored[p.Name] {
			return nil, fmt.Errorf("failed to create provider governance mapping for %s: no provider row found (budget_id=%v, rate_limit_id=%v)", p.Name, p.BudgetID, p.RateLimitID)
		}
		linkers = append(linkers, limitLinker{kind: "provider", id: p.Name, budgetID: p.BudgetID, rateLimitID: p.RateLimitID, asLimit: true, applied: g.providers[providerPlace(p.Name)]})
	}
	for i := range g.before.Providers {
		if p := &g.before.Providers[i]; !listed[p.Name] && !removes("providers") {
			linkers = append(linkers, limitLinker{kind: "provider", id: p.Name, budgetID: p.BudgetID, rateLimitID: p.RateLimitID, asLimit: true})
		}
	}
	return linkers, nil
}

// validateLinks refuses an applied entry that names a budget or rate limit that does not exist, and one that names what
// another owner has when either of the two is a limit. validateModelConfigGovernanceOwnership asks the same
// of the others from the stored rows. Two more are declaredLimits' to report: what the section of a file that decides leaves
// out, and a budget in the budget_ids of a model config that a provider or another one has as its budget_id.
func (g *limitSync) validateLinks(configData *ConfigData, changes *governanceChanges) error {
	linkers, err := g.limitLinkers(configData, changes)
	if err != nil {
		return err
	}
	file := configData.Governance
	leftOut := func(section string) bool {
		return configData.isConfigJSONSourceOfTruth() && configData.governanceSectionPresent(section)
	}
	budgets, rateLimits, teamOf := map[string]*configstoreTables.TableBudget{}, map[string]bool{}, map[string]string{}
	stated := statedBudgets(file) // an owner's entry can state the budget of a provider, which is written after it
	for _, governance := range []*configstore.GovernanceConfig{g.before, file} {
		for i := range governance.Budgets {
			budgets[governance.Budgets[i].ID] = &governance.Budgets[i]
		}
		for i := range governance.RateLimits {
			rateLimits[governance.RateLimits[i].ID] = true
		}
	}
	// Teams are written before model configs and providers: one this sync applies has let go of what its entry no longer names.
	applied := slices.Concat(changes.teamsToAdd, changes.teamsToUpdate)
	held := slices.DeleteFunc(slices.Clone(g.before.Teams), func(t configstoreTables.TableTeam) bool {
		return slices.ContainsFunc(applied, func(a configstoreTables.TableTeam) bool { return a.ID == t.ID })
	})
	for _, team := range append(held, applied...) {
		if team.RateLimitID != nil {
			teamOf[strings.TrimSpace(*team.RateLimitID)] = team.ID
		}
	}
	// other refuses id when another owner's own row names it.
	other := func(l *limitLinker, field, id string, link func(*limitLinker) *string) error {
		if id == "" {
			return nil
		}
		for i := range linkers {
			o := &linkers[i]
			if named := link(o); (o.kind != l.kind || o.id != l.id) && (o.asLimit || l.asLimit) && named != nil && strings.TrimSpace(*named) == id {
				return fmt.Errorf("%s %q is already linked to %s %q; cannot link to %s %q", field, id, o.kind, o.id, l.kind, l.id)
			}
		}
		return nil
	}
	validBudget := func(l *limitLinker, id string) error {
		if id = strings.TrimSpace(id); id == "" {
			return nil
		}
		b := budgets[id]
		if b == nil {
			if l.asLimit && (leftOut("budgets") || l.kind == "provider" && stated[id]) {
				return nil
			}
			return fmt.Errorf("budget_id %q referenced by %s %q does not exist", id, l.kind, l.id)
		}
		if b.TeamID != nil || b.VirtualKeyID != nil || b.ProviderConfigID != nil {
			return fmt.Errorf("budget_id %q is already owned by another governance entity and cannot be linked to %s %q", id, l.kind, l.id)
		}
		return nil
	}
	validRateLimit := func(l *limitLinker, id string) error {
		if id = strings.TrimSpace(id); id == "" {
			return nil
		}
		if !rateLimits[id] && l.asLimit && leftOut("rate_limits") {
			return nil
		}
		if !rateLimits[id] {
			return fmt.Errorf("rate_limit_id %q referenced by %s %q does not exist", id, l.kind, l.id)
		}
		if err := other(l, "rate_limit_id", id, func(o *limitLinker) *string { return o.rateLimitID }); err != nil {
			return err
		}
		if team, held := teamOf[id]; held {
			return fmt.Errorf("rate_limit_id %q is already linked to team %q; cannot link to %s %q", id, team, l.kind, l.id)
		}
		return nil
	}
	for i := range linkers {
		l := &linkers[i]
		if !l.applied {
			continue
		}
		if l.budgetID != nil {
			if err := validBudget(l, *l.budgetID); err != nil {
				return err
			}
			if err := other(l, "budget_id", strings.TrimSpace(*l.budgetID), func(o *limitLinker) *string { return o.budgetID }); err != nil {
				return err
			}
		}
		if l.rateLimitID != nil {
			if err := validRateLimit(l, *l.rateLimitID); err != nil {
				return err
			}
		}
		for _, id := range l.budgetIDs {
			if err := validBudget(l, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// withoutLimits takes what is a limit out of the merged governance config, which the prune then compares with the file:
// save has removed what the file no longer has.
func (g *limitSync) withoutLimits(governance *configstore.GovernanceConfig) {
	asLimit, rateLimits := map[string]bool{}, map[string]bool{}
	for i := range g.stored {
		l := &g.stored[i]
		for _, w := range l.Windows {
			asLimit[w.ID] = true
		}
		for _, row := range l.V2Rows {
			switch row.Kind {
			case configstoreTables.V2KindBudget:
				asLimit[row.V2ID] = true
			case configstoreTables.V2KindRateLimit:
				rateLimits[row.V2ID] = true
			}
		}
	}
	governance.Budgets = slices.DeleteFunc(governance.Budgets, func(b configstoreTables.TableBudget) bool {
		return asLimit[b.ID] || g.has(configstoreTables.V2KindBudget, b.ID)
	})
	governance.RateLimits = slices.DeleteFunc(governance.RateLimits, func(rl configstoreTables.TableRateLimit) bool {
		return rateLimits[rl.ID] || g.has(configstoreTables.V2KindRateLimit, rl.ID)
	})
	governance.ModelConfigs = slices.DeleteFunc(governance.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return configstore.ModelConfigsAreLimits(mc.Scope) })
}

// storedPlace is the place of a stored limit.
func storedPlace(l *configstoreTables.TableLimit) configstoreTables.LimitPlace {
	place := configstoreTables.LimitPlace{Scope: l.Scope, Model: l.Model}
	if l.ScopeID != nil {
		place.ScopeID = *l.ScopeID
	}
	if l.Provider != nil {
		place.Provider = *l.Provider
	}
	return place
}

// unsaved lists the owners whose entry in file states a limit that their own stored one lacks, whoever else has it. A start
// saves it also when the entry did not change.
func (g *limitSync) unsaved(file *configstore.GovernanceConfig) []ownerID {
	type placed struct {
		place configstoreTables.LimitPlace
		entry limitEntryID
	}
	places, stored := map[configstoreTables.LimitPlace]bool{}, map[placed]bool{}
	for i := range g.stored {
		place := storedPlace(&g.stored[i].TableLimit)
		places[place] = true
		for _, row := range g.stored[i].V2Rows {
			stored[placed{place, limitEntryID{row.Kind, row.V2ID}}] = true
		}
	}
	missing := map[ownerID]bool{}
	note := func(id ownerID, provider, kind, entry string) {
		place := ownerPlace(id.scope, id.id)
		place.Provider = provider
		if !places[place] || entry != "" && !stored[placed{place, limitEntryID{kind, entry}}] {
			missing[id] = true
		}
	}
	for i := range file.Budgets {
		b := &file.Budgets[i]
		if o := budgetNames(b); o != nil {
			note(ownerID{o.scope, **o.budget(b)}, "", configstoreTables.V2KindBudget, b.ID)
		}
	}
	for _, o := range limitOwners {
		for _, e := range o.entries(file) {
			id := ownerID{o.scope, e.id}
			for _, l := range e.limits {
				for j := range *l.budgets {
					note(id, l.provider, configstoreTables.V2KindBudget, (*l.budgets)[j].ID)
				}
				if l.budgetID != nil && *l.budgetID != nil {
					note(id, l.provider, configstoreTables.V2KindBudget, strings.TrimSpace(**l.budgetID))
				}
				if name := l.rateLimitName(); name != "" || *l.rateLimit != nil {
					note(id, l.provider, configstoreTables.V2KindRateLimit, name)
				}
			}
		}
	}
	return slices.Collect(maps.Keys(missing))
}

// has reports whether a limit has the budget or rate limit id after this start.
func (g *limitSync) has(kind, id string) bool {
	places := g.file.budgetPlaces
	if kind == configstoreTables.V2KindRateLimit {
		places = g.file.rateLimitPlaces
	}
	if place, placed := places[id]; placed {
		return limitsHaveWindows(place.Scope)
	}
	return slices.ContainsFunc(g.steps, func(s limitStep) bool {
		return slices.ContainsFunc(s.kept, func(c keptCap) bool { return c.row.Kind == kind && c.row.V2ID == id })
	})
}

// rows lists the entries of config.json the limit of s is made from.
func (s *limitStep) rows() []configstoreTables.TableLimitV2Row {
	var rows []configstoreTables.TableLimitV2Row
	if s.file != nil {
		rows = append(rows, s.file.Rows...)
	}
	for _, c := range s.kept {
		if c.row.V2ID != "" && !slices.ContainsFunc(rows, sameEntry(&c.row)) {
			rows = append(rows, c.row)
		}
	}
	return rows
}

// sameEntry matches the rows that stand for the entry row does.
func sameEntry(row *configstoreTables.TableLimitV2Row) func(configstoreTables.TableLimitV2Row) bool {
	return func(r configstoreTables.TableLimitV2Row) bool { return r.Kind == row.Kind && r.V2ID == row.V2ID }
}

// pair finds the stored limit each limit of the file is saved over, and what becomes of the other stored ones, in the
// order save writes them. A limit whose model config names another place now goes there with its usage, once that place
// is free or left by one that went before it. The others take what is stored at their place.
func (g *limitSync) pair() {
	at, byID := map[configstoreTables.LimitPlace]*configstore.StoredLimit{}, map[string]*configstore.StoredLimit{}
	for i := range g.stored {
		l := &g.stored[i]
		at[storedPlace(&l.TableLimit)], byID[l.ID] = l, l
	}
	for i := range g.stored { // a model config that joined a limit has another ID than the limit
		var configs []string
		for _, row := range g.stored[i].V2Rows {
			if row.Kind == configstoreTables.V2KindModelConfig {
				configs = append(configs, row.V2ID)
			}
		}
		if len(configs) == 1 && byID[configs[0]] == nil {
			byID[configs[0]] = &g.stored[i]
		}
	}
	g.steps, g.left = nil, map[string]bool{}
	done := map[string]bool{}
	var parts []*configstore.StoredLimit // the parts of split limits that stay
	whole := map[string]*configstore.StoredLimit{}
	add := func(l *fileLimit, held, from *configstore.StoredLimit) *limitStep {
		s := limitStep{place: l.LimitPlace, file: l, stored: held, from: from}
		if held != nil {
			done[held.ID], s.whole = true, whole[held.ID]
			s.kept = g.keptCaps(l.LimitPlace, l, held, from)
		}
		g.steps = append(g.steps, s)
		return &g.steps[len(g.steps)-1]
	}
	placed := make([]bool, len(g.file.Limits))
	for went := true; went; {
		went = false
		for i := range g.file.Limits {
			l := &g.file.Limits[i]
			held, own := at[l.LimitPlace], byID[l.ID]
			if !limitsHaveWindows(l.Scope) || placed[i] || own == nil || done[own.ID] || storedPlace(&own.TableLimit) == l.LimitPlace || held != nil && !done[held.ID] {
				continue
			}
			from := storedPlace(&own.TableLimit)
			if !fileStatesLimitsOf(from.Scope) {
				continue // that limit stays with its owner: the config's caps and usage go to a new one
			}
			id := from.DerivedLimitID()
			if byID[id] != nil {
				id = uuid.NewString()
			}
			rest, staying := splitLimit(own, id, func(row *configstoreTables.TableLimitV2Row) bool { return g.staysWithout(row, from) })
			if staying != nil {
				at[from], whole[own.ID], whole[id] = staying, own, own
				parts = append(parts, staying)
			}
			add(l, rest, nil).staying = staying
			placed[i], went = true, true
		}
	}
	from := make([]*configstore.StoredLimit, len(g.file.Limits))
	for i := range g.file.Limits {
		l := &g.file.Limits[i]
		if own := byID[l.ID]; !placed[i] && limitsHaveWindows(l.Scope) && own != nil && !done[own.ID] && storedPlace(&own.TableLimit) != l.LimitPlace {
			from[i], g.left[own.ID] = own, true
		}
	}
	for i := range g.file.Limits {
		l := &g.file.Limits[i]
		if placed[i] || !limitsHaveWindows(l.Scope) {
			continue
		}
		held := at[l.LimitPlace]
		if held != nil && done[held.ID] {
			held = nil
		}
		add(l, held, from[i])
	}
	gone := func(l *configstore.StoredLimit) limitStep {
		place := storedPlace(&l.TableLimit)
		return limitStep{place: place, stored: l, whole: whole[l.ID], kept: g.keptCaps(place, &fileLimit{LimitPlace: place}, l, nil)}
	}
	// The limits the file no longer has go before the ones it adds, which may take their place, and the part that stays of a
	// split one after the other.
	var first []limitStep
	for i := range g.stored {
		if l := &g.stored[i]; !done[l.ID] {
			first = append(first, gone(l))
		}
	}
	g.steps = append(first, g.steps...)
	for _, l := range parts {
		if !done[l.ID] {
			g.steps = append(g.steps, gone(l))
		}
	}
}

// staysWithout reports whether what row stands for stays at place when the model config there leaves it: a provider's own,
// or one that an entry of the file still states there.
func (g *limitSync) staysWithout(row *configstoreTables.TableLimitV2Row, place configstoreTables.LimitPlace) bool {
	var to configstoreTables.LimitPlace
	given := false
	switch row.Kind {
	case configstoreTables.V2KindBudget:
		to, given = g.file.budgetPlaces[row.V2ID]
	case configstoreTables.V2KindRateLimit:
		to, given = g.file.rateLimitPlaces[row.V2ID]
	}
	return row.Link == configstoreTables.V2LinkConfigProvider || given && to == place
}

// splitLimit makes two of l, whose model config leaves its place: what the entries stays reports have of it, which is the
// limit id there, and the rest, nil and l when they have nothing of it. A window with caps of both is in each part, with
// that part's caps.
func splitLimit(l *configstore.StoredLimit, id string, stays func(*configstoreTables.TableLimitV2Row) bool) (rest, staying *configstore.StoredLimit) {
	own, others := *l, *l
	own.ID, own.Windows, others.Windows = id, nil, nil
	isOwn := func(row configstoreTables.TableLimitV2Row) bool { return stays(&row) }
	own.V2Rows = slices.DeleteFunc(slices.Clone(l.V2Rows), func(row configstoreTables.TableLimitV2Row) bool { return !isOwn(row) })
	others.V2Rows = slices.DeleteFunc(slices.Clone(l.V2Rows), isOwn)
	only := len(rateLimitRows(l)) == 1 // every token and request cap is its rate limit's
	for _, w := range l.Windows {
		// has reports whether an entry of rows has the cap of w that named finds, and part keeps the caps that do.
		has := func(rows []configstoreTables.TableLimitV2Row, kind string, named func(*configstoreTables.TableLimitV2Row) *string) bool {
			return slices.ContainsFunc(rows, func(row configstoreTables.TableLimitV2Row) bool {
				id := named(&row)
				return row.Kind == kind && (id != nil && *id == w.ID || only && kind == configstoreTables.V2KindRateLimit)
			})
		}
		part := func(caps func(kind string, named func(*configstoreTables.TableLimitV2Row) *string) bool, to *configstore.StoredLimit) {
			p := w
			if !caps(configstoreTables.V2KindBudget, func(r *configstoreTables.TableLimitV2Row) *string { return r.WindowID }) {
				p.MaxCost = nil
			}
			if !caps(configstoreTables.V2KindRateLimit, func(r *configstoreTables.TableLimitV2Row) *string { return r.TokenWindowID }) {
				p.MaxTokens = nil
			}
			if !caps(configstoreTables.V2KindRateLimit, func(r *configstoreTables.TableLimitV2Row) *string { return r.RequestWindowID }) {
				p.MaxRequests = nil
			}
			if p.MaxCost != nil || p.MaxTokens != nil || p.MaxRequests != nil {
				to.Windows = append(to.Windows, p)
			}
		}
		part(func(kind string, named func(*configstoreTables.TableLimitV2Row) *string) bool {
			return has(own.V2Rows, kind, named)
		}, &own)
		part(func(kind string, named func(*configstoreTables.TableLimitV2Row) *string) bool {
			return has(others.V2Rows, kind, named) || !has(own.V2Rows, kind, named)
		}, &others)
	}
	if len(own.Windows) == 0 {
		return l, nil
	}
	return &others, &own
}

// leavePart moves the stored limit of s to its new place and makes the part of it that stays a limit of its own at the
// old one, with its windows, what they counted and their raised caps.
func (s *limitStep) leavePart(ctx context.Context, tx *gorm.DB) error {
	db := tx.WithContext(ctx)
	if err := db.Model(&configstoreTables.TableLimit{}).Where("id = ?", s.stored.ID).
		UpdateColumns(map[string]any{"provider": providerOrNil(s.place.Provider), "model": s.place.Model}).Error; err != nil {
		return err
	}
	if err := db.Create(&s.staying.TableLimit).Error; err != nil {
		return err
	}
	var windows []string
	for _, w := range s.staying.Windows {
		windows = append(windows, w.ID)
	}
	if err := db.Model(&configstoreTables.TableLimitWindow{}).Where("id IN ?", windows).UpdateColumn("limit_id", s.staying.ID).Error; err != nil {
		return err
	}
	for _, row := range s.staying.V2Rows {
		if err := db.Model(&configstoreTables.TableLimitV2Row{}).Where("kind = ? AND v2_id = ?", row.Kind, row.V2ID).UpdateColumn("limit_id", s.staying.ID).Error; err != nil {
			return err
		}
	}
	return nil
}

// inPlace is the stored limit of s without the windows that stay at its old place.
func (s *limitStep) inPlace() *configstore.StoredLimit {
	if s.stored == nil || s.staying == nil {
		return s.stored
	}
	left := *s.stored
	left.Windows = slices.DeleteFunc(slices.Clone(left.Windows), func(w configstoreTables.TableLimitWindow) bool { return windowOf(s.staying, &w.ID) != nil })
	return &left
}

// applies reports whether this sync applies the budget or rate limit row stands for.
func (g *limitSync) applies(row configstoreTables.TableLimitV2Row) bool {
	return row.Kind == configstoreTables.V2KindBudget && g.budgets[row.V2ID] || row.Kind == configstoreTables.V2KindRateLimit && g.rateLimits[row.V2ID]
}

// givesAway reports whether the file has a budget of stored on a place whose limits are rows.
func (g *limitSync) givesAway(stored *configstore.StoredLimit) bool {
	toRow := func(id string) bool {
		to, given := g.file.budgetPlaces[id]
		return id != "" && given && !limitsHaveWindows(to.Scope)
	}
	return slices.ContainsFunc(stored.Windows, func(w configstoreTables.TableLimitWindow) bool { return toRow(w.ID) }) ||
		slices.ContainsFunc(stored.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
			return row.Kind == configstoreTables.V2KindBudget && toRow(row.V2ID)
		})
}

// findUnsettled adds to unsettled the entries that share a cap of a stored window when one of them is applied or leaves
// the limit, and reports whether it found new ones.
func (g *limitSync) findUnsettled() bool {
	found := false
	for i := range g.steps {
		s := &g.steps[i]
		if s.stored == nil {
			continue
		}
		after, before := s.rows(), cmp.Or(s.whole, s.stored)
		for j := range before.Windows {
			id := before.Windows[j].ID
			for _, windowOfRow := range []func(*configstoreTables.TableLimitV2Row) *string{
				func(r *configstoreTables.TableLimitV2Row) *string { return r.WindowID },
				func(r *configstoreTables.TableLimitV2Row) *string { return r.TokenWindowID },
				func(r *configstoreTables.TableLimitV2Row) *string { return r.RequestWindowID },
			} {
				sharing := slices.DeleteFunc(slices.Clone(before.V2Rows), func(row configstoreTables.TableLimitV2Row) bool {
					w := windowOfRow(&row)
					return w == nil || *w != id
				})
				if len(sharing) < 2 || !slices.ContainsFunc(sharing, func(row configstoreTables.TableLimitV2Row) bool {
					return g.applies(row) || !slices.ContainsFunc(after, sameEntry(&row))
				}) {
					continue
				}
				for _, row := range sharing {
					if entry := (limitEntryID{row.Kind, row.V2ID}); !g.unsettled[entry] {
						g.unsettled[entry], found = true, true
					}
				}
			}
		}
	}
	return found
}

// save makes the limits what config.json says. A place none of whose entries this sync applies is left
// alone, so its limit stays as the dashboard has it.
func (g *limitSync) save(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB) error {
	var limits []configstoreTables.TableLimit
	var windows []configstoreTables.TableLimitWindow
	storedFor := map[configstoreTables.LimitPlace]*configstore.StoredLimit{}
	for i := range g.steps {
		if l := g.steps[i].inPlace(); l != nil {
			limits, windows = append(limits, l.TableLimit), append(windows, l.Windows...)
			storedFor[g.steps[i].place] = g.steps[i].stored
		}
	}
	moved, touched := map[string]bool{}, map[configstoreTables.LimitPlace]bool{} // touched are the places a window or a rate limit leaves or comes to
	for _, w := range g.file.movedWindows(limits, windows) {
		// A window that is already of the limit that goes there, or that stays at its old place, is not taken from anyone.
		if l := storedFor[w.To]; l != nil && windowOf(l, &w.ID) != nil {
			continue
		}
		if limitsHaveWindows(w.To.Scope) {
			moved[w.ID], touched[w.From], touched[w.To] = true, true, true
		}
	}
	for i := range g.stored { // no window shows that a rate limit goes to another owner
		from := storedPlace(&g.stored[i].TableLimit)
		for _, row := range rateLimitRows(&g.stored[i]) {
			if to, given := g.file.rateLimitPlaces[row.V2ID]; given && to != from {
				touched[from], touched[to] = true, true
			}
		}
	}
	var left []string // the windows whose budgets all go where another limit is stored
	for i := range g.steps {
		s := &g.steps[i]
		if s.from == nil {
			continue
		}
		from := storedPlace(&s.from.TableLimit)
		touched[from] = true
		for j := range s.from.Windows {
			id := s.from.Windows[j].ID
			if !slices.ContainsFunc(s.from.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return g.staysWithout(&row, from) && row.WindowID != nil && *row.WindowID == id
			}) {
				left = append(left, id)
			}
		}
		for _, w := range s.file.Config.Windows {
			if windowOf(s.from, &w.ID) != nil && !slices.ContainsFunc(s.from.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return g.staysWithout(&row, from) && row.WindowID != nil && *row.WindowID == w.ID
			}) {
				moved[w.ID] = true
			}
		}
	}
	g.raises = map[string][]configstoreTables.TableLimitOverride{}
	if len(left) > 0 {
		var raises []configstoreTables.TableLimitOverride
		if err := tx.WithContext(ctx).Where("window_id IN ?", left).Find(&raises).Error; err != nil {
			return fmt.Errorf("failed to read the raised caps of budgets that move: %w", err)
		}
		for _, o := range raises {
			g.raises[o.WindowID] = append(g.raises[o.WindowID], o)
		}
	}
	if len(moved) > 0 {
		if err := tx.WithContext(ctx).Where("id IN ?", slices.Sorted(maps.Keys(moved))).Delete(&configstoreTables.TableLimitWindow{}).Error; err != nil {
			return fmt.Errorf("failed to move budgets between limits: %w", err)
		}
	}
	held := map[string]bool{} // the windows there are now
	for i := range windows {
		held[windows[i].ID] = !moved[windows[i].ID]
	}
	for i := range g.steps {
		s := &g.steps[i]
		applied := g.file.fileDecides && (fileRemovesLimitsOf(s.place.Scope) || s.stored != nil && g.givesAway(s.stored)) || touched[s.place] || g.modelConfigs[s.place] || g.ownerApplied(s.place) || s.stored == nil || s.whole != nil || slices.ContainsFunc(s.rows(), g.applies)
		if s.stored != nil {
			from := storedPlace(&s.stored.TableLimit)
			applied = applied || from != s.place || touched[from] || g.left[s.stored.ID] || slices.ContainsFunc(s.stored.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return g.applies(row) || g.unsettled[limitEntryID{row.Kind, row.V2ID}]
			})
		}
		if !applied || g.file.governed(s.place.Scope, s.place.ScopeID) {
			continue
		}
		if err := g.saveLimit(ctx, store, tx, s, held); err != nil {
			return fmt.Errorf("failed to save the limit of %s: %w", s.place, err)
		}
		if g.arrived[s.place] {
			// From now on the limit missing here means the dashboard removed it.
			if err := tx.WithContext(ctx).Table(limitOwnerOf(s.place.Scope).table).Where("id = ?", s.place.ScopeID).UpdateColumn("updated_at", time.Now()).Error; err != nil {
				return fmt.Errorf("failed to note that the limit of %s is stored: %w", s.place, err)
			}
		}
	}
	return nil
}

// unmoved reports whether b stays where it is stored though its entry names the limit at to. An entry that changed only
// its owner is not applied, since its hash leaves the owner out. It leaves an owner of a kind a build adds all the same: no
// entry can name one, so that it names another owner now is what changed.
func (g *limitSync) unmoved(b *configstoreTables.TableBudget, to configstoreTables.LimitPlace) bool {
	at, stored := g.budgetsAt[b.ID]
	if o := limitOwnerOf(at.Scope); !stored || g.budgets[b.ID] || o != nil && o.write != nil {
		return false
	}
	if b.ModelConfigID != nil {
		if was, stored := g.configsAt[*b.ModelConfigID]; stored && was == at {
			return false // its model config takes it along when it goes to another place
		}
	}
	return at != to
}

// storedPlaces returns where the model configs and budgets of a config are, by ID. A budget nobody has is at no place.
func storedPlaces(stored *configstore.GovernanceConfig) (configs, budgets map[string]configstoreTables.LimitPlace) {
	configs, budgets = map[string]configstoreTables.LimitPlace{}, map[string]configstoreTables.LimitPlace{}
	for i := range stored.ModelConfigs {
		configs[stored.ModelConfigs[i].ID] = modelConfigPlace(&stored.ModelConfigs[i])
	}
	for i := range stored.Budgets {
		b := &stored.Budgets[i]
		if o := budgetNames(b); o != nil {
			budgets[b.ID] = ownerPlace(o.scope, **o.budget(b))
		} else if b.ModelConfigID != nil {
			budgets[b.ID] = configs[*b.ModelConfigID]
		} else {
			budgets[b.ID] = configstoreTables.LimitPlace{}
		}
	}
	return configs, budgets
}

// ownerApplied reports whether this sync applies the entry of the provider or owner a limit at place is of.
func (g *limitSync) ownerApplied(place configstoreTables.LimitPlace) bool {
	return g.providers[place] || g.owners[ownerID{place.Scope, place.ScopeID}]
}

// alignment is whether the limit of s follows the calendar once saved. A model config of the file says it, else the
// owner's own switch: where the owner's entry can set a limit, and on a model when the switch changed. Another limit
// stays as it is.
func (g *limitSync) alignment(s *limitStep, declared bool) bool {
	if s.file != nil && slices.ContainsFunc(s.file.Rows, func(row configstoreTables.TableLimitV2Row) bool {
		return row.Kind == configstoreTables.V2KindModelConfig
	}) {
		return declared
	}
	// A model config that states no cap here says it too.
	if i := slices.IndexFunc(g.now.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return modelConfigPlace(&mc) == s.place }); i >= 0 {
		return g.now.ModelConfigs[i].CalendarAligned
	}
	owner := g.file.owners[ownerID{s.place.Scope, s.place.ScopeID}]
	if entry := owner.entry(); entry != nil && (s.place.Model == configstoreTables.ModelConfigAllModels || owner.stored != nil && *owner.stored.aligned != *entry.aligned) {
		return *entry.aligned
	}
	if s.stored != nil {
		return s.stored.CalendarAligned
	}
	return declared
}

// saveLimit saves the limit of s: what the file declares, with the caps that stay. held are the IDs of the windows there
// are.
func (g *limitSync) saveLimit(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, s *limitStep, held map[string]bool) error {
	file, stored := s.file, s.stored
	if file == nil {
		file = &fileLimit{LimitPlace: s.place}
	}
	if stored == nil {
		stored = &configstore.StoredLimit{}
	}
	sources := slices.Clone(file.Sources)
	for _, c := range s.kept {
		sources = append(sources, c.sources...)
	}
	lowest := configstoreTables.LowestCaps(time.Now(), sources...)
	config := configstoreTables.LimitFromV2(sources...)
	config.CalendarAligned = g.alignment(s, config.CalendarAligned)
	newID := cmp.Or(file.ID, s.place.DerivedLimitID())
	if g.limitIDs[newID] {
		newID = uuid.NewString() // another place's limit has it
	}
	inPlace, counted := stored, stored
	if s.whole != nil {
		inPlace, counted = s.inPlace(), s.whole
	}
	if s.staying != nil {
		if err := s.leavePart(ctx, tx); err != nil {
			return fmt.Errorf("failed to leave the caps that stay at their place: %w", err)
		}
	}
	nameWindows(config.Windows, sources, inPlace, s.from, cmp.Or(stored.ID, newID), held)
	placed := configstore.PlacedLimit{Provider: providerOrNil(s.place.Provider), Model: s.place.Model, Config: config,
		NewID: newID, NewWindowsTakeTheirIDs: true, NewWindowUsage: g.windowUsage(lowest, counted, s.from)}
	if s.stored != nil {
		from := storedPlace(&stored.TableLimit)
		placed.MovedFrom = &from
	}
	saved, err := store.SaveLimit(ctx, tx, s.place.Scope, s.place.ScopeID, stored.ID, placed)
	if err != nil || saved == "" {
		return err
	}
	var windows []configstoreTables.TableLimitWindow
	if err := tx.WithContext(ctx).Where("limit_id = ?", saved).Find(&windows).Error; err != nil {
		return err
	}
	if err := saveRows(ctx, tx, saved, s, windows); err != nil {
		return err
	}
	if err := raiseNewWindows(ctx, store, tx, windows, stored, lowest[:len(file.Sources)]); err != nil {
		return err
	}
	if err := dropReplacedRaises(ctx, tx, windows, stored, lowest); err != nil {
		return err
	}
	return g.moveRaises(ctx, store, tx, windows, lowest, s.from)
}

// dropReplacedRaises takes the raise off each window stored has that goes on with the lower cap of a budget it did not have:
// what was raised is the cap that budget replaces. lowest are the caps the windows have now.
func dropReplacedRaises(ctx context.Context, tx *gorm.DB, windows []configstoreTables.TableLimitWindow, stored *configstore.StoredLimit, lowest []configstoreTables.V2LimitSource) error {
	for _, source := range lowest {
		for _, b := range source.Budgets {
			w := windowOn(windows, &b.ResetDuration)
			if w == nil || budgetWindow(stored, b.ID) != nil {
				continue
			}
			if had := windowOf(stored, &w.ID); had == nil || had.MaxCost == nil || *had.MaxCost <= b.MaxLimit {
				continue
			}
			if err := tx.WithContext(ctx).Where("window_id = ?", w.ID).Delete(&configstoreTables.TableLimitOverride{}).Error; err != nil {
				return fmt.Errorf("failed to drop the raise of the cap budget %s replaces: %w", b.ID, err)
			}
		}
	}
	return nil
}

// moveRaises gives each of windows whose cap is that of a budget from had the raised caps the budget had there, in place
// of those of the budget it replaces. A window with the cap of another budget keeps its own, and so does one on another
// period than the budget had: a changed period ends a raise. The raise of a window that stays where it was stays with it.
func (g *limitSync) moveRaises(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, windows []configstoreTables.TableLimitWindow, sources []configstoreTables.V2LimitSource, from *configstore.StoredLimit) error {
	if from == nil {
		return nil
	}
	for i := range windows {
		w := &windows[i]
		var capped *configstoreTables.TableBudget
		for _, source := range sources {
			for j := range source.Budgets {
				if b := &source.Budgets[j]; periodOrNever(&b.ResetDuration) == w.ResetPeriod && (capped == nil || b.MaxLimit < capped.MaxLimit) {
					capped = b
				}
			}
		}
		if capped == nil || capped.ID == "" {
			continue
		}
		had := budgetWindow(from, capped.ID)
		if had == nil || had.ResetPeriod != w.ResetPeriod {
			continue
		}
		if err := tx.WithContext(ctx).Where("window_id = ?", w.ID).Delete(&configstoreTables.TableLimitOverride{}).Error; err != nil {
			return fmt.Errorf("failed to replace the raise of budget %s: %w", capped.ID, err)
		}
		for _, raise := range g.raises[had.ID] {
			raise.WindowID = w.ID
			if err := store.SaveLimitOverride(ctx, tx, &raise); err != nil {
				return fmt.Errorf("failed to keep the raise of budget %s: %w", capped.ID, err)
			}
		}
	}
	return nil
}

// budgetWindow is the window of stored that budget id fed, nil when it was not of that limit. A window made in the
// dashboard is the budget the dashboard shows it as.
func budgetWindow(stored *configstore.StoredLimit, id string) *configstoreTables.TableLimitWindow {
	fed := false
	for i := range stored.V2Rows {
		row := &stored.V2Rows[i]
		if row.Kind != configstoreTables.V2KindBudget {
			continue
		}
		if row.V2ID == id {
			return windowOf(stored, row.WindowID)
		}
		fed = fed || row.WindowID != nil && *row.WindowID == id
	}
	if fed {
		return nil
	}
	return windowOf(stored, &id)
}

// nameWindows gives each of windows, made from sources, the ID it is saved under. One that a budget of stored still feeds
// goes on as that budget's window, with its usage, whatever joined or left it: of two such windows the one on its
// period, else the one that has the budget the stored one is named after. Another takes its first budget's ID. One no
// budget feeds is matched by its period, unless a rate limit from had caps it, whose usage it takes along, or gets the ID
// derived from limitID. An ID in held is another window's.
func nameWindows(windows []configstoreTables.LimitWindowConfig, sources []configstoreTables.V2LimitSource, stored, from *configstore.StoredLimit, limitID string, held map[string]bool) {
	budgets := make([][]string, len(windows))
	for _, source := range sources {
		for _, b := range source.Budgets {
			i := slices.IndexFunc(windows, func(w configstoreTables.LimitWindowConfig) bool {
				return w.Reset == periodOrNever(&b.ResetDuration)
			})
			if b.ID != "" {
				budgets[i] = append(budgets[i], b.ID)
			}
		}
	}
	named, goesOn := map[string]bool{}, make([]bool, len(windows))
	for _, fits := range []func(i int, w *configstoreTables.TableLimitWindow, budget string) bool{
		func(i int, w *configstoreTables.TableLimitWindow, budget string) bool {
			return w.ID == budget && w.ResetPeriod == windows[i].Reset
		},
		func(i int, w *configstoreTables.TableLimitWindow, _ string) bool {
			return w.ResetPeriod == windows[i].Reset
		},
		func(_ int, w *configstoreTables.TableLimitWindow, budget string) bool { return w.ID == budget },
		func(int, *configstoreTables.TableLimitWindow, string) bool { return true },
	} {
		for i := range windows {
			for _, id := range budgets[i] {
				if w := budgetWindow(stored, id); !goesOn[i] && w != nil && held[w.ID] && !named[w.ID] && fits(i, w, id) {
					windows[i].ID, goesOn[i], named[w.ID] = w.ID, true, true
				}
			}
		}
	}
	// comes reports whether a rate limit from had caps tokens or requests on period.
	comes := func(period string) bool {
		return from != nil && slices.ContainsFunc(sources, func(source configstoreTables.V2LimitSource) bool {
			rl := source.RateLimit
			return rl != nil && rl.ID != "" && slices.ContainsFunc(from.V2Rows, sameEntry(&configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindRateLimit, V2ID: rl.ID})) &&
				(rl.TokenMaxLimit != nil && periodOrNever(rl.TokenResetDuration) == period || rl.RequestMaxLimit != nil && periodOrNever(rl.RequestResetDuration) == period)
		})
	}
	for i := range windows {
		w := &windows[i]
		if goesOn[i] || w.ID != "" && !held[w.ID] {
			continue
		}
		if len(budgets[i]) == 0 && !comes(w.Reset) && slices.ContainsFunc(stored.Windows, func(o configstoreTables.TableLimitWindow) bool {
			return o.ResetPeriod == w.Reset && held[o.ID] && !named[o.ID]
		}) {
			continue
		}
		if w.ID = configstoreTables.DerivedWindowID(limitID, w.Reset); held[w.ID] {
			w.ID = uuid.NewString()
		}
	}
}

// windowUsage is what the owner has used on each period of the limit sources make, for the windows the save adds: what
// the caps that feed the window have counted on stored, or on from, when not nil, for the entries it has, or, for an
// entry the store did not know, what the file states.
func (g *limitSync) windowUsage(sources []configstoreTables.V2LimitSource, stored, from *configstore.StoredLimit) map[string]configstore.WindowUsage {
	out, now := map[string]configstore.WindowUsage{}, time.Now()
	// countedOn is the limit the entry has counted on.
	countedOn := func(kind, id string) *configstore.StoredLimit {
		if from != nil && id != "" && (kind == configstoreTables.V2KindBudget && budgetWindow(from, id) != nil ||
			slices.ContainsFunc(from.V2Rows, sameEntry(&configstoreTables.TableLimitV2Row{Kind: kind, V2ID: id}))) {
			return from
		}
		return stored
	}
	// carry gives period the usage of the cap that counted on a window of limit, the most used one's when several do.
	carry := func(limit *configstore.StoredLimit, period *string, window *configstoreTables.TableLimitWindow, stated configstoreTables.TableLimitCounter, last time.Time,
		unit func(*configstore.WindowUsage) **configstoreTables.TableLimitCounter, used func(*configstoreTables.TableLimitCounter) float64) {
		last = cmp.Or(last, now)
		stated.WindowStart = &last
		c := &stated
		if window != nil {
			if i := slices.IndexFunc(limit.Counters, func(c configstoreTables.TableLimitCounter) bool { return c.WindowID == window.ID }); i >= 0 {
				c = &limit.Counters[i]
			}
		}
		use := out[periodOrNever(period)]
		if held := unit(&use); used(c) > 0 && (*held == nil || used(c) > used(*held)) {
			*held = c
			out[periodOrNever(period)] = use
		}
	}
	for _, source := range sources {
		for _, b := range source.Budgets {
			stated := configstoreTables.TableLimitCounter{Cost: b.CurrentUsage}
			if _, stored := g.onLimits[limitEntryID{configstoreTables.V2KindBudget, b.ID}]; stored {
				stated.Cost = 0 // the usage read with a stored one is its last owner's
			}
			on := countedOn(configstoreTables.V2KindBudget, b.ID)
			carry(on, &b.ResetDuration, budgetWindow(on, b.ID), stated, b.LastReset,
				func(u *configstore.WindowUsage) **configstoreTables.TableLimitCounter { return &u.Cost },
				func(c *configstoreTables.TableLimitCounter) float64 { return c.Cost })
		}
		rl := source.RateLimit
		if rl == nil {
			continue
		}
		on := countedOn(configstoreTables.V2KindRateLimit, rl.ID)
		before, stated := *rl, configstoreTables.TableLimitCounter{Tokens: rl.TokenCurrentUsage, Requests: rl.RequestCurrentUsage}
		if _, stored := g.onLimits[limitEntryID{configstoreTables.V2KindRateLimit, rl.ID}]; stored {
			stated.Tokens, stated.Requests = 0, 0
		}
		if rl.ID != "" { // a cap without an entry is on the period it was
			before = configstoreTables.TableRateLimit{}
			entry := configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindRateLimit, V2ID: rl.ID}
			if i := slices.IndexFunc(on.V2Rows, sameEntry(&entry)); i >= 0 {
				before = *cmp.Or(rateLimitOf(on, &on.V2Rows[i]), &before)
			}
		}
		if rl.TokenMaxLimit != nil {
			carry(on, rl.TokenResetDuration, capWindow(on.Windows, before.TokenMaxLimit, before.TokenResetDuration), stated, rl.TokenLastReset,
				func(u *configstore.WindowUsage) **configstoreTables.TableLimitCounter { return &u.Tokens },
				func(c *configstoreTables.TableLimitCounter) float64 { return float64(c.Tokens) })
		}
		if rl.RequestMaxLimit != nil {
			carry(on, rl.RequestResetDuration, capWindow(on.Windows, before.RequestMaxLimit, before.RequestResetDuration), stated, rl.RequestLastReset,
				func(u *configstore.WindowUsage) **configstoreTables.TableLimitCounter { return &u.Requests },
				func(c *configstoreTables.TableLimitCounter) float64 { return float64(c.Requests) })
		}
	}
	return out
}

// periodOrNever is the reset period of a cap as its window has it: one without a period never resets.
func periodOrNever(period *string) string {
	if period == nil {
		return configstoreTables.ResetDurationNever
	}
	return cmp.Or(*period, configstoreTables.ResetDurationNever)
}

// windowOn is the one of windows on period, nil for none.
func windowOn(windows []configstoreTables.TableLimitWindow, period *string) *configstoreTables.TableLimitWindow {
	if i := slices.IndexFunc(windows, func(w configstoreTables.TableLimitWindow) bool { return w.ResetPeriod == periodOrNever(period) }); i >= 0 {
		return &windows[i]
	}
	return nil
}

// capWindow is the one of windows that a token or request cap on period is on, nil for no cap.
func capWindow(windows []configstoreTables.TableLimitWindow, limit *int64, period *string) *configstoreTables.TableLimitWindow {
	if limit == nil {
		return nil
	}
	return windowOn(windows, period)
}

// idOf is the ID of w, nil for no window.
func idOf(w *configstoreTables.TableLimitWindow) *string {
	if w == nil {
		return nil
	}
	return &w.ID
}

// providerOrNil is the provider of a place as a limit row has it, nil for every provider.
func providerOrNil(provider string) *string {
	if provider == "" {
		return nil
	}
	return &provider
}

// keptCap is what a sync leaves of a stored limit from one entry the file does not state there: the entry's row, whose V2ID is
// empty for a cap set since the upgrade, the caps, and the budget or rate limit the entry is now.
type keptCap struct {
	row       configstoreTables.TableLimitV2Row
	sources   []configstoreTables.V2LimitSource
	budget    *configstoreTables.TableBudget
	rateLimit *configstoreTables.TableRateLimit
	dashboard bool // a budget of the dashboard's
}

// nameShared gives each budget of the dashboard in kept that shares its period with an entry of config.json, one of file's
// or a kept one, a row with its own cap, under its window's ID: the window has the lower cap of the two, and the entry may
// leave it again. One that has its window to itself needs none.
func nameShared(kept []keptCap, file *fileLimit) {
	for i := range kept {
		c := &kept[i]
		if !c.dashboard {
			continue
		}
		same := func(b configstoreTables.TableBudget) bool {
			return periodOrNever(&b.ResetDuration) == periodOrNever(&c.budget.ResetDuration)
		}
		shared := slices.ContainsFunc(file.Sources, func(s configstoreTables.V2LimitSource) bool { return slices.ContainsFunc(s.Budgets, same) }) ||
			slices.ContainsFunc(kept, func(o keptCap) bool { return o.budget != nil && !o.dashboard && same(*o.budget) })
		c.row.V2ID, c.row.Link, c.row.MaxCost = "", "", nil
		if shared {
			c.row.V2ID, c.row.Link, c.row.MaxCost = c.budget.ID, configstoreTables.V2LinkModelConfig, &c.budget.MaxLimit
		}
	}
}

// keptCaps lists what stays of stored that no entry of file states. An entry the file still lists, though nothing there
// links it, has the values the file gives it as this start applies them, and any other those of its window. from is the
// limit the place's model config had elsewhere, nil for none.
func (g *limitSync) keptCaps(place configstoreTables.LimitPlace, file *fileLimit, stored, from *configstore.StoredLimit) []keptCap {
	ownerEdited, modelConfigEdited := g.ownerApplied(place), g.modelConfigs[place]
	if from := storedPlace(&stored.TableLimit); from != place {
		modelConfigEdited = true // the config that names the limit's new place is the one that changed
	}
	if from != nil && !slices.ContainsFunc(g.now.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool {
		return mc.ID == stored.ID || slices.ContainsFunc(stored.V2Rows, sameEntry(&configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindModelConfig, V2ID: mc.ID}))
	}) {
		modelConfigEdited = false // the config that comes joins one the file does not have
	}
	stays := func(row *configstoreTables.TableLimitV2Row) bool {
		if g.left[stored.ID] && !g.staysWithout(row, place) {
			return false // it went with its model config
		}
		places := g.file.budgetPlaces
		if row.Kind == configstoreTables.V2KindRateLimit {
			places = g.file.rateLimitPlaces
		}
		to, given := places[row.V2ID]
		if given && row.Kind == configstoreTables.V2KindRateLimit && !fileStatesLimitsOf(place.Scope) && !limitsHaveWindows(to.Scope) {
			given = false // the file cannot take it from here: both owners have one
		}
		if row.V2ID != "" && (given && to != place || slices.ContainsFunc(file.Rows, sameEntry(row))) {
			return false
		}
		return g.file.keeps(place, *row, ownerEdited, modelConfigEdited, row.Kind == configstoreTables.V2KindBudget && g.budgets[row.V2ID])
	}
	var out []keptCap
	costFed, tokensFed, requestsFed := map[string]bool{}, map[string]bool{}, map[string]bool{} // the caps an entry's row stands for
	feeds := func(id *string, fed map[string]bool) {
		if id != nil {
			fed[*id] = true
		}
	}
	keepBudget := func(row configstoreTables.TableLimitV2Row, w *configstoreTables.TableLimitWindow) {
		if !stays(&row) {
			return
		}
		b := &configstoreTables.TableBudget{ID: cmp.Or(row.V2ID, w.ID), MaxLimit: *w.MaxCost, ResetDuration: w.ResetPeriod, ResetConfig: w.ResetConfig}
		if row.MaxCost != nil && slices.ContainsFunc(stored.V2Rows, func(o configstoreTables.TableLimitV2Row) bool {
			return o.Kind == row.Kind && o.V2ID != row.V2ID && o.WindowID != nil && *o.WindowID == w.ID
		}) {
			b.MaxLimit = max(b.MaxLimit, *row.MaxCost) // the window has the lower cap of the two
		}
		if i := slices.IndexFunc(g.now.Budgets, func(b configstoreTables.TableBudget) bool { return b.ID == row.V2ID }); i >= 0 {
			b = &g.now.Budgets[i]
			row.ConfigHash = v2RowOf(row.Kind, row.V2ID, row.Link, b.ConfigHash).ConfigHash
		}
		out = append(out, keptCap{row: row, sources: []configstoreTables.V2LimitSource{{Budgets: []configstoreTables.TableBudget{*b}}}, budget: b, dashboard: row.V2ID == "" || row.MaxCost != nil})
	}
	// capOn is the token cap, or the request cap, of w as a rate limit without an ID.
	capOn := func(w *configstoreTables.TableLimitWindow, tokens bool) configstoreTables.V2LimitSource {
		rl := &configstoreTables.TableRateLimit{ExcludeCachedReadTokens: stored.ExcludeCachedReadTokens}
		if tokens {
			rl.TokenMaxLimit, rl.TokenResetDuration = w.MaxTokens, &w.ResetPeriod
		} else {
			rl.RequestMaxLimit, rl.RequestResetDuration = w.MaxRequests, &w.ResetPeriod
		}
		return configstoreTables.V2LimitSource{RateLimit: rl}
	}
	only := len(rateLimitRows(stored)) == 1 // every token and request cap is its rate limit's
	for _, row := range stored.V2Rows {
		switch row.Kind {
		case configstoreTables.V2KindModelConfig:
			if !g.left[stored.ID] && !(g.file.speaksFor("model_configs") && fileManagedModelConfigScope(place.Scope)) && !slices.ContainsFunc(file.Rows, sameEntry(&row)) {
				if mc := findModelConfig(g.now.ModelConfigs, row.V2ID); mc != nil {
					row.ConfigHash = v2RowOf(row.Kind, row.V2ID, row.Link, mc.ConfigHash).ConfigHash // it states no cap any more
				}
				out = append(out, keptCap{row: row})
			}
		case configstoreTables.V2KindBudget:
			if w := windowOf(stored, row.WindowID); w != nil && w.MaxCost != nil {
				costFed[w.ID] = true
				keepBudget(row, w)
			}
		case configstoreTables.V2KindRateLimit:
			feeds(row.TokenWindowID, tokensFed)
			feeds(row.RequestWindowID, requestsFed)
			rl := rateLimitOf(stored, &row)
			if rl == nil || !stays(&row) {
				continue
			}
			c := keptCap{row: row, rateLimit: rl}
			if i := slices.IndexFunc(g.now.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return rl.ID == row.V2ID }); i >= 0 {
				c.rateLimit = &g.now.RateLimits[i]
				c.row.ConfigHash = v2RowOf(row.Kind, row.V2ID, row.Link, c.rateLimit.ConfigHash).ConfigHash
				c.sources = append(c.sources, configstoreTables.V2LimitSource{RateLimit: c.rateLimit})
			} else {
				for i := range stored.Windows {
					w := &stored.Windows[i]
					if w.MaxTokens != nil && (only || row.TokenWindowID != nil && *row.TokenWindowID == w.ID) {
						c.sources = append(c.sources, capOn(w, true))
					}
					if w.MaxRequests != nil && (only || row.RequestWindowID != nil && *row.RequestWindowID == w.ID) {
						c.sources = append(c.sources, capOn(w, false))
					}
				}
			}
			out = append(out, c)
		}
	}
	// What the dashboard set has no entry.
	link := limitLinkOf(place.Scope)
	unnamed := keptCap{row: configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindRateLimit, Link: link}}
	for i := range stored.Windows {
		w := &stored.Windows[i]
		if w.MaxCost != nil && !costFed[w.ID] {
			keepBudget(configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindBudget, Link: link}, w)
		}
		if w.MaxTokens != nil && !only && !tokensFed[w.ID] {
			unnamed.sources = append(unnamed.sources, capOn(w, true))
		}
		if w.MaxRequests != nil && !only && !requestsFed[w.ID] {
			unnamed.sources = append(unnamed.sources, capOn(w, false))
		}
	}
	if len(unnamed.sources) > 0 && stays(&unnamed.row) {
		out = append(out, unnamed)
	}
	nameShared(out, file)
	return out
}

// saveRows records which entries of config.json the limit limitID, saved with windows, was made from, with their hashes, for
// the next start to compare, and drops the record of those it no longer has.
func saveRows(ctx context.Context, tx *gorm.DB, limitID string, s *limitStep, windows []configstoreTables.TableLimitWindow) error {
	db := tx.WithContext(ctx)
	budgets, rateLimits := map[string]*configstoreTables.TableBudget{}, map[string]*configstoreTables.TableRateLimit{}
	for _, c := range s.kept {
		if c.budget != nil {
			budgets[c.row.V2ID] = c.budget
		}
		if c.rateLimit != nil {
			rateLimits[c.row.V2ID] = c.rateLimit
		}
	}
	if s.file != nil {
		for i := range s.file.Sources {
			for j := range s.file.Sources[i].Budgets {
				b := &s.file.Sources[i].Budgets[j]
				budgets[b.ID] = b
			}
			if rl := s.file.Sources[i].RateLimit; rl != nil {
				rateLimits[rl.ID] = rl
			}
		}
	}
	if err := db.Where("limit_id = ?", limitID).Delete(&configstoreTables.TableLimitV2Row{}).Error; err != nil {
		return err
	}
	for _, row := range s.rows() {
		row.LimitID, row.WindowID, row.TokenWindowID, row.RequestWindowID = limitID, nil, nil, nil
		if b := budgets[row.V2ID]; row.Kind == configstoreTables.V2KindBudget && b != nil {
			row.WindowID = idOf(windowOn(windows, &b.ResetDuration))
		}
		if rl := rateLimits[row.V2ID]; row.Kind == configstoreTables.V2KindRateLimit && rl != nil {
			row.TokenWindowID = idOf(capWindow(windows, rl.TokenMaxLimit, rl.TokenResetDuration))
			row.RequestWindowID = idOf(capWindow(windows, rl.RequestMaxLimit, rl.RequestResetDuration))
		}
		// An entry another limit was made from before is this one's now.
		if err := db.Where("kind = ? AND v2_id = ?", row.Kind, row.V2ID).Delete(&configstoreTables.TableLimitV2Row{}).Error; err != nil {
			return err
		}
		if err := db.Omit("Limit", "Window").Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

// raiseNewWindows raises the cap of each window stored did not have as the budget of sources that made it states.
func raiseNewWindows(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, windows []configstoreTables.TableLimitWindow, stored *configstore.StoredLimit, sources []configstoreTables.V2LimitSource) error {
	for _, source := range sources {
		for _, b := range source.Budgets {
			w := windowOn(windows, &b.ResetDuration)
			if b.OverrideMode == configstoreTables.BudgetOverrideModeNone || w == nil || windowOf(stored, &w.ID) != nil {
				continue
			}
			raised := &configstoreTables.TableLimitOverride{WindowID: w.ID, Amount: b.OverrideAmount, Mode: b.OverrideMode, CyclesTotal: cmp.Or(b.OverrideCyclesTotal, b.OverrideCyclesRemaining), AnchorReset: b.OverrideAnchorReset}
			if raised.AnchorReset == nil {
				raised.AnchorReset = &w.CreatedAt
			}
			if err := store.SaveLimitOverride(ctx, tx, raised); err != nil {
				return fmt.Errorf("failed to raise budget %s: %w", b.ID, err)
			}
		}
	}
	return nil
}
