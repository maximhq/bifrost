package lib

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// LimitOwnerKind is a kind of owner that a build adds to those config.json gives limits of their own
// (RegisterLimitOwnerKinds). The sync saves the limit its entries state and asks the build to save the rest of each. What
// an entry states can be wrong without stopping the start: the owner stays as it is stored, or is not made, a warning
// names it and what is wrong, and the next start tries again.
type LimitOwnerKind struct {
	Scope string // of its limits, and the kind of holder the guard of access profiles is asked about
	Noun  string // what a message calls it
	Table string // its rows, with the columns id, name, calendar_aligned and config_hash
	// Entries are the owners config.json has, in its order. Of two that state one budget the first has it. An owner without
	// an entry keeps its limits, which then only follow the budgets and rate limits config.json lists: the build removes it
	// when the file decides, and gives no entries in a start that does not apply them.
	Entries []configstore.RegisteredOwner
	// Budget is the field by which a budget names an owner of the kind.
	Budget func(*configstoreTables.TableBudget) **string
	// Write saves the row of the entry id in tx, without its limits. An error that is the entry's fault, as a name another
	// row has, leaves the owner as it was (configstore.IsRefusedRow), any other fails the sync, which runs again from the start.
	Write func(ctx context.Context, tx *gorm.DB, id string, how LimitOwnerWrite) error
}

// LimitOwnerWrite is how a LimitOwnerKind saves an entry.
type LimitOwnerWrite struct {
	New         bool   // there is no row yet
	ConfigHash  string // what the row keeps as its hash: the entry's, or none when the next start has to apply it again
	KeepsLimits bool   // an access profile governs the owner, so its calendar switch stays as it is stored
}

// RegisterLimitOwnerKinds sets the kinds of owner a build adds to config.json, in place of those set before. A build
// calls it from its config store ready hook and takes them out again once LoadConfig returned.
func RegisterLimitOwnerKinds(kinds ...LimitOwnerKind) {
	limitOwners = nil
	for _, k := range kinds {
		limitOwners = append(limitOwners, registeredLimitOwner(k))
	}
	limitOwners = append(limitOwners, ownLimitOwners...)
}

// registeredLimitOwner describes the kind k. Its entries are read in reverse, since a later one takes a budget from an
// earlier one.
func registeredLimitOwner(k LimitOwnerKind) *limitOwner {
	return &limitOwner{
		scope: k.Scope, noun: k.Noun, table: k.Table, link: k.Scope, allBudgets: true,
		fileEntries: k.Entries, budget: k.Budget, write: k.Write,
		entries: func(g *configstore.GovernanceConfig) []ownerEntry {
			var out []ownerEntry
			for i := range slices.Backward(g.RegisteredOwners) {
				if e := &g.RegisteredOwners[i]; e.Scope == k.Scope {
					out = append(out, ownerEntry{id: e.ID, name: e.Name, wrong: e.Wrong, aligned: &e.CalendarAligned, limits: []ownerLimits{{
						budgets: &e.Budgets, budgetID: &e.BudgetID, rateLimitID: &e.RateLimitID, rateLimit: new(*configstoreTables.TableRateLimit),
					}}})
				}
			}
			return out
		},
		detach: func(g *configstore.GovernanceConfig) { g.RegisteredOwners = slices.Clone(g.RegisteredOwners) },
	}
}

// limitOwner describes a kind of owner whose entries in config.json set limits of their own, as limitOwners has them.
// Everything the file's reader (declaredLimits) and the sync (limitSync) know of a kind is here, so a new kind is
// one more description. Models and providers are not described: their entries are model configs and
// governance.providers.
type limitOwner struct {
	scope   string // LimitPlace.Scope of its limits
	noun    string // what a message calls it
	section string // its section under governance
	table   string // its rows
	// lockedAt is its place in the order in which every writer locks the rows of owners, all of them before any limit.
	lockedAt int
	// link is the TableLimitV2Row.Link of what its entry states. With V2LinkModelConfig the entry speaks for the same limits
	// as the model configs of its scope: a model config's rate limit and calendar setting count first, the entry is read
	// after governance.model_configs, and its limits are shown to the comparison as model configs.
	link string
	// allBudgets is whether its entry lists every budget it has, so an entry that is applied removes the others. Otherwise
	// governance.budgets says which of the others stay.
	allBudgets bool
	// keepsBudgets and keepsRateLimit are whether a budget, or the rate limit, its entry states itself keeps the caps and the
	// periods it is stored with, so the entry only gives new ones. What governance.budgets and governance.rate_limits state
	// follows the file as for any owner.
	keepsBudgets, keepsRateLimit bool
	// keepsListed is whether, where the file decides, a budget that is stored on an owner whose entry states it stays there
	// when governance.budgets lists it for another owner.
	keepsListed bool
	// entries lists the owners of the kind a config has. An entry points into the config, so what is set through it changes
	// the config.
	entries func(*configstore.GovernanceConfig) []ownerEntry
	// detach gives a config its own copy of what entries points to.
	detach func(*configstore.GovernanceConfig)
	// budget is the field by which a row of governance.budgets names its owner.
	budget func(*configstoreTables.TableBudget) **string
	// write saves the row of an owner of a kind a build adds, nil for the others, whose rows the sync saves itself. Such an
	// owner keeps a limit that no entry of the file speaks for.
	write func(ctx context.Context, tx *gorm.DB, id string, how LimitOwnerWrite) error
	// fileEntries are the entries of such a kind in the file, which no other part of the load reads.
	fileEntries []configstore.RegisteredOwner
}

// ownerEntry is one owner in a config. An entry without an ID is the stored owner of that name. A wrong one says nothing
// of the owner's limits (RegisteredOwner.Wrong).
type ownerEntry struct {
	id, name string
	wrong    bool
	aligned  *bool
	limits   []ownerLimits
	savedAt  time.Time // when its row was last saved, zero for a kind that states no limits on providers
}

// ownerLimits is what an entry states about one of its limits on every model: its own, or the one on provider. budgetID is
// the single budget some rows also name, and number the ID of the provider config, by which a budget can name it; both are
// zero for a kind that has none.
type ownerLimits struct {
	provider    string
	number      uint
	budgets     *[]configstoreTables.TableBudget
	budgetID    **string
	rateLimitID **string
	rateLimit   **configstoreTables.TableRateLimit
}

// rateLimitName is the ID of the rate limit l names or declares itself, "" for none.
func (l *ownerLimits) rateLimitName() string {
	if id := *l.rateLimitID; id != nil && *id != "" {
		return *id
	}
	if rl := *l.rateLimit; rl != nil {
		return rl.ID
	}
	return ""
}

// clear takes out of l everything it states.
func (l *ownerLimits) clear() {
	*l.budgets, *l.rateLimitID, *l.rateLimit = nil, nil, nil
	if l.budgetID != nil {
		*l.budgetID = nil
	}
}

// ownerID names one owner: LimitPlace's Scope and ScopeID.
type ownerID struct{ scope, id string }

// limitOwners are the kinds of owner there are, those a build adds before the others, in the order their entries are read:
// a budget that the entries of two kinds have goes to the later kind, as a rate limit does (LimitPlace.Compare), and of one
// kind to the later entry.
var limitOwners = ownLimitOwners

// ownLimitOwners are the kinds every build has.
var ownLimitOwners = []*limitOwner{
	{
		scope: configstoreTables.LimitScopeCustomer, noun: "customer", section: "customers", lockedAt: 1,
		table: configstoreTables.TableCustomer{}.TableName(), link: configstoreTables.V2LinkCustomer, allBudgets: true, keepsRateLimit: true, keepsListed: true,
		entries: func(g *configstore.GovernanceConfig) []ownerEntry {
			return entriesOf(g.Customers, func(c *configstoreTables.TableCustomer) ownerEntry {
				return ownerEntry{id: c.ID, name: c.Name, aligned: &c.CalendarAligned,
					limits: []ownerLimits{{budgets: &c.Budgets, budgetID: &c.BudgetID, rateLimitID: &c.RateLimitID, rateLimit: &c.RateLimit}}}
			})
		},
		detach: func(g *configstore.GovernanceConfig) { g.Customers = slices.Clone(g.Customers) },
		budget: func(b *configstoreTables.TableBudget) **string { return &b.CustomerID },
	},
	{
		scope: configstoreTables.LimitScopeTeam, noun: "team", section: "teams", lockedAt: 2,
		table: configstoreTables.TableTeam{}.TableName(), link: configstoreTables.V2LinkTeam, keepsBudgets: true, keepsRateLimit: true,
		entries: func(g *configstore.GovernanceConfig) []ownerEntry {
			entry := func(t *configstoreTables.TableTeam) ownerEntry {
				return ownerEntry{id: t.ID, name: t.Name, aligned: &t.CalendarAligned,
					limits: []ownerLimits{{budgets: &t.Budgets, rateLimitID: &t.RateLimitID, rateLimit: &t.RateLimit}}}
			}
			teams := entriesOf(g.Teams, entry)
			for i := range g.Customers { // a customer's entry can hold teams, which are created with it
				teams = append(teams, entriesOf(g.Customers[i].Teams, entry)...)
			}
			return teams
		},
		detach: func(g *configstore.GovernanceConfig) {
			g.Teams, g.Customers = slices.Clone(g.Teams), slices.Clone(g.Customers)
			for i := range g.Customers {
				g.Customers[i].Teams = slices.Clone(g.Customers[i].Teams)
			}
		},
		budget: func(b *configstoreTables.TableBudget) **string { return &b.TeamID },
	},
	{
		scope: configstoreTables.ModelConfigScopeVirtualKey, noun: "virtual key", section: "virtual_keys", lockedAt: 3,
		table: configstoreTables.TableVirtualKey{}.TableName(), link: configstoreTables.V2LinkModelConfig,
		entries: func(g *configstore.GovernanceConfig) []ownerEntry {
			return entriesOf(g.VirtualKeys, func(vk *configstoreTables.TableVirtualKey) ownerEntry {
				limits := make([]ownerLimits, 1, 1+len(vk.ProviderConfigs))
				limits[0] = ownerLimits{budgets: &vk.Budgets, rateLimitID: &vk.RateLimitID, rateLimit: &vk.RateLimit}
				for i := range vk.ProviderConfigs {
					pc := &vk.ProviderConfigs[i]
					limits = append(limits, ownerLimits{provider: pc.Provider, number: pc.ID, budgets: &pc.Budgets, rateLimitID: &pc.RateLimitID, rateLimit: &pc.RateLimit})
				}
				return ownerEntry{id: vk.ID, name: vk.Name, aligned: &vk.CalendarAligned, limits: limits, savedAt: vk.UpdatedAt}
			})
		},
		detach: func(g *configstore.GovernanceConfig) {
			g.VirtualKeys = slices.Clone(g.VirtualKeys)
			for i := range g.VirtualKeys {
				g.VirtualKeys[i].ProviderConfigs = slices.Clone(g.VirtualKeys[i].ProviderConfigs)
			}
		},
		budget: func(b *configstoreTables.TableBudget) **string { return &b.VirtualKeyID },
	},
}

// entriesOf makes the entry of each of rows.
func entriesOf[T any](rows []T, entry func(*T) ownerEntry) []ownerEntry {
	out := make([]ownerEntry, len(rows))
	for i := range rows {
		out[i] = entry(&rows[i])
	}
	return out
}

// limitOwnerOf describes the owners of scope, nil for a scope that is none of limitOwners.
func limitOwnerOf(scope string) *limitOwner {
	if i := slices.IndexFunc(limitOwners, func(o *limitOwner) bool { return o.scope == scope }); i >= 0 {
		return limitOwners[i]
	}
	return nil
}

// limitsHaveWindows reports whether the limits of scope are stored with windows: those of an owner, the global scope's
// and those of a scope a build registers (configstore.RegisterLimitModelConfigScope).
func limitsHaveWindows(scope string) bool {
	return limitOwnerOf(scope) != nil || configstore.ModelConfigsAreLimits(scope)
}

// fileStatesLimitsOf reports whether config.json can state a limit of scope: one of an owner, or a model config of a scope
// the build takes from callers (configstoreTables.RegisterModelConfigScope). It cannot of any other scope a build registers.
func fileStatesLimitsOf(scope string) bool {
	return limitOwnerOf(scope) != nil || fileManagedModelConfigScope(scope) || configstoreTables.IsValidModelConfigScope(scope)
}

// fileRemovesLimitsOf reports whether a file that decides takes away the limits of scope that it does not state. Those of
// a scope a build registers stay: whoever has the scope removes them.
func fileRemovesLimitsOf(scope string) bool {
	return limitOwnerOf(scope) != nil || fileManagedModelConfigScope(scope)
}

// limitLinkOf is the Link of a cap of scope that no entry of config.json states: the model config's, or the owner's.
func limitLinkOf(scope string) string {
	if o := limitOwnerOf(scope); o != nil {
		return o.link
	}
	return configstoreTables.V2LinkModelConfig
}

// fileOwner is one owner as the file and the store have it, nil where it is missing.
type fileOwner struct{ file, stored *ownerEntry }

// entry is the file's entry of o, else the stored one, nil when there is neither.
func (o fileOwner) entry() *ownerEntry { return cmp.Or(o.file, o.stored) }
