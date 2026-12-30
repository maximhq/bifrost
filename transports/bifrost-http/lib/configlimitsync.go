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

// globalLimitSync is the part of one governance sync that keeps the limits of the global scope, a model's and a
// provider's, which are stored with windows (configstore.ModelConfigsAreLimits). config.json states them as model
// configs, provider links, budgets and rate limits, so the sync compares its entries with the stored limits shown that
// way (newGlobalLimitSync), takes what the global scope has out of the rows it writes (split), and saves the limits
// themselves (save).
//
// An entry that did not change in the file keeps what is stored, a dashboard's edit included, one that did replaces
// it, and fileLimitSet.keeps decides about the caps no entry states. A window has one cap for all the entries that feed
// it, the lowest, so an entry whose window loses or changes another one goes by the file again (showUnsettled).
//
// The limits of a scope a build registers (configstore.RegisterLimitModelConfigScope) are kept beside them. config.json
// cannot declare a model config of such a scope (fileManagedModelConfigScope), so one that is new or changed is refused.
// One an earlier version took from the file may still be there as it was, and the budgets and rate limits the file has of
// such a limit are applied to it. Whatever else the limit has stays: the file does not remove it, but for a budget that a
// file which decides gives to another owner.
type globalLimitSync struct {
	stored []configstore.StoredLimit
	before *configstore.GovernanceConfig // the store as config.json would state it, before the comparison replaces entries
	now    *configstore.GovernanceConfig // the file as this start applies it (effective)
	file   *fileLimitSet
	steps  []limitStep

	budgets, rateLimits     map[string]bool // the entries this sync applies, by ID
	modelConfigs, providers map[configstoreTables.LimitPlace]bool
	unsettled               map[limitEntryID]bool // the entries that shared a window this start changes
	left                    map[string]bool       // the limits whose model config is a step's from, or a row now, by ID

	raises map[string][]configstoreTables.TableLimitOverride // the raised caps on the windows of each step's from, by window, as they were stored

	takenBudgets, takenRateLimits []string // the stored rows whose budget or rate limit a limit has from this start on

	// The model configs whose scope the file changed between one stored as rows and one whose limits have windows, by ID.
	toRows   map[string]bool
	toLimits []string
}

// limitEntryID names a budget or rate limit of config.json: a TableLimitV2Row's Kind and V2ID.
type limitEntryID struct{ kind, id string }

// limitStep is what a start makes of one limit: what the file declares at place, nil for nothing, the stored limit it is
// saved over, nil for a new one, and the caps of that one that stay though the file does not state them there.
//
// A model config that leaves the place of a provider's own caps makes two of the limit stored there (splitProvider).
// stored is then one of the parts and whole the limit both were, which has what they counted; provider is the part that
// stays, on the step of the one that goes. from is the limit the place's model config had elsewhere, when a stored limit
// is in its way here: that one is saved over, and the config's caps and usage are taken from from.
type limitStep struct {
	place           configstoreTables.LimitPlace
	file            *fileLimit
	stored          *configstore.StoredLimit
	kept            []keptCap
	whole, provider *configstore.StoredLimit
	from            *configstore.StoredLimit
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
}

// newGlobalLimitSync locks the stored limits of these scopes and shows them in snapshot as config.json states them:
// each model config, budget and rate limit under the ID its entry has, with the hash the entry had when it was applied.
func newGlobalLimitSync(ctx context.Context, tx *gorm.DB, snapshot *configstore.GovernanceConfig) (*globalLimitSync, error) {
	stored, err := configstore.LockScopeLimits(ctx, tx, configstore.LimitModelConfigScopes()...)
	if err != nil {
		return nil, fmt.Errorf("failed to read the limits stored with windows: %w", err)
	}
	limitIDs := map[string]bool{}
	for i := range stored {
		limitIDs[stored[i].ID] = true
	}
	snapshot.ModelConfigs = slices.DeleteFunc(snapshot.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return limitIDs[mc.ID] })
	snapshot.RateLimits = slices.DeleteFunc(snapshot.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return limitIDs[rl.ID] })
	snapshot.Budgets = slices.DeleteFunc(snapshot.Budgets, func(b configstoreTables.TableBudget) bool {
		return b.ModelConfigID != nil && limitIDs[*b.ModelConfigID]
	})
	for i := range stored {
		showStoredLimit(&stored[i], snapshot)
	}
	before := *snapshot
	before.Budgets, before.RateLimits, before.ModelConfigs = slices.Clone(snapshot.Budgets), slices.Clone(snapshot.RateLimits), slices.Clone(snapshot.ModelConfigs)
	before.Providers, before.VirtualKeys = slices.Clone(snapshot.Providers), slices.Clone(snapshot.VirtualKeys)
	before.Teams, before.Customers = slices.Clone(snapshot.Teams), slices.Clone(snapshot.Customers)
	return &globalLimitSync{stored: stored, before: &before,
		budgets: map[string]bool{}, rateLimits: map[string]bool{},
		modelConfigs: map[configstoreTables.LimitPlace]bool{}, providers: map[configstoreTables.LimitPlace]bool{}, unsettled: map[limitEntryID]bool{}, toRows: map[string]bool{}}, nil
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
	for i := range governance.Teams {
		add(governance.Teams[i].Budgets)
	}
	for i := range governance.Customers {
		add(governance.Customers[i].Budgets)
	}
	for i := range governance.VirtualKeys {
		vk := &governance.VirtualKeys[i]
		add(vk.Budgets)
		for j := range vk.ProviderConfigs {
			add(vk.ProviderConfigs[j].Budgets)
		}
	}
	return ids
}

// nameBudgets gives each window of limits that has the ID of a budget in stated and no entry's row a row for that budget:
// the upgrade writes none for a budget without a hash whose window has its ID, as those a model config's entry states are.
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
				l.V2Rows = append(l.V2Rows, configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindBudget, V2ID: w.ID, LimitID: l.ID, WindowID: &w.ID, Link: configstoreTables.V2LinkModelConfig})
			}
		}
	}
}

// showStoredLimit adds limit to snapshot as the entries of config.json it was made from, and as the model config the
// dashboard shows when no entry declared that one. A cap that is gone since has no entry left.
func showStoredLimit(limit *configstore.StoredLimit, snapshot *configstore.GovernanceConfig) {
	mc := configstoreTables.TableModelConfig{ID: limit.ID, ModelName: limit.Model, Provider: limit.Provider, Scope: limit.Scope, ScopeID: limit.ScopeID, CalendarAligned: limit.CalendarAligned}
	named := false
	shown := map[string]bool{}
	var modelConfigs []configstoreTables.TableModelConfig
	addBudget := func(id string, w *configstoreTables.TableLimitWindow, hash string) {
		shown[w.ID] = true
		snapshot.Budgets = append(snapshot.Budgets, configstoreTables.TableBudget{ID: id, MaxLimit: *w.MaxCost, ResetDuration: w.ResetPeriod, ResetConfig: w.ResetConfig, ConfigHash: hash, ModelConfigID: &limit.ID})
	}
	link := func(row *configstoreTables.TableLimitV2Row, set func(*configstoreTables.TableProvider)) {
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
				link(row, func(p *configstoreTables.TableProvider) { p.BudgetID = &row.V2ID })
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
			link(row, func(p *configstoreTables.TableProvider) { p.RateLimitID = &row.V2ID })
			if row.Link == configstoreTables.V2LinkModelConfig {
				mc.RateLimitID = &row.V2ID
			}
		}
	}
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

// split works out the limits config.json declares for the global scope and takes them out of changes and file, so that
// what is left is written as rows: the model configs and provider links go, with the budgets and rate limits the
// global scope has. A budget or rate limit the file gave to another owner since is written as a row again. fileDecides is
// whether source_of_truth is config.json, and protected are the virtual keys the prune guard keeps.
func (g *globalLimitSync) split(ctx context.Context, tx *gorm.DB, configData *ConfigData, protected map[string]bool, changes *governanceChanges) error {
	file := configData.Governance
	nameBudgets(g.stored, statedBudgets(file))
	if err := refuseUndeclarable(ctx, tx, configData, changes); err != nil {
		return err
	}
	if err := g.findMovedConfigs(ctx, tx, changes); err != nil {
		return err
	}
	g.note(changes)
	if err := g.checkCaps(ctx, tx, file, changes); err != nil {
		return err
	}
	if err := g.validateLinks(configData, changes); err != nil {
		return err
	}
	for {
		effective := *configData
		effective.Governance = g.effective(file)
		var warnings, failures []string
		limits, err := declaredLimits(&effective, g.before, protected, nil, func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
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

	global, wasGlobal := map[string]bool{}, map[string]bool{} // the model configs after this start and before it, by ID
	for i := range g.before.ModelConfigs {
		mc := &g.before.ModelConfigs[i]
		wasGlobal[mc.ID] = configstore.ModelConfigsAreLimits(mc.Scope)
	}
	maps.Copy(global, wasGlobal)
	for i := range file.ModelConfigs {
		global[file.ModelConfigs[i].ID] = configstore.ModelConfigsAreLimits(file.ModelConfigs[i].Scope)
	}
	budgetTaken := func(id string) bool { return g.has(configstoreTables.V2KindBudget, id) }
	rateLimitTaken := func(id string) bool { return g.has(configstoreTables.V2KindRateLimit, id) }

	storedAsLimit := func(modelConfigID *string) bool { return modelConfigID != nil && global[*modelConfigID] }
	onLimit, rateLimitOnLimit := map[string]bool{}, map[string]bool{} // what limits have now, by ID
	for i := range g.before.Budgets {
		if b := &g.before.Budgets[i]; b.ModelConfigID != nil && wasGlobal[*b.ModelConfigID] {
			onLimit[b.ID] = true
		}
	}
	for i := range g.stored {
		for _, row := range g.stored[i].V2Rows {
			if row.Kind == configstoreTables.V2KindRateLimit {
				rateLimitOnLimit[row.V2ID] = true
			}
		}
	}
	var budgets []configstoreTables.TableBudget
	for i := range file.Budgets {
		b := &file.Budgets[i]
		if storedAsLimit(b.ModelConfigID) && !budgetTaken(b.ID) {
			b.ModelConfigID = nil // the config's own list leaves it out
		}
		if !budgetTaken(b.ID) && onLimit[b.ID] {
			budgets = append(budgets, *b)
		}
	}
	var rateLimits []configstoreTables.TableRateLimit
	for i := range file.RateLimits {
		if rl := &file.RateLimits[i]; !rateLimitTaken(rl.ID) && rateLimitOnLimit[rl.ID] {
			rateLimits = append(rateLimits, *rl)
		}
	}
	moved := func(b configstoreTables.TableBudget) bool { return budgetTaken(b.ID) || onLimit[b.ID] }
	for _, set := range []*[]configstoreTables.TableBudget{&changes.budgetsToAdd, &changes.budgetsToUpdate} {
		*set = slices.DeleteFunc(*set, moved)
		for i := range *set {
			if storedAsLimit((*set)[i].ModelConfigID) {
				(*set)[i].ModelConfigID = nil
			}
		}
	}
	movedRateLimit := func(rl configstoreTables.TableRateLimit) bool {
		return rateLimitTaken(rl.ID) || rateLimitOnLimit[rl.ID]
	}
	changes.rateLimitsToAdd = slices.DeleteFunc(changes.rateLimitsToAdd, movedRateLimit)
	changes.rateLimitsToUpdate = slices.DeleteFunc(changes.rateLimitsToUpdate, movedRateLimit)
	if err := writeAsRows(ctx, tx, budgets, rateLimits, changes); err != nil {
		return err
	}
	if err := g.findTakenRows(ctx, tx); err != nil {
		return err
	}

	isGlobal := func(mc configstoreTables.TableModelConfig) bool { return configstore.ModelConfigsAreLimits(mc.Scope) }
	changes.modelConfigsToAdd = slices.DeleteFunc(changes.modelConfigsToAdd, isGlobal)
	changes.modelConfigsToUpdate = slices.DeleteFunc(changes.modelConfigsToUpdate, isGlobal)
	changes.providersToAdd, changes.providersToUpdate = nil, nil

	// The other owners' entries no longer name what the global scope has.
	drop := func(id **string) {
		if *id != nil && rateLimitTaken(**id) {
			*id = nil
		}
	}
	own := func(budgets []configstoreTables.TableBudget) []configstoreTables.TableBudget {
		return slices.DeleteFunc(budgets, func(b configstoreTables.TableBudget) bool { return budgetTaken(b.ID) })
	}
	for _, keys := range [][]configstoreTables.TableVirtualKey{file.VirtualKeys, changes.virtualKeysToAdd, changes.virtualKeysToUpdate} {
		for i := range keys {
			drop(&keys[i].RateLimitID)
			keys[i].Budgets = own(keys[i].Budgets)
			for j := range keys[i].ProviderConfigs {
				drop(&keys[i].ProviderConfigs[j].RateLimitID)
				keys[i].ProviderConfigs[j].Budgets = own(keys[i].ProviderConfigs[j].Budgets)
			}
		}
	}
	for _, configs := range [][]configstoreTables.TableModelConfig{file.ModelConfigs, changes.modelConfigsToAdd, changes.modelConfigsToUpdate} {
		for i := range configs {
			drop(&configs[i].RateLimitID)
			configs[i].BudgetIDs = slices.DeleteFunc(slices.Clone(configs[i].BudgetIDs), func(id string) bool { return budgetTaken(strings.TrimSpace(id)) })
		}
	}
	for _, teams := range [][]configstoreTables.TableTeam{changes.teamsToAdd, changes.teamsToUpdate} {
		for i := range teams {
			drop(&teams[i].RateLimitID)
			teams[i].Budgets = own(teams[i].Budgets)
		}
	}
	for _, customers := range [][]configstoreTables.TableCustomer{changes.customersToAdd, changes.customersToUpdate} {
		for i := range customers {
			drop(&customers[i].RateLimitID)
			customers[i].Budgets = own(customers[i].Budgets)
			if customers[i].BudgetID != nil && budgetTaken(*customers[i].BudgetID) {
				customers[i].BudgetID = nil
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
		return configstore.ModelConfigsAreLimits(mc.Scope) && !fileManagedModelConfigScope(mc.Scope)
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
	file := configData.Governance
	for _, configs := range []*[]configstoreTables.TableModelConfig{&file.ModelConfigs, &changes.modelConfigsToAdd} {
		*configs = slices.DeleteFunc(*configs, func(mc configstoreTables.TableModelConfig) bool { return asApplied[mc.ID] })
	}
	for _, budgets := range [][]configstoreTables.TableBudget{file.Budgets, changes.budgetsToAdd, changes.budgetsToUpdate} {
		for i := range budgets {
			if b := &budgets[i]; b.ModelConfigID != nil && asApplied[*b.ModelConfigID] {
				b.ModelConfigID = nil
			}
		}
	}
	return nil
}

// findMovedConfigs notes the model configs the file moved between a scope stored as rows and one whose limits have windows.
// One that is a row from this start on is made an addition, and an addition whose ID a kept row still has an update.
func (g *globalLimitSync) findMovedConfigs(ctx context.Context, tx *gorm.DB, changes *governanceChanges) error {
	var ids []string
	for i := range changes.modelConfigsToAdd {
		ids = append(ids, changes.modelConfigsToAdd[i].ID)
	}
	for i := range changes.modelConfigsToUpdate {
		mc := &changes.modelConfigsToUpdate[i]
		stored := findModelConfig(g.before.ModelConfigs, mc.ID)
		if stored == nil {
			continue
		}
		switch was, is := configstore.ModelConfigsAreLimits(stored.Scope), configstore.ModelConfigsAreLimits(mc.Scope); {
		case was && !is:
			g.toRows[mc.ID], ids = true, append(ids, mc.ID)
		case is && !was:
			g.toLimits = append(g.toLimits, mc.ID)
		}
	}
	there, err := storedRowIDs(tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}), ids)
	if err != nil {
		return err
	}
	isNew := func(mc configstoreTables.TableModelConfig) bool { return g.toRows[mc.ID] && !there[mc.ID] }
	isKept := func(mc configstoreTables.TableModelConfig) bool {
		return !configstore.ModelConfigsAreLimits(mc.Scope) && there[mc.ID]
	}
	add, update := changes.modelConfigsToAdd, changes.modelConfigsToUpdate
	changes.modelConfigsToAdd, changes.modelConfigsToUpdate = nil, nil
	for _, mc := range add {
		if isKept(mc) {
			changes.modelConfigsToUpdate = append(changes.modelConfigsToUpdate, mc)
		} else {
			changes.modelConfigsToAdd = append(changes.modelConfigsToAdd, mc)
		}
	}
	for _, mc := range update {
		if isNew(mc) {
			changes.modelConfigsToAdd = append(changes.modelConfigsToAdd, mc)
		} else {
			changes.modelConfigsToUpdate = append(changes.modelConfigsToUpdate, mc)
		}
	}
	return nil
}

// writeAsRows adds to changes the budgets and rate limits the file took from a global limit for another owner, and makes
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
func (g *globalLimitSync) findTakenRows(ctx context.Context, tx *gorm.DB) error {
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

// removeTakenRows deletes the rows findTakenRows noted, once their owners are written without them, and before them the
// rows of the model configs that are limits now. A rate limit that an owner this sync does not write still names stays as
// that owner's.
func (g *globalLimitSync) removeTakenRows(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, locks *governanceLimitLocks) error {
	if err := lockGovernanceLimits(ctx, tx, locks, g.takenBudgets, g.takenRateLimits); err != nil {
		return err
	}
	for _, id := range g.toLimits {
		if err := linkModelConfigBudgets(tx.WithContext(ctx), id, nil); err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Where("id = ?", id).Delete(&configstoreTables.TableModelConfig{}).Error; err != nil {
			return fmt.Errorf("failed to remove the row of model config %s, which is a limit now: %w", id, err)
		}
	}
	for _, id := range g.takenBudgets {
		if err := store.DeleteBudget(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to remove budget %s, which a limit has now: %w", id, err)
		}
	}
	for _, id := range g.takenRateLimits {
		err := configstore.RunInSavepoint(ctx, tx, "bifrost_taken_rate_limit", func() error { return store.DeleteRateLimit(ctx, id, tx) })
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			logger.Warn("rate limit %s limits a model or provider now and another owner still names it, which keeps its own: %v", id, err)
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

// checkCaps refuses an entry this sync applies that has a budget or rate limit no row could hold: as a window, a cap without
// a period would never reset. In an entry that was there before, a model config's own caps do not stop the start: what is stored
// stays in place of such a cap, and a line says so.
func (g *globalLimitSync) checkCaps(ctx context.Context, tx *gorm.DB, file *configstore.GovernanceConfig, changes *governanceChanges) error {
	checkBudget := func(b *configstoreTables.TableBudget) error {
		caps := configstoreTables.TableBudget{MaxLimit: b.MaxLimit, ResetDuration: b.ResetDuration, ResetConfig: b.ResetConfig}
		return caps.BeforeSave(nil)
	}
	for _, budgets := range [][]configstoreTables.TableBudget{changes.budgetsToAdd, changes.budgetsToUpdate} {
		for i := range budgets {
			if err := checkBudget(&budgets[i]); err != nil {
				return fmt.Errorf("budget %q: %w", budgets[i].ID, err)
			}
		}
	}
	for _, rateLimits := range [][]configstoreTables.TableRateLimit{changes.rateLimitsToAdd, changes.rateLimitsToUpdate} {
		for i := range rateLimits {
			if err := rateLimits[i].BeforeSave(nil); err != nil {
				return fmt.Errorf("rate limit %q: %w", rateLimits[i].ID, err)
			}
		}
	}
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
			err := checkBudget(&b)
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
	return nil
}

// note records which entries this sync applies. A model config without a cap that the store knows nothing of is none of
// them: no limit keeps its hash, so it would look new at every start and clear what the dashboard gave its place.
func (g *globalLimitSync) note(changes *governanceChanges) {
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

// effective is the file's governance section with what the store has now in place of each entry of the global scope that
// this sync does not apply, so a limit made from both has the file's caps of one and the stored caps of the other. An
// unsettled entry's stored cap is its window's, which another entry may have lowered, so the file's counts when it is
// higher; a window above it was raised in the dashboard.
func (g *globalLimitSync) effective(file *configstore.GovernanceConfig) *configstore.GovernanceConfig {
	out := *file
	out.Budgets, out.RateLimits, out.ModelConfigs = slices.Clone(file.Budgets), slices.Clone(file.RateLimits), slices.Clone(file.ModelConfigs)
	held, heldRateLimits := map[string]*configstoreTables.TableBudget{}, map[string]*configstoreTables.TableRateLimit{}
	for i := range g.before.Budgets {
		held[g.before.Budgets[i].ID] = &g.before.Budgets[i]
	}
	for i := range g.before.RateLimits {
		heldRateLimits[g.before.RateLimits[i].ID] = &g.before.RateLimits[i]
	}
	for i := range out.Budgets {
		b := &out.Budgets[i]
		if s := held[b.ID]; s != nil && !g.budgets[b.ID] {
			if !g.unsettled[limitEntryID{configstoreTables.V2KindBudget, b.ID}] || s.MaxLimit > b.MaxLimit {
				b.MaxLimit = s.MaxLimit
			}
			b.ResetDuration, b.ResetConfig, b.ConfigHash = s.ResetDuration, s.ResetConfig, s.ConfigHash
			if (b.TeamID != nil || b.VirtualKeyID != nil || b.ProviderConfigID != nil) && g.staysOnLimit(s, file) {
				b.TeamID, b.VirtualKeyID, b.ProviderConfigID, b.ModelConfigID = nil, nil, nil, s.ModelConfigID
			}
		}
	}
	for i := range out.RateLimits {
		rl := &out.RateLimits[i]
		if s := heldRateLimits[rl.ID]; s != nil && !g.rateLimits[rl.ID] {
			stored := *s
			if g.unsettled[limitEntryID{configstoreTables.V2KindRateLimit, rl.ID}] {
				stored.TokenMaxLimit, stored.RequestMaxLimit = higherCap(stored.TokenMaxLimit, rl.TokenMaxLimit), higherCap(stored.RequestMaxLimit, rl.RequestMaxLimit)
			}
			*rl = stored
		}
	}
	names := func(id *string) bool {
		return id == nil || slices.ContainsFunc(out.RateLimits, func(rl configstoreTables.TableRateLimit) bool { return rl.ID == strings.TrimSpace(*id) })
	}
	for i := range out.ModelConfigs {
		mc := &out.ModelConfigs[i]
		if !configstore.ModelConfigsAreLimits(mc.Scope) && !names(mc.RateLimitID) {
			mc.RateLimitID = nil // its own row keeps the stored rate limit, which no global limit can have
		}
		stored := findModelConfig(g.before.ModelConfigs, mc.ID)
		if !configstore.ModelConfigsAreLimits(mc.Scope) || stored == nil || g.modelConfigs[modelConfigPlace(mc)] {
			continue
		}
		mc.ModelName, mc.Provider, mc.CalendarAligned = stored.ModelName, stored.Provider, stored.CalendarAligned
		if mc.RateLimitID != nil && (stored.RateLimitID == nil || *stored.RateLimitID != *mc.RateLimitID) {
			mc.RateLimitID = nil // the dashboard removed it
		}
		if ids := budgetIDsOf(mc); len(ids) > 0 {
			mc.BudgetIDs = slices.DeleteFunc(ids, func(id string) bool { return held[id] == nil })
			if len(mc.BudgetIDs) == 0 {
				mc.BudgetIDs = []string{}
			}
		}
	}
	return &out
}

// staysOnLimit reports whether the model config or provider that has the stored budget b in a limit is one whose entry this
// sync does not apply. The budget is then still its own: an entry that only names another owner did not change.
func (g *globalLimitSync) staysOnLimit(b *configstoreTables.TableBudget, file *configstore.GovernanceConfig) bool {
	if b.ModelConfigID != nil {
		stored, entry := findModelConfig(g.before.ModelConfigs, *b.ModelConfigID), findModelConfig(file.ModelConfigs, *b.ModelConfigID)
		return stored != nil && configstore.ModelConfigsAreLimits(stored.Scope) && (entry == nil || !g.modelConfigs[modelConfigPlace(entry)])
	}
	return slices.ContainsFunc(g.before.Providers, func(p configstoreTables.TableProvider) bool {
		return p.BudgetID != nil && *p.BudgetID == b.ID && !g.providers[providerPlace(p.Name)]
	})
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
	global, applied       bool
}

// limitLinkers lists the model configs and providers there are after this start: the file's, and the stored ones it
// neither has nor removes.
func (g *globalLimitSync) limitLinkers(configData *ConfigData, changes *governanceChanges) ([]limitLinker, error) {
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
	var linkers []limitLinker
	inFile := map[string]bool{}
	for i := range file.ModelConfigs {
		mc := &file.ModelConfigs[i]
		inFile[mc.ID] = true
		linkers = append(linkers, limitLinker{kind: "model config", id: mc.ID, budgetID: mc.BudgetID, rateLimitID: mc.RateLimitID, budgetIDs: mc.BudgetIDs,
			global: configstore.ModelConfigsAreLimits(mc.Scope), applied: applied[mc.ID]})
	}
	for i := range g.before.ModelConfigs {
		if mc := &g.before.ModelConfigs[i]; !inFile[mc.ID] && !(removes("model_configs") && fileManagedModelConfigScope(mc.Scope)) {
			linkers = append(linkers, limitLinker{kind: "model config", id: mc.ID, rateLimitID: mc.RateLimitID, global: configstore.ModelConfigsAreLimits(mc.Scope)})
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
		linkers = append(linkers, limitLinker{kind: "provider", id: p.Name, budgetID: p.BudgetID, rateLimitID: p.RateLimitID, global: true, applied: g.providers[providerPlace(p.Name)]})
	}
	for i := range g.before.Providers {
		if p := &g.before.Providers[i]; !listed[p.Name] && !removes("providers") {
			linkers = append(linkers, limitLinker{kind: "provider", id: p.Name, budgetID: p.BudgetID, rateLimitID: p.RateLimitID, global: true})
		}
	}
	return linkers, nil
}

// validateLinks refuses an applied entry that names a budget or rate limit that does not exist, and one that names what
// another owner has when either of the two is of the global scope. validateModelConfigGovernanceOwnership asks the same
// of the others from the stored rows. Two more are declaredLimits' to report: what the section of a file that decides leaves
// out, and a budget in the budget_ids of a model config that a provider or another one has as its budget_id.
func (g *globalLimitSync) validateLinks(configData *ConfigData, changes *governanceChanges) error {
	linkers, err := g.limitLinkers(configData, changes)
	if err != nil {
		return err
	}
	leftOut := func(section string) bool {
		return configData.isConfigJSONSourceOfTruth() && configData.governanceSectionPresent(section)
	}
	file := configData.Governance
	budgets, rateLimits, teamOf := map[string]*configstoreTables.TableBudget{}, map[string]bool{}, map[string]string{}
	stated := statedBudgets(file) // an owner's entry can state the budget of a provider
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
			if named := link(o); (o.kind != l.kind || o.id != l.id) && (o.global || l.global) && named != nil && strings.TrimSpace(*named) == id {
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
			if l.global && (leftOut("budgets") || l.kind == "provider" && stated[id]) {
				return nil
			}
			return fmt.Errorf("budget_id %q referenced by %s %q does not exist", id, l.kind, l.id)
		}
		if l.global && (b.TeamID != nil || b.VirtualKeyID != nil || b.ProviderConfigID != nil) {
			return fmt.Errorf("budget_id %q is already owned by another governance entity and cannot be linked to %s %q", id, l.kind, l.id)
		}
		return nil
	}
	validRateLimit := func(l *limitLinker, id string) error {
		if id = strings.TrimSpace(id); id == "" {
			return nil
		}
		if !rateLimits[id] && l.global && leftOut("rate_limits") {
			return nil
		}
		if !rateLimits[id] {
			return fmt.Errorf("rate_limit_id %q referenced by %s %q does not exist", id, l.kind, l.id)
		}
		if err := other(l, "rate_limit_id", id, func(o *limitLinker) *string { return o.rateLimitID }); err != nil {
			return err
		}
		if team, held := teamOf[id]; held && l.global {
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

// withoutGlobal takes the global scope's rows out of the merged governance config, which the prune then compares with
// the file: save has removed what the file no longer has.
func (g *globalLimitSync) withoutGlobal(governance *configstore.GovernanceConfig) {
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

// has reports whether a limit of the global scope has the budget or rate limit id after this start.
func (g *globalLimitSync) has(kind, id string) bool {
	places := g.file.budgetPlaces
	if kind == configstoreTables.V2KindRateLimit {
		places = g.file.rateLimitPlaces
	}
	if place, placed := places[id]; placed {
		return configstore.ModelConfigsAreLimits(place.Scope)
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
func (g *globalLimitSync) pair() {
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
	var providers []*configstore.StoredLimit // the parts of split limits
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
			if !configstore.ModelConfigsAreLimits(l.Scope) || placed[i] || own == nil || done[own.ID] || storedPlace(&own.TableLimit) == l.LimitPlace || held != nil && !done[held.ID] {
				continue
			}
			from := storedPlace(&own.TableLimit)
			if from.Scope != l.Scope {
				continue // a limit stays with its owner: the config's caps and usage go to a new one
			}
			id := from.DerivedLimitID()
			if byID[id] != nil {
				id = uuid.NewString()
			}
			rest, provider := splitProvider(own, id)
			if provider != nil {
				at[from], whole[own.ID], whole[id] = provider, own, own
				providers = append(providers, provider)
			}
			add(l, rest, nil).provider = provider
			placed[i], went = true, true
		}
	}
	from := make([]*configstore.StoredLimit, len(g.file.Limits))
	for i := range g.file.Limits {
		l := &g.file.Limits[i]
		if own := byID[l.ID]; !placed[i] && configstore.ModelConfigsAreLimits(l.Scope) && own != nil && !done[own.ID] && storedPlace(&own.TableLimit) != l.LimitPlace {
			from[i], g.left[own.ID] = own, true
		}
	}
	for id := range g.toRows {
		if own := byID[id]; own != nil {
			g.left[own.ID] = true
		}
	}
	for i := range g.file.Limits {
		l := &g.file.Limits[i]
		if placed[i] || !configstore.ModelConfigsAreLimits(l.Scope) {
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
	// The limits the file no longer has go before the ones it adds, which may take their place, and a provider's part
	// after the one it is split from.
	var first []limitStep
	for i := range g.stored {
		if l := &g.stored[i]; !done[l.ID] {
			first = append(first, gone(l))
		}
	}
	g.steps = append(first, g.steps...)
	for _, l := range providers {
		if !done[l.ID] {
			g.steps = append(g.steps, gone(l))
		}
	}
}

// splitProvider makes two of l, whose model config leaves its place: what the provider's own entry has of it, which stays
// under id, and the rest, nil and l when the provider has nothing of it. A window with caps of both is in each part, with
// that part's caps.
func splitProvider(l *configstore.StoredLimit, id string) (rest, provider *configstore.StoredLimit) {
	own, others := *l, *l
	own.ID, own.Windows, others.Windows = id, nil, nil
	isOwn := func(row configstoreTables.TableLimitV2Row) bool {
		return row.Link == configstoreTables.V2LinkConfigProvider
	}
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

// leaveProvider moves the stored limit of s to its new place and makes the provider's part of it a limit of its own at the
// old one, with its windows, what they counted and their raised caps.
func (s *limitStep) leaveProvider(ctx context.Context, tx *gorm.DB) error {
	db := tx.WithContext(ctx)
	if err := db.Model(&configstoreTables.TableLimit{}).Where("id = ?", s.stored.ID).
		UpdateColumns(map[string]any{"provider": providerOrNil(s.place.Provider), "model": s.place.Model}).Error; err != nil {
		return err
	}
	if err := db.Create(&s.provider.TableLimit).Error; err != nil {
		return err
	}
	var windows []string
	for _, w := range s.provider.Windows {
		windows = append(windows, w.ID)
	}
	if err := db.Model(&configstoreTables.TableLimitWindow{}).Where("id IN ?", windows).UpdateColumn("limit_id", s.provider.ID).Error; err != nil {
		return err
	}
	return db.Model(&configstoreTables.TableLimitV2Row{}).Where("limit_id = ? AND link = ?", s.stored.ID, configstoreTables.V2LinkConfigProvider).UpdateColumn("limit_id", s.provider.ID).Error
}

// inPlace is the stored limit of s without the windows its provider's part keeps.
func (s *limitStep) inPlace() *configstore.StoredLimit {
	if s.stored == nil || s.provider == nil {
		return s.stored
	}
	left := *s.stored
	left.Windows = slices.DeleteFunc(slices.Clone(left.Windows), func(w configstoreTables.TableLimitWindow) bool { return windowOf(s.provider, &w.ID) != nil })
	return &left
}

// applies reports whether this sync applies the budget or rate limit row stands for.
func (g *globalLimitSync) applies(row configstoreTables.TableLimitV2Row) bool {
	return row.Kind == configstoreTables.V2KindBudget && g.budgets[row.V2ID] || row.Kind == configstoreTables.V2KindRateLimit && g.rateLimits[row.V2ID]
}

// givesAway reports whether the file has a budget of stored on an owner whose limits are rows.
func (g *globalLimitSync) givesAway(stored *configstore.StoredLimit) bool {
	toRow := func(id string) bool {
		to, given := g.file.budgetPlaces[id]
		return id != "" && given && !configstore.ModelConfigsAreLimits(to.Scope)
	}
	return slices.ContainsFunc(stored.Windows, func(w configstoreTables.TableLimitWindow) bool { return toRow(w.ID) }) ||
		slices.ContainsFunc(stored.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
			return row.Kind == configstoreTables.V2KindBudget && toRow(row.V2ID)
		})
}

// findUnsettled adds to unsettled the entries that share a cap of a stored window when one of them is applied or leaves
// the limit, and reports whether it found new ones.
func (g *globalLimitSync) findUnsettled() bool {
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

// save makes the limits of the global scope what config.json says. A place none of whose entries this sync applies is left
// alone, so its limit stays as the dashboard has it.
func (g *globalLimitSync) save(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB) error {
	var limits []configstoreTables.TableLimit
	var windows []configstoreTables.TableLimitWindow
	storedFor := map[configstoreTables.LimitPlace]*configstore.StoredLimit{}
	for i := range g.steps {
		if l := g.steps[i].inPlace(); l != nil {
			limits, windows = append(limits, l.TableLimit), append(windows, l.Windows...)
			storedFor[g.steps[i].place] = g.steps[i].stored
		}
	}
	moved, robbed := map[string]bool{}, map[configstoreTables.LimitPlace]bool{}
	for _, w := range g.file.movedWindows(limits, windows) {
		// A window that is already of the limit that goes there, or that a provider's part keeps of it, is not taken from anyone.
		if l := storedFor[w.To]; l != nil && windowOf(l, &w.ID) != nil {
			continue
		}
		if configstore.ModelConfigsAreLimits(w.To.Scope) {
			moved[w.ID], robbed[w.From] = true, true
		}
	}
	var left []string // the windows whose budgets all go where another limit is stored
	for i := range g.steps {
		s := &g.steps[i]
		if s.from == nil {
			continue
		}
		robbed[storedPlace(&s.from.TableLimit)] = true
		for j := range s.from.Windows {
			id := s.from.Windows[j].ID
			if !slices.ContainsFunc(s.from.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return row.Link == configstoreTables.V2LinkConfigProvider && row.WindowID != nil && *row.WindowID == id
			}) {
				left = append(left, id)
			}
		}
		for _, w := range s.file.Config.Windows {
			if windowOf(s.from, &w.ID) != nil && !slices.ContainsFunc(s.from.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return row.Link == configstoreTables.V2LinkConfigProvider && row.WindowID != nil && *row.WindowID == w.ID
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
		applied := g.file.fileDecides && (fileManagedModelConfigScope(s.place.Scope) || s.stored != nil && g.givesAway(s.stored)) || robbed[s.place] || g.modelConfigs[s.place] || g.providers[s.place] || s.stored == nil || s.whole != nil || slices.ContainsFunc(s.rows(), g.applies)
		if s.stored != nil {
			from := storedPlace(&s.stored.TableLimit)
			applied = applied || from != s.place || robbed[from] || g.left[s.stored.ID] || slices.ContainsFunc(s.stored.V2Rows, func(row configstoreTables.TableLimitV2Row) bool {
				return g.applies(row) || g.unsettled[limitEntryID{row.Kind, row.V2ID}]
			})
		}
		if !applied {
			continue
		}
		if err := g.saveLimit(ctx, store, tx, s, held); err != nil {
			return fmt.Errorf("failed to save the limit of %s: %w", s.place, err)
		}
	}
	return nil
}

// saveLimit saves the limit of s: what the file declares, with the caps that stay. held are the IDs of the windows there
// are.
func (g *globalLimitSync) saveLimit(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, s *limitStep, held map[string]bool) error {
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
	config := configstoreTables.LimitFromV2(sources...)
	if stored.ID != "" && !slices.ContainsFunc(file.Rows, func(row configstoreTables.TableLimitV2Row) bool {
		return row.Kind == configstoreTables.V2KindModelConfig
	}) {
		config.CalendarAligned = stored.CalendarAligned // only a model config says how a limit resets
		// One that states no cap here says it too, when it changed.
		if i := slices.IndexFunc(g.now.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return modelConfigPlace(&mc) == s.place }); i >= 0 && g.modelConfigs[s.place] {
			config.CalendarAligned = g.now.ModelConfigs[i].CalendarAligned
		}
	}
	newID := cmp.Or(file.ID, s.place.DerivedLimitID())
	if slices.ContainsFunc(g.stored, func(l configstore.StoredLimit) bool { return l.ID == newID }) {
		newID = uuid.NewString() // another place's limit has it
	}
	inPlace, counted := stored, stored
	if s.whole != nil {
		inPlace, counted = s.inPlace(), s.whole
	}
	if s.provider != nil {
		if err := s.leaveProvider(ctx, tx); err != nil {
			return fmt.Errorf("failed to leave the provider's own caps at their place: %w", err)
		}
	}
	nameWindows(config.Windows, sources, inPlace, cmp.Or(stored.ID, newID), held)
	saved, err := store.SaveLimit(ctx, tx, s.place.Scope, s.place.ScopeID, stored.ID, configstore.PlacedLimit{Provider: providerOrNil(s.place.Provider), Model: s.place.Model, Config: config,
		NewID: newID, NewWindowsTakeTheirIDs: true, NewWindowUsage: g.windowUsage(sources, counted, s.from)})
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
	if err := raiseNewWindows(ctx, store, tx, windows, stored, file.Sources); err != nil {
		return err
	}
	return g.moveRaises(ctx, store, tx, windows, sources, s.from)
}

// moveRaises gives each of windows whose cap is that of a budget from had the raised caps the budget had there, in place
// of those of the budget it replaces. A window with the cap of another budget keeps its own, and so does one on another
// period than the budget had: a changed period ends a raise. The raise of a window that stays where it was stays with it.
func (g *globalLimitSync) moveRaises(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, windows []configstoreTables.TableLimitWindow, sources []configstoreTables.V2LimitSource, from *configstore.StoredLimit) error {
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
// period, else the one that has the budget the stored one is named after. Another takes its first budget's ID, and one no
// budget feeds is matched by its period, or gets the ID derived from limitID. An ID in held is another window's.
func nameWindows(windows []configstoreTables.LimitWindowConfig, sources []configstoreTables.V2LimitSource, stored *configstore.StoredLimit, limitID string, held map[string]bool) {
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
	for i := range windows {
		w := &windows[i]
		if goesOn[i] || w.ID != "" && !held[w.ID] {
			continue
		}
		if len(budgets[i]) == 0 && slices.ContainsFunc(stored.Windows, func(o configstoreTables.TableLimitWindow) bool {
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
func (g *globalLimitSync) windowUsage(sources []configstoreTables.V2LimitSource, stored, from *configstore.StoredLimit) map[string]configstore.WindowUsage {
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
			if slices.ContainsFunc(g.before.Budgets, func(s configstoreTables.TableBudget) bool { return s.ID == b.ID }) {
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
		if slices.ContainsFunc(g.before.RateLimits, func(s configstoreTables.TableRateLimit) bool { return s.ID == rl.ID }) {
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
func (g *globalLimitSync) keptCaps(place configstoreTables.LimitPlace, file *fileLimit, stored, from *configstore.StoredLimit) []keptCap {
	ownerEdited, modelConfigEdited := g.providers[place], g.modelConfigs[place]
	if from := storedPlace(&stored.TableLimit); from != place {
		modelConfigEdited = true // the config that names the limit's new place is the one that changed
	}
	if from != nil && !slices.ContainsFunc(g.now.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool {
		return mc.ID == stored.ID || slices.ContainsFunc(stored.V2Rows, sameEntry(&configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindModelConfig, V2ID: mc.ID}))
	}) {
		modelConfigEdited = false // the config that comes joins one the file does not have
	}
	stays := func(row *configstoreTables.TableLimitV2Row) bool {
		if g.left[stored.ID] && row.Link != configstoreTables.V2LinkConfigProvider {
			return false // it went with its model config
		}
		places := g.file.budgetPlaces
		if row.Kind == configstoreTables.V2KindRateLimit {
			places = g.file.rateLimitPlaces
		}
		to, given := places[row.V2ID]
		if given && row.Kind == configstoreTables.V2KindRateLimit && !fileManagedModelConfigScope(place.Scope) && !configstore.ModelConfigsAreLimits(to.Scope) {
			given = false // the file cannot take it from here: both owners have one
		}
		if row.V2ID != "" && (given && to != place || slices.ContainsFunc(file.Rows, sameEntry(row))) {
			return false
		}
		return g.file.keeps(place, *row, ownerEdited, modelConfigEdited)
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
	unnamed := keptCap{row: configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindRateLimit}}
	for i := range stored.Windows {
		w := &stored.Windows[i]
		if w.MaxCost != nil && !costFed[w.ID] {
			keepBudget(configstoreTables.TableLimitV2Row{Kind: configstoreTables.V2KindBudget}, w)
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
