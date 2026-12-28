// Package governance provides the in-memory cache store for fast governance data access
package governance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LocalGovernanceStore answers governance questions from the live store's collections (keys,
// teams, customers, limits, providers and virtual MCPs) and keeps the usage of the limits' windows in a
// live store state table.
type LocalGovernanceStore struct {
	// live holds the configuration records this store reads.
	live *livestore.Store
	// unsubscribe cancels the subscriptions that keep the limit index following the limits.
	unsubscribe []func()
	closeOnce   sync.Once
	// logTimestampPrecision is the precision the log store keeps request timestamps at; zero keeps
	// them exact. Init sets it from Config before any usage is charged.
	logTimestampPrecision time.Duration

	// limitCounters holds the usage of the limits' windows, one counter per window and template
	// consumer, made by the first charge: a missing counter is zero. Every change is a compare-and-swap.
	// termsOfConsumer is what SetConsumerTerms set, nil until then.
	limitCounters   *livestore.Table[CounterKey, *CounterState]
	termsOfConsumer atomic.Pointer[ConsumerTermsFunc]
	// limitIndex finds a limit by what it applies to: its owner, provider and model.
	limitIndex *livestore.Table[limitIndexKey, string]
	// limitKeyOf remembers the key each limit was indexed under, so a limit that changes or is removed leaves
	// no old entry behind.
	limitKeyOf *livestore.Table[string, limitIndexKey]
	// removedWindows queues the IDs of removed windows whose counters CleanUpLimitCounters has yet to drop.
	removedWindows *livestore.Table[string, struct{}]
	// usageMoves are the caps MoveLimitUsage took usage along for whose limit is yet to be published, under
	// usageMovesMu.
	usageMovesMu sync.Mutex
	usageMoves   []usageMove
	// permitViews holds what each grant set confers, keyed by the set's ID. permitGen counts the
	// changes to what a view reads besides its set (providers, MCP clients and virtual MCPs): a
	// view from an older generation, or older than permitViewTTL, reads as missing and is rebuilt.
	permitViews *livestore.Table[livestore.Hash, *permitView]
	permitGen   atomic.Uint64

	// Config store for refresh operations
	configStore configstore.ConfigStore

	// Model catalog for cross-provider model matching (optional)
	modelCatalog *modelcatalog.ModelCatalog

	// Logger
	logger schemas.Logger
}

// GovernanceData is the governance configuration as the config store holds it, which the
// from_memory admin reads serve: every key, team and customer row under its ID, every model config
// row in creation order, and every budget and rate limit that shows a limit, by ID with its live usage.
// GovernanceDataFromRows builds it.
type GovernanceData struct {
	VirtualKeys  map[string]*configstoreTables.TableVirtualKey `json:"virtual_keys"`
	Teams        map[string]*configstoreTables.TableTeam       `json:"teams"`
	Customers    map[string]*configstoreTables.TableCustomer   `json:"customers"`
	Budgets      map[string]*configstoreTables.TableBudget     `json:"budgets"`
	RateLimits   map[string]*configstoreTables.TableRateLimit  `json:"rate_limits"`
	ModelConfigs []*configstoreTables.TableModelConfig         `json:"model_configs"`
}

// GovernanceSnapshot is what a governance store holds in memory of the owners of limits: the live-store
// records of every virtual key, team and customer, each list in ID order. The records are the
// collections' own, shared and read-only, and include a key whose value could not be resolved. It carries
// no row column the records leave out; GovernanceDataFromRows serves the rows.
type GovernanceSnapshot struct {
	VirtualKeys []*registry.VirtualKey
	Teams       []*registry.Team
	Customers   []*registry.Customer
}

// BudgetAndRateLimitStatus represents the current budget and rate limit usage state
// Exhaustion is determined by percent_used >= 100
type BudgetAndRateLimitStatus struct {
	BudgetPercentUsed           float64 `json:"budget_percent_used"`             // 0-100, >100 means exhausted
	RateLimitTokenPercentUsed   float64 `json:"rate_limit_token_percent_used"`   // 0-100, >100 means exhausted
	RateLimitRequestPercentUsed float64 `json:"rate_limit_request_percent_used"` // 0-100, >100 means exhausted
}

// GovernanceStore defines the interface for governance data access and policy evaluation.
//
// Error semantics contract:
//   - CheckLimits returns a non-nil error to indicate a governance/policy
//     violation (not an infrastructure/operational failure).
//   - Callers must treat any non-nil error from it as an explicit denial/violation
//     decision rather than a retryable infrastructure error.
//   - This contract ensures consistent behavior across implementations (e.g., in-memory,
//     DB-backed) and prevents retry loops on policy violations.
type GovernanceStore interface {
	// Close stops the store following the live store and releases what it registered there. The
	// plugin calls it once on Cleanup, so a reload leaves nothing of the old store behind; calling it
	// again does nothing.
	Close()
	// ModelConfigIndexKey is the model spelling a config for (model, provider) is indexed under:
	// the catalog base name for a provider-less config, the canonical spelling otherwise.
	ModelConfigIndexKey(model string, provider *string) string
	// GetGovernanceData returns the records of the owners this store holds (see GovernanceSnapshot).
	GetGovernanceData(ctx context.Context) *GovernanceSnapshot
	GetVirtualKey(ctx context.Context, vkValue string) (*registry.VirtualKey, bool)
	GetVirtualKeyByID(ctx context.Context, vkID string) (*registry.VirtualKey, bool)
	// ResolvePermits reports the permits a request carries: the ones its caller holds, the permit
	// scoping the request, and the mode composing them.
	//
	// Everything is resolved from the request itself, starting with the identity the transport
	// settled on its grant, so a caller needs nothing but the context to ask.
	//
	// A store that knows only about virtual keys answers with the presented key's permit and nothing
	// scoping it. A store that resolves other holders answers for those too, including a caller whose
	// permits do not come from a key at all, and it may answer with several: a caller holding more
	// than one is read as holding all of them at once.
	//
	// Answering with nothing means one of two things the funnel tells apart by what was presented: a
	// request that presented nothing carries no access and is governed as unrestricted, and one that
	// presented something this store resolves permits from, which resolved to nothing, is refused.
	//
	// A store that resolves a project the request named answers the same way about that: the scoping
	// slot is filled when the request may be scoped by the project it named, and left empty when it
	// may not. Which of those happened is not this store's to report: the funnel refuses a request
	// that named a project and carries no scoping permit, exactly as it refuses one that presented a
	// credential nothing granted.
	//
	// levelMode says how the caller's levels combine (see grant.NewAccess), separately from mode.
	ResolvePermits(ctx *schemas.BifrostContext) (bases []schemas.Permit, levelMode grant.CompositionMode, scoping schemas.Permit, mode grant.CompositionMode)
	// GatherLimits assembles every limit an attempt answers to, once its provider and model are
	// known: the deployment's own for the pair, what funds each owner the request carries, and what
	// funds their use of the provider. Which owners pay is the store's to say: a store that composes
	// several possible payers settles here on who pays, and everything downstream (the checks, the
	// co-payers named on the log row, the charge) reads that one settled answer off the grant rather
	// than assembling its own. The list is in the order a refusal looks for a spent limit.
	//
	// An error is a request whose payers cannot be settled at all, which the funnel refuses as such;
	// it is not a limit being exhausted, which the checks report.
	GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) ([]schemas.Limit, error)
	// The gather primitives below are one vocabulary: who owns the money (the deployment, or a
	// permit's owner) crossed with what scopes it (a provider, or a model on a provider), plus
	// OwnerLimits for what funds the owner whichever provider serves. GatherLimits composes them;
	// nothing else decides who is charged. All are resolved per attempt because a request can fail
	// over to another provider or have its model rewritten, so none of them are facts about the
	// permit. Each returns a slice of the caller's own.

	// GlobalModelLimits reports the deployment's own limits covering the pair, wildcard tiers
	// included. A provider's own limits are the tier of that provider on every model.
	GlobalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string) []schemas.Limit
	// OwnerLimits reports what funds a permit's owner whichever provider serves the request: for a
	// virtual key, its team's and customer's. Not on the permit because these
	// cannot tell one provider from another, so load balancing has no use for them and asking once
	// per candidate answers the same question N times.
	//
	// This is the seam a deployment reimplements to fund requests from something other than a key.
	// Nothing downstream asks what kind of owner answered.
	OwnerLimits(ctx context.Context, permit schemas.Permit) []schemas.Limit
	// PermitModelLimits reports the permit owner's own model-config limits covering the pair,
	// keyed by the permit's identity. The deployment's are not
	// folded in, so a caller composing several owners can ask about each without gathering the
	// same deployment rows once per owner.
	PermitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) []schemas.Limit
	// CheckLimits reports whether any of the given limits is exhausted: it compares every cap and reports
	// a spent token or request cap before a spent cost cap. ChargeLimits counts cost, tokens and requests
	// against them at once. What to check and charge is the caller's to assemble, and both are handed the
	// same list, so a request cannot be checked against one set and billed to another; neither knows what
	// kind of owner is paying. ResetExpiredCounters starts the next period of every counter whose period
	// has ended. A store that knows of usage outside itself adds it to the check whatever remote is.
	CheckLimits(ctx context.Context, limits []schemas.Limit, remote RemoteUsage) (Decision, error)
	ChargeLimits(ctx context.Context, limits []schemas.Limit, usage CounterUsage)
	ResetExpiredCounters() []CounterKey
	// LoadLimitCounters reads the saved counters keys name and keeps those memory holds none for; a key with an empty
	// consumer type and ID names the usage of the limit's owner. A caller runs it before it brings in windows or
	// consumers that can begin with usage, or a request would be counted from zero first.
	LoadLimitCounters(ctx context.Context, keys []CounterKey) error
	// MoveLimitUsage makes the counters of a limit's owner, and of consumers, who count on it too, follow a save that
	// moved a token or request cap to another window, before the refresh brings next, the limit as it is stored now, in. A
	// store that knows the consumers of a limit adds them, and one that keeps the counters of other nodes makes them
	// follow too, whatever is passed.
	MoveLimitUsage(next *registry.Limit, consumers iter.Seq[schemas.LimitRef], follow func(from, to CounterKey, move UsageMove))
	// CheckProviderCandidateExclusion reports whether a load-balancing candidate can serve this
	// request right now, answering with a Decision like the checks above. What to tell the caller
	// about a refusal is the caller's to word: it is the one writing a routing log. Only spending
	// decides here: what a candidate may reach was already settled by the access it came from.
	//
	// Only the limits that can tell one candidate from another are asked about: the deployment's own
	// on that provider, and what every permit that pays for the pair is funded by on it. A limit
	// covering every provider answers the same for all of them, so it can only exclude every
	// candidate at once, which is a refusal, and one the funnel states with a reason.
	//
	// The store answers because the store owns what pays for a candidate. A store that knows only
	// about virtual keys looks at what the presented key funds; a store that funds candidates from
	// something else answers for that too, and load balancing does not need to know the difference.
	CheckProviderCandidateExclusion(ctx *schemas.BifrostContext, access schemas.Access, candidate schemas.ProviderCandidate, model string) (Decision, error)
	// OverlayLiveUsage gives the budgets and rate limits a response shows, which show limits to callers that
	// know limits as those, the figures enforcement reads for them, changing them in place: a budget's usage,
	// last reset and reset epoch, with its override cycles re-derived from the result, and a rate limit's
	// token and request usage, last resets and reset epochs. Every response that shows a limit's usage
	// goes through it, so each shows the same figure; the database trails memory by a dump cycle,
	// which is why a row's own usage is not that figure. Each of budgets is the budget slice of one
	// owner or tier; nil rate limits are skipped, and a limit the store does not hold keeps the row's
	// figures. A store that also counts usage outside itself, such as on other nodes sharing the
	// limits, adds that usage. It writes nothing.
	OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit)
	// GetLimitCounterDumper captures the counters, with what remote returns for each and those remoteKeys names added,
	// and returns the writer that saves them, to invoke after releasing accounting locks.
	GetLimitCounterDumper(ctx context.Context, remote RemoteUsage, remoteKeys iter.Seq[CounterKey]) func(context.Context) error
	// CleanUpLimitCounters drops the counters of removed windows, and their rows when saved is set.
	CleanUpLimitCounters(ctx context.Context, saved bool) error
	// Budget and rate limit status queries for routing with baseline support
	// GetBudgetAndRateLimitStatus reports how close the request is to what it answers to for a
	// provider and model pair, read from the access on its grant. Routing asks this before an attempt's
	// limits are settled, one pair at a time, so it gathers rather than reads the settled set.
	GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) *BudgetAndRateLimitStatus
	// CollectModelScopedLimits returns the counters of the limits that name the model, across the global
	// and virtual-key scopes plus whatever scopes a registered resolver derives from the IDs (see
	// RegisterExtraScopedIDsResolver). It takes the virtual key's ID rather than its value, so a caller
	// settling long after the request (batch accounting, which has only a stored row) can still reach the
	// same limits. Of a limit several consumers share, only one naming the model is returned.
	CollectModelScopedLimits(ctx context.Context, virtualKeyID string, userID string, provider schemas.ModelProvider, model string) schemas.LimitRefs
}

// Names of the tables a store keeps in the live store. A process runs one governance store, since
// the plugins API does not create, change or delete the governance plugin, so the names are fixed.
const (
	limitIndexTable     = "governance_limit_index"
	limitKeyOfTable     = "governance_limit_index_of"
	limitCountersTable  = "governance_limit_counters"
	removedWindowsTable = "governance_removed_limit_windows"
	permitViewsTable    = "governance_permit_views"
)

// NewLocalGovernanceStore creates a governance store over live, whose collections must already be
// loaded. It loads the saved counters of the limits' windows, and follows every later change to the limits,
// and through it to the keys lookups use. Close stops that.
//
// The modelCatalog parameter is optional (can be nil) and enables cross-provider model matching
// for governance lookups (e.g., "openai/gpt-4o" matching config for "gpt-4o"). configStore, when
// set, is where usage is persisted.
func NewLocalGovernanceStore(ctx context.Context, logger schemas.Logger, configStore configstore.ConfigStore, live *livestore.Store, modelCatalog *modelcatalog.ModelCatalog) (*LocalGovernanceStore, error) {
	if live == nil {
		return nil, fmt.Errorf("governance store: %w", livestore.ErrNoLiveStore)
	}
	store := &LocalGovernanceStore{
		live:         live,
		configStore:  configStore,
		logger:       logger,
		modelCatalog: modelCatalog,
	}
	if err := store.createTables(ctx); err != nil {
		store.dropTables()
		return nil, err
	}
	if err := store.loadLimitCounters(ctx); err != nil {
		store.dropTables()
		return nil, err
	}
	store.follow()
	store.logger.Info("governance store initialized successfully")
	return store, nil
}

// createTables registers the store's tables in the live store.
func (gs *LocalGovernanceStore) createTables(ctx context.Context) error {
	var err error
	if gs.limitIndex, err = gs.live.NewTable[limitIndexKey, string](ctx, limitIndexTable); err != nil {
		return err
	}
	if gs.limitKeyOf, err = gs.live.NewTable[string, limitIndexKey](ctx, limitKeyOfTable); err != nil {
		return err
	}
	if gs.limitCounters, err = gs.live.NewTable[CounterKey, *CounterState](ctx, limitCountersTable); err != nil {
		return err
	}
	if gs.removedWindows, err = gs.live.NewTable[string, struct{}](ctx, removedWindowsTable); err != nil {
		return err
	}
	if gs.permitViews, err = gs.live.NewTable[livestore.Hash, *permitView](ctx, permitViewsTable, livestore.WithGeneration(gs.permitGen.Load)); err != nil {
		return err
	}
	return nil
}

// dropTables removes the tables createTables registered, skipping any it did not get to.
func (gs *LocalGovernanceStore) dropTables() {
	if gs.limitIndex != nil {
		_ = gs.live.DropTable(context.Background(), gs.limitIndex.Name())
	}
	if gs.limitKeyOf != nil {
		_ = gs.live.DropTable(context.Background(), gs.limitKeyOf.Name())
	}
	if gs.limitCounters != nil {
		_ = gs.live.DropTable(context.Background(), gs.limitCounters.Name())
	}
	if gs.removedWindows != nil {
		_ = gs.live.DropTable(context.Background(), gs.removedWindows.Name())
	}
	if gs.permitViews != nil {
		_ = gs.live.DropTable(context.Background(), gs.permitViews.Name())
	}
}

// follow subscribes to the limits and then indexes those held, so no change falls between the two, and to what
// a permit view reads besides its grant set.
func (gs *LocalGovernanceStore) follow() {
	gs.unsubscribe = append(gs.unsubscribe,
		gs.live.Collections.Limits.Subscribe(func(_ context.Context, changes []livestore.Change[registry.Limit]) {
			for _, c := range changes {
				gs.indexLimit(c.ID, c.New)
				if c.New != nil {
					gs.settleUsageMoves(c.New)
				}
				gs.queueRemovedWindows(c.Old, c.New)
			}
		}),
		// A permit view reads the providers, MCP clients and virtual MCPs as well as its grant set.
		gs.live.Collections.Providers.Subscribe(func(context.Context, []livestore.Change[registry.Provider]) {
			gs.permitGen.Add(1)
		}),
		gs.live.Collections.MCPClients.Subscribe(func(context.Context, []livestore.Change[registry.MCPClient]) {
			gs.permitGen.Add(1)
		}),
		gs.live.Collections.VirtualMCPs.Subscribe(func(context.Context, []livestore.Change[registry.VirtualMCP]) {
			gs.permitGen.Add(1)
		}),
	)
	var limits []*registry.Limit
	gs.live.Collections.Limits.Range(func(l *registry.Limit) bool {
		limits = append(limits, l)
		return true
	})
	// In ID order: of two limits under one key, the later answers.
	sort.Slice(limits, func(i, j int) bool { return limits[i].ID < limits[j].ID })
	for _, l := range limits {
		gs.indexLimit(l.ID, l)
	}
}

// Close stops following the live store and drops the store's tables (the limit index and
// the counters), so a plugin reload leaves nothing of the old store behind. Calling it again does nothing.
func (gs *LocalGovernanceStore) Close() {
	gs.closeOnce.Do(func() {
		for _, cancel := range gs.unsubscribe {
			cancel()
		}
		gs.dropTables()
	})
}

// OverlayLiveUsage gives the budgets and rate limits a response shows the figures this store holds
// for them, as GovernanceStore.OverlayLiveUsage sets out; this store counts every use itself.
func (gs *LocalGovernanceStore) OverlayLiveUsage(_ context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit) {
	gs.OverlayLimitUsage(budgets, rateLimits, nil)
}

// SetLogTimestampPrecision sets the precision the log store keeps request timestamps at, so a charge
// is compared with a usage reset at the precision the logs record it; zero keeps them exact. Call it
// before the plugin charges anything, as Init and InitFromStore do.
func (gs *LocalGovernanceStore) SetLogTimestampPrecision(precision time.Duration) {
	gs.logTimestampPrecision = precision
}

// countsAfterUsageReset matches recovery's inclusive cutoff for an actual clear.
// A missing start time or unknown reset cutoff leaves the charge eligible.
func countsAfterUsageReset(startedAt time.Time, resetEpoch int64) bool {
	return resetEpoch == 0 || startedAt.IsZero() || startedAt.UnixNano() >= resetEpoch
}

// netOfCachedReads returns gross minus the cached reads it includes, with the read
// count bounded to [0, gross]: a negative count leaves the gross and a count above
// the gross charges nothing.
func netOfCachedReads(gross, cachedReads int64) int64 {
	if cachedReads <= 0 {
		return gross
	}
	if cachedReads >= gross {
		return 0
	}
	return gross - cachedReads
}

// GetGovernanceData returns a snapshot of what this store holds: the records of every key, team and
// customer, in ID order.
// The records are the collections' own, so a reader needing a row column reads the row.
func (gs *LocalGovernanceStore) GetGovernanceData(_ context.Context) *GovernanceSnapshot {
	snapshot := &GovernanceSnapshot{}
	gs.live.Collections.VirtualKeys.Range(func(k *registry.VirtualKey) bool {
		snapshot.VirtualKeys = append(snapshot.VirtualKeys, k)
		return true
	})
	gs.live.Collections.Teams.Range(func(t *registry.Team) bool {
		snapshot.Teams = append(snapshot.Teams, t)
		return true
	})
	gs.live.Collections.Customers.Range(func(c *registry.Customer) bool {
		snapshot.Customers = append(snapshot.Customers, c)
		return true
	})
	sort.Slice(snapshot.VirtualKeys, func(i, j int) bool { return snapshot.VirtualKeys[i].ID < snapshot.VirtualKeys[j].ID })
	sort.Slice(snapshot.Teams, func(i, j int) bool { return snapshot.Teams[i].ID < snapshot.Teams[j].ID })
	sort.Slice(snapshot.Customers, func(i, j int) bool { return snapshot.Customers[i].ID < snapshot.Customers[j].ID })
	return snapshot
}

// GovernanceDataFromRows assembles GovernanceData from the configuration rows: every key, team,
// customer and model config as the config store loads them. The from_memory admin reads serve it, so
// their responses carry every column of the rows and list each key once, under its ID, as the
// database listing does, a key whose value no longer resolves included. A team, a customer and a model
// config is read with its budgets and rate limit, which show its limits, and overlay, a store's
// OverlayLiveUsage, gives those their live usage.
func GovernanceDataFromRows(ctx context.Context, configStore configstore.ConfigStore, overlay func(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit)) (*GovernanceData, error) {
	src, err := loadSnapshotSources(ctx, configStore, overlay)
	if err != nil {
		return nil, err
	}

	virtualKeys := make(map[string]*configstoreTables.TableVirtualKey)
	src.virtualKeys.Range(func(key, value interface{}) bool {
		vk, ok := value.(*configstoreTables.TableVirtualKey)
		if !ok || vk == nil {
			return true // continue
		}
		clone := *vk
		virtualKeys[key.(string)] = &clone
		return true // continue iteration
	})
	teams := make(map[string]*configstoreTables.TableTeam)
	src.teams.Range(func(key, value interface{}) bool {
		team, ok := value.(*configstoreTables.TableTeam)
		if !ok || team == nil {
			return true // continue
		}
		clone := *team
		// Reset to 0: recomputed from the keys below.
		clone.VirtualKeyCount = 0
		teams[key.(string)] = &clone
		return true // continue iteration
	})
	customers := make(map[string]*configstoreTables.TableCustomer)
	src.customers.Range(func(key, value interface{}) bool {
		customer, ok := value.(*configstoreTables.TableCustomer)
		if !ok || customer == nil {
			return true // continue
		}
		clone := *customer
		clone.Teams = make([]configstoreTables.TableTeam, 0)
		clone.VirtualKeys = make([]configstoreTables.TableVirtualKey, 0)
		customers[key.(string)] = &clone
		return true // continue iteration
	})
	// virtualKeys level data
	for _, vk := range virtualKeys {
		if vk == nil {
			continue
		}
		if vk.TeamID != nil {
			if team, exists := teams[*vk.TeamID]; exists && team != nil {
				vk.Team = team
				team.VirtualKeyCount++
			}
		}
		if vk.CustomerID != nil {
			if customer, exists := customers[*vk.CustomerID]; exists && customer != nil {
				vk.Customer = customer

				nestedVK := *vk
				nestedVK.Customer = nil
				customer.VirtualKeys = append(customer.VirtualKeys, nestedVK)
			}
		}
	}
	// Team level data
	for _, team := range teams {
		if team == nil {
			continue
		}
		if team.CustomerID != nil {
			if customer, exists := customers[*team.CustomerID]; exists && customer != nil {
				team.Customer = customer

				nestedTeam := *team
				nestedTeam.Customer = nil
				customer.Teams = append(customer.Teams, nestedTeam)
			}
		}
	}
	// Customer level data
	for _, customer := range customers {
		if customer == nil {
			continue
		}
		sort.Slice(customer.Teams, func(i, j int) bool {
			if customer.Teams[i].CreatedAt.Equal(customer.Teams[j].CreatedAt) {
				return customer.Teams[i].ID < customer.Teams[j].ID
			}
			return customer.Teams[i].CreatedAt.Before(customer.Teams[j].CreatedAt)
		})
		sort.Slice(customer.VirtualKeys, func(i, j int) bool {
			if customer.VirtualKeys[i].CreatedAt.Equal(customer.VirtualKeys[j].CreatedAt) {
				return customer.VirtualKeys[i].ID < customer.VirtualKeys[j].ID
			}
			return customer.VirtualKeys[i].CreatedAt.Before(customer.VirtualKeys[j].CreatedAt)
		})
	}
	budgets := make(map[string]*configstoreTables.TableBudget)
	src.budgets.Range(func(key, value interface{}) bool {
		budget, ok := value.(*configstoreTables.TableBudget)
		if !ok || budget == nil {
			return true // continue
		}
		budgets[key.(string)] = budget
		return true // continue iteration
	})
	rateLimits := make(map[string]*configstoreTables.TableRateLimit)
	src.rateLimits.Range(func(key, value interface{}) bool {
		rateLimit, ok := value.(*configstoreTables.TableRateLimit)
		if !ok || rateLimit == nil {
			return true // continue
		}
		rateLimits[key.(string)] = rateLimit
		return true // continue iteration
	})
	var modelConfigsList []*configstoreTables.TableModelConfig
	src.modelConfigs.Range(func(key, value any) bool {
		mc, ok := value.(*configstoreTables.TableModelConfig)
		if !ok || mc == nil {
			return true // continue
		}
		clone := *mc
		modelConfigsList = append(modelConfigsList, &clone)
		return true // continue iteration
	})
	// Sort model configs by CreatedAt so responses are sent in consistent order
	sort.Slice(modelConfigsList, func(i, j int) bool {
		return modelConfigsList[i].CreatedAt.Before(modelConfigsList[j].CreatedAt)
	})
	return &GovernanceData{
		VirtualKeys:  virtualKeys,
		Teams:        teams,
		Customers:    customers,
		Budgets:      budgets,
		RateLimits:   rateLimits,
		ModelConfigs: modelConfigsList,
	}, nil
}

// snapshotSource is a read-only set of rows with the Load and Range methods of the maps the in-memory
// snapshot read from, so GovernanceDataFromRows assembles exactly as that snapshot did.
type snapshotSource map[any]any

// Load returns the row under key.
func (s snapshotSource) Load(key any) (any, bool) {
	v, ok := s[key]
	return v, ok
}

// Range calls fn for every row until fn returns false.
func (s snapshotSource) Range(fn func(key, value any) bool) {
	for k, v := range s {
		if !fn(k, v) {
			return
		}
	}
}

// snapshotSources holds the rows GovernanceDataFromRows assembles from, under the names the
// in-memory snapshot read them by.
type snapshotSources struct {
	virtualKeys, teams, customers, budgets, rateLimits, modelConfigs snapshotSource
}

// loadSnapshotSources reads the configuration rows from configStore, and takes budgets and rate limits from
// the teams, customers and model configs among them, with the live usage overlay gives those.
func loadSnapshotSources(ctx context.Context, configStore configstore.ConfigStore, overlay func(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit)) (*snapshotSources, error) {
	src := &snapshotSources{
		virtualKeys: snapshotSource{}, teams: snapshotSource{}, customers: snapshotSource{}, budgets: snapshotSource{},
		rateLimits: snapshotSource{}, modelConfigs: snapshotSource{},
	}
	keys, err := configStore.GetVirtualKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual keys: %w", err)
	}
	for i := range keys {
		src.virtualKeys[keys[i].ID] = &keys[i]
	}
	teams, err := configStore.GetTeams(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("failed to load teams: %w", err)
	}
	for i := range teams {
		src.teams[teams[i].ID] = &teams[i]
	}
	customers, err := configStore.GetCustomers(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load customers: %w", err)
	}
	for i := range customers {
		src.customers[customers[i].ID] = &customers[i]
	}
	modelConfigs, err := configStore.GetModelConfigs(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load model configs: %w", err)
	}
	for i := range modelConfigs {
		src.modelConfigs[modelConfigs[i].ID] = &modelConfigs[i]
	}
	var ofLimits [][]configstoreTables.TableBudget
	var ratesOfLimits []*configstoreTables.TableRateLimit
	add := func(budgets []configstoreTables.TableBudget, rateLimit *configstoreTables.TableRateLimit) {
		ofLimits, ratesOfLimits = append(ofLimits, budgets), append(ratesOfLimits, rateLimit)
		for i := range budgets {
			src.budgets[budgets[i].ID] = &budgets[i]
		}
		if rateLimit != nil {
			src.rateLimits[rateLimit.ID] = rateLimit
		}
	}
	for i := range modelConfigs {
		add(modelConfigs[i].Budgets, modelConfigs[i].RateLimit)
	}
	for i := range teams {
		add(teams[i].Budgets, teams[i].RateLimit)
	}
	for i := range customers {
		add(customers[i].Budgets, customers[i].RateLimit)
	}
	overlay(ctx, ofLimits, ratesOfLimits)
	return src, nil
}

// GetVirtualKey returns the key presented with this value: the key whose current value it is,
// or else a rotating key still accepting it as its previous value.
func (gs *LocalGovernanceStore) GetVirtualKey(ctx context.Context, vkValue string) (*registry.VirtualKey, bool) {
	if vkValue == "" {
		return nil, false
	}
	if vk, ok := gs.live.Collections.VirtualKeys.GetBy(registry.VirtualKeyByValue, vkValue); ok {
		return vk, true
	}
	now := time.Now()
	for _, vk := range gs.live.Collections.VirtualKeys.List(registry.VirtualKeyByPreviousValue, vkValue) {
		if vk.HasActivePreviousValue(now) {
			gs.logger.Debug("virtual key %s authenticated via rotation grace-period value", vk.ID)
			return vk, true
		}
	}
	return nil, false
}

// GetVirtualKeyByID returns the key with this row ID, for paths that know the key by ID, such as
// /mcp JWT auth. A key whose value could not be resolved is treated as absent, as it is by value.
func (gs *LocalGovernanceStore) GetVirtualKeyByID(ctx context.Context, vkID string) (*registry.VirtualKey, bool) {
	vk, ok := gs.live.Collections.VirtualKeys.Get(vkID)
	if !ok || vk.Value == "" {
		return nil, false
	}
	return vk, true
}

// ResolvePermits reports the permits a request carries. This store knows only about virtual keys,
// so the presented key's permit is the whole answer and nothing scopes it.
func (gs *LocalGovernanceStore) ResolvePermits(ctx *schemas.BifrostContext) ([]schemas.Permit, grant.CompositionMode, schemas.Permit, grant.CompositionMode) {
	virtualKeyValue := PresentedVirtualKey(ctx)
	if virtualKeyValue == "" {
		// A key is the only thing this store resolves permits from, so no key means nothing granted
		// this request anything. It carries no access, which is what a request with no credential has
		// always been: unrestricted, and still bound by the deployment's own limits, which are gathered
		// for it whether or not it carries a permit.
		return nil, "", nil, ""
	}
	virtualKey, ok := gs.GetVirtualKey(ctx, virtualKeyValue)
	if !ok || virtualKey == nil {
		// A credential was presented and resolves to nothing. That is refused, not widened: the
		// funnel's identity step tells the two apart by what was presented.
		return nil, "", nil, ""
	}
	gs.StampVirtualKeyScope(ctx, virtualKey)
	if virtualKey.TeamID != "" {
		gs.StampTeamContentLogging(ctx, virtualKey.TeamID)
	}
	return []schemas.Permit{gs.permitForVirtualKey(ctx, virtualKey)}, "", nil, ""
}

// StampTeamContentLogging stamps the team's own content-logging decision for the request. The team
// is read from the live store's team collection, so a team edit reaches requests as soon as its
// record is refreshed. A team that inherits stamps nothing.
//
// Exported because a store that resolves callers other than keys (a user in several teams) stamps
// every team it resolves the same way.
func (gs *LocalGovernanceStore) StampTeamContentLogging(ctx *schemas.BifrostContext, teamID string) {
	if ctx == nil || teamID == "" {
		return
	}
	team, ok := gs.live.Collections.Teams.Get(teamID)
	if !ok || team == nil || team.DisableContentLogging == nil {
		return
	}
	schemas.StampContentLoggingDecision(ctx, schemas.BifrostContextKeyTeamDisableContentLogging, *team.DisableContentLogging)
}

// PresentedVirtualKey is the virtual key the request presented, read off the identity the
// transport settled on its grant. A grant nothing settled an identity on is read the way it always
// was, from the key stamped on the context directly.
//
// Exported because a store that resolves permits from something other than a key still resolves
// keys, and which key a request presented is the same question either way.
func PresentedVirtualKey(ctx *schemas.BifrostContext) string {
	// A context built without a grant (an MCP connect, an internal probe) settled nothing, so it falls
	// through to the key it carries under the key's own name.
	if g := ctx.Grant(); g != nil {
		if identity := g.Identity(); identity != nil {
			if credential := identity.Credential(); credential.Kind == string(grant.CredentialVirtualKey) {
				return credential.Value
			}
			// An identity was settled and it is not a key: whatever the context also carries under the
			// key's own name did not authenticate this request.
			return ""
		}
	}
	virtualKeyValue, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	return virtualKeyValue
}

// StampVirtualKeyScope records which key a request was made with, and the team and customer it sits
// under, so everything downstream reads the identity that resolving the access answered for rather
// than looking it up again. It is recorded twice: on the request's identity, which is what carries
// who the request is from here on, and under the context keys everything that predates the identity
// still reads.
//
// Exported because a store that resolves permits from something other than a key still resolves
// keys, and the scope a key puts on a request is the same either way. Two copies of this would be
// two records of who the caller is, free to disagree about a key that names a customer directly and
// also reaches one through its team, the case the ordering below decides.
func (gs *LocalGovernanceStore) StampVirtualKeyScope(ctx *schemas.BifrostContext, virtualKey *registry.VirtualKey) {
	if ctx == nil || virtualKey == nil {
		return
	}
	org := keyOrganizationOf(gs.live, virtualKey)
	recordVirtualKeyIdentity(ctx, virtualKey, org)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, virtualKey.ID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, virtualKey.Name)
	// A key's holder may name only the storage locations a provider key allows (operator credentials).
	ctx.RestrictCallerStorageLocations()
	stampVirtualKeyContentLogging(ctx, virtualKey)
	stampVirtualKeyMetadata(ctx, virtualKey)
	org.stamp(ctx)
}

// keyOrganization is where a key sits: its team, that team's customer, and the customer it names
// directly. Each is nil when the key names none or the record is not held.
type keyOrganization struct {
	team                   *registry.Team
	teamCustomer, customer *registry.Customer
}

// keyOrganizationOf looks up the team and customers a key sits under in live.
func keyOrganizationOf(live *livestore.Store, vk *registry.VirtualKey) keyOrganization {
	var org keyOrganization
	cols := live.Collections
	if vk.TeamID != "" {
		if team, ok := cols.Teams.Get(vk.TeamID); ok {
			org.team = team
			if team.CustomerID != "" {
				org.teamCustomer, _ = cols.Customers.Get(team.CustomerID)
			}
		}
	}
	if vk.CustomerID != "" {
		org.customer, _ = cols.Customers.Get(vk.CustomerID)
	}
	return org
}

// stamp puts the team and customer on the context keys that predate the request's identity.
func (org keyOrganization) stamp(ctx *schemas.BifrostContext) {
	if org.team != nil {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamID, org.team.ID)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamName, org.team.Name)
		if org.teamCustomer != nil {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, org.teamCustomer.ID)
			ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerName, org.teamCustomer.Name)
		}
	}
	// A customer the key names directly wins over one reached through its team: it is the more specific
	// statement of who pays, and it is stamped second so it overwrites.
	if org.customer != nil {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, org.customer.ID)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerName, org.customer.Name)
	}
}

// stampVirtualKeyContentLogging publishes the key's own content-logging decision for the logging
// plugin, which runs before governance in the plugin chain and so cannot look the key up itself.
// Only a decision is stamped: a key that inherits leaves the context alone, so the plugin falls
// through to the client setting instead of reading a false it would have to treat as a choice.
//
// The stamp goes through schemas.StampContentLoggingDecision, which also keeps the request's root
// span marked when the layers resolve to off: observability connectors are handed the finished
// trace without the request context, so the span is the only place they can read the decision from.
//
// A project the request is scoped to can override the key's decision once it is admitted, on the
// context and on the span alike.
func stampVirtualKeyContentLogging(ctx *schemas.BifrostContext, virtualKey *registry.VirtualKey) {
	if ctx == nil || virtualKey == nil || virtualKey.DisableContentLogging == nil {
		return
	}
	schemas.StampContentLoggingDecision(ctx, schemas.BifrostContextKeyGovernanceDisableContentLogging, *virtualKey.DisableContentLogging)
}

// VirtualKeyMetadataContextKey carries the resolved virtual key's own metadata (map[string]string,
// a copy the request owns): operator-set attribution such as cost center or owner. The logging
// plugin merges it into the log row's metadata after request-supplied entries, so a caller cannot
// override a key the virtual key sets. Absent when the key has no metadata. Set by this plugin -
// DO NOT SET THIS MANUALLY.
//
// The logging plugin (which cannot import this package) and the HTTP transport's realtime handlers
// declare the same key locally, so the plugins keep building against published core; the string
// must stay identical in all three places.
const VirtualKeyMetadataContextKey schemas.BifrostContextKey = "bifrost-governance-virtual-key-metadata"

// stampVirtualKeyMetadata publishes the key's metadata for the logging plugin, which snapshots it
// onto the log row so spend can be filtered by it. The context gets its own copy: the key is shared
// by every in-flight request and replaced wholesale on reload, and nothing a request does to its
// copy may reach the store. A key without metadata leaves the context alone.
func stampVirtualKeyMetadata(ctx *schemas.BifrostContext, virtualKey *registry.VirtualKey) {
	if ctx == nil || virtualKey == nil || len(virtualKey.Metadata) == 0 {
		return
	}
	ctx.SetValue(VirtualKeyMetadataContextKey, maps.Clone(virtualKey.Metadata))
	stampVirtualKeyDimensions(ctx, virtualKey.Metadata)
}

// stampVirtualKeyDimensions adds the key's metadata to the request's dimensions, where metrics and
// connectors read x-bf-dim-* labels: the context, the trace and the root span, the same three places
// the transport puts header dimensions. The key's value wins over a header of the same name. "path"
// and "method" are skipped, as for headers, since they name the root span's http attributes.
func stampVirtualKeyDimensions(ctx *schemas.BifrostContext, metadata map[string]string) {
	// May be the stored key's shared map: everything below copies it, never keeps it.
	added := metadata
	_, hasPath := metadata["path"]
	_, hasMethod := metadata["method"]
	if hasPath || hasMethod {
		added = maps.Clone(metadata)
		delete(added, "path")
		delete(added, "method")
		if len(added) == 0 {
			return
		}
	}
	existing, _ := ctx.Value(schemas.BifrostContextKeyDimensions).(map[string]string)
	dims := make(map[string]string, len(existing)+len(added))
	maps.Copy(dims, existing)
	maps.Copy(dims, added)
	// A new map: other readers of the request may hold the previous one.
	ctx.SetValue(schemas.BifrostContextKeyDimensions, dims)

	tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if tracer == nil || traceID == "" {
		return
	}
	tracer.MergeTraceDimensions(traceID, added)
	root := tracer.SpanFromHandle(tracer.GetSpanHandleByID(traceID, nil))
	for key, value := range added {
		// Never replace an attribute Bifrost set on the root span (the content-logging flag, http.*,
		// identity); only a header dimension's value, which the key's value overrides.
		if current, set := root.GetAttribute(key); set {
			if header, isHeader := existing[key]; !isHeader || current != header {
				continue
			}
		}
		root.SetAttribute(key, value)
	}
}

// recordVirtualKeyIdentity completes the request's identity with what the presented key resolved to:
// the key itself, and the team and customer it sits under, the attributed one first. What the
// transport settled, the credential and any user it named, is kept. A grant nothing settled an
// identity on has nothing to complete.
func recordVirtualKeyIdentity(ctx *schemas.BifrostContext, virtualKey *registry.VirtualKey, org keyOrganization) {
	current := ctx.Grant().Identity()
	if current == nil {
		return
	}
	var teams, customers []schemas.EntityRef
	if org.team != nil {
		teams = append(teams, schemas.EntityRef{ID: org.team.ID, Name: org.team.Name})
	}
	// The customer the key names directly is the one the request is attributed to, and comes first;
	// one reached through the team is still one the request happens under.
	if org.customer != nil {
		customers = append(customers, schemas.EntityRef{ID: org.customer.ID, Name: org.customer.Name})
	}
	if org.teamCustomer != nil && (org.customer == nil || org.customer.ID != org.teamCustomer.ID) {
		customers = append(customers, schemas.EntityRef{ID: org.teamCustomer.ID, Name: org.teamCustomer.Name})
	}
	ctx.Grant().SetIdentity(grant.NewIdentity(
		current.Credential(),
		current.User(),
		&schemas.EntityRef{ID: virtualKey.ID, Name: virtualKey.Name},
		teams,
		customers,
		current.BusinessUnits(),
		current.Project(),
	))
}

// CheckProviderCandidateExclusion reports whether a load-balancing candidate can serve this request
// right now: DecisionAllow when nothing stops it, and otherwise whichever refusal the checks below
// produced, unchanged. The caller decides what to say about it, because the caller is the one writing
// a routing log and this store has no business inventing the words for one.
//
// Only spending decides here: what a candidate may reach was already settled by the grant it came from.
//
// It asks about the limits that can tell one candidate from another, and only those: the deployment's
// own limits on that provider, its model configs scoped to the provider, and what the grant's configs
// for it are funded by, the owner's provider-scoped model configs included. A limit that covers
// every provider answers the same for all of them, so it cannot make one candidate better than
// another: it can only exclude every candidate at once, which is a refusal, and the funnel states it
// with a reason rather than load balancing quietly running out of options. That is why the
// provider-less model-config tiers stay out (see ProviderScopedModelLimits).
//
// So load balancing routes around a provider that is out of room, and being out of money overall is
// left to the funnel, which is the only place that can say so.
//
// The model says two things here: which permits pay for the candidate (every permit that permits the
// model on the candidate's provider is funded on it, and a candidate is affordable only when all of
// them have room), and which per-model configs cover the pair on this provider and no other.
func (gs *LocalGovernanceStore) CheckProviderCandidateExclusion(ctx *schemas.BifrostContext, access schemas.Access, candidate schemas.ProviderCandidate, model string) (Decision, error) {
	if spendingChecksSkipped(ctx) {
		return DecisionAllow, nil
	}

	provider := schemas.ModelProvider(candidate.Provider)
	held := gs.ProviderScopedModelLimits(ctx, nil, provider, model)
	if access != nil {
		for _, permit := range access.PermitsForModel(candidate.Provider, model) {
			held = append(held, gs.ProviderScopedModelLimits(ctx, permit, provider, model)...)
		}
	}
	return gs.CheckLimits(ctx, held, nil)
}

// virtualMCPByID returns the virtual MCP definition with this row ID, nil when there is none.
func (gs *LocalGovernanceStore) virtualMCPByID(id uint) *configstoreTables.TableVirtualMCP {
	if v, ok := gs.live.Collections.VirtualMCPs.Get(registry.VirtualMCPKey(id)); ok {
		return &v.TableVirtualMCP
	}
	return nil
}

// grantedVirtualMCPsKey keys the per-request set of addressable Virtual MCPs.
type grantedVirtualMCPsKey struct{}

// grantedVirtualMCPs is the per-request set of vMCPs reachable at /mcp/<slug>, keyed by slug. Only the
// addressable paths record here (direct key assignment; enterprise access profiles); legacy
// team/customer/provider scopes don't, so those grant on /mcp but not /mcp/<slug>.
type grantedVirtualMCPs struct {
	bySlug map[string]configstoreTables.TableVirtualMCP
}

// grantedVirtualMCPsMu guards the per-request set's get-or-create and its bySlug map. Resolution is
// single-goroutine per request today, so it is uncontended; it stops a concurrent-map panic if a
// record path is ever parallelized.
var grantedVirtualMCPsMu sync.Mutex

// RecordGrantedVirtualMCP records an enabled vMCP as reachable at /mcp/<slug> for this request. No-op
// off the gateway path or for a disabled/slug-less vMCP. Exported so enterprise records profile vMCPs.
func RecordGrantedVirtualMCP(ctx context.Context, vmcp *configstoreTables.TableVirtualMCP) {
	if vmcp == nil || !vmcp.Enabled || vmcp.EndpointSlug == "" {
		return
	}
	bctx, ok := ctx.(*schemas.BifrostContext)
	if !ok {
		return
	}
	if gateway, _ := bctx.Value(schemas.BifrostContextKeyIsMCPGateway).(bool); !gateway {
		return
	}
	grantedVirtualMCPsMu.Lock()
	defer grantedVirtualMCPsMu.Unlock()
	set, _ := bctx.Value(grantedVirtualMCPsKey{}).(*grantedVirtualMCPs)
	if set == nil {
		set = &grantedVirtualMCPs{bySlug: make(map[string]configstoreTables.TableVirtualMCP)}
		bctx.SetValue(grantedVirtualMCPsKey{}, set)
	}
	set.bySlug[vmcp.EndpointSlug] = *vmcp
}

// grantedVirtualMCP returns the Virtual MCP recorded under slug for the request, if any.
func grantedVirtualMCP(ctx context.Context, slug string) (*configstoreTables.TableVirtualMCP, bool) {
	bctx, ok := ctx.(*schemas.BifrostContext)
	if !ok {
		return nil, false
	}
	grantedVirtualMCPsMu.Lock()
	defer grantedVirtualMCPsMu.Unlock()
	set, _ := bctx.Value(grantedVirtualMCPsKey{}).(*grantedVirtualMCPs)
	if set == nil {
		return nil, false
	}
	v, ok := set.bySlug[slug]
	if !ok {
		return nil, false
	}
	return &v, true
}

// VirtualMCPToolAccess resolves the tool include-list a /mcp/<slug> request may see. The slug must
// have been recorded addressable during resolution (assigned=false → the caller answers 403); its
// tools are then narrowed to what the request's access grants, so an excluded tool can't leak. A nil
// access restricts nothing, so the vMCP's own tools are served as-is.
func (gs *LocalGovernanceStore) VirtualMCPToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) (served []string, assigned bool) {
	target, ok := grantedVirtualMCP(ctx, slug)
	if !ok {
		return nil, false
	}

	clientNames := MCPClientNames(gs.live)
	requested := make([]string, 0, len(target.ParsedTools))
	for _, spec := range target.ParsedTools {
		name := clientNames[spec.MCPClientID]
		if name == "" {
			// Client no longer configured (or unnamed): nothing to serve for it.
			continue
		}
		// WhiteList semantics: ["*"] serves the whole client (name-*), [] serves nothing, a named list
		// serves those tools. grant.Wildcard is "*", so the loop below produces name-* for the all case.
		for _, tool := range spec.ToolNames {
			if tool == "" {
				continue
			}
			requested = append(requested, name+"-"+tool)
		}
	}
	if access == nil {
		return requested, true
	}
	return access.NarrowMCPToolIncludeList(requested), true
}

// MCPClientToolAccess resolves what a /mcp/<slug> request may see for one MCP client: the client's tools
// narrowed to the caller's access (empty → not granted → the caller answers 403). Nil access serves the
// whole client. No per-request recording (unlike a Virtual MCP): the access already names the clients.
func (gs *LocalGovernanceStore) MCPClientToolAccess(ctx *schemas.BifrostContext, slug string, access schemas.Access) (served []string, ok bool) {
	client, found := gs.live.Collections.MCPClients.GetBy(registry.MCPClientBySlug, slug)
	if !found || client.Config.Disabled || client.Config.Name == "" {
		return nil, false
	}
	clientName := client.Config.Name
	// Narrow the whole client (name-*) to what access grants; empty means not granted.
	whole := []string{clientName + "-" + grant.Wildcard}
	if access == nil {
		return whole, true
	}
	served = access.NarrowMCPToolIncludeList(whole)
	return served, len(served) > 0
}

// virtualKeyOf is the key row behind a permit, when the permit is a key's. Nothing else this store
// funds, so any other permit answers with nothing.
func (gs *LocalGovernanceStore) virtualKeyOf(ctx context.Context, permit schemas.Permit) *registry.VirtualKey {
	if permit == nil || permit.Type() != string(grant.PermitVirtualKey) || permit.ID() == "" {
		return nil
	}
	vk, ok := gs.GetVirtualKeyByID(ctx, permit.ID())
	if !ok || vk == nil {
		return nil
	}
	return vk
}

// OwnerLimits reports what funds a permit's owner whichever provider serves the request: for a
// virtual key, those of the team and customer it sits under.
//
// Separate from the permit, and resolved when a request's provider and model are settled rather than
// when its permit is built, because these limits cannot tell one provider from another. Load
// balancing asks which provider still has room; a limit that answers the same for every provider
// cannot help it choose, and asking it once per candidate is how the same question gets answered N
// times. ProviderScopedModelLimits answers what discriminates, and this answers the rest.
//
// This is the seam a deployment reimplements to fund requests from something other than a key.
// Nothing downstream asks what kind of owner came back, so answering with a project's limits, or a
// user's, or both according to how that deployment is configured, needs no other path to change.
//
// A key's own limits are limits on every model, which PermitModelLimits returns.
func (gs *LocalGovernanceStore) OwnerLimits(ctx context.Context, permit schemas.Permit) []schemas.Limit {
	vk := gs.virtualKeyOf(ctx, permit)
	if vk == nil {
		return nil
	}

	return gs.organizationLimitsForVirtualKey(ctx, vk)
}

// The team and customer rows an owner sits under, read straight from the in-memory maps.
//
// These answer "what does this team fund" without deciding who is asking or how the hierarchy above
// them is shaped. This store walks a key's team and customer itself, just below; a store that
// composes a different hierarchy (more levels, several customers per team, its own filtering) needs
// the same rows to walk and cannot reach this state any other way, so the lookups are exported and
// the walk is not.

// GetTeamCustomerID returns a team's customer id, or "" if the team is unknown or has no customer.
// A store composing a different team-to-customer hierarchy uses it to leave out the customer the
// key-team-customer chain already charges, so that customer is not charged twice.
func (gs *LocalGovernanceStore) GetTeamCustomerID(ctx context.Context, teamID string) string {
	if team, ok := gs.live.Collections.Teams.Get(teamID); ok {
		return team.CustomerID
	}
	return ""
}

// TeamLimits returns the limits a team has of its own, under its name, for a store that folds them into a hierarchy of
// its own the way a key's hierarchy does; nil when the team is unknown or has none. They cover every provider and model.
func (gs *LocalGovernanceStore) TeamLimits(teamID string) []schemas.Limit {
	team, ok := gs.live.Collections.Teams.Get(teamID)
	if !ok {
		return nil
	}
	return gs.limitsOfTeam(team)
}

// CustomerLimits returns the limits a customer has of its own, as TeamLimits does for a team.
func (gs *LocalGovernanceStore) CustomerLimits(customerID string) []schemas.Limit {
	customer, ok := gs.live.Collections.Customers.Get(customerID)
	if !ok {
		return nil
	}
	return gs.limitsOfCustomer(customer)
}

// limitsOfTeam is TeamLimits for a team already looked up.
func (gs *LocalGovernanceStore) limitsOfTeam(team *registry.Team) []schemas.Limit {
	return grant.LimitsOwnedBy(grant.LimitOwnerTeam, team.ID, team.Name, "", "", gs.limitIDsOf(configstoreTables.LimitScopeTeam, team.ID)...)
}

// limitsOfCustomer is CustomerLimits for a customer already looked up.
func (gs *LocalGovernanceStore) limitsOfCustomer(customer *registry.Customer) []schemas.Limit {
	return grant.LimitsOwnedBy(grant.LimitOwnerCustomer, customer.ID, customer.Name, "", "", gs.limitIDsOf(configstoreTables.LimitScopeCustomer, customer.ID)...)
}

// limitIDsOf returns the IDs of the limits with windows of the owner (scope, id).
func (gs *LocalGovernanceStore) limitIDsOf(scope, id string) []string {
	var ids []string
	for _, limit := range gs.ScopedLimits(scope, id) {
		ids = append(ids, limit.ID)
	}
	return ids
}

// organizationLimitsForVirtualKey collects the limits a key answers to because of where it sits in
// the organization: its team's, and its customer's.
//
// The chain matches how enforcement derives it. A key attached straight to a customer answers to
// that customer; otherwise a customer is reached through the key's team, so a team's requests count
// against the customer containing it. Team and customer limits are provider-agnostic (they govern
// everything under them, whichever provider serves it), so they carry no provider of their own.
//
// The key names its team and customer by ID, and their limits are found by those.
func (gs *LocalGovernanceStore) organizationLimitsForVirtualKey(ctx context.Context, vk *registry.VirtualKey) (limits []schemas.Limit) {
	org := keyOrganizationOf(gs.live, vk)
	if org.team != nil {
		limits = gs.limitsOfTeam(org.team)
	}

	customer := org.customer
	if customer == nil && org.teamCustomer != nil {
		customer = org.teamCustomer
		// A request can be scoped to one customer of the key's team, and then only that customer pays.
		// The customer a key reaches through its team is dropped when the request is scoped to a
		// different one: the scoped customer is enforced by whoever scoped it, and charging the team's
		// as well would bill a customer the request was explicitly directed away from. A customer the
		// key names directly is not reached through a team, so scoping cannot redirect it.
		if scopedCustomerID, _ := ctx.Value(schemas.BifrostContextKeyGovernanceScopedCustomerID).(string); scopedCustomerID != "" && scopedCustomerID != customer.ID {
			customer = nil
		}
	}
	if customer != nil {
		limits = append(limits, gs.limitsOfCustomer(customer)...)
	}
	return limits
}

const modelConfigWildcard = configstoreTables.ModelConfigAllModels

// modelConfigKeys returns the two in-memory lookup keys a model name resolves to: its canonical
// spelling and its base-model alias. Storing a model config and looking one up both go through
// this function, so the two sides can never disagree on what a model is called and a limit set
// on a model cannot be side-stepped by respelling it.
//
// The canonical spelling is derived in this order:
//  1. surrounding whitespace is trimmed;
//  2. the "*" all-models sentinel is returned unchanged as both keys;
//  3. a leading provider prefix is removed when it names the given provider ("openai/gpt-4o" on
//     openai is "gpt-4o"). With no provider, any known-provider prefix is removed, which is how
//     the catalog already resolves cross-provider names. A prefix naming a different provider is
//     kept: nested slugs such as groq's "openai/gpt-oss-120b" are the model's real name;
//  4. the result is lower-cased.
//
// The base key is the lower-cased catalog base model of the prefix-stripped name
// ("gpt-4o-2024-08-06" is a "gpt-4o"). Without a catalog, or when the name has no recognised
// alias, it equals the canonical key.
func (gs *LocalGovernanceStore) modelConfigKeys(model string, provider *string) (canonical, base string) {
	canonical = CanonicalModelConfigName(model, provider)
	if canonical == "" || canonical == modelConfigWildcard {
		return canonical, canonical
	}
	base = canonical
	if gs.modelCatalog != nil {
		if baseName := gs.modelCatalog.GetBaseModelName(canonical); baseName != "" {
			base = strings.ToLower(baseName)
		}
	}
	return canonical, base
}

// CanonicalModelConfigName is the catalog-independent spelling a model config is keyed by:
// trimmed, lower-cased, with a provider prefix stripped when it names the config's own provider
// (any prefix when the config is provider-less). Two configs whose names canonicalise to the same
// value in the same scope and provider would index to one key and shadow each other, so the
// management API refuses that at create and update time.
func CanonicalModelConfigName(model string, provider *string) string {
	// Lower-case before parsing so a prefix spelled "OpenAI/" is recognised as the openai
	// provider; the result is lower-cased anyway.
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" || name == modelConfigWildcard {
		return name
	}
	if provider != nil {
		if prefix, rest := schemas.ParseModelString(name, ""); prefix != "" && strings.EqualFold(string(prefix), strings.TrimSpace(*provider)) {
			name = rest
		}
	} else {
		_, name = schemas.ParseModelString(name, "")
	}
	return name
}

// ModelConfigIndexKey returns the model spelling the model config index keys a config for
// (model, provider) under, so the management API can refuse a config that would share a key
// with an existing one: the catalog base name for a provider-less config (every alias of a
// base model collapses onto it), the canonical spelling for a provider-scoped one.
func (gs *LocalGovernanceStore) ModelConfigIndexKey(model string, provider *string) string {
	canonical, base := gs.modelConfigKeys(model, provider)
	if provider != nil {
		return canonical
	}
	return base
}

// limitIndexKey is what a limit with windows applies to, as lookups ask for it: its owner, the model as
// modelConfigKeys spells it, and the provider, empty for every provider.
type limitIndexKey struct {
	scope, scopeID, model, provider string
}

// limitIndexKeyOf is the key l is indexed under, its model spelled as ModelConfigIndexKey says.
func (gs *LocalGovernanceStore) limitIndexKeyOf(l *registry.Limit) limitIndexKey {
	canonical, base := gs.modelConfigKeys(l.Model, l.Provider)
	key := limitIndexKey{scope: l.Scope, model: base}
	if l.ScopeID != nil {
		key.scopeID = *l.ScopeID
	}
	if l.Provider != nil {
		key.model, key.provider = canonical, *l.Provider
	}
	return key
}

// indexLimit puts the limit id under the key l now has, or under none when l is nil, moving it off the
// key it had. Of two limits whose models fold to one name, the one indexed last answers.
func (gs *LocalGovernanceStore) indexLimit(id string, l *registry.Limit) {
	var key limitIndexKey
	if l != nil {
		key = gs.limitIndexKeyOf(l)
	}
	previous, held := gs.limitKeyOf.Get(id)
	if held && (l == nil || previous != key) {
		if at, _ := gs.limitIndex.Get(previous); at == id {
			gs.limitIndex.Delete(previous)
		}
	}
	if l == nil {
		gs.limitKeyOf.Delete(id)
		return
	}
	if at, ok := gs.limitIndex.Get(key); ok && at != id {
		gs.logger.Warn("limit %s shadows limit %s for model %q", id, at, l.Model)
	}
	gs.limitIndex.Put(key, id)
	gs.limitKeyOf.Put(id, key)
}

// ScopedLimits returns every limit with windows an owner has: the one on everything, then for each provider,
// in name order, the one on it and the ones on its models. The records are shared: callers never change them.
func (gs *LocalGovernanceStore) ScopedLimits(scope, scopeID string) []*registry.Limit {
	out := slices.Clone(gs.live.Collections.Limits.List(registry.LimitByScope, registry.LimitScopeKey(scope, scopeID)))
	place := func(l *registry.Limit) (provider, model string) {
		if l.Provider != nil {
			provider = *l.Provider
		}
		if l.Model != configstoreTables.ModelConfigAllModels {
			model = l.Model
		}
		return provider, model
	}
	slices.SortFunc(out, func(a, b *registry.Limit) int {
		aProvider, aModel := place(a)
		bProvider, bModel := place(b)
		return cmp.Or(cmp.Compare(aProvider, bProvider), cmp.Compare(aModel, bModel), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// OwnerLimitsFor returns the limits with windows the owner (scope, scopeID) has that cover the pair, most
// specific first: the ones on the model, on the provider and on everything. The model matches as
// eachPlaceFor says, key aliases included. The records are shared: callers never change them.
func (gs *LocalGovernanceStore) OwnerLimitsFor(ctx context.Context, scope, scopeID string, provider schemas.ModelProvider, model string) []*registry.Limit {
	providerName := providerPtrFor(provider)
	return gs.ownerLimitsFor(scope, scopeID, providerName, model, gs.aliasTargets(ctx, providerName, model))
}

// ownerLimitsFor is OwnerLimitsFor with the models a key alias resolves to already worked out.
func (gs *LocalGovernanceStore) ownerLimitsFor(scope, scopeID string, provider *string, model string, targets []string) []*registry.Limit {
	var out []*registry.Limit
	gs.eachPlaceFor(model, provider, targets, func(modelKey string, prov *string) {
		l := gs.limitAt(scope, scopeID, modelKey, prov)
		if l != nil && !slices.ContainsFunc(out, func(held *registry.Limit) bool { return held.ID == l.ID }) {
			out = append(out, l)
		}
	})
	return out
}

// limitAt returns the limit with windows the owner (scope, scopeID) has at one place eachPlaceFor visits,
// nil when there is none.
func (gs *LocalGovernanceStore) limitAt(scope, scopeID, modelKey string, provider *string) *registry.Limit {
	key := limitIndexKey{scope: scope, scopeID: scopeID, model: modelKey}
	if provider != nil {
		key.provider = *provider
	}
	id, ok := gs.limitIndex.Get(key)
	if !ok {
		return nil
	}
	l, _ := gs.live.Collections.Limits.Get(id)
	return l
}

// CollectModelScopedLimits returns the counters of the limits that name the model, across the global and
// virtual-key scopes plus whatever scopes a registered resolver derives from the IDs (see
// RegisterExtraScopedIDsResolver).
//
// It exists for delayed settlement. A request's limits are settled while it is in flight, and a batch
// create carries no top-level model (each input-file row names its own), so only the limits on every
// model match then and never the ones on a model. Settlement does know the models, and calls this per
// model to charge what the create could not see.
//
// An owner's limits on every model are returned too: the caller leaves out what the job's create was
// charged to. One that counts one of several consumers is left out here: it was charged when the job was
// created, by the consumer that paid for it, which is not for settlement to decide again.
func (gs *LocalGovernanceStore) CollectModelScopedLimits(ctx context.Context, virtualKeyID string, userID string, provider schemas.ModelProvider, model string) schemas.LimitRefs {
	providerName := providerPtrFor(provider)
	targets := gs.aliasTargets(ctx, providerName, model)
	var refs schemas.LimitRefs
	seen := make(map[schemas.LimitRef]bool)
	collect := func(scope, scopeID, consumerType, consumerID string) {
		for _, l := range gs.ownerLimitsFor(scope, scopeID, providerName, model, targets) {
			ref := schemas.LimitRef{ID: l.ID, ConsumerType: consumerType, ConsumerID: consumerID}
			if (l.Model != modelConfigWildcard || schemas.CountsForOwner(consumerType, consumerID)) && !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	collect(configstoreTables.ModelConfigScopeGlobal, "", "", "")
	if virtualKeyID != "" {
		collect(configstoreTables.ModelConfigScopeVirtualKey, virtualKeyID, "", "")
	}
	for _, pair := range collectExtraScopedIDs(ctx, virtualKeyID, userID) {
		collect(pair.Scope, pair.ScopeID, pair.ConsumerType, pair.ConsumerID)
	}
	return refs
}

// extractModelAndProvider extracts the model name and optional provider from a request.
func extractModelAndProvider(request *EvaluationRequest) (string, *string) {
	if request == nil {
		return "", nil
	}
	var provider *string
	if request.Provider != "" {
		p := string(request.Provider)
		provider = &p
	}
	return request.Model, provider
}

type limitsContextKey struct{}

// literalLimitsContextKey marks a context whose model runs at the provider exactly as written, so
// no key alias is applied to it and no alias target's limits may be added.
var literalLimitsContextKey = limitsContextKey{}

type chargedKeyContextKey struct{}

// chargedKeyContext marks a limit walk made at charge time for the key that ran: alias targets are
// then the ones that key maps the name to, not every eligible key's. See limitsForKeyThatRan.
var chargedKeyContext = chargedKeyContextKey{}

type aliasLimitTargetsContextKey struct{}

// aliasLimitTargetsContext holds a settledAliasTargets on the request once GatherLimits has added
// alias targets' limits to it.
var aliasLimitTargetsContext = aliasLimitTargetsContextKey{}

// settledAliasTargets records that the limits settled for (provider, model) include the limits of
// targets, the models the eligible keys map the name to. A handful of model names, not stream data.
type settledAliasTargets struct {
	provider schemas.ModelProvider
	model    string
	targets  []string
}

// runsAsWritten reports whether the model on ctx reaches the provider exactly as the client named
// it: the caller marked it literal, or the credential skips key selection, so no key alias is
// ever applied.
func runsAsWritten(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if literal, _ := ctx.Value(literalLimitsContextKey).(bool); literal {
		return true
	}
	if _, direct := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); direct {
		return true
	}
	skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool)
	return skip
}

// aliasTargets returns the models the provider's eligible keys map the requested name to, or nil
// when the lookup has no provider, the store cannot see provider config, or no key carries an
// alias. It is resolved once per attempt and handed to the model-config walks, so the provider
// lookup (a shared read lock in production) and the alias scan are not repeated per scope.
func (gs *LocalGovernanceStore) aliasTargets(ctx context.Context, provider *string, model string) []string {
	if provider == nil {
		return nil
	}
	// The context reads come after HasKeyAliases and MayBeKeyAlias: each takes the context's lock,
	// and a provider without aliases, or a name that is no alias, must not pay for them.
	list, ok := gs.live.Views.ProviderKeyLists.Get(*provider)
	if !ok {
		return nil
	}
	all := *list // shared, read only
	if !modelcatalog.HasKeyAliases(all) || !modelcatalog.MayBeKeyAlias(schemas.ModelProvider(*provider), model, all) || runsAsWritten(ctx) {
		return nil
	}
	keys, ok := pinnedKeys(ctx, all)
	if !ok {
		return nil
	}
	// At charge time only the key that ran counts: a model another key would have run never ran.
	if keyID, charging := ctx.Value(chargedKeyContext).(string); charging {
		if keys, ok = keyByID(keys, keyID); !ok {
			return nil
		}
	}
	var targets []string
	collect := func(target string) {
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	modelcatalog.KeyAliasTargets(model, keys, allKeyIDs, collect)
	// Key selection picks only among the keys the request's access allows. Asked only once the name
	// is an alias at all, so a provider whose aliases do not cover the name pays nothing for it.
	if len(targets) > 0 {
		if keyIDs, restricted := accessKeysForModel(ctx, *provider, model); restricted {
			targets = targets[:0]
			modelcatalog.KeyAliasTargets(model, keys, keyIDs, collect)
		}
	}
	return targets
}

// allKeyIDs is the key restriction that restricts nothing.
var allKeyIDs = schemas.WhiteList{"*"}

// accessKeysForModel is the key restriction the access on ctx's grant places on (provider, model),
// as Evaluate publishes it to key selection. No grant, no access, or no restriction answers false.
func accessKeysForModel(ctx context.Context, provider, model string) (schemas.WhiteList, bool) {
	bctx, ok := ctx.(*schemas.BifrostContext)
	if !ok || bctx == nil {
		return nil, false
	}
	g := bctx.Grant()
	if g == nil {
		return nil, false
	}
	access := g.Access()
	if access == nil {
		return nil, false
	}
	// KeysForModel re-runs the model checks; an access none of whose permits restricts the
	// provider's keys answers without them.
	if ga, ok := access.(*grant.Access); ok && !ga.RestrictsKeys(provider) {
		return nil, false
	}
	keyIDs, restricted := access.KeysForModel(provider, model)
	return schemas.WhiteList(keyIDs), restricted
}

// keyByID is the one-key subslice of keys whose ID is id, and false when no key has it.
func keyByID(keys []schemas.Key, id string) ([]schemas.Key, bool) {
	for i := range keys {
		if keys[i].ID == id {
			return keys[i : i+1], true
		}
	}
	return nil, false
}

// pinnedKeys narrows keys to the one a pinned request is served from, in core's order: a model
// router's pin, then the caller's key id, then the caller's key name. Unpinned, keys is returned as is. A pin
// that names no key returns false: core refuses that request, so no alias of it applies. The result
// is a subslice, so nothing is allocated.
func pinnedKeys(ctx context.Context, keys []schemas.Key) ([]schemas.Key, bool) {
	if ctx == nil {
		return keys, true
	}
	byID := func(id string) ([]schemas.Key, bool) {
		for i := range keys {
			if keys[i].ID == id {
				return keys[i : i+1], true
			}
		}
		return nil, false
	}
	if pin, _ := ctx.Value(schemas.BifrostContextKeyRoutingPinnedAPIKeyID).(string); strings.TrimSpace(pin) != "" {
		return byID(strings.TrimSpace(pin))
	}
	if pin, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); strings.TrimSpace(pin) != "" {
		return byID(strings.TrimSpace(pin))
	}
	if pin, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); strings.TrimSpace(pin) != "" {
		name := strings.TrimSpace(pin)
		for i := range keys {
			if keys[i].Name == name {
				return keys[i : i+1], true
			}
		}
		return nil, false
	}
	return keys, true
}

// eachPlaceFor calls visit with every (model, provider) a limit on the request may be stored under, across
// six tiers, most specific first. The model is canonicalised by modelConfigKeys, the same way it was when
// the limits were indexed, so every spelling of a model reaches its limits:
//  1. (canonical model, provider)  exact model on this provider
//  2. (base model, provider)       the model's base alias on this provider
//  3. (canonical model, nil)       exact model on all providers
//  4. (base model, nil)            the model's base alias on all providers
//  5. ("*", provider)              all models on this provider  (provider-level governance)
//  6. ("*", nil)                   all models on all providers
//
// When targets is non-nil (the models a key alias resolves to), tiers 1-4 are repeated for each target
// after the six, so a limit on the aliased model also applies to a request that names the alias. A place
// may be visited twice, so a caller drops a limit it already has.
//
// This is the single source of truth for which limits apply: checks, charges and settlement all walk it.
func (gs *LocalGovernanceStore) eachPlaceFor(model string, provider *string, targets []string, visit func(modelKey string, provider *string)) {
	if provider != nil {
		canonical, base := gs.modelConfigKeys(model, provider)
		visit(canonical, provider) // tier 1: exact model + provider
		visit(base, provider)      // tier 2: base model + provider
	}
	canonical, base := gs.modelConfigKeys(model, nil)
	visit(canonical, nil) // tier 3: exact model, all providers
	visit(base, nil)      // tier 4: base model, all providers
	if provider != nil {
		visit(modelConfigWildcard, provider) // tier 5: all models on this provider
	}
	visit(modelConfigWildcard, nil) // tier 6: all models, all providers
	// A key alias is resolved only at key selection, after this lookup, so a limit set on the model
	// an alias stands for would never meet a request that names the alias. targets are the models the
	// eligible keys map the name to (see aliasTargets), resolved once per attempt by the caller; each
	// is looked up the same way the name itself was.
	for _, target := range targets {
		if provider != nil {
			targetCanonical, targetBase := gs.modelConfigKeys(target, provider)
			visit(targetCanonical, provider)
			visit(targetBase, provider)
		}
		targetCanonical, targetBase := gs.modelConfigKeys(target, nil)
		visit(targetCanonical, nil)
		visit(targetBase, nil)
	}
}

// GetTeamName returns a team's display name from the in-memory store, or "" if
// the team is unknown. The enterprise layer uses it as the fallback for log
// stamping when its edge-driven name caches miss (e.g. a team with no user
// members and no business unit).
func (gs *LocalGovernanceStore) GetTeamName(ctx context.Context, teamID string) string {
	if team, ok := gs.live.Collections.Teams.Get(teamID); ok {
		return team.Name
	}
	return ""
}

// GetCustomerName returns a customer's display name from the in-memory store,
// or "" if the customer is unknown. Same fallback role as GetTeamName.
func (gs *LocalGovernanceStore) GetCustomerName(ctx context.Context, customerID string) string {
	if customer, ok := gs.live.Collections.Customers.Get(customerID); ok {
		return customer.Name
	}
	return ""
}

// rateLimitResetCadence describes when a rate-limit counter resets, for violation messages.
func rateLimitResetCadence(duration *string) string {
	if duration == nil {
		return "resets every unknown"
	}
	if configstoreTables.IsNeverResetDuration(*duration) {
		return "never resets"
	}
	return "resets every " + *duration
}

// dumpBatchSize bounds how many counters one statement and transaction of a save covers: a statement for each
// would cost a round trip per counter, and one for all would keep every row locked until the whole save is done.
const dumpBatchSize = 500

// isDumpDeadlock reports whether a dump error is a Postgres deadlock (40P01). In a
// multi-node setup that simply means another node wrote the same rows first;
// this node's usage is still held in memory and in the gossip baselines, so the
// next cycle persists it. Serialization failures (40001) are not matched, since the
// final dump at shutdown has no next cycle and must report them.
func isDumpDeadlock(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40P01"
	}
	// Some wrappers flatten the driver error to text.
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE 40P01") || strings.Contains(msg, "deadlock detected")
}

// supportsBatchedDump reports whether the dialect can look the counters of a batch up from arrays of their keys.
// Only PostgreSQL does here; every other dialect names the keys column by column.
func supportsBatchedDump(tx *gorm.DB) bool {
	return tx.Dialector.Name() == "postgres"
}

// PermitGeneration counts changes to the providers, MCP clients and virtual MCPs a permit view reads.
// A view a build derives from those records the same way is stale once the count moves, so it can
// key its own views to this count instead of following the records itself.
func (gs *LocalGovernanceStore) PermitGeneration() uint64 {
	return gs.permitGen.Load()
}

// counterPageSize is how many saved counters one read at startup returns.
const counterPageSize = 5000

// limitCounterKeyColumns is the primary key of a saved counter.
const limitCounterKeyColumns = "window_id, consumer_type, consumer_id"

// loadLimitCounters reads the saved counters of the windows the live store holds, page by page in key
// order, and queues the others' for CleanUpLimitCounters. It fails rather than start a counter it could not read at zero, since the next save would then
// write that zero over the usage already spent.
//
// Without a database the counters start from the usage config.json states.
func (gs *LocalGovernanceStore) loadLimitCounters(ctx context.Context) error {
	if gs.configStore == nil {
		gs.live.Collections.Limits.Range(func(l *registry.Limit) bool {
			for i := range l.Windows {
				if w := &l.Windows[i]; w.Stated != nil {
					gs.limitCounters.Put(CounterKey{WindowID: w.ID}, savedCounter(w.Stated))
				}
			}
			return true
		})
		return nil
	}
	var last configstoreTables.TableLimitCounter
	for {
		var page []configstoreTables.TableLimitCounter
		if err := gs.configStore.DB().WithContext(ctx).
			Where("("+limitCounterKeyColumns+") > (?, ?, ?)", last.WindowID, last.ConsumerType, last.ConsumerID).
			Order(limitCounterKeyColumns).Limit(counterPageSize).Find(&page).Error; err != nil {
			return fmt.Errorf("failed to load limit counters: %w", err)
		}
		for i := range page {
			row := &page[i]
			if _, _, ok := gs.limitOfWindow(row.WindowID); !ok {
				gs.removedWindows.Put(row.WindowID, struct{}{})
				continue
			}
			key := CounterKey{WindowID: row.WindowID, ConsumerType: row.ConsumerType, ConsumerID: row.ConsumerID}
			gs.limitCounters.Put(key, savedCounter(row))
		}
		if len(page) < counterPageSize {
			return nil
		}
		last = page[len(page)-1]
	}
}

// savedCounter is the state a saved counter starts from.
func savedCounter(row *configstoreTables.TableLimitCounter) *CounterState {
	saved := CounterUsage{Cost: row.Cost, Tokens: row.Tokens, Requests: row.Requests}
	st := CounterState{TotalUsage: saved, LastDBUsage: saved}
	if row.WindowStart != nil {
		st.Start = unixNanos(*row.WindowStart)
	}
	if row.UsageResetAt != nil {
		st.ResetAt = unixNanos(*row.UsageResetAt)
	}
	if row.PeriodsFrom != nil {
		st.PeriodsFrom = unixNanos(*row.PeriodsFrom)
	}
	return &st
}

// loadCountersBatch is how many counters LoadLimitCounters looks up in one query.
const loadCountersBatch = 500

// LoadLimitCounters reads the saved counters keys name and keeps those memory holds none for, marked with when they
// were read (CounterState.LoadedAt); an empty consumer type and ID name the limit's owner. It is for a consumer, or an
// owner's new window, that begins with usage it was given: a caller loads it before it publishes the consumer or the
// window, so no request is counted from zero first. It keeps the counters of one batch before it reads the next, so a
// failed read leaves those loaded so far, which a later call finds held.
func (gs *LocalGovernanceStore) LoadLimitCounters(ctx context.Context, keys []CounterKey) error {
	if gs.configStore == nil {
		return nil
	}
	// Two consumer types can use the same ID, so each type is asked for on its own.
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b CounterKey) int {
		return cmp.Or(cmp.Compare(a.ConsumerType, b.ConsumerType), cmp.Compare(a.ConsumerID, b.ConsumerID), cmp.Compare(a.WindowID, b.WindowID))
	})
	for len(sorted) > 0 {
		n := 1
		for n < min(len(sorted), loadCountersBatch) && sorted[n].ConsumerType == sorted[0].ConsumerType {
			n++
		}
		if err := gs.loadCounterBatch(ctx, sorted[:n]); err != nil {
			return err
		}
		sorted = sorted[n:]
	}
	return nil
}

// loadCounterBatch is LoadLimitCounters for keys of one consumer type. The query can answer with a consumer's counter
// of a window only another key names, which is left out.
func (gs *LocalGovernanceStore) loadCounterBatch(ctx context.Context, keys []CounterKey) error {
	windows, consumers, asked := make([]string, len(keys)), make([]string, len(keys)), make(map[CounterKey]struct{}, len(keys))
	for i, key := range keys {
		windows[i], consumers[i], asked[key] = key.WindowID, key.ConsumerID, struct{}{}
	}
	slices.Sort(windows)
	var rows []configstoreTables.TableLimitCounter
	db := gs.configStore.DB().WithContext(ctx)
	if err := db.Where(queryscope.InStrings(db, "window_id", slices.Compact(windows))).Where("consumer_type = ?", keys[0].ConsumerType).
		Where(queryscope.InStrings(db, "consumer_id", slices.Compact(consumers))).Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to load %d saved limit counters of consumer type %q: %w", len(keys), keys[0].ConsumerType, err)
	}
	for i := range rows {
		key := CounterKey{WindowID: rows[i].WindowID, ConsumerType: rows[i].ConsumerType, ConsumerID: rows[i].ConsumerID}
		if _, ok := asked[key]; !ok {
			continue
		}
		loaded := savedCounter(&rows[i])
		loaded.LoadedAt = time.Now().UnixNano()
		gs.changeCounter(key, func(st *CounterState) (CounterState, bool) {
			return *loaded, st == nil
		})
	}
	return nil
}

// GetLimitCounterDumper captures every counter of a held window, with what remote returns for it added,
// and returns their database writer. remoteKeys names the counters other nodes hold, so that one this node
// never charged is saved too; nil names none. The capture does no database I/O, so a caller can release its
// accounting locks before it writes.
func (gs *LocalGovernanceStore) GetLimitCounterDumper(_ context.Context, remote RemoteUsage, remoteKeys iter.Seq[CounterKey]) func(context.Context) error {
	if gs.configStore == nil {
		return func(context.Context) error { return nil }
	}
	now := time.Now()
	var rows []configstoreTables.TableLimitCounter
	capture := func(key CounterKey, st *CounterState) {
		used := st.TotalUsage
		if remote != nil {
			used.add(remote(key, st.ResetAt))
		}
		rows = append(rows, configstoreTables.TableLimitCounter{
			WindowID: key.WindowID, ConsumerType: key.ConsumerType, ConsumerID: key.ConsumerID,
			Cost: used.Cost, Tokens: used.Tokens, Requests: used.Requests,
			WindowStart: savedInstant(st.Start), UsageResetAt: savedInstant(st.ResetAt), PeriodsFrom: savedInstant(st.PeriodsFrom),
		})
	}
	gs.limitCounters.Range(func(key CounterKey, st *CounterState) bool {
		if _, _, ok := gs.limitOfWindow(key.WindowID); ok {
			// As it reads now: usage a Reset Usage cleared is never saved with other nodes' newer usage.
			cur := gs.currentCounter(key, st, now)
			capture(key, &cur)
		}
		return true
	})
	if remoteKeys != nil {
		for key := range remoteKeys {
			if _, held := gs.limitCounters.Get(key); held {
				continue
			}
			limit, w, ok := gs.limitOfWindow(key.WindowID)
			if !ok {
				continue
			}
			if began, _, ok := gs.consumerTerms(limit, w, key); ok {
				cur := counterAt(limit, w, began, nil, now)
				capture(key, &cur)
			}
		}
	}
	// One order for every node, so two saving at once take their row locks in the same sequence.
	slices.SortFunc(rows, func(a, b configstoreTables.TableLimitCounter) int {
		return compareCounterKeys(CounterKey{WindowID: a.WindowID, ConsumerType: a.ConsumerType, ConsumerID: a.ConsumerID},
			CounterKey{WindowID: b.WindowID, ConsumerType: b.ConsumerType, ConsumerID: b.ConsumerID})
	})
	return func(ctx context.Context) error { return gs.writeLimitCounters(ctx, rows) }
}

// compareCounterKeys is the order in which the save and the clean-ups take the rows of saved counters.
func compareCounterKeys(a, b CounterKey) int {
	return cmp.Or(strings.Compare(a.WindowID, b.WindowID), strings.Compare(a.ConsumerType, b.ConsumerType), strings.Compare(a.ConsumerID, b.ConsumerID))
}

// savedInstant is the column value of a counter's instant: UTC, and NULL for one that is not known.
func savedInstant(nanos int64) *time.Time {
	if nanos == 0 {
		return nil
	}
	t := timeOfNanos(nanos)
	return &t
}

// limitCounterSaved is when a save writes over a counter's row: the row was cleared no later and holds
// something else. A counter captured before a reset another node has saved therefore never brings the cleared
// usage back, and an idle counter gets no new row version. A counter that was never cleared (its
// usage_reset_at is NULL) counts from the start of its period, so it writes over a row cleared at that start
// or before. A new period clears the counter too, so the row's window_start is not asked: it is later than the
// capture's when the window's period was made longer since.
const limitCounterSaved = "(governance_limit_counters.usage_reset_at IS NULL OR governance_limit_counters.usage_reset_at <= COALESCE(excluded.usage_reset_at, excluded.window_start))" +
	" AND (governance_limit_counters.cost <> excluded.cost OR governance_limit_counters.tokens <> excluded.tokens" +
	" OR governance_limit_counters.requests <> excluded.requests" +
	" OR governance_limit_counters.window_start IS DISTINCT FROM excluded.window_start" +
	" OR governance_limit_counters.usage_reset_at IS DISTINCT FROM excluded.usage_reset_at)"

// writeLimitCounters saves captured counters in batches, making the row of a counter saved for the first
// time, so no row stays locked for the whole sweep. Only changedCounters are written: the statement locks
// every row it is given, also one it then leaves as it is. The IDs of the v2 rows a counter was made from
// are left as they are.
func (gs *LocalGovernanceStore) writeLimitCounters(ctx context.Context, rows []configstoreTables.TableLimitCounter) error {
	for batch := range slices.Chunk(rows, dumpBatchSize) {
		changed, err := gs.changedCounters(ctx, batch)
		if err == nil && len(changed) > 0 {
			err = gs.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
				return tx.WithContext(ctx).Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "window_id"}, {Name: "consumer_type"}, {Name: "consumer_id"}},
					DoUpdates: clause.AssignmentColumns([]string{"cost", "tokens", "requests", "window_start", "usage_reset_at"}),
					Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: limitCounterSaved}}},
				}).Create(&changed).Error
			})
		}
		if isDumpDeadlock(err) {
			// Another node is writing these rows. The usage stays in memory, so the next cycle saves it.
			gs.logger.Debug("Limit counter dump chunk encountered deadlock (another node is updating) - will retry next cycle")
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to dump limit counters to database: %w", err)
		}
	}
	return nil
}

// changedCounters returns the counters of batch, in their order, whose row is missing or differs in a column
// a save updates. It reads the rows without locking them, so an idle counter's row stays free for others.
func (gs *LocalGovernanceStore) changedCounters(ctx context.Context, batch []configstoreTables.TableLimitCounter) ([]configstoreTables.TableLimitCounter, error) {
	var rows []configstoreTables.TableLimitCounter
	if err := savedCountersOf(gs.configStore.DB().WithContext(ctx), batch).Find(&rows).Error; err != nil {
		return nil, err
	}
	saved := make(map[CounterKey]*configstoreTables.TableLimitCounter, len(rows))
	for i := range rows {
		saved[CounterKey{WindowID: rows[i].WindowID, ConsumerType: rows[i].ConsumerType, ConsumerID: rows[i].ConsumerID}] = &rows[i]
	}
	var changed []configstoreTables.TableLimitCounter
	for _, c := range batch {
		row := saved[CounterKey{WindowID: c.WindowID, ConsumerType: c.ConsumerType, ConsumerID: c.ConsumerID}]
		if row == nil || row.Cost != c.Cost || row.Tokens != c.Tokens || row.Requests != c.Requests ||
			!sameSavedInstant(row.WindowStart, c.WindowStart) || !sameSavedInstant(row.UsageResetAt, c.UsageResetAt) {
			changed = append(changed, c)
		}
	}
	return changed, nil
}

// savedCountersOf selects the rows of the counters in batch. On Postgres it looks up one row for each by the
// whole key, whatever the table's statistics say. With a list per column Postgres reads whole windows until the table
// is analyzed, so the first save of many counters would take time quadratic in their number.
func savedCountersOf(db *gorm.DB, batch []configstoreTables.TableLimitCounter) *gorm.DB {
	windows, types, ids := make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch))
	for i := range batch {
		windows[i], types[i], ids[i] = batch[i].WindowID, batch[i].ConsumerType, batch[i].ConsumerID
	}
	if supportsBatchedDump(db) {
		_, w := queryscope.InSet(db, windows)
		_, t := queryscope.InSet(db, types)
		_, c := queryscope.InSet(db, ids)
		return db.Table("unnest(?::text[], ?::text[], ?::text[]) AS v(w, t, c)", w, t, c).Select("counter.*").
			Joins("CROSS JOIN LATERAL (SELECT * FROM governance_limit_counters WHERE window_id = v.w AND consumer_type = v.t AND consumer_id = v.c LIMIT 1) AS counter")
	}
	return db.Where(queryscope.InStrings(db, "window_id", sortedUnique(windows))).Where(queryscope.InStrings(db, "consumer_type", sortedUnique(types))).
		Where(queryscope.InStrings(db, "consumer_id", sortedUnique(ids)))
}

// sortedUnique sorts ids and drops the repeated ones, in place.
func sortedUnique(ids []string) []string {
	slices.Sort(ids)
	return slices.Compact(ids)
}

// sameSavedInstant reports whether a row's instant is the one a counter would save. Postgres keeps
// microseconds, so less than one apart is the same instant, whatever the time zone it was read in.
func sameSavedInstant(row, counter *time.Time) bool {
	if row == nil || counter == nil {
		return row == counter
	}
	return row.Sub(*counter).Abs() < time.Microsecond
}

// cleanUpBatchSize and cleanUpBatches bound how many rows one clean-up deletes: what is left waits for the
// next, so a window many consumers counted on never delays the resets that share its worker.
const (
	cleanUpBatchSize = 1000
	cleanUpBatches   = 20
)

// queueRemovedWindows queues for CleanUpLimitCounters the windows a change of a limit's record removed.
func (gs *LocalGovernanceStore) queueRemovedWindows(before, after *registry.Limit) {
	if before == nil {
		return
	}
	for i := range before.Windows {
		id := before.Windows[i].ID
		if after == nil || !slices.Contains(registry.LimitWindowIDs(after), id) {
			gs.removedWindows.Put(id, struct{}{})
		}
	}
}

// CleanUpLimitCounters drops the counters of removed windows from memory and, when saved is set, deletes
// their rows in batches. Removing a window cannot delete them itself, since every consumer of its limit has
// one. A window the database still holds keeps its rows: this node may not have read its record yet.
func (gs *LocalGovernanceStore) CleanUpLimitCounters(ctx context.Context, saved bool) error {
	if gs.removedWindows.Len() == 0 {
		return nil
	}
	gs.limitCounters.Range(func(key CounterKey, _ *CounterState) bool {
		if _, removed := gs.removedWindows.Get(key.WindowID); removed {
			if _, _, held := gs.limitOfWindow(key.WindowID); !held {
				gs.limitCounters.Delete(key)
			}
		}
		return true
	})
	var err error
	batches := cleanUpBatches
	gs.removedWindows.Range(func(id string, _ struct{}) bool {
		done := !saved || gs.configStore == nil
		for !done && batches > 0 && err == nil {
			batches--
			done, err = gs.deleteCounterBatch(ctx, id)
		}
		if done {
			gs.removedWindows.Delete(id)
		}
		return batches > 0 && err == nil
	})
	return err
}

// deleteCounterBatch deletes up to cleanUpBatchSize saved counters of a window no limit has, and reports
// whether none is left to delete. It locks them first in the order a save takes its rows, which a DELETE does
// not promise, so the two wait for each other instead of deadlocking.
func (gs *LocalGovernanceStore) deleteCounterBatch(ctx context.Context, windowID string) (done bool, err error) {
	db := gs.configStore.DB().WithContext(ctx)
	var page []configstoreTables.TableLimitCounter
	if err := db.Select(limitCounterKeyColumns).Where("window_id = ?", windowID).
		Order(limitCounterKeyColumns).Limit(cleanUpBatchSize).Find(&page).Error; err != nil {
		return false, fmt.Errorf("failed to read the counters of removed window %s: %w", windowID, err)
	}
	if len(page) == 0 {
		return true, nil
	}
	last, full := page[len(page)-1], len(page) == cleanUpBatchSize
	var deleted int64
	err = db.Transaction(func(tx *gorm.DB) error {
		removed := tx.Where("window_id = ? AND (consumer_type, consumer_id) <= (?, ?)", windowID, last.ConsumerType, last.ConsumerID).
			Where("NOT EXISTS (?)", tx.Model(&configstoreTables.TableLimitWindow{}).Select("1").Where("id = ?", windowID)).Session(&gorm.Session{})
		if tx.Dialector.Name() == "postgres" {
			if err := removed.Select("consumer_id").Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
				Order(`consumer_type COLLATE "C", consumer_id COLLATE "C"`).Find(&page).Error; err != nil {
				return err
			}
		}
		result := removed.Delete(&configstoreTables.TableLimitCounter{})
		deleted = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return false, fmt.Errorf("failed to delete the counters of removed window %s: %w", windowID, err)
	}
	return deleted == 0 || !full, nil
}

// DeleteLimitCounters drops these counters, for consumers that are gone: their rows first when saved is set, so that a
// failure leaves them in memory for the next call, then memory. It sorts keys into the order a save takes its
// rows, so the two wait for each other instead of deadlocking.
func (gs *LocalGovernanceStore) DeleteLimitCounters(ctx context.Context, keys []CounterKey, saved bool) error {
	slices.SortFunc(keys, compareCounterKeys)
	for batch := range slices.Chunk(keys, cleanUpBatchSize) {
		if saved && gs.configStore != nil {
			err := gs.configStore.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				for _, key := range batch {
					if err := tx.Where("window_id = ? AND consumer_type = ? AND consumer_id = ?", key.WindowID, key.ConsumerType, key.ConsumerID).
						Delete(&configstoreTables.TableLimitCounter{}).Error; err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("failed to delete the limit counters of removed consumers: %w", err)
			}
		}
		for _, key := range batch {
			gs.limitCounters.Delete(key)
		}
	}
	return nil
}

// DATABASE METHODS

// ScopedID names a (scope, scope_id) pair for a limit lookup, and the owner kind its per-model limits
// are attributed to when the scope is enforced by name (see ScopedModelLimits). The kind is left empty
// by a caller that only wants CollectModelScopedLimits's counters, since that path never attributes a
// limit to an owner.
type ScopedID struct {
	Scope   string
	ScopeID string
	Kind    grant.LimitOwnerKind
	// ConsumerType and ConsumerID are whose usage the scope's limits count, when the scope is a template
	// several consumers share.
	ConsumerType string
	ConsumerID   string
}

// ExtraScopedIDsResolver returns additional (scope, scope_id) pairs whose limits a
// settled job answers to, given its virtual key and user IDs. Lets downstream
// consumers (e.g. enterprise access profiles) graft
// extra scopes onto CollectModelScopedLimits's built-in global/
// virtual_key set without this package needing to know their scope semantics.
// Must be fast and non-blocking (in-memory only).
//
// modelConfigScopeOf does not consult these resolvers: a caller wanting one of these scopes
// enforced passes it to ScopedModelLimits / ProviderScopedModelLimitsInScope, where the ScopedID's
// Kind is what a refusal names as the owner of the limit that ran out; see ScopedID.
type ExtraScopedIDsResolver func(ctx context.Context, virtualKeyID, userID string) []ScopedID

var (
	extraScopedIDsResolversMu sync.RWMutex
	extraScopedIDsResolvers   []ExtraScopedIDsResolver
)

// RegisterExtraScopedIDsResolver adds fn to the resolvers consulted by
// CollectModelScopedLimits. Intended to be called once at process
// startup; safe to call concurrently.
func RegisterExtraScopedIDsResolver(fn ExtraScopedIDsResolver) {
	if fn == nil {
		return
	}
	extraScopedIDsResolversMu.Lock()
	extraScopedIDsResolvers = append(extraScopedIDsResolvers, fn)
	extraScopedIDsResolversMu.Unlock()
}

// collectExtraScopedIDs asks every registered resolver for the extra model-config scopes of a key
// and user, in registration order.
func collectExtraScopedIDs(ctx context.Context, virtualKeyID, userID string) []ScopedID {
	extraScopedIDsResolversMu.RLock()
	resolvers := extraScopedIDsResolvers
	extraScopedIDsResolversMu.RUnlock()
	if len(resolvers) == 0 {
		return nil
	}
	var out []ScopedID
	for _, fn := range resolvers {
		out = append(out, fn(ctx, virtualKeyID, userID)...)
	}
	return out
}

// PUBLIC API METHODS

// Helper functions

// GatherLimits assembles every limit an attempt answers to: the deployment's own for the pair, and for
// every permit the request carries, what funds the owner and the owner's own limits covering the pair.
//
// An owner's own limits bind whatever the request does, whichever permit admits the pair: a key
// whose budget is spent is spent, however the request reached the provider.
//
// The deployment's own come first, because that is the order refusals report in: what the
// deployment imposes before what the owner is funded by. Every carried permit is gathered: this
// store resolves one permit per credential, so there is nothing to pick between, and one limit
// reached twice is still one limit once the list is settled.
func (gs *LocalGovernanceStore) GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) ([]schemas.Limit, error) {
	// A request naming no provider and no model (a relay call, an MCP tool execution) still walks
	// the model-config scopes: only the all-models, all-providers tier can match then, and that
	// tier is where a key's own budget and rate limit live since the model-config migration.
	// Provider- and model-specific tiers cannot match an empty pair, so they never reach it.
	targets := gs.aliasTargets(ctx, providerPtrFor(provider), model)
	// Recorded for limitsForKeyThatRan, but not by its own charge-time walk: the record is what the
	// check answered to.
	if len(targets) > 0 && ctx != nil && ctx.Value(chargedKeyContext) == nil {
		ctx.SetValue(aliasLimitTargetsContext, settledAliasTargets{provider: provider, model: model, targets: targets})
	}
	held := gs.globalModelLimits(ctx, provider, model, targets)
	if access == nil {
		return held, nil
	}
	carried := access.Bases()
	if scoping := access.Scoping(); scoping != nil {
		carried = append(carried, scoping)
	}
	for _, permit := range carried {
		held = append(held, gs.OwnerLimits(ctx, permit)...)
		// The owner's own model limits, gathered per permit because they are keyed by the
		// permit's identity.
		held = append(held, gs.permitModelLimits(ctx, permit, provider, model, targets)...)
	}
	return held, nil
}

// GetBudgetAndRateLimitStatus implements GovernanceStore. It gathers what the request would answer to
// for the pair, from the store and the access on its grant, and reports the fullest cost, token and
// request cap among them. A request with no access still answers to the deployment's own limits.
func (gs *LocalGovernanceStore) GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) *BudgetAndRateLimitStatus {
	limits, _ := gs.GatherLimits(ctx, ctx.Grant().Access(), provider, model)
	status := &BudgetAndRateLimitStatus{}
	gs.AddLimitStatus(status, limits, nil)
	return status
}

// ProviderScopedModelLimits reports the model limits that can tell one
// load-balancing candidate from another for this model: the ones scoped to the candidate's
// provider, exact pair and all-models-on-the-provider, in the scope the permit selects (the
// deployment's own for nil, the owner's otherwise).
//
// The provider-less tiers are deliberately absent, and this method rather than GlobalModelLimits
// or PermitModelLimits is what routing asks so they stay absent: a limit covering every provider
// answers the same for every candidate, so it can only exclude all of them at once, which is a
// refusal for the funnel to state with a reason rather than load balancing quietly running out of
// options.
func (gs *LocalGovernanceStore) ProviderScopedModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) []schemas.Limit {
	return gs.modelLimitsInScope(modelConfigScopeOf(permit), provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), true)
}

// ProviderScopedModelLimitsInScope is ProviderScopedModelLimits over one named scope, attributed to
// the given owner kind: the routing-side counterpart of ScopedModelLimits, and there for the same
// reason. A store layered on this one may impose per-model limits on the caller themselves, under
// a scope no permit stands for, and a provider-scoped one of those prices the caller out of that
// provider exactly as a permit's would. Load balancing has to ask about it the same way, or it
// routes to a provider the funnel then refuses.
func (gs *LocalGovernanceStore) ProviderScopedModelLimitsInScope(ctx context.Context, scope, scopeID string, kind grant.LimitOwnerKind, provider schemas.ModelProvider, model string) []schemas.Limit {
	if scope == "" || scopeID == "" {
		return nil
	}
	return gs.modelLimitsInScope(limitScope{name: scope, id: scopeID, kind: kind}, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), true)
}

// modelLimitsInScope names the limits of one scope covering the pair, most specific first as eachPlaceFor
// walks the places: exact pair, exact model on any provider, any model on this provider, any model
// anywhere. onProviderOnly keeps the ones that name the provider, so routing's subset cannot drift from
// what a request is held to. A scope whose limits count under consumers of their own names none here.
//
// A request with no model still walks the scope: only the wildcard places can match then, and an
// all-models budget covers a request whatever it runs. Batch creation is the case that carries no
// top-level model, and skipping the walk there left the unscoped budget a key was created with
// unchecked and never bumped.
func (gs *LocalGovernanceStore) modelLimitsInScope(scope limitScope, provider schemas.ModelProvider, model string, targets []string, onProviderOnly bool) []schemas.Limit {
	if scope.consumers {
		return nil
	}
	providerName := string(provider)
	var limits []schemas.Limit
	gs.eachPlaceFor(model, providerPtrFor(provider), targets, func(modelKey string, prov *string) {
		if onProviderOnly && prov == nil {
			return
		}
		l := gs.limitAt(scope.name, scope.id, modelKey, prov)
		if l == nil || slices.ContainsFunc(limits, func(held schemas.Limit) bool { return held.ID == l.ID }) {
			return
		}
		limits = append(limits, schemas.Limit{
			ID: l.ID, OwnerKind: string(scope.kind), OwnerID: l.ID, OwnerName: modelLimitName(l.Model, l.Provider), Provider: providerName, Model: model,
		})
	})
	return limits
}

// GlobalModelLimits reports the deployment's own model-config limits covering the pair.
//
// Resolved per attempt rather than carried on the grant. A grant is built before a provider is
// chosen, and an attempt can fail over to a different provider or have its model rewritten, so
// which configs apply is a fact about the attempt. Resolving them here costs four keyed lookups
// per scope instead of a scan over every model config the deployment has. The caller gathers these
// into the attempt's settled limits rather than storing them anywhere longer-lived, so one
// attempt's limits are never charged to the next.
func (gs *LocalGovernanceStore) GlobalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string) []schemas.Limit {
	return gs.globalModelLimits(ctx, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model))
}

// globalModelLimits is GlobalModelLimits with the alias targets already resolved, so a caller
// gathering several scopes for one attempt resolves them once.
func (gs *LocalGovernanceStore) globalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string, targets []string) []schemas.Limit {
	return gs.modelLimitsInScope(modelConfigScopeOf(nil), provider, model, targets, false)
}

// providerPtrFor is the provider argument of a model-config lookup: nil when no provider is named.
func providerPtrFor(provider schemas.ModelProvider) *string {
	if provider == "" {
		return nil
	}
	name := string(provider)
	return &name
}

// PermitModelLimits reports the permit owner's own model-config limits covering the pair, in the
// scope the permit's identity selects and no other: the deployment's rows are GlobalModelLimits's
// to report, so a caller composing several owners never gathers them once per owner. Per attempt
// for the reasons on GlobalModelLimits.
func (gs *LocalGovernanceStore) PermitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) []schemas.Limit {
	if permit == nil || permit.ID() == "" {
		return nil
	}
	return gs.permitModelLimits(ctx, permit, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model))
}

// permitModelLimits is PermitModelLimits with the alias targets already resolved.
func (gs *LocalGovernanceStore) permitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string, targets []string) []schemas.Limit {
	if permit == nil || permit.ID() == "" {
		// A permit selects the scope, so no permit selects nothing: falling through would answer
		// with the deployment's rows under a method that promised one owner's.
		return nil
	}
	return gs.modelLimitsInScope(modelConfigScopeOf(permit), provider, model, targets, false)
}

// ScopedModelLimits reports the model-config limits covering the pair in one named scope, attributed
// to the given owner kind.
//
// The scope is named directly rather than derived from a permit, because a scope can belong to an
// identity no permit stands for: a store layered on this one may impose per-model limits on the
// caller themselves, whose rows are keyed by a scope this package has no permit type for. What
// covers a pair stays modelLimitsInScope's single answer.
func (gs *LocalGovernanceStore) ScopedModelLimits(ctx context.Context, scope, scopeID string, kind grant.LimitOwnerKind, provider schemas.ModelProvider, model string) []schemas.Limit {
	if scope == "" || scopeID == "" {
		return nil
	}
	return gs.modelLimitsInScope(limitScope{name: scope, id: scopeID, kind: kind}, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), false)
}

// limitScope is one model-config scope to resolve limits from, with the owner kind its limits are
// attributed to.
type limitScope struct {
	name string
	id   string
	kind grant.LimitOwnerKind
	// consumers marks the scope of a permit whose limits with windows also count under consumers the permit's ID does
	// not name, as an access profile's do under each holder. The store that knows the consumers gathers them.
	consumers bool
}

// modelConfigScopeOf is the model-config scope one permit selects: the deployment's global
// scope for a nil permit, and the permit owner's own scope otherwise.
//
// The owner's scope is keyed by the permit's identity rather than by a virtual key, so a permit
// from any other kind of owner is looked up the same way without this needing to know what it is.
// One permit, one owner's scope: whoever gathers an attempt's limits asks once per permit it means
// to charge, which is what lets it charge one owner among several without collecting the others.
func modelConfigScopeOf(permit schemas.Permit) limitScope {
	if permit == nil || permit.ID() == "" {
		return limitScope{name: configstoreTables.ModelConfigScopeGlobal, kind: grant.LimitOwnerModelConfig}
	}
	scope := limitScope{name: modelConfigScopeFor(permit.Type()), id: permit.ID(), kind: scopedModelConfigKind(permit.Type())}
	scope.consumers = scope.name == configstoreTables.ModelConfigScopeAccessProfile || scope.name == configstoreTables.ModelConfigScopeEntityAccessProfile || scope.name == configstoreTables.ModelConfigScopeProject
	return scope
}

// modelConfigScopeFor is the scope a permit owner's own model configs are stored under.
//
// A permit type and a model-config scope are different vocabularies: the scope is a persisted
// column, the type names what resolved the permit, and the two spell several of them differently.
// The translation is explicit rather than a cast, because casting one to the other silently finds
// nothing: the lookup is keyed by scope name, so a near-miss reads as "this owner configured no
// model limits" rather than as an error.
//
// A type with no case falls back to its own name, which is a scope nothing is stored under - the
// same "no per-model limits" answer, rather than another owner's rows.
func modelConfigScopeFor(permitType string) string {
	switch grant.PermitType(permitType) {
	case grant.PermitVirtualKey:
		return configstoreTables.ModelConfigScopeVirtualKey
	case grant.PermitProject:
		return configstoreTables.ModelConfigScopeProject
	case grant.PermitAccessProfile:
		return configstoreTables.ModelConfigScopeAccessProfile
	case grant.PermitTeamAccessProfile, grant.PermitBusinessUnitAccessProfile, grant.PermitCustomerAccessProfile:
		// One scope for all three: an attachment's rows are keyed by the attachment's own id, and the
		// kind below is what tells a refusal whose profile it was.
		return configstoreTables.ModelConfigScopeEntityAccessProfile
	default:
		return permitType
	}
}

// scopedModelConfigKind is the kind a permit owner's own per-model limits are attributed to, so a
// refusal can say whose model limit ran out. A type with no case is attributed to the generic
// model-config owner rather than to a particular one: naming another owner's kind would put one
// owner's name on a refusal that came from somewhere else.
func scopedModelConfigKind(permitType string) grant.LimitOwnerKind {
	switch grant.PermitType(permitType) {
	case grant.PermitVirtualKey:
		return grant.LimitOwnerVirtualKeyModelConfig
	case grant.PermitProject:
		return grant.LimitOwnerProjectModelConfig
	case grant.PermitAccessProfile:
		return grant.LimitOwnerUserAccessProfileModelConfig
	case grant.PermitTeamAccessProfile:
		return grant.LimitOwnerTeamAccessProfileModelConfig
	case grant.PermitBusinessUnitAccessProfile:
		return grant.LimitOwnerBusinessUnitAccessProfileModelConfig
	case grant.PermitCustomerAccessProfile:
		return grant.LimitOwnerCustomerAccessProfileModelConfig
	default:
		return grant.LimitOwnerModelConfig
	}
}

// modelLimitName is what a refusal calls a limit on model, on provider when it names one.
func modelLimitName(model string, provider *string) string {
	if provider != nil && *provider != "" {
		return model + " on " + *provider
	}
	return model
}

// limitLabel names a limit's owner for the log lines and refusals the check emits. It is what the
// per-owner checks used to hardcode, now read off the limit itself.
func limitLabel(limit schemas.Limit) string {
	if limit.OwnerName != "" {
		return fmt.Sprintf("%s %s", limit.OwnerKind, limit.OwnerName)
	}
	return string(limit.OwnerKind)
}
