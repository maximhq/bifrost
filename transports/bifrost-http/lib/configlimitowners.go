package lib

import (
	"cmp"
	"slices"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// limitOwner describes a kind of owner whose entries in config.json set limits of their own, as limitOwners lists them.
// Everything the file's reader (declaredLimits) and the sync (limitSync) know of a kind is here, so a new kind, or one whose
// limits get windows, is a change of its description. Models and providers are not described: their entries are model
// configs and governance.providers.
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
	// windows is whether its limits are stored with windows, and so are saved by limitSync. The rows of another kind are
	// written as before, and its entries only decide who has a budget or rate limit.
	windows bool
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
}

// ownerEntry is one owner in a config. An entry without an ID is the stored owner of that name.
type ownerEntry struct {
	id, name string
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

// limitOwners are the kinds of owner there are, in the order their entries are read: a budget that the entries of two kinds
// have goes to the later kind, as a rate limit does (LimitPlace.Compare), and of one kind to the later entry.
var limitOwners = []limitOwner{
	{
		scope: configstoreTables.LimitScopeCustomer, noun: "customer", section: "customers", lockedAt: 1,
		table: configstoreTables.TableCustomer{}.TableName(), link: configstoreTables.V2LinkCustomer, allBudgets: true, keepsListed: true,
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
		table: configstoreTables.TableTeam{}.TableName(), link: configstoreTables.V2LinkTeam, windows: true, keepsBudgets: true, keepsRateLimit: true,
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
		table: configstoreTables.TableVirtualKey{}.TableName(), link: configstoreTables.V2LinkModelConfig, windows: true,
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
	if i := slices.IndexFunc(limitOwners, func(o limitOwner) bool { return o.scope == scope }); i >= 0 {
		return &limitOwners[i]
	}
	return nil
}

// limitsHaveWindows reports whether the limits of scope are stored with windows, the global scope's and those of a scope
// a build registers (configstore.RegisterLimitModelConfigScope) included.
func limitsHaveWindows(scope string) bool {
	o := limitOwnerOf(scope)
	return o != nil && o.windows || configstore.ModelConfigsAreLimits(scope)
}

// fileStatesLimitsOf reports whether config.json can state a limit of scope. It cannot of a scope a build registers, whose
// limits a sync keeps.
func fileStatesLimitsOf(scope string) bool {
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
