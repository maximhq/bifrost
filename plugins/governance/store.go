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
	"strconv"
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

type (
	EntityWiseBudgets    map[string][]*configstoreTables.TableBudget
	EntityWiseRateLimits map[string][]*configstoreTables.TableRateLimit
)

// LocalGovernanceStore answers governance questions from the live store's collections (keys,
// teams, customers, model configs, providers, virtual MCPs, and budget and rate limit settings)
// and keeps budget and rate limit usage in live store state tables, seeded from those collections.
type LocalGovernanceStore struct {
	// live holds the configuration records this store reads.
	live *livestore.Store
	// modelConfigIndex indexes model configs by the keys lookups ask for, which depend on the model
	// catalog: computed key -> ID of the config indexed there last. modelConfigKeyOf remembers each
	// config's key, so removing a config finds its entry even if the catalog has since changed.
	modelConfigIndex *livestore.Table[string, string]
	modelConfigKeyOf *livestore.Table[string, string]
	// unsubscribe cancels the subscriptions that keep the usage states and the model config index
	// following the collections.
	unsubscribe []func()
	closeOnce   sync.Once
	// limitHooks is what SetLimitHooks set, nil until then.
	limitHooks atomic.Pointer[LimitHooks]
	// logTimestampPrecision is the precision the log store keeps request timestamps at; zero keeps
	// them exact. Init sets it from Config before any usage is charged.
	logTimestampPrecision time.Duration

	// budgetUsage and rateLimitUsage hold every limit's live usage, keyed by limit ID. They are
	// state of the budget and rate limit kinds, so a limit the live store removes loses its usage
	// with it. Every change is a compare-and-swap of the state pointer.
	budgetUsage    *livestore.Table[string, *LimitState]
	rateLimitUsage *livestore.Table[string, *LimitState]
	// limitCounters holds the usage of the limits' windows, one counter per window and template
	// consumer, made by the first charge: a missing counter is zero. Every change is a compare-and-swap.
	// consumerStart is what SetConsumerStart set, nil until then.
	limitCounters *livestore.Table[CounterKey, *CounterState]
	consumerStart atomic.Pointer[ConsumerStart]
	// limitIndex finds a limit by what it applies to: its owner, provider and model.
	limitIndex *livestore.Table[limitIndexKey, string]
	// limitKeyOf remembers the key each limit was indexed under, so a limit that changes or is removed leaves
	// no old entry behind.
	limitKeyOf *livestore.Table[string, limitIndexKey]
	// removedWindows queues the IDs of removed windows whose counters CleanUpLimitCounters has yet to drop.
	removedWindows *livestore.Table[string, struct{}]
	// budgetIncarnations numbers the budget states this store seeds; see LimitState.ResetGen.
	budgetIncarnations atomic.Uint64

	// rateLimitDeletions invalidates captures that might include a deleted rate limit.
	rateLimitDeletions atomic.Uint64

	// permitViews holds what each grant set confers, keyed by the set's ID. permitGen counts the
	// changes to what a view reads besides its set (providers, MCP clients and virtual MCPs): a
	// view from an older generation, or older than permitViewTTL, reads as missing and is rebuilt.
	permitViews *livestore.Table[livestore.Hash, *permitView]
	permitGen   atomic.Uint64

	// Config store for refresh operations
	configStore configstore.ConfigStore

	// Model catalog for cross-provider model matching (optional)
	modelCatalog *modelcatalog.ModelCatalog

	// Reset hooks allow wrappers to observe request-time local resets.
	resetHooksMu      sync.RWMutex
	onBudgetsReset    func([]*configstoreTables.TableBudget)
	onRateLimitsReset func([]*configstoreTables.TableRateLimit)

	// Logger
	logger schemas.Logger
}

// GovernanceData is the governance configuration as the config store holds it, which the
// from_memory admin reads serve: every key, team and customer row under its ID, every model config
// row in creation order, and every budget and rate limit by ID with its live usage.
// GovernanceDataFromRows builds it.
type GovernanceData struct {
	VirtualKeys  map[string]*configstoreTables.TableVirtualKey `json:"virtual_keys"`
	Teams        map[string]*configstoreTables.TableTeam       `json:"teams"`
	Customers    map[string]*configstoreTables.TableCustomer   `json:"customers"`
	Budgets      map[string]*configstoreTables.TableBudget     `json:"budgets"`
	RateLimits   map[string]*configstoreTables.TableRateLimit  `json:"rate_limits"`
	ModelConfigs []*configstoreTables.TableModelConfig         `json:"model_configs"`
}

// GovernanceSnapshot is what a governance store holds in memory: the live-store records of every
// virtual key, team, customer and model config, each list in ID order, and every budget and rate
// limit by ID, each a copy of its settings with its live usage. The records are the collections'
// own, shared and read-only, and include a key whose value could not be resolved. It carries no
// row column the records leave out; GovernanceDataFromRows serves the rows.
type GovernanceSnapshot struct {
	VirtualKeys  []*registry.VirtualKey
	Teams        []*registry.Team
	Customers    []*registry.Customer
	ModelConfigs []*registry.ModelConfig
	Budgets      map[string]*configstoreTables.TableBudget
	RateLimits   map[string]*configstoreTables.TableRateLimit
}

// BusinessUnitGovernance names the budgets and rate limit a business unit holds itself, as the
// in-memory store publishes them. BudgetIDs carries one id per reset window, like a team's.
type BusinessUnitGovernance struct {
	BudgetIDs   []string
	RateLimitID *string
}

// UserGovernance holds governance data for a user (enterprise-only)
type UserGovernance struct {
	BudgetID    *string `json:"budget_id,omitempty"`
	RateLimitID *string `json:"rate_limit_id,omitempty"`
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
//   - CheckRateLimits and CheckBudgets return a non-nil error to indicate a governance/policy
//     violation (not an infrastructure/operational failure).
//   - Callers must treat any non-nil error from these methods as an explicit denial/violation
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
	// GetGovernanceData returns the records this store holds and every budget and rate limit with
	// its live usage (see GovernanceSnapshot).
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
	// than assembling its own. budgets and rateLimits are held to CheckBudgets and CheckRateLimits;
	// limits, those with windows, to CheckLimits.
	//
	// An error is a request whose payers cannot be settled at all, which the funnel refuses as such;
	// it is not a limit being exhausted, which the checks report.
	GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit, err error)
	// The gather primitives below are one vocabulary: who owns the money (the deployment, or a
	// permit's owner) crossed with what scopes it (a provider, or a model on a provider), plus
	// OwnerLimits for what funds the owner whichever provider serves. GatherLimits composes them;
	// nothing else decides who is charged. All are resolved per attempt because a request can fail
	// over to another provider or have its model rewritten, so none of them are facts about the
	// permit. Each returns an owner's limits in every form it holds them, limits being those with
	// windows, in slices of the caller's own; GatheredLimits.Add takes them as they come.

	// GlobalProviderLimits reports the deployment's own limits on a provider, spent by every
	// request that provider serves whatever granted it.
	GlobalProviderLimits(ctx context.Context, provider schemas.ModelProvider) (budgets, rateLimits, limits []schemas.Limit)
	// GlobalModelLimits reports the deployment's own model-config limits covering the pair,
	// wildcard tiers included.
	GlobalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit)
	// OwnerLimits reports what funds a permit's owner whichever provider serves the request: for a
	// virtual key, its own limits plus its team's and customer's. Not on the permit because these
	// cannot tell one provider from another, so load balancing has no use for them and asking once
	// per candidate answers the same question N times.
	//
	// This is the seam a deployment reimplements to fund requests from something other than a key.
	// Nothing downstream asks what kind of owner answered.
	OwnerLimits(ctx context.Context, permit schemas.Permit) (budgets, rateLimits, limits []schemas.Limit)
	// PermitProviderLimits reports what funds a permit's use of one provider: the limits configured
	// against that provider on the owner, and no other. These are the limits that can tell one
	// provider from another, which is what load balancing asks about, and they are gathered again
	// with the rest once the attempt's provider is settled. A permit describes what may be reached;
	// what that costs is the store's to know, keyed by the permit's identity.
	PermitProviderLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider) (budgets, rateLimits, limits []schemas.Limit)
	// PermitModelLimits reports the permit owner's own model-config limits covering the pair,
	// keyed by the permit's identity the way PermitProviderLimits is. The deployment's are not
	// folded in, so a caller composing several owners can ask about each without gathering the
	// same deployment rows once per owner.
	PermitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit)
	// CheckBudgets reports whether any of the given budgets is exhausted, and CheckRateLimits the
	// same for rate limits. What to check is the caller's to assemble; these only evaluate, so
	// neither knows what kind of owner is paying.
	CheckBudgets(ctx context.Context, limits []schemas.Limit, baselines map[string]float64) (Decision, error)
	CheckRateLimits(ctx context.Context, limits []schemas.Limit, tokensBaselines map[string]int64, requestsBaselines map[string]int64) (Decision, error)
	// ChargeBudgets bills a cost to the given budgets, and ChargeRateLimits counts a request against the
	// given rate limits. What to charge is the caller's to have settled: these are handed the same list
	// the checks were, so a request cannot be checked against one set and billed to another.
	ChargeBudgets(ctx context.Context, limits []schemas.Limit, cost float64) error
	ChargeRateLimits(ctx context.Context, limits []schemas.Limit, tokensUsed int64, shouldUpdateTokens bool, shouldUpdateRequests bool) error
	// CheckLimits, ChargeLimits and ResetExpiredCounters are the same for limits with windows: one check
	// compares every cap and reports a spent token or request cap before a spent cost cap, a charge counts
	// cost, tokens and requests at once, and the reset starts the next period of every counter whose period
	// has ended. A store that knows of usage outside itself adds it to the check whatever remote is.
	CheckLimits(ctx context.Context, limits []schemas.Limit, remote RemoteUsage) (Decision, error)
	ChargeLimits(ctx context.Context, limits []schemas.Limit, usage CounterUsage)
	ResetExpiredCounters() []CounterKey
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
	// Budgets and rate limits come from the live store's records, with usage kept in the store's
	// state; LoadBudget and LoadRateLimit return a copy of one as the store holds it.
	LoadBudget(ctx context.Context, budgetID string) *configstoreTables.TableBudget
	BumpBudgetUsage(ctx context.Context, budgetID string, cost float64) error
	LoadRateLimit(ctx context.Context, rateLimitID string) *configstoreTables.TableRateLimit
	BumpRateLimitUsage(ctx context.Context, rateLimitID string, tokensUsed int64, shouldUpdateTokens, shouldUpdateRequests bool) error
	// OverlayLiveUsage gives the budgets and rate limits a response shows, rows read from the
	// database, the figures enforcement reads for them, changing them in place: a budget's usage, last
	// reset and reset epoch, with its override cycles re-derived from the result, and a rate limit's
	// token and request usage, last resets and reset epochs. Every response that shows a limit's usage
	// goes through it, so each shows the same figure; the database trails memory by a dump cycle,
	// which is why a row's own usage is not that figure. Each of budgets is the budget slice of one
	// owner or tier; nil rate limits are skipped, and a limit the store does not hold keeps the row's
	// figures. A store that also counts usage outside itself, such as on other nodes sharing the
	// limits, adds that usage. It writes nothing.
	OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit)
	// In-memory usage updates (for VK-level)
	// In-memory usage updates for scoped model configs (mirror the global model updates).
	// scope/scopeID identify the owning entity; an empty scope or scopeID is a no-op.
	// In-memory reset checks (return items that need DB sync)
	ResetExpiredRateLimitsInMemory(ctx context.Context, refreshReferences bool, rateLimitIDs ...string) []*RateLimitReset
	ResetExpiredBudgetsInMemory(ctx context.Context, refreshReferences bool, budgetIDs ...string) []*configstoreTables.TableBudget
	// ResetBudgetUsageInMemory clears one budget's usage on operator request,
	// leaving its reset boundary untouched.
	ResetBudgetUsageInMemory(ctx context.Context, budgetID string) (*configstoreTables.TableBudget, bool)
	// AdoptCalendarAlignmentInMemory re-anchors a budget onto the calendar boundary
	// it has just been told to follow, preserving its usage. Reports whether the
	// boundary moved.
	AdoptCalendarAlignmentInMemory(ctx context.Context, budgetID string, now time.Time) bool
	// AdoptRateLimitCalendarAlignmentInMemory is the rate-limit counterpart,
	// applying the rule to the token and request counters independently.
	AdoptRateLimitCalendarAlignmentInMemory(ctx context.Context, rateLimitID string, now time.Time) bool
	// DB sync for expired items
	ResetExpiredRateLimits(ctx context.Context, resetRateLimits []*RateLimitReset) error
	ResetExpiredBudgets(ctx context.Context, resetBudgets []*configstoreTables.TableBudget) error
	// Provider and model-level usage updates (combined)
	// Dump operations capture counters and return a writer to invoke after releasing accounting locks.
	GetRateLimitDumper(ctx context.Context, tokenBaselines map[string]int64, requestBaselines map[string]int64) func(context.Context) error
	GetBudgetDumper(ctx context.Context, baselines map[string]float64) func(context.Context) error
	GetLimitCounterDumper(ctx context.Context, remote RemoteUsage, remoteKeys iter.Seq[CounterKey]) func(context.Context) error
	// CleanUpLimitCounters drops the counters of removed windows, and their rows when saved is set.
	CleanUpLimitCounters(ctx context.Context, saved bool) error
	// Budget and rate limit status queries for routing with baseline support
	// GetBudgetAndRateLimitStatus reports how close the request is to what it answers to for a
	// provider and model pair, read from the access on its grant. Routing asks this before an attempt's
	// limits are settled, one pair at a time, so it gathers rather than reads the settled set.
	GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *BudgetAndRateLimitStatus
	// CollectModelScopedGovernanceIDs returns the budget and rate-limit IDs owned by
	// model configs matching (provider, model) across the global and virtual-key scopes,
	// plus whatever scopes a registered resolver derives from the IDs (see
	// RegisterExtraScopedIDsResolver). It takes the virtual key's ID rather than its
	// value, so a caller settling long after the request — batch accounting, which has
	// only a stored row — can still reach the same configs.
	CollectModelScopedGovernanceIDs(ctx context.Context, virtualKeyID string, userID string, provider schemas.ModelProvider, model string) (budgetIDs []string, rateLimitIDs []string)
	// CollectModelScopedLimits is CollectModelScopedGovernanceIDs for limits with windows, as the
	// counters they charge. Of a limit several consumers share, only one naming the model is returned.
	CollectModelScopedLimits(ctx context.Context, virtualKeyID string, userID string, provider schemas.ModelProvider, model string) schemas.LimitRefs
}

// Names of the tables a store keeps in the live store. A process runs one governance store, since
// the plugins API does not create, change or delete the governance plugin, so the names are fixed.
const (
	modelConfigKeysTable  = "governance_model_config_keys"
	limitIndexTable       = "governance_limit_index"
	limitKeyOfTable       = "governance_limit_index_of"
	modelConfigKeyOfTable = "governance_model_config_keys_of"
	budgetUsageTable      = "governance_budget_usage"
	rateLimitUsageTable   = "governance_rate_limit_usage"
	limitCountersTable    = "governance_limit_counters"
	removedWindowsTable   = "governance_removed_limit_windows"
	permitViewsTable      = "governance_permit_views"
)

// NewLocalGovernanceStore creates a governance store over live, whose collections must already be
// loaded. It seeds budget and rate limit usage from the limits live holds, loads the saved counters of
// the limits with windows, and follows every later
// change to them, to model configs, and through them to the keys lookups use. Close stops that.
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
	if gs.modelConfigIndex, err = gs.live.NewTable[string, string](ctx, modelConfigKeysTable); err != nil {
		return err
	}
	if gs.modelConfigKeyOf, err = gs.live.NewTable[string, string](ctx, modelConfigKeyOfTable); err != nil {
		return err
	}
	if gs.limitIndex, err = gs.live.NewTable[limitIndexKey, string](ctx, limitIndexTable); err != nil {
		return err
	}
	if gs.limitKeyOf, err = gs.live.NewTable[string, limitIndexKey](ctx, limitKeyOfTable); err != nil {
		return err
	}
	if gs.budgetUsage, err = gs.live.NewTable[string, *LimitState](ctx, budgetUsageTable, livestore.KeyedBy(livestore.KindBudget)); err != nil {
		return err
	}
	if gs.rateLimitUsage, err = gs.live.NewTable[string, *LimitState](ctx, rateLimitUsageTable, livestore.KeyedBy(livestore.KindRateLimit)); err != nil {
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
	if gs.modelConfigIndex != nil {
		_ = gs.live.DropTable(context.Background(), gs.modelConfigIndex.Name())
	}
	if gs.modelConfigKeyOf != nil {
		_ = gs.live.DropTable(context.Background(), gs.modelConfigKeyOf.Name())
	}
	if gs.limitIndex != nil {
		_ = gs.live.DropTable(context.Background(), gs.limitIndex.Name())
	}
	if gs.limitKeyOf != nil {
		_ = gs.live.DropTable(context.Background(), gs.limitKeyOf.Name())
	}
	if gs.budgetUsage != nil {
		_ = gs.live.DropTable(context.Background(), gs.budgetUsage.Name())
	}
	if gs.rateLimitUsage != nil {
		_ = gs.live.DropTable(context.Background(), gs.rateLimitUsage.Name())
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

// follow subscribes to the limit and model config collections and then seeds usage for what they
// hold, so no change falls between the two. A limit's settings are read from its record, so only a
// limit with no usage yet is seeded, from the usage its row carries; a limit already held keeps
// its usage through every settings change. Each change set of limits is applied under the limit
// hooks' lock, and its removals reported to them.
//
// The live store stamps each limit's record with its holder's calendar flag as it reads the row,
// so a record whose holder is unchanged, with the flag off before and on now, is the holder
// switching alignment on (see budgetSwitchedToCalendar), a holder a build adds as much as one the
// registry knows, and the limit's open windows are moved onto the calendar grid of the new record,
// a duration the same edit changed included. A limit
// first seen, one a holder takes over, or one whose holder was already aligned adopts nothing and
// keeps a reset that is really due. A holder's reload moves the windows before the refresh brings
// the new record in, since a sweep or charge between the record and this call would read an open
// window as overdue. A window whose duration changed with the flag was moved then on the previous
// duration's grid, and is moved here again when the new duration's boundary is later; a window
// never moves back, so its next reset is the new duration's next boundary either way.
func (gs *LocalGovernanceStore) follow() {
	gs.unsubscribe = append(gs.unsubscribe,
		gs.live.Collections.Budgets.Subscribe(func(ctx context.Context, changes []livestore.Change[registry.Budget]) {
			unlock := gs.lockLimits()
			defer unlock()
			var removed []string
			for _, c := range changes {
				if c.New == nil {
					// The live store dropped the budget's state with its record.
					removed = append(removed, c.ID)
					continue
				}
				gs.applyBudgetRecord(c.ID, &c.New.TableBudget)
				if budgetSwitchedToCalendar(c.Old, c.New) {
					gs.AdoptCalendarAlignmentInMemory(ctx, c.ID, time.Now())
				}
			}
			gs.limitsRemoved(ctx, removed, nil)
		}),
		gs.live.Collections.RateLimits.Subscribe(func(ctx context.Context, changes []livestore.Change[registry.RateLimit]) {
			unlock := gs.lockLimits()
			defer unlock()
			var removed []string
			for _, c := range changes {
				if c.New == nil {
					// The live store dropped the rate limit's state with its record. A dump capture
					// taken before cannot tell a later replacement from it, so the drop invalidates
					// every capture.
					gs.rateLimitDeletions.Add(1)
					removed = append(removed, c.ID)
					continue
				}
				gs.seedRateLimitState(c.ID, &c.New.TableRateLimit)
				if rateLimitSwitchedToCalendar(c.Old, c.New) {
					gs.AdoptRateLimitCalendarAlignmentInMemory(ctx, c.ID, time.Now())
				}
			}
			gs.limitsRemoved(ctx, nil, removed)
		}),
		gs.live.Collections.Limits.Subscribe(func(_ context.Context, changes []livestore.Change[registry.Limit]) {
			for _, c := range changes {
				gs.indexLimit(c.ID, c.New)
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
		gs.live.Collections.ModelConfigs.Subscribe(func(_ context.Context, changes []livestore.Change[registry.ModelConfig]) {
			for _, c := range changes {
				// An update is indexed in place: indexModelConfig moves the config off a key it
				// left, and a key it keeps is never empty for a concurrent lookup.
				switch {
				case c.New != nil:
					gs.indexModelConfig(c.New)
				case c.Old != nil:
					gs.unindexModelConfig(c.Old)
				}
			}
		}),
	)
	gs.live.Collections.Budgets.Range(func(b *registry.Budget) bool {
		gs.applyBudgetRecord(b.ID, &b.TableBudget)
		return true
	})
	gs.live.Collections.RateLimits.Range(func(r *registry.RateLimit) bool {
		gs.seedRateLimitState(r.ID, &r.TableRateLimit)
		return true
	})
	// In ID order, as the configs always loaded: of two configs under one key, the later answers.
	var configs []*registry.ModelConfig
	gs.live.Collections.ModelConfigs.Range(func(m *registry.ModelConfig) bool {
		configs = append(configs, m)
		return true
	})
	sort.Slice(configs, func(i, j int) bool { return configs[i].ID < configs[j].ID })
	for _, m := range configs {
		gs.indexModelConfig(m)
	}
	var limits []*registry.Limit
	gs.live.Collections.Limits.Range(func(l *registry.Limit) bool {
		limits = append(limits, l)
		return true
	})
	sort.Slice(limits, func(i, j int) bool { return limits[i].ID < limits[j].ID })
	for _, l := range limits {
		gs.indexLimit(l.ID, l)
	}
}

// budgetSwitchedToCalendar reports whether a budget record's change is its holder switching
// calendar alignment on: the same holder held it before and holds it now (registry.SameBudgetHolder,
// a build's own holders included), with the flag off before and on now. A holder taking over a
// budget it did not hold, as a write handing an owner an existing budget does, is not a switch:
// like a holder first seen, it adopts nothing and keeps a reset that is really due.
func budgetSwitchedToCalendar(old, cur *registry.Budget) bool {
	return old != nil && cur != nil && !old.IsCalendarAligned && cur.IsCalendarAligned && registry.SameBudgetHolder(old, cur)
}

// rateLimitSwitchedToCalendar is budgetSwitchedToCalendar for rate limits.
func rateLimitSwitchedToCalendar(old, cur *registry.RateLimit) bool {
	return old != nil && cur != nil && !old.IsCalendarAligned && cur.IsCalendarAligned && registry.SameRateLimitHolder(old, cur)
}

// Close stops following the live store and drops the store's tables (the model config index and
// the usage states), so a plugin reload leaves nothing of the old store behind. Calling it again does nothing.
func (gs *LocalGovernanceStore) Close() {
	gs.closeOnce.Do(func() {
		for _, cancel := range gs.unsubscribe {
			cancel()
		}
		gs.dropTables()
	})
}

// LimitHooks let whoever owns a store keep its own bookkeeping atomic with the budget and rate-limit
// changes the store applies from the live store.
type LimitHooks struct {
	// Lock is held while the store installs or removes the budgets, or the rate limits, of one
	// change set from the live store. It must not be held by whoever refreshes the live store.
	Lock sync.Locker
	// Removed is called with Lock held, after the store dropped them, with the IDs of the budgets
	// and rate limits one change set removed.
	Removed func(ctx context.Context, budgetIDs, rateLimitIDs []string)
}

// SetLimitHooks sets the hooks the store runs around the limit changes it applies from the live
// store. Set them before the live store is refreshed.
func (gs *LocalGovernanceStore) SetLimitHooks(hooks LimitHooks) {
	gs.limitHooks.Store(&hooks)
}

// lockLimits takes the limit hooks' lock, when there is one, and returns what releases it.
func (gs *LocalGovernanceStore) lockLimits() func() {
	hooks := gs.limitHooks.Load()
	if hooks == nil || hooks.Lock == nil {
		return func() {}
	}
	hooks.Lock.Lock()
	return hooks.Lock.Unlock
}

// limitsRemoved tells the limit hooks which budgets and rate limits one change set removed.
func (gs *LocalGovernanceStore) limitsRemoved(ctx context.Context, budgetIDs, rateLimitIDs []string) {
	hooks := gs.limitHooks.Load()
	if hooks == nil || hooks.Removed == nil || len(budgetIDs)+len(rateLimitIDs) == 0 {
		return
	}
	hooks.Removed(ctx, budgetIDs, rateLimitIDs)
}

// SetResetHooks configures callbacks that run after successful local resets.
func (gs *LocalGovernanceStore) SetResetHooks(onBudgetsReset func([]*configstoreTables.TableBudget), onRateLimitsReset func([]*configstoreTables.TableRateLimit)) {
	gs.resetHooksMu.Lock()
	defer gs.resetHooksMu.Unlock()
	gs.onBudgetsReset = onBudgetsReset
	gs.onRateLimitsReset = onRateLimitsReset
}

func (gs *LocalGovernanceStore) getBudgetsResetHook() func([]*configstoreTables.TableBudget) {
	gs.resetHooksMu.RLock()
	defer gs.resetHooksMu.RUnlock()
	return gs.onBudgetsReset
}

func (gs *LocalGovernanceStore) getRateLimitsResetHook() func([]*configstoreTables.TableRateLimit) {
	gs.resetHooksMu.RLock()
	defer gs.resetHooksMu.RUnlock()
	return gs.onRateLimitsReset
}

// LoadBudget returns a copy of a budget as this store holds it: its settings with its live usage
// and last reset, and its override count derived for that last reset. Nil when the budget is not
// held. Changing the copy changes nothing in the store.
func (gs *LocalGovernanceStore) LoadBudget(ctx context.Context, budgetID string) *configstoreTables.TableBudget {
	settings, st, ok := gs.budgetAt(budgetID)
	if !ok {
		return nil
	}
	view := budgetView(settings, st)
	return &view
}

// keepUnresetRows returns the rows of a dump batch whose budget has not been reset since snapshot
// was taken. A row that has been reset carries the usage the reset cleared, so writing it would put
// that number straight back; a budget with no state was deleted, and writing it would resurrect it.
//
// Dropping is safe and self-correcting: the post-reset usage is already in memory, so the next dump
// cycle persists it a few seconds later. Re-checked per batch rather than once per dump because
// batches are separated by database round trips, which is time enough for a reset to land between
// them.
func (gs *LocalGovernanceStore) keepUnresetRows(batch []budgetDumpRow, snapshot map[string]uint64) []budgetDumpRow {
	var kept []budgetDumpRow
	for i, row := range batch {
		st, ok := gs.budgetUsage.Get(row.ID)
		if ok && st.ResetGen == snapshot[row.ID] {
			if kept != nil {
				kept = append(kept, row)
			}
			continue
		}
		if kept == nil {
			kept = make([]budgetDumpRow, i, len(batch)-1)
			copy(kept, batch[:i])
		}
	}
	if kept == nil {
		return batch
	}
	return kept
}

// LoadRateLimit returns a copy of a rate limit as this store holds it: its settings with its live
// token and request usage and last resets. Nil when the rate limit is not held. Changing the copy
// changes nothing in the store.
func (gs *LocalGovernanceStore) LoadRateLimit(ctx context.Context, rateLimitID string) *configstoreTables.TableRateLimit {
	settings, st, ok := gs.rateLimitAt(rateLimitID)
	if !ok {
		return nil
	}
	view := rateLimitView(settings, st)
	return &view
}

// OverlayLiveUsage gives the budgets and rate limits a response shows the figures this store holds
// for them, as GovernanceStore.OverlayLiveUsage sets out; this store counts every use itself.
func (gs *LocalGovernanceStore) OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit) {
	for _, group := range budgets {
		for i := range group {
			budget := &group[i]
			if live := gs.LoadBudget(ctx, budget.ID); live != nil {
				budget.CurrentUsage = live.CurrentUsage
				budget.LastReset = live.LastReset
				budget.UsageResetEpoch = live.UsageResetEpoch
			}
			budget.RefreshOverrideCyclesRemaining()
		}
	}
	for _, rateLimit := range rateLimits {
		if rateLimit == nil {
			continue
		}
		live := gs.LoadRateLimit(ctx, rateLimit.ID)
		if live == nil {
			continue
		}
		rateLimit.TokenCurrentUsage = live.TokenCurrentUsage
		rateLimit.RequestCurrentUsage = live.RequestCurrentUsage
		rateLimit.TokenLastReset = live.TokenLastReset
		rateLimit.RequestLastReset = live.RequestLastReset
		rateLimit.TokenUsageResetEpoch = live.TokenUsageResetEpoch
		rateLimit.RequestUsageResetEpoch = live.RequestUsageResetEpoch
	}
}

// maxRequestTimeResetAttempts bounds how many times a Bump* usage loop defers
// to the shared reset path before falling back to an inline reset. A converging
// target needs exactly one attempt; the bound exists so a non-converging target
// (issue #4851 class) can never spin a request-path goroutine at 100% CPU.
const maxRequestTimeResetAttempts = 3

// BumpBudgetUsage atomically adds cost to the usage of the budget identified by
// budgetID and, as a side effect, zeros the usage / advances LastReset when the
// budget's window has closed. Every change is a compare-and-swap of the budget's
// state, so concurrent callers on the same budget never drop increments: a lost
// swap retries against the winner's state. No-op when the budget is absent, which
// includes a budget whose record is published but whose usage state the store has
// not seeded yet: it applies to charges and checks alike once seeded.
//
// This is the serialisation point for every usage increment: callers MUST
// funnel through this method (directly or via one of the higher-level
// ChargeBudgets). The budget is read on the stack, so a charge allocates only
// the state it stores.
func (gs *LocalGovernanceStore) BumpBudgetUsage(ctx context.Context, budgetID string, cost float64) error {
	requestStartedAt := gs.usageLogTimestamp(ctx)
	resetAttempts := 0
	for {
		settings, cur, ok := gs.budgetAt(budgetID)
		if !ok {
			return nil
		}
		view := budgetView(settings, cur)
		target := gs.budgetResetTarget(&view, time.Now())
		if target != nil && resetAttempts < maxRequestTimeResetAttempts {
			resetAttempts++
			gs.ResetExpiredBudgetsInMemory(ctx, false, budgetID)
			continue
		}
		next := *cur
		if target != nil {
			// The reset target is still due after maxRequestTimeResetAttempts
			// shared-path resets, so it is not converging (issue #4851 class:
			// a target function bug or bad duration slipped past validation).
			// Reset inline in the same swap so this loop always terminates,
			// zeroing the baseline and moving the reset generation exactly like
			// ResetBudgetAt so DB delta folding stays consistent. Only the reset
			// hook (DB persistence of LastReset) is skipped on the request path.
			//
			// budgetResetTarget returns a window boundary, so applying it makes
			// the next evaluation return nil and this branch is unreachable for
			// any valid duration. It survives purely as a termination guard.
			//
			// Skipping the hook is safe for the override lifecycle: the remaining
			// count is derived from the grant and LastReset, so nothing needs
			// persisting here beyond LastReset itself, which the next dump writes.
			gs.logger.Error("budget %s reset target not converging after %d resets; applying inline reset to avoid request-path spin", budgetID, resetAttempts)
			next.Usage[BudgetSlot] = Count{}
			next.setLastReset(BudgetSlot, *target)
			next.LastDBUsage[BudgetSlot] = Count{}
			next.ResetEpoch[BudgetSlot] = max(next.ResetEpoch[BudgetSlot], unixNanos(*target))
			next.ResetGen++
		}
		if countsAfterUsageReset(requestStartedAt, next.ResetEpoch[BudgetSlot]) {
			next.Usage[BudgetSlot] = DollarCount(next.Usage[BudgetSlot].Dollars() + cost)
		} else if target == nil {
			return nil
		}
		if livestore.CompareAndSwap(gs.budgetUsage, budgetID, cur, &next) {
			return nil
		}
	}
}

// usageLogTimestamp applies the log backend's timestamp precision before comparing
// a request's attribution time against the exact reset epoch.
func (gs *LocalGovernanceStore) usageLogTimestamp(ctx context.Context) time.Time {
	return usageSettlementOf(ctx).startedAt().Truncate(gs.logTimestampPrecision)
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

// BumpRateLimitUsage atomically increments the token and/or request counters on
// the rate limit identified by rateLimitID and, as a side effect, zeros the
// relevant counter / advances its LastReset when the rolling
// TokenResetDuration / RequestResetDuration has elapsed. Same compare-and-swap
// contract as BumpBudgetUsage: no increment is ever dropped under concurrent
// callers. Eligibility is checked independently for each dimension against the
// reset evidence in the same state as the write. No-op when the rate limit is
// absent, including one whose usage state the store has not seeded yet.
//
// A limit whose settings leave cached reads out is charged tokensUsed minus the
// cached read count ctx carries (see netOfCachedReads), recomputed from
// tokensUsed on every retry; any other limit is charged tokensUsed. O(1) per
// attempt; the only allocation is the state the swap stores.
func (gs *LocalGovernanceStore) BumpRateLimitUsage(ctx context.Context, rateLimitID string, tokensUsed int64, shouldUpdateTokens, shouldUpdateRequests bool) error {
	settlement := usageSettlementOf(ctx)
	requestStartedAt := settlement.startedAt().Truncate(gs.logTimestampPrecision)
	resetAttempts := 0
	for {
		settings, cur, ok := gs.rateLimitAt(rateLimitID)
		if !ok {
			return nil
		}
		view := rateLimitView(settings, cur)
		tokenNewLastReset, requestNewLastReset := gs.rateLimitResetTargets(&view, time.Now())
		if (tokenNewLastReset != nil || requestNewLastReset != nil) && resetAttempts < maxRequestTimeResetAttempts {
			resetAttempts++
			gs.ResetExpiredRateLimitsInMemory(ctx, false, rateLimitID)
			continue
		}
		next := *cur
		if tokenNewLastReset != nil || requestNewLastReset != nil {
			// The reset target is still due after maxRequestTimeResetAttempts
			// shared-path resets, so it is not converging (issue #4851 class:
			// a target function bug or bad duration slipped past validation).
			// Reset inline in the same swap so this loop always terminates,
			// zeroing the baselines exactly like ResetRateLimitAt so DB delta
			// folding stays consistent. Only the reset hook (DB persistence of
			// LastReset) is skipped on the request path.
			gs.logger.Error("rate limit %s reset target not converging after %d resets; applying inline reset to avoid request-path spin", rateLimitID, resetAttempts)
			if tokenNewLastReset != nil {
				next.Usage[TokenSlot] = Count{}
				next.setLastReset(TokenSlot, *tokenNewLastReset)
				next.LastDBUsage[TokenSlot] = Count{}
				next.ResetEpoch[TokenSlot] = max(next.ResetEpoch[TokenSlot], unixNanos(*tokenNewLastReset))
			}
			if requestNewLastReset != nil {
				next.Usage[RequestSlot] = Count{}
				next.setLastReset(RequestSlot, *requestNewLastReset)
				next.LastDBUsage[RequestSlot] = Count{}
				next.ResetEpoch[RequestSlot] = max(next.ResetEpoch[RequestSlot], unixNanos(*requestNewLastReset))
			}
		}
		countTokens := shouldUpdateTokens && countsAfterUsageReset(requestStartedAt, next.ResetEpoch[TokenSlot])
		countRequests := shouldUpdateRequests && countsAfterUsageReset(requestStartedAt, next.ResetEpoch[RequestSlot])
		if !countTokens && !countRequests && tokenNewLastReset == nil && requestNewLastReset == nil {
			return nil
		}
		if countTokens {
			charged := tokensUsed
			if settings.ExcludeCachedReadTokens {
				charged = netOfCachedReads(tokensUsed, settlement.cachedReadTokens)
			}
			next.Usage[TokenSlot] = WholeCount(next.Usage[TokenSlot].Whole() + charged)
		}
		if countRequests {
			next.Usage[RequestSlot] = WholeCount(next.Usage[RequestSlot].Whole() + 1)
		}
		if livestore.CompareAndSwap(gs.rateLimitUsage, rateLimitID, cur, &next) {
			return nil
		}
	}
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

// BumpBudgetUsageBy atomically adds an arbitrary delta without applying a
// window reset, never taking usage below zero. The compare-and-swap retry
// preserves concurrent request increments.
func (gs *LocalGovernanceStore) BumpBudgetUsageBy(_ context.Context, budgetID string, delta float64) error {
	if delta == 0 {
		return nil
	}
	gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		s.Usage[BudgetSlot] = DollarCount(max(s.Usage[BudgetSlot].Dollars()+delta, 0))
		return s, true
	})
	return nil
}

// BumpRateLimitUsageBy atomically adds arbitrary token and request deltas to the
// rate limit identified by rateLimitID. Unlike BumpRateLimitUsage (which adds a
// token count and a single request), this adds caller-supplied counts on both
// dimensions — used to fold accumulated usage carried from another rate limit.
// Same compare-and-swap contract: no increment is dropped under concurrent
// callers. No window-reset side effect, since carried deltas are not request
// traffic. The deltas are already counted, so a limit that leaves cached reads
// out takes them as given. No-op when the rate limit is absent or both deltas
// are zero.
func (gs *LocalGovernanceStore) BumpRateLimitUsageBy(ctx context.Context, rateLimitID string, tokenDelta, requestDelta int64) error {
	if tokenDelta == 0 && requestDelta == 0 {
		return nil
	}
	gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		s.Usage[TokenSlot] = WholeCount(s.Usage[TokenSlot].Whole() + tokenDelta)
		s.Usage[RequestSlot] = WholeCount(s.Usage[RequestSlot].Whole() + requestDelta)
		return s, true
	})
	return nil
}

// ChargeBudgetInWindow adds cost to the budget only while its window still starts at windowStart, and
// reports whether it did. It is for usage that belongs to one known window, such as a log row found after
// its counter was set: the window check and the increment are one compare-and-swap, so a reset that moves
// the window first makes the charge a no-op instead of billing the new window. It never resets the budget
// itself: a window that is due but not reset yet still holds the charge, and its reset clears it with the
// rest of that window's usage. No-op when the budget is absent.
func (gs *LocalGovernanceStore) ChargeBudgetInWindow(budgetID string, cost float64, windowStart time.Time) bool {
	_, _, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		if !s.lastResetAt(BudgetSlot).Equal(windowStart) {
			return s, false
		}
		s.Usage[BudgetSlot] = DollarCount(s.Usage[BudgetSlot].Dollars() + cost)
		return s, true
	})
	return ok
}

// ChargeRateLimitInWindow is ChargeBudgetInWindow for rate limits. A non-zero tokens is checked against the
// token window and a non-zero requests against the request window, and the charge lands only if every
// window it touches still starts at windowStart. Requests are added in one step, so a row that counts
// several requests is never split across two windows.
func (gs *LocalGovernanceStore) ChargeRateLimitInWindow(rateLimitID string, tokens, requests int64, windowStart time.Time) bool {
	_, _, ok := gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		if tokens != 0 && !s.lastResetAt(TokenSlot).Equal(windowStart) {
			return s, false
		}
		if requests != 0 && !s.lastResetAt(RequestSlot).Equal(windowStart) {
			return s, false
		}
		s.Usage[TokenSlot] = WholeCount(s.Usage[TokenSlot].Whole() + tokens)
		s.Usage[RequestSlot] = WholeCount(s.Usage[RequestSlot].Whole() + requests)
		return s, true
	})
	return ok
}

// baselineClearsUsage reports whether a baseline from a later window replaces local
// usage instead of rebasing it. A known epoch no newer than the local one means the
// sender moved its boundary without resetting, as calendar adoption does, so local
// charges it has not folded still count. A zero epoch is unknown and keeps the replacement.
func baselineClearsUsage(localReset, boundary time.Time, localEpoch, incomingEpoch int64) bool {
	return localReset.Before(boundary) && (incomingEpoch == 0 || incomingEpoch > localEpoch)
}

// ApplyBudgetBaselineWithResetEpoch installs a baseline only in its matching window: a newer
// window rejects it, an older one is moved to the baseline's window, and usage is replaced by the
// baseline when the window was cleared (see baselineClearsUsage), otherwise shifted by how far the
// baseline moved. A window that accepts it also takes the received reset evidence, which only
// moves forward. The usage, the window, the recorded baseline and the evidence change in one swap,
// so concurrent charges and local resets are never lost or half-applied.
func (gs *LocalGovernanceStore) ApplyBudgetBaselineWithResetEpoch(ctx context.Context, budgetID string, baseline float64, boundary time.Time, usageResetEpoch int64) bool {
	_, _, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		lastReset := s.lastResetAt(BudgetSlot)
		if lastReset.After(boundary) {
			return s, false
		}
		if baselineClearsUsage(lastReset, boundary, s.ResetEpoch[BudgetSlot], usageResetEpoch) {
			s.Usage[BudgetSlot] = DollarCount(baseline)
		} else {
			s.Usage[BudgetSlot] = DollarCount(max(0, s.Usage[BudgetSlot].Dollars()+baseline-s.LastDBUsage[BudgetSlot].Dollars()))
		}
		if lastReset.Before(boundary) {
			s.setLastReset(BudgetSlot, boundary)
		}
		s.ResetEpoch[BudgetSlot] = max(s.ResetEpoch[BudgetSlot], usageResetEpoch)
		s.LastDBUsage[BudgetSlot] = DollarCount(baseline)
		return s, true
	})
	return ok
}

// ApplyRateLimitBaselinesWithResetEpochs installs each baseline only in its matching window, with
// that counter's received reset evidence. Independent acceptance flags let a newer local window
// reject just that counter, leaving the other counter's usage and evidence as they are.
func (gs *LocalGovernanceStore) ApplyRateLimitBaselinesWithResetEpochs(ctx context.Context, rateLimitID string, tokens, requests int64, tokenBoundary, requestBoundary time.Time, tokenUsageResetEpoch, requestUsageResetEpoch int64) (bool, bool) {
	var acceptTokens, acceptRequests bool
	_, _, ok := gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		acceptTokens = applyCounterBaseline(&s, TokenSlot, tokens, tokenBoundary, tokenUsageResetEpoch)
		acceptRequests = applyCounterBaseline(&s, RequestSlot, requests, requestBoundary, requestUsageResetEpoch)
		return s, acceptTokens || acceptRequests
	})
	if !ok {
		return false, false
	}
	return acceptTokens, acceptRequests
}

// applyCounterBaseline applies one rate-limit counter's baseline and reset evidence to s the way
// ApplyBudgetBaselineWithResetEpoch applies a budget's, and reports whether the counter's window
// accepted it.
func applyCounterBaseline(s *LimitState, slot int, baseline int64, boundary time.Time, usageResetEpoch int64) bool {
	lastReset := s.lastResetAt(slot)
	if lastReset.After(boundary) {
		return false
	}
	if baselineClearsUsage(lastReset, boundary, s.ResetEpoch[slot], usageResetEpoch) {
		s.Usage[slot] = WholeCount(baseline)
	} else {
		s.Usage[slot] = WholeCount(max(0, s.Usage[slot].Whole()+baseline-s.LastDBUsage[slot].Whole()))
	}
	if lastReset.Before(boundary) {
		s.setLastReset(slot, boundary)
	}
	s.ResetEpoch[slot] = max(s.ResetEpoch[slot], usageResetEpoch)
	s.LastDBUsage[slot] = WholeCount(baseline)
	return true
}

// ResetBudgetAt atomically zeros the budget's usage and advances its LastReset
// to newLastReset, provided the currently-stored state has an older LastReset.
// Returns the reset budget and true when the swap lands; (nil, false) if the
// budget is absent or another writer has already advanced LastReset to at least
// newLastReset. Callers (e.g. ResetExpiredBudgetsInMemory) use the false return
// to skip the DB-persistence and reference-refresh work that would otherwise be
// redundant. The same swap clears the budget's baseline and moves its reset
// generation, so neither a concurrent RebaseBudget nor an in-flight dump can observe
// a half-applied reset.
func (gs *LocalGovernanceStore) ResetBudgetAt(ctx context.Context, budgetID string, newLastReset time.Time) (*configstoreTables.TableBudget, bool) {
	settings, st, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		if !s.lastResetAt(BudgetSlot).Before(newLastReset) {
			// Someone else already advanced LastReset past ours, or the reset
			// window hasn't actually opened relative to the stored state.
			return s, false
		}
		s.Usage[BudgetSlot] = Count{}
		s.setLastReset(BudgetSlot, newLastReset)
		s.LastDBUsage[BudgetSlot] = Count{}
		s.ResetEpoch[BudgetSlot] = max(s.ResetEpoch[BudgetSlot], unixNanos(newLastReset))
		s.ResetGen++
		return s, true
	})
	if !ok {
		return nil, false
	}
	view := budgetView(settings, st)
	return &view, true
}

// RateLimitReset carries the snapshot and the dimensions reset by the same swap.
type RateLimitReset struct {
	*configstoreTables.TableRateLimit
	tokenReset   bool
	requestReset bool
}

// TokenReset reports whether the token counter was reset.
func (r *RateLimitReset) TokenReset() bool { return r.tokenReset }

// RequestReset reports whether the request counter was reset.
func (r *RateLimitReset) RequestReset() bool { return r.requestReset }

// ResetRateLimitAt atomically resets one or both rate-limit counters on the
// rate limit identified by rateLimitID. A non-nil tokenNewLastReset resets the
// token counter and advances TokenLastReset; similarly for
// requestNewLastReset. Each reset is conditional on the corresponding
// LastReset currently being strictly older than the supplied target, so
// concurrent resetters targeting the same boundary collapse into a single
// successful write. Returns the snapshot and accepted dimensions with true
// after a reset, or (nil, false) otherwise. Accepted counters clear their
// baselines in the same swap, so a concurrent rebase cannot observe a
// half-applied reset.
func (gs *LocalGovernanceStore) ResetRateLimitAt(ctx context.Context, rateLimitID string, tokenNewLastReset, requestNewLastReset *time.Time) (*RateLimitReset, bool) {
	if tokenNewLastReset == nil && requestNewLastReset == nil {
		return nil, false
	}
	// fn may run more than once; the dimensions kept are those of the run whose state was stored.
	var tokenReset, requestReset bool
	settings, st, ok := gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		tokenReset = resetCounter(&s, TokenSlot, tokenNewLastReset)
		requestReset = resetCounter(&s, RequestSlot, requestNewLastReset)
		return s, tokenReset || requestReset
	})
	if !ok {
		return nil, false
	}
	view := rateLimitView(settings, st)
	return &RateLimitReset{TableRateLimit: &view, tokenReset: tokenReset, requestReset: requestReset}, true
}

// resetCounter zeros one rate-limit counter of s and its baseline, moves its LastReset to
// newLastReset and records the clear as its reset evidence, when newLastReset is set and newer
// than the counter's. It reports whether it did.
func resetCounter(s *LimitState, slot int, newLastReset *time.Time) bool {
	if newLastReset == nil || !s.lastResetAt(slot).Before(*newLastReset) {
		return false
	}
	s.Usage[slot] = Count{}
	s.setLastReset(slot, *newLastReset)
	s.LastDBUsage[slot] = Count{}
	s.ResetEpoch[slot] = max(s.ResetEpoch[slot], unixNanos(*newLastReset))
	return true
}

// RebaseBudget atomically installs a cluster-authoritative usage value and, when
// newLastReset is non-nil, raises LastReset toward it. Returns the rebased
// snapshot and true when the swap landed; (nil, false) when the budget is absent.
//
// LastReset is never moved backward. A leader state sync that arrives after this
// node already crossed a boundary must not reopen the window it closed: with
// boundaries deterministic, the leader is publishing a value this node already
// holds, so a backward move could only ever un-spend an override cycle. The
// override count is derived from the same LastReset on every read, so remaining
// and LastReset can never be observed out of step.
//
// Use ApplyBudgetBaseline when installing a baseline while preserving local
// charges; this method installs an already-computed absolute usage value.
func (gs *LocalGovernanceStore) RebaseBudget(ctx context.Context, budgetID string, newUsage float64, newLastReset *time.Time) (*configstoreTables.TableBudget, bool) {
	settings, st, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		s.Usage[BudgetSlot] = DollarCount(newUsage)
		raiseLastReset(&s, BudgetSlot, newLastReset)
		return s, true
	})
	if !ok {
		return nil, false
	}
	view := budgetView(settings, st)
	return &view, true
}

// RebaseRateLimit atomically installs cluster-authoritative token and request
// usage values and raises each dimension's LastReset toward the supplied target
// when it is non-nil and strictly newer. Each dimension is rebased independently,
// and neither boundary is ever moved backward. Same contract and rationale as
// RebaseBudget. Returns the rebased snapshot and true when the swap landed.
func (gs *LocalGovernanceStore) RebaseRateLimit(ctx context.Context, rateLimitID string, newTokens, newRequests int64, tokenLastReset, requestLastReset *time.Time) (*configstoreTables.TableRateLimit, bool) {
	settings, st, ok := gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		s.Usage[TokenSlot] = WholeCount(newTokens)
		s.Usage[RequestSlot] = WholeCount(newRequests)
		raiseLastReset(&s, TokenSlot, tokenLastReset)
		raiseLastReset(&s, RequestSlot, requestLastReset)
		return s, true
	})
	if !ok {
		return nil, false
	}
	view := rateLimitView(settings, st)
	return &view, true
}

// raiseLastReset moves one counter's LastReset in s forward to target, when target is set and
// newer; it never moves it back.
func raiseLastReset(s *LimitState, slot int, target *time.Time) {
	if target != nil && s.lastResetAt(slot).Before(*target) {
		s.setLastReset(slot, *target)
	}
}

// GetGovernanceUsageData returns every budget and rate limit this store holds, by ID, each a copy of
// its settings with its live usage. Use this when callers need usage and nothing else.
func (gs *LocalGovernanceStore) GetGovernanceUsageData(_ context.Context) (map[string]*configstoreTables.TableBudget, map[string]*configstoreTables.TableRateLimit) {
	budgets := make(map[string]*configstoreTables.TableBudget)
	gs.budgetUsage.Range(func(id string, st *LimitState) bool {
		if settings, ok := gs.budgetSettings(id); ok {
			view := budgetView(settings, st)
			budgets[id] = &view
		}
		return true
	})

	rateLimits := make(map[string]*configstoreTables.TableRateLimit)
	gs.rateLimitUsage.Range(func(id string, st *LimitState) bool {
		if settings, ok := gs.rateLimitSettings(id); ok {
			view := rateLimitView(settings, st)
			rateLimits[id] = &view
		}
		return true
	})

	return budgets, rateLimits
}

// GetGovernanceData returns a snapshot of what this store holds: the records of every key, team,
// customer and model config, in ID order, and every budget and rate limit with its live usage.
// The records are the collections' own, so a reader needing a row column reads the row.
func (gs *LocalGovernanceStore) GetGovernanceData(ctx context.Context) *GovernanceSnapshot {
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
	gs.live.Collections.ModelConfigs.Range(func(m *registry.ModelConfig) bool {
		snapshot.ModelConfigs = append(snapshot.ModelConfigs, m)
		return true
	})
	sort.Slice(snapshot.VirtualKeys, func(i, j int) bool { return snapshot.VirtualKeys[i].ID < snapshot.VirtualKeys[j].ID })
	sort.Slice(snapshot.Teams, func(i, j int) bool { return snapshot.Teams[i].ID < snapshot.Teams[j].ID })
	sort.Slice(snapshot.Customers, func(i, j int) bool { return snapshot.Customers[i].ID < snapshot.Customers[j].ID })
	sort.Slice(snapshot.ModelConfigs, func(i, j int) bool { return snapshot.ModelConfigs[i].ID < snapshot.ModelConfigs[j].ID })
	snapshot.Budgets, snapshot.RateLimits = gs.GetGovernanceUsageData(ctx)
	return snapshot
}

// GovernanceDataFromRows assembles GovernanceData from the configuration rows: every key, team,
// customer and model config as the config store loads them, with their budgets and rate limits
// replaced by the live ones in liveBudgets and liveRateLimits. The from_memory admin reads serve it,
// so their responses carry every column of the rows and list each key once, under its ID, as the
// database listing does, a key whose value no longer resolves included.
func GovernanceDataFromRows(ctx context.Context, configStore configstore.ConfigStore, liveBudgets map[string]*configstoreTables.TableBudget, liveRateLimits map[string]*configstoreTables.TableRateLimit) (*GovernanceData, error) {
	src, err := loadSnapshotSources(ctx, configStore, liveBudgets, liveRateLimits)
	if err != nil {
		return nil, err
	}
	refreshVKAssociations := func(vk *configstoreTables.TableVirtualKey) {
		if vk == nil {
			return
		}
		// Replace the row's budgets and rate limit with the live ones, which carry the usage
		// counted since the row was written.
		if len(vk.Budgets) > 0 {
			liveBudgets := make([]configstoreTables.TableBudget, 0, len(vk.Budgets))
			for _, b := range vk.Budgets {
				if lb, exists := src.budgets.Load(b.ID); exists && lb != nil {
					if budget, ok := lb.(*configstoreTables.TableBudget); ok {
						liveBudgets = append(liveBudgets, *budget)
					}
				}
			}
			vk.Budgets = liveBudgets
		}
		if vk.RateLimitID != nil {
			if liveRL, exists := src.rateLimits.Load(*vk.RateLimitID); exists && liveRL != nil {
				if rl, ok := liveRL.(*configstoreTables.TableRateLimit); ok {
					vk.RateLimit = rl
				}
			}
		}
		if len(vk.ProviderConfigs) > 0 {
			configs := make([]configstoreTables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
			copy(configs, vk.ProviderConfigs)
			for i := range configs {
				// Hydrate provider config multi-budgets
				if len(configs[i].Budgets) > 0 {
					liveBudgets := make([]configstoreTables.TableBudget, 0, len(configs[i].Budgets))
					for _, b := range configs[i].Budgets {
						if lb, exists := src.budgets.Load(b.ID); exists && lb != nil {
							if budget, ok := lb.(*configstoreTables.TableBudget); ok {
								liveBudgets = append(liveBudgets, *budget)
							}
						}
					}
					configs[i].Budgets = liveBudgets
				}
				if configs[i].RateLimitID != nil {
					if liveRL, exists := src.rateLimits.Load(*configs[i].RateLimitID); exists && liveRL != nil {
						if rl, ok := liveRL.(*configstoreTables.TableRateLimit); ok {
							configs[i].RateLimit = rl
						}
					}
				}
			}
			vk.ProviderConfigs = configs
		}
	}

	refreshTeamAssociations := func(team *configstoreTables.TableTeam) {
		if team == nil {
			return
		}
		// Allocate a fresh slice: shallow-copying `team` (via `clone := *team` at the caller)
		// reuses the backing array, so in-place writes would change the source row. Mirrors the
		// VK pattern above. Budgets missing from the live budgets are dropped rather than kept
		// stale.
		if len(team.Budgets) > 0 {
			liveBudgets := make([]configstoreTables.TableBudget, 0, len(team.Budgets))
			for _, b := range team.Budgets {
				if lb, exists := src.budgets.Load(b.ID); exists && lb != nil {
					if budget, ok := lb.(*configstoreTables.TableBudget); ok {
						liveBudgets = append(liveBudgets, *budget)
					}
				}
			}
			team.Budgets = liveBudgets
		}
		if team.RateLimitID != nil {
			if liveRL, exists := src.rateLimits.Load(*team.RateLimitID); exists && liveRL != nil {
				if rl, ok := liveRL.(*configstoreTables.TableRateLimit); ok {
					team.RateLimit = rl
				}
			}
		}
	}
	virtualKeys := make(map[string]*configstoreTables.TableVirtualKey)
	src.virtualKeys.Range(func(key, value interface{}) bool {
		vk, ok := value.(*configstoreTables.TableVirtualKey)
		if !ok || vk == nil {
			return true // continue
		}
		clone := *vk
		refreshVKAssociations(&clone)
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
		refreshTeamAssociations(&clone)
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
		// Refresh each owned budget from the live budget map.
		refreshedBudgets := make([]configstoreTables.TableBudget, 0, len(clone.Budgets))
		for _, b := range clone.Budgets {
			if liveBudget, exists := src.budgets.Load(b.ID); exists && liveBudget != nil {
				if lb, ok := liveBudget.(*configstoreTables.TableBudget); ok {
					refreshedBudgets = append(refreshedBudgets, *lb)
					continue
				}
			}
			refreshedBudgets = append(refreshedBudgets, b)
		}
		clone.Budgets = refreshedBudgets
		if clone.RateLimitID != nil {
			if liveRL, exists := src.rateLimits.Load(*clone.RateLimitID); exists && liveRL != nil {
				if rl, ok := liveRL.(*configstoreTables.TableRateLimit); ok {
					clone.RateLimit = rl
				}
			}
		}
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
		// Cross-reference live budgets/rate limit from standalone maps.
		clone := *mc
		if len(clone.Budgets) > 0 {
			liveBudgets := make([]configstoreTables.TableBudget, 0, len(clone.Budgets))
			for _, b := range clone.Budgets {
				if lb, exists := src.budgets.Load(b.ID); exists && lb != nil {
					if budget, ok := lb.(*configstoreTables.TableBudget); ok {
						liveBudgets = append(liveBudgets, *budget)
					}
				}
			}
			clone.Budgets = liveBudgets
		}
		if clone.RateLimitID != nil {
			if liveRL, exists := src.rateLimits.Load(*clone.RateLimitID); exists && liveRL != nil {
				if rl, ok := liveRL.(*configstoreTables.TableRateLimit); ok {
					clone.RateLimit = rl
				}
			}
		}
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

// loadSnapshotSources reads the configuration rows from configStore with the loaders the store
// once loaded itself from, and takes budgets and rate limits, with their live usage, from budgets
// and rateLimits.
func loadSnapshotSources(ctx context.Context, configStore configstore.ConfigStore, budgets map[string]*configstoreTables.TableBudget, rateLimits map[string]*configstoreTables.TableRateLimit) (*snapshotSources, error) {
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
	for id, b := range budgets {
		src.budgets[id] = b
	}
	for id, rl := range rateLimits {
		src.rateLimits[id] = rl
	}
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
	var held GatheredLimits
	held.Add(gs.GlobalProviderLimits(ctx, provider))
	held.Add(gs.ProviderScopedModelLimits(ctx, nil, provider, model))
	if access != nil {
		for _, permit := range access.PermitsForModel(candidate.Provider, model) {
			held.Add(gs.PermitProviderLimits(ctx, permit, provider))
			held.Add(gs.ProviderScopedModelLimits(ctx, permit, provider, model))
		}
	}
	return CheckGatheredLimits(ctx, gs, held)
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

// PermitProviderLimits reports what funds a key's use of one provider: the limits of every provider config
// the key holds for it. Every config, not the first: two configs for one provider are funded
// separately, and a request served by that provider draws on both. A config keeps its own row
// identity as owner, because nothing makes a provider unique within a key. A key's limit with windows on a
// provider is one of its model limits, on every model, which PermitModelLimits returns.
func (gs *LocalGovernanceStore) PermitProviderLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider) (budgets, rateLimits, limits []schemas.Limit) {
	vk := gs.virtualKeyOf(ctx, permit)
	if vk == nil || provider == "" {
		return nil, nil, nil
	}
	for i := range vk.ProviderLimits {
		limit := &vk.ProviderLimits[i]
		if limit.Provider != string(provider) {
			continue
		}
		ownerID := strconv.FormatUint(uint64(limit.ConfigID), 10)
		budgets = append(budgets, grant.LimitsOwnedBy(grant.LimitOwnerVirtualKeyProviderConfig, ownerID, vk.Name, limit.Provider, "", limit.BudgetIDs...)...)
		rateLimits = append(rateLimits, grant.LimitsOwnedBy(grant.LimitOwnerVirtualKeyProviderConfig, ownerID, vk.Name, limit.Provider, "", idList(limit.RateLimitID)...)...)
	}
	return budgets, rateLimits, nil
}

// OwnerLimits reports what funds a permit's owner whichever provider serves the request: for a
// virtual key, its own limits plus those of the team and customer it sits under.
//
// Separate from the permit, and resolved when a request's provider and model are settled rather than
// when its permit is built, because these limits cannot tell one provider from another. Load
// balancing asks which provider still has room; a limit that answers the same for every provider
// cannot help it choose, and asking it once per candidate is how the same question gets answered N
// times. PermitProviderLimits answers what discriminates, and this answers the rest.
//
// This is the seam a deployment reimplements to fund requests from something other than a key.
// Nothing downstream asks what kind of owner came back, so answering with a project's limits, or a
// user's, or both according to how that deployment is configured, needs no other path to change.
//
// A key's own limits with windows are model limits on everything, which PermitModelLimits returns, and
// teams and customers hold none.
func (gs *LocalGovernanceStore) OwnerLimits(ctx context.Context, permit schemas.Permit) (budgets, rateLimits, limits []schemas.Limit) {
	vk := gs.virtualKeyOf(ctx, permit)
	if vk == nil {
		return nil, nil, nil
	}

	budgets = grant.LimitsOwnedBy(grant.LimitOwnerVirtualKey, vk.ID, vk.Name, "", "", vk.BudgetIDs...)
	rateLimits = grant.LimitsOwnedBy(grant.LimitOwnerVirtualKey, vk.ID, vk.Name, "", "", idList(vk.RateLimitID)...)

	orgBudgets, orgRateLimits := gs.organizationLimitsForVirtualKey(ctx, vk)
	return append(budgets, orgBudgets...), append(rateLimits, orgRateLimits...), nil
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

// CollectTeamBudgets returns the live budgets a team holds, or nil when the team is unknown or
// holds none. Exported so a store composing its own hierarchy can fold team budgets into it the way
// a key's hierarchy folds them in.
func (gs *LocalGovernanceStore) CollectTeamBudgets(ctx context.Context, teamID string) []*configstoreTables.TableBudget {
	team, ok := gs.live.Collections.Teams.Get(teamID)
	if !ok {
		return nil
	}
	return gs.loadBudgets(ctx, team.BudgetIDs)
}

// CollectTeamRateLimits returns the live rate limit a team holds (at most one), or nil when the team
// is unknown or holds none. Exported for the same reason as CollectTeamBudgets.
func (gs *LocalGovernanceStore) CollectTeamRateLimits(ctx context.Context, teamID string) []*configstoreTables.TableRateLimit {
	team, ok := gs.live.Collections.Teams.Get(teamID)
	if !ok {
		return nil
	}
	return gs.loadRateLimits(ctx, team.RateLimitID)
}

// CollectCustomerBudgets returns the live budgets a customer holds, or nil when the customer is
// unknown or holds none.
func (gs *LocalGovernanceStore) CollectCustomerBudgets(ctx context.Context, customerID string) []*configstoreTables.TableBudget {
	customer, ok := gs.live.Collections.Customers.Get(customerID)
	if !ok {
		return nil
	}
	return gs.loadBudgets(ctx, customer.BudgetIDs)
}

// CollectCustomerRateLimits returns the live rate limit a customer holds (at most one), or nil when
// the customer is unknown or holds none.
func (gs *LocalGovernanceStore) CollectCustomerRateLimits(ctx context.Context, customerID string) []*configstoreTables.TableRateLimit {
	customer, ok := gs.live.Collections.Customers.Get(customerID)
	if !ok {
		return nil
	}
	return gs.loadRateLimits(ctx, customer.RateLimitID)
}

// loadBudgets returns the live budgets with these IDs, leaving out any this store does not hold,
// or nil when none is held.
func (gs *LocalGovernanceStore) loadBudgets(ctx context.Context, ids []string) []*configstoreTables.TableBudget {
	var list []*configstoreTables.TableBudget
	for _, id := range ids {
		if hot := gs.LoadBudget(ctx, id); hot != nil {
			list = append(list, hot)
		}
	}
	return list
}

// loadRateLimits returns the live rate limit with this ID as a list, or nil for "" or one this
// store does not hold.
func (gs *LocalGovernanceStore) loadRateLimits(ctx context.Context, id string) []*configstoreTables.TableRateLimit {
	if id == "" {
		return nil
	}
	if rl := gs.LoadRateLimit(ctx, id); rl != nil {
		return []*configstoreTables.TableRateLimit{rl}
	}
	return nil
}

// organizationLimitsForVirtualKey collects the limits a key answers to because of where it sits in
// the organization: its team's, and its customer's.
//
// The chain matches how enforcement derives it. A key attached straight to a customer answers to
// that customer; otherwise a customer is reached through the key's team, so a team's requests count
// against the customer containing it. Team and customer limits are provider-agnostic (they govern
// everything under them, whichever provider serves it), so they carry no provider of their own.
//
// The key names its team and customer by ID; their limits come from the team and customer records.
func (gs *LocalGovernanceStore) organizationLimitsForVirtualKey(ctx context.Context, vk *registry.VirtualKey) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	org := keyOrganizationOf(gs.live, vk)
	if org.team != nil {
		budgets = append(budgets, grant.LimitsOwnedBy(grant.LimitOwnerTeam, org.team.ID, org.team.Name, "", "", org.team.BudgetIDs...)...)
		rateLimits = append(rateLimits, grant.LimitsOwnedBy(grant.LimitOwnerTeam, org.team.ID, org.team.Name, "", "", idList(org.team.RateLimitID)...)...)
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
		budgets = append(budgets, grant.LimitsOwnedBy(grant.LimitOwnerCustomer, customer.ID, customer.Name, "", "", customer.BudgetIDs...)...)
		rateLimits = append(rateLimits, grant.LimitsOwnedBy(grant.LimitOwnerCustomer, customer.ID, customer.Name, "", "", idList(customer.RateLimitID)...)...)
	}
	return budgets, rateLimits
}

// idList names an owner's single optional limit as the list a grant records. A key, a
// provider config, a team and a customer each carry at most one, but how many limits an owner
// answers to is the owner's business: a caller written against exactly one would have to be
// rewritten for the first owner with two.
func idList(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}

// checkRateLimit reports whether one rate limit, held by the named entity, is exhausted once the
// remote baselines are added to its local usage. A counter whose window has closed but has not been
// swept yet is skipped, and the request counter is skipped for a live session's continuation.
func (gs *LocalGovernanceStore) checkRateLimit(entity string, rateLimit *configstoreTables.TableRateLimit, tokensBaselines map[string]int64, requestsBaselines map[string]int64, sessionContinuation bool, now time.Time) (Decision, error) {
	var violations []string
	// Whether a window has closed must be decided by exactly the same
	// predicate the reset path uses, as checkBudget does. Open-coding it
	// here as time.Since(LastReset) >= ParseDuration(...) disagreed with
	// rateLimitResetTarget in two ways: it judged a calendar-aligned
	// 1M/1Q/1Y window as 30/90/365 days, so on the last day of a longer
	// period it skipped enforcement while no reset was due; and a
	// non-positive duration skipped enforcement forever.
	//
	// An expired-but-unswept counter is skipped rather than denied, as
	// before: the reset lands on the next sweep or in the post-request
	// usage bump.
	_, tokenLimitExpired := gs.rateLimitResetDue(rateLimit.TokenResetDuration, rateLimit.IsCalendarAligned, rateLimit.CreatedAt, rateLimit.TokenLastReset, now, false)
	_, requestLimitExpired := gs.rateLimitResetDue(rateLimit.RequestResetDuration, rateLimit.IsCalendarAligned, rateLimit.CreatedAt, rateLimit.RequestLastReset, now, false)

	tokensBaseline, exists := tokensBaselines[rateLimit.ID]
	if !exists {
		tokensBaseline = 0
	}
	requestsBaseline, exists := requestsBaselines[rateLimit.ID]
	if !exists {
		requestsBaseline = 0
	}

	// Token limits - check if total usage (local + remote baseline) exceeds limit
	// Skip this check if token limit has expired
	if !tokenLimitExpired && rateLimit.TokenMaxLimit != nil && rateLimit.TokenCurrentUsage+tokensBaseline >= *rateLimit.TokenMaxLimit {
		violations = append(violations, fmt.Sprintf("token limit exceeded (%d/%d, %s)",
			rateLimit.TokenCurrentUsage+tokensBaseline, *rateLimit.TokenMaxLimit, rateLimitResetCadence(rateLimit.TokenResetDuration)))
	}

	// Request limits - check if total usage (local + remote baseline) exceeds limit
	// Skip this check if request limit has expired
	if !sessionContinuation && !requestLimitExpired && rateLimit.RequestMaxLimit != nil && rateLimit.RequestCurrentUsage+requestsBaseline >= *rateLimit.RequestMaxLimit {
		violations = append(violations, fmt.Sprintf("request limit exceeded (%d/%d, %s)",
			rateLimit.RequestCurrentUsage+requestsBaseline, *rateLimit.RequestMaxLimit, rateLimitResetCadence(rateLimit.RequestResetDuration)))
	}

	if len(violations) > 0 {
		// Determine specific violation type
		decision := DecisionRateLimited // Default to general rate limited decision
		if len(violations) == 1 {
			if strings.Contains(violations[0], "token") {
				decision = DecisionTokenLimited // More specific violation type
			} else if strings.Contains(violations[0], "request") {
				decision = DecisionRequestLimited // More specific violation type
			}
		}
		return decision, fmt.Errorf("rate limit violated for %s: %s", entity, violations)
	}
	return DecisionAllow, nil
}

// checkBudget reports whether one budget, held by the named entity, is exhausted at now once its
// remote baseline is added to its local usage.
func (gs *LocalGovernanceStore) checkBudget(entity string, budget *configstoreTables.TableBudget, baselines map[string]float64, now time.Time) (Decision, error) {
	// Whether the window has closed must be decided by exactly the same
	// predicate the reset path uses. Open-coding it here previously
	// disagreed with budgetResetTarget in two ways: it ignored
	// IsCalendarAligned, so a calendar-aligned budget was judged on a
	// rolling clock for enforcement while resetting on the calendar; and
	// it had no non-positive-duration guard, so because time.Since is
	// always at least zero such a budget skipped enforcement forever,
	// which is unlimited spend.
	//
	// An expired-but-unswept budget is skipped rather than denied: the
	// reset lands on the next sweep or in the post-request usage bump,
	// and skipping errs permissive for at most one ticker interval.
	if gs.budgetResetTarget(budget, now) != nil {
		gs.logger.Debug("LocalStore CheckBudget: Budget %s (%s) expired, skipping check", budget.ID, entity)
		return DecisionAllow, nil
	}
	baseline, exists := baselines[budget.ID]
	if !exists {
		baseline = 0
	}
	effectiveMaxLimit := budget.EffectiveMaxLimit()
	gs.logger.Debug("LocalStore CheckBudget: Checking %s budget %s: local=%.4f, remote=%.4f, total=%.4f, limit=%.4f",
		entity, budget.ID, budget.CurrentUsage, baseline, budget.CurrentUsage+baseline, effectiveMaxLimit)
	// Check if current usage (local + remote baseline) exceeds budget limit
	if budget.CurrentUsage+baseline >= effectiveMaxLimit {
		gs.logger.Debug("LocalStore CheckBudget: Budget %s EXCEEDED", budget.ID)
		return DecisionBudgetExceeded, fmt.Errorf("%s budget exceeded: %.4f >= %.4f dollars",
			entity, budget.CurrentUsage+baseline, effectiveMaxLimit)
	}
	return DecisionAllow, nil
}

const modelConfigWildcard = configstoreTables.ModelConfigAllModels

// modelConfigStoreKey builds the in-memory cache key for a model config.
func modelConfigStoreKey(scope, scopeID, modelKey string, provider *string) string {
	base := modelKey
	if provider != nil {
		base = fmt.Sprintf("%s:%s", modelKey, *provider)
	}
	if scope == "" || scope == configstoreTables.ModelConfigScopeGlobal {
		return base
	}
	return fmt.Sprintf("%s:%s:%s", scope, scopeID, base)
}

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

// modelConfigIndexKey is the key a model config is indexed under: its scope, then the model name
// lookups ask for (the catalog base name for a provider-less config, the canonical spelling
// otherwise), then its provider.
func (gs *LocalGovernanceStore) modelConfigIndexKey(mc *registry.ModelConfig) string {
	canonical, base := gs.modelConfigKeys(mc.ModelName, mc.Provider)
	modelKey := base
	if mc.Provider != nil {
		modelKey = canonical
	}
	return modelConfigStoreKey(mc.Scope, mc.ScopeID, modelKey, mc.Provider)
}

// indexModelConfig puts a model config under its key, moving it off the key it had before. Two configs
// whose names fold to one key shadow each other: the one indexed last answers, with a warning, as a
// later write always has.
func (gs *LocalGovernanceStore) indexModelConfig(mc *registry.ModelConfig) {
	key := gs.modelConfigIndexKey(mc)
	if previous, ok := gs.modelConfigKeyOf.Get(mc.ID); ok && previous != key {
		if owner, _ := gs.modelConfigIndex.Get(previous); owner == mc.ID {
			gs.modelConfigIndex.Delete(previous)
		}
	}
	if owner, ok := gs.modelConfigIndex.Get(key); ok && owner != mc.ID {
		shadowedName := ""
		if shadowed, ok := gs.live.Collections.ModelConfigs.Get(owner); ok {
			shadowedName = shadowed.ModelName
		}
		gs.logger.Warn("model config %s (%s) shadows model config %s (%s) under the same key %q", mc.ID, mc.ModelName, owner, shadowedName, key)
	}
	gs.modelConfigIndex.Put(key, mc.ID)
	gs.modelConfigKeyOf.Put(mc.ID, key)
}

// unindexModelConfig removes a model config from the key it was indexed under. A config it shadowed
// does not come back: as before, the key is empty until a config is indexed there again.
func (gs *LocalGovernanceStore) unindexModelConfig(mc *registry.ModelConfig) {
	key, ok := gs.modelConfigKeyOf.Get(mc.ID)
	if !ok {
		key = gs.modelConfigIndexKey(mc)
	}
	if owner, _ := gs.modelConfigIndex.Get(key); owner == mc.ID {
		gs.modelConfigIndex.Delete(key)
	}
	gs.modelConfigKeyOf.Delete(mc.ID)
}

// modelConfigAt returns the model config answering for key, nil when none does.
func (gs *LocalGovernanceStore) modelConfigAt(key string) *registry.ModelConfig {
	id, ok := gs.modelConfigIndex.Get(key)
	if !ok {
		return nil
	}
	mc, _ := gs.live.Collections.ModelConfigs.Get(id)
	return mc
}

// limitIndexKey is what a limit with windows applies to, as lookups ask for it: its owner, the model as
// modelConfigKeys spells it, and the provider, empty for every provider.
type limitIndexKey struct {
	scope, scopeID, model, provider string
}

// limitIndexKeyOf is the key l is indexed under, its model spelled as modelConfigIndexKey spells a model
// config's.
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
// key it had. Of two limits whose models fold to one name, the one indexed last answers, as with
// model configs.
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
// specific first: the ones on the model, on the provider and on everything. The model matches as it does
// for model configs (see collectModelConfigsFor), key aliases included. The records are shared: callers
// never change them.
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

// CollectModelScopedLimits returns the counters of the limits with windows that name the model, over the
// scopes CollectModelScopedGovernanceIDs walks, and of its owner's limits the ones on every model too, as
// that does for model configs: the caller leaves out what the job's create was charged to. A limit on every
// model that counts one of several consumers is left out here: it was charged when the job was created, by
// the consumer that paid for it, which is not for settlement to decide again.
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

// collectModelConfigsFor returns every model config that applies to a request for
// (model, provider) within a single scope, across six tiers (most → least specific),
// deduped by config ID. The model is canonicalised by modelConfigKeys, the same way it
// was when the configs were indexed, so every spelling of a model reaches its limits:
//  1. (canonical model, provider)  exact model on this provider
//  2. (base model, provider)       the model's base alias on this provider
//  3. (canonical model, nil)       exact model on all providers
//  4. (base model, nil)            the model's base alias on all providers
//  5. ("*", provider)              all models on this provider  (provider-level governance)
//  6. ("*", nil)                   all models on all providers
//
// When targets is non-nil (the models a key alias resolves to), tiers 1-4 are repeated for each
// target after the six tiers above, deduped by config ID, so a limit on the aliased model also
// applies to a request that names the alias.
//
// This is the single source of truth for "which model configs apply"; every budget /
// rate-limit check and usage-tracking site iterates it so the wildcard tiers are matched
// consistently everywhere.
func (gs *LocalGovernanceStore) collectModelConfigsFor(ctx context.Context, scope, scopeID, model string, provider *string, targets []string) []*registry.ModelConfig {
	var out []*registry.ModelConfig
	seen := make(map[string]bool)
	add := func(mc *registry.ModelConfig) {
		if mc == nil || seen[mc.ID] {
			return
		}
		seen[mc.ID] = true
		out = append(out, mc)
	}
	gs.eachPlaceFor(model, provider, targets, func(modelKey string, prov *string) {
		add(gs.modelConfigAt(modelConfigStoreKey(scope, scopeID, modelKey, prov)))
	})
	return out
}

// eachPlaceFor calls visit with every (model, provider) a limit on the request may be stored under, in
// the tiers collectModelConfigsFor lists. A place may be visited twice.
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
	// is looked up the same way the name itself was, and the dedupe above keeps a limit reached twice
	// as one.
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

// modelConfigEntityKey builds a stable, unique entity description for a model config
func modelConfigEntityKey(mc *registry.ModelConfig) string {
	name := mc.ModelName
	if name == modelConfigWildcard {
		name = "AllModels"
	}
	key := "Model:" + name
	if mc.Provider != nil {
		key += ":Provider:" + *mc.Provider
	}
	if mc.Scope != "" && mc.Scope != configstoreTables.ModelConfigScopeGlobal {
		key += ":" + mc.Scope + ":" + mc.ScopeID
	}
	return key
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

// budgetResetTarget returns the LastReset value to write when budget is expired,
// or nil when the current window is still open.
//
// The returned value is always a window boundary from TableBudget.WindowStart,
// never the caller's wall clock. That distinction is the whole point: a boundary
// is a pure function of the persisted row, so every node in a cluster writes the
// identical value and the LastReset guards in ResetBudgetAt and in the reset SQL
// collapse duplicate work instead of each node advancing to its own timestamp.
// Stamping now() instead makes LastReset a function of ticker phase, which then
// becomes the origin of that node's next window, so the phase error compounds
// every cycle. LastReset is only ever read here to decide whether to write; it
// never influences what gets written.
//
// A gap of many windows collapses to a single reset at the current boundary
// rather than replaying one reset per elapsed window, and applying the returned
// target makes an immediate re-evaluation return nil, so a target can never be
// perpetually due (issue #4851 class).
// The usage sync reads a budget's window start from LastReset, so keep it equal to the window start.
func (gs *LocalGovernanceStore) budgetResetTarget(budget *configstoreTables.TableBudget, now time.Time) *time.Time {
	if budget == nil || budget.ResetDuration == "" || configstoreTables.IsNeverResetDuration(budget.ResetDuration) {
		return nil
	}
	// Sub-day durations have no calendar boundary; see rateLimitResetTarget.
	// WindowStart applies the same guard, so validation here exists purely to
	// surface a misconfigured duration in the logs.
	if !budget.IsCalendarAligned || !configstoreTables.IsCalendarAlignableDuration(budget.ResetDuration) {
		duration, err := configstoreTables.ParseDuration(budget.ResetDuration)
		if err != nil {
			gs.logger.Error("invalid budget reset duration %s: %v", budget.ResetDuration, err)
			return nil
		}
		if duration <= 0 {
			gs.logger.Error("non-positive budget reset duration %s: budget will not auto-reset", budget.ResetDuration)
			return nil
		}
		// WindowStart anchors a rolling window at CreatedAt, or LastReset when it is unset.
		anchor := budget.CreatedAt
		if anchor.IsZero() {
			anchor = budget.LastReset
		}
		target := budget.WindowStart(now)
		if configstoreTables.RollingResetDue(anchor, budget.LastReset, target, duration) {
			return &target
		}
		return nil
	}
	target := budget.WindowStart(now)
	if target.After(budget.LastReset) {
		return &target
	}
	return nil
}

// resetExpiredBudgetFromSnapshot applies the local side effects for an expired budget snapshot.
// Owner reference refresh is NOT done here; ResetExpiredBudgetsInMemory batches it
// once per sweep so a sweep costs O(owners + resets) instead of O(owners x resets).
func (gs *LocalGovernanceStore) resetExpiredBudgetFromSnapshot(ctx context.Context, budget *configstoreTables.TableBudget, now time.Time) *configstoreTables.TableBudget {
	newLastReset := gs.budgetResetTarget(budget, now)
	if newLastReset == nil {
		return nil
	}
	resetBudget, ok := gs.ResetBudgetAt(ctx, budget.ID, *newLastReset)
	if !ok {
		return nil
	}
	oldUsage := budget.CurrentUsage
	gs.logger.Debug(fmt.Sprintf("Reset budget %s (was %.2f, reset to 0)", resetBudget.ID, oldUsage))
	return resetBudget
}

// ResetBudgetUsageInMemory clears one budget's usage on operator request, without
// moving its reset boundary.
//
// This is the deliberate counterpart to resetExpiredBudgetFromSnapshot above. That
// one is driven by a window closing, so it advances LastReset; this one is driven
// by a person choosing "reset usage", where the window has not closed and the
// boundary must stay exactly where it is. Every persistence path guards LastReset
// forward-only, so a boundary move here would be refused anyway.
//
// Clearing the baseline is not optional. The dump path writes the difference
// between in-memory usage and that baseline, and each gateway instance sharing
// the database contributes CurrentUsage - LastDBUsage to the shared total. Leaving the old
// baseline behind would re-add the spend that was just cleared, or drive the
// contribution negative. Usage, baseline and reset generation change in one swap.
//
// Returns the reset snapshot and true, or (nil, false) when the budget is unknown.
func (gs *LocalGovernanceStore) ResetBudgetUsageInMemory(ctx context.Context, budgetID string) (*configstoreTables.TableBudget, bool) {
	settings, st, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		s.Usage[BudgetSlot] = Count{}
		s.LastDBUsage[BudgetSlot] = Count{}
		s.ResetGen++
		return s, true
	})
	if !ok {
		return nil, false
	}
	reset := budgetView(settings, st)
	gs.logger.Debug(fmt.Sprintf("Reset budget %s usage on operator request (boundary unchanged at %s)", budgetID, reset.LastReset))
	return &reset, true
}

// SetBudgetUsageInMemory installs usage as both the budget's current usage and
// its database baseline, so this node contributes a delta of zero to the
// cluster total. It is the "set" counterpart of ResetBudgetUsageInMemory and
// leaves the reset boundary alone. The reset generation moves too, so a dump
// that snapshotted the old value cannot write it back.
//
// Returns false when the budget is unknown.
func (gs *LocalGovernanceStore) SetBudgetUsageInMemory(ctx context.Context, budgetID string, usage float64) bool {
	_, _, ok := gs.changeBudget(budgetID, func(_ *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		s.Usage[BudgetSlot] = DollarCount(usage)
		s.LastDBUsage[BudgetSlot] = DollarCount(usage)
		s.ResetGen++
		return s, true
	})
	return ok
}

// SetRateLimitUsageInMemory installs token and request usage as both the rate
// limit's current counters and their database baselines, leaving the window
// boundaries alone. A negative argument leaves that counter untouched, which
// lets a caller rebuild one dimension of a limit that only configures one.
//
// Returns false when the rate limit is unknown.
func (gs *LocalGovernanceStore) SetRateLimitUsageInMemory(ctx context.Context, rateLimitID string, tokens, requests int64) bool {
	_, _, ok := gs.changeRateLimit(rateLimitID, func(_ *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		if tokens >= 0 {
			s.Usage[TokenSlot] = WholeCount(tokens)
			s.LastDBUsage[TokenSlot] = WholeCount(tokens)
		}
		if requests >= 0 {
			s.Usage[RequestSlot] = WholeCount(requests)
			s.LastDBUsage[RequestSlot] = WholeCount(requests)
		}
		return s, true
	})
	return ok
}

// AdoptCalendarAlignmentInMemory re-anchors a budget onto the calendar grid when
// its owner has just switched alignment on, and reports whether it moved.
//
// Called on the false-to-true transition only. Without it the switch is
// destructive: budgetResetTarget resets whenever WindowStart(now) is after
// LastReset, so a window that opened before the current boundary is instantly due
// and the next sweep clears its usage. See TableBudget.AdoptCalendarAlignment.
//
// The usage carried into the swap is the one observed inside the compare-and-swap
// loop, not a value read beforehand: a request bumping this budget between a read
// and the write would otherwise have its spend dropped. No reset generation is
// moved here - nothing was reset, so an in-flight dump's rows are still accurate.
func (gs *LocalGovernanceStore) AdoptCalendarAlignmentInMemory(ctx context.Context, budgetID string, now time.Time) bool {
	_, st, ok := gs.changeBudget(budgetID, func(settings *configstoreTables.TableBudget, s LimitState) (LimitState, bool) {
		view := budgetView(settings, &s)
		// The owner's flag has already been applied upstream; it is stamped on the
		// view as well so adoption never declines its own work.
		view.IsCalendarAligned = true
		if !view.AdoptCalendarAlignment(now) {
			return s, false
		}
		s.setLastReset(BudgetSlot, view.LastReset)
		return s, true
	})
	if !ok {
		return false
	}
	gs.logger.Debug(fmt.Sprintf("Adopted budget %s onto its calendar boundary %s (usage %.2f preserved)",
		budgetID, st.lastResetAt(BudgetSlot), st.Usage[BudgetSlot].Dollars()))
	return true
}

// AdoptRateLimitCalendarAlignmentInMemory is the rate-limit counterpart, applying
// the same switch-over rule to the token and request counters independently.
func (gs *LocalGovernanceStore) AdoptRateLimitCalendarAlignmentInMemory(ctx context.Context, rateLimitID string, now time.Time) bool {
	_, st, ok := gs.changeRateLimit(rateLimitID, func(settings *configstoreTables.TableRateLimit, s LimitState) (LimitState, bool) {
		view := rateLimitView(settings, &s)
		view.IsCalendarAligned = true
		if !view.AdoptCalendarAlignment(now) {
			return s, false
		}
		s.setLastReset(TokenSlot, view.TokenLastReset)
		s.setLastReset(RequestSlot, view.RequestLastReset)
		return s, true
	})
	if !ok {
		return false
	}
	gs.logger.Debug(fmt.Sprintf("Adopted rate limit %s onto its calendar boundaries (token %s, request %s)",
		rateLimitID, st.lastResetAt(TokenSlot), st.lastResetAt(RequestSlot)))
	return true
}

// ResetExpiredBudgetsInMemory checks and resets budgets that have exceeded their reset duration.
// With no budgetIDs it scans every budget; with IDs it only checks those budgets.
func (gs *LocalGovernanceStore) ResetExpiredBudgetsInMemory(ctx context.Context, refreshReferences bool, budgetIDs ...string) []*configstoreTables.TableBudget {
	_ = refreshReferences
	now := time.Now()
	var resetBudgets []*configstoreTables.TableBudget
	resetOne := func(id string, st *LimitState) {
		settings, ok := gs.budgetSettings(id)
		if !ok {
			return
		}
		budget := budgetView(settings, st)
		if resetBudget := gs.resetExpiredBudgetFromSnapshot(ctx, &budget, now); resetBudget != nil {
			resetBudgets = append(resetBudgets, resetBudget)
		}
	}
	if len(budgetIDs) == 0 {
		gs.budgetUsage.Range(func(id string, st *LimitState) bool {
			resetOne(id, st)
			return true
		})
	} else {
		for _, budgetID := range budgetIDs {
			if st, ok := gs.budgetUsage.Get(budgetID); ok {
				resetOne(budgetID, st)
			}
		}
	}
	if len(resetBudgets) > 0 {
		if onBudgetsReset := gs.getBudgetsResetHook(); onBudgetsReset != nil {
			onBudgetsReset(resetBudgets)
		}
	}
	return resetBudgets
}

// rateLimitResetTarget returns the LastReset value to write when a rate-limit counter is expired.
// Calendar alignment only applies to durations with a calendar boundary (d/w/M/Q/Y);
// sub-day durations fall back to rolling-window semantics even when the owner is
// calendar-aligned, mirroring the handler-side snap logic. Without this guard
// GetCalendarPeriodStart returns now for sub-day durations, making the reset
// target perpetually due and spinning BumpRateLimitUsage forever (issue #4851).
//
// Rate limits carry no quarter definition - quarters are configured per budget -
// so the quarter start is not applicable here and plain calendar quarters apply.
// The returned value is a window boundary anchored on the rate limit's
// CreatedAt, never the caller's wall clock, so every cluster node computes the
// same instant from the same persisted row. See budgetResetTarget for why that
// matters; the two must stay in step because a rate limit and a budget on the
// same owner are expected to roll over together.
// The usage sync reads each window start from TokenLastReset and RequestLastReset, so keep them exact.
func (gs *LocalGovernanceStore) rateLimitResetTarget(resetDuration *string, calendarAligned bool, anchor, lastReset time.Time, now time.Time) *time.Time {
	target, due := gs.rateLimitResetDue(resetDuration, calendarAligned, anchor, lastReset, now, true)
	if !due {
		return nil
	}
	return &target
}

// rateLimitResetDue is rateLimitResetTarget returning the target by value, so
// checkRateLimit can ask whether a window has closed on every request without
// a heap allocation for the pointer. logInvalid reports an invalid or
// non-positive duration; checkRateLimit passes false so a misconfigured limit
// is not logged on every request it checks.
func (gs *LocalGovernanceStore) rateLimitResetDue(resetDuration *string, calendarAligned bool, anchor, lastReset time.Time, now time.Time, logInvalid bool) (time.Time, bool) {
	if resetDuration == nil || configstoreTables.IsNeverResetDuration(*resetDuration) {
		return time.Time{}, false
	}
	if calendarAligned && configstoreTables.IsCalendarAlignableDuration(*resetDuration) {
		period := configstoreTables.GetCalendarPeriodStart(*resetDuration, now, configstoreTables.QuarterStartNotApplicable)
		if period.After(lastReset) {
			return period, true
		}
		return time.Time{}, false
	}
	duration, err := configstoreTables.ParseDuration(*resetDuration)
	if err != nil {
		if logInvalid {
			gs.logger.Error("invalid rate limit reset duration %s: %v", *resetDuration, err)
		}
		return time.Time{}, false
	}
	// A non-positive duration would be perpetually due, spinning BumpRateLimitUsage
	// forever (issue #4851 class); treat it as invalid, same as unparseable.
	if duration <= 0 {
		if logInvalid {
			gs.logger.Error("non-positive rate limit reset duration %s: counter will not auto-reset", *resetDuration)
		}
		return time.Time{}, false
	}
	if anchor.IsZero() {
		anchor = lastReset
	}
	target := configstoreTables.RollingWindowStart(anchor, duration, now)
	if configstoreTables.RollingResetDue(anchor, lastReset, target, duration) {
		return target, true
	}
	return time.Time{}, false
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

// rateLimitResetTargets returns reset targets for the token and request counters.
// Both dimensions share the rate limit's CreatedAt as their lattice anchor, so
// they stay phase-locked to each other as well as across nodes.
func (gs *LocalGovernanceStore) rateLimitResetTargets(rateLimit *configstoreTables.TableRateLimit, now time.Time) (*time.Time, *time.Time) {
	if rateLimit == nil {
		return nil, nil
	}
	calendarAligned := rateLimit.IsCalendarAligned
	anchor := rateLimit.CreatedAt
	return gs.rateLimitResetTarget(rateLimit.TokenResetDuration, calendarAligned, anchor, rateLimit.TokenLastReset, now),
		gs.rateLimitResetTarget(rateLimit.RequestResetDuration, calendarAligned, anchor, rateLimit.RequestLastReset, now)
}

// resetExpiredRateLimitFromSnapshot applies the local side effects for an expired rate-limit snapshot.
// Owner reference refresh is NOT done here; ResetExpiredRateLimitsInMemory batches it
// once per sweep so a sweep costs O(owners + resets) instead of O(owners x resets).
func (gs *LocalGovernanceStore) resetExpiredRateLimitFromSnapshot(ctx context.Context, rateLimit *configstoreTables.TableRateLimit, now time.Time) *RateLimitReset {
	tokenNewLastReset, requestNewLastReset := gs.rateLimitResetTargets(rateLimit, now)
	if tokenNewLastReset == nil && requestNewLastReset == nil {
		return nil
	}
	resetRateLimit, ok := gs.ResetRateLimitAt(ctx, rateLimit.ID, tokenNewLastReset, requestNewLastReset)
	if !ok {
		return nil
	}
	return resetRateLimit
}

// ResetExpiredRateLimitsInMemory performs reset of expired rate limits for both provider-level and VK-level.
// With no rateLimitIDs it scans every rate limit; with IDs it only checks those rate limits.
func (gs *LocalGovernanceStore) ResetExpiredRateLimitsInMemory(ctx context.Context, refreshReferences bool, rateLimitIDs ...string) []*RateLimitReset {
	_ = refreshReferences
	now := time.Now()
	var resetRateLimits []*RateLimitReset
	resetOne := func(id string, st *LimitState) {
		settings, ok := gs.rateLimitSettings(id)
		if !ok {
			return
		}
		rateLimit := rateLimitView(settings, st)
		if resetRateLimit := gs.resetExpiredRateLimitFromSnapshot(ctx, &rateLimit, now); resetRateLimit != nil {
			resetRateLimits = append(resetRateLimits, resetRateLimit)
		}
	}
	if len(rateLimitIDs) == 0 {
		gs.rateLimitUsage.Range(func(id string, st *LimitState) bool {
			resetOne(id, st)
			return true
		})
	} else {
		for _, rateLimitID := range rateLimitIDs {
			if st, ok := gs.rateLimitUsage.Get(rateLimitID); ok {
				resetOne(rateLimitID, st)
			}
		}
	}
	if len(resetRateLimits) > 0 {
		if onRateLimitsReset := gs.getRateLimitsResetHook(); onRateLimitsReset != nil {
			snapshots := make([]*configstoreTables.TableRateLimit, 0, len(resetRateLimits))
			for _, reset := range resetRateLimits {
				snapshots = append(snapshots, reset.TableRateLimit)
			}
			onRateLimitsReset(snapshots)
		}
	}
	return resetRateLimits
}

// ResetExpiredBudgets checks and resets budgets that have exceeded their reset duration in database
func (gs *LocalGovernanceStore) ResetExpiredBudgets(ctx context.Context, resetBudgets []*configstoreTables.TableBudget) error {
	// Persist to database if any resets occurred using direct UPDATE to avoid
	// overwriting config fields. Both statements share the strict "<" guard so a
	// snapshot that lost the override race cannot advance last_reset on its own.
	if gs.configStore == nil {
		return nil
	}
	rows := make([]budgetDumpRow, 0, len(resetBudgets))
	for _, budget := range resetBudgets {
		if budget == nil {
			continue
		}
		rows = append(rows, budgetDumpRow{
			ID:                      budget.ID,
			CurrentUsage:            budget.CurrentUsage,
			LastReset:               budget.LastReset,
			UsageResetEpoch:         budget.UsageResetEpoch,
			OverrideAmount:          budget.OverrideAmount,
			OverrideMode:            budget.OverrideMode,
			OverrideCyclesRemaining: budget.OverrideCyclesRemaining,
			OverrideCyclesTotal:     budget.OverrideCyclesTotal,
			OverrideAnchorReset:     budget.OverrideAnchorReset,
		})
	}
	// Stable ID order keeps concurrent writers taking row locks in the same
	// sequence, which is what keeps them deadlock-free rather than merely lucky.
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })

	// Chunked so row locks are released between batches instead of being held
	// for every reset row at once, and so each batch costs one round trip
	// rather than two per row. A batch that fails leaves earlier batches
	// committed, which is safe: every write is guarded and monotonic, so the
	// next sweep re-applies whatever did not land.
	for start := 0; start < len(rows); start += dumpBatchSize {
		end := min(start+dumpBatchSize, len(rows))
		if err := gs.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			return gs.writeBudgetBatch(ctx, tx, rows[start:end], "<")
		}); err != nil {
			return fmt.Errorf("failed to persist budget resets to database: %w", err)
		}
	}

	return nil
}

// ResetExpiredRateLimits performs background reset of expired rate limits for both provider-level and VK-level in database
func (gs *LocalGovernanceStore) ResetExpiredRateLimits(ctx context.Context, resetRateLimits []*RateLimitReset) error {
	if gs.configStore == nil {
		return nil
	}
	// Calendar adoption can advance a boundary without clearing usage.
	// Only persist dimensions the in-memory reset actually cleared.
	var tokenRows, requestRows []rateLimitBoundaryRow
	for _, rateLimit := range resetRateLimits {
		if rateLimit == nil {
			continue
		}
		if rateLimit.tokenReset {
			tokenRows = append(tokenRows, rateLimitBoundaryRow{ID: rateLimit.ID, Boundary: rateLimit.TokenLastReset, UsageResetEpoch: rateLimit.TokenUsageResetEpoch})
		}
		if rateLimit.requestReset {
			requestRows = append(requestRows, rateLimitBoundaryRow{ID: rateLimit.ID, Boundary: rateLimit.RequestLastReset, UsageResetEpoch: rateLimit.RequestUsageResetEpoch})
		}
	}
	// Stable ID order within each dimension, and a fixed dimension order, so
	// concurrent writers acquire row locks in the same sequence.
	sort.Slice(tokenRows, func(i, j int) bool { return tokenRows[i].ID < tokenRows[j].ID })
	sort.Slice(requestRows, func(i, j int) bool { return requestRows[i].ID < requestRows[j].ID })

	dimensions := []struct {
		usageColumn    string
		boundaryColumn string
		rows           []rateLimitBoundaryRow
	}{
		{"token_current_usage", "token_last_reset", tokenRows},
		{"request_current_usage", "request_last_reset", requestRows},
	}
	for _, dimension := range dimensions {
		for start := 0; start < len(dimension.rows); start += dumpBatchSize {
			end := min(start+dumpBatchSize, len(dimension.rows))
			batch := dimension.rows[start:end]
			if err := gs.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
				return gs.resetRateLimitDimensionBatch(ctx, tx, dimension.usageColumn, dimension.boundaryColumn, batch)
			}); err != nil {
				return fmt.Errorf("failed to persist rate limit resets to database: %w", err)
			}
		}
	}
	return nil
}

// dumpBatchSize bounds both how many rows one batched UPDATE folds together and
// how many rows a single dump transaction covers.
//
// The dump used to issue one statement per row inside one transaction spanning
// the whole table. That cost a network round trip per row, which is invisible
// against a local database and ruinous when the leader and the database sit in
// different regions, and it held every row lock until the sweep committed, so an
// interactive virtual key save could block for the length of the entire sweep.
// Batching collapses the round trips; chunking bounds how long any row stays
// locked.
const dumpBatchSize = 500

// rateLimitDumpRow is one rate limit's persisted counter state for a dump write.
type rateLimitDumpRow struct {
	TokenUsageResetEpoch   int64
	RequestUsageResetEpoch int64
	ID                     string
	TokenCurrentUsage      int64
	TokenLastReset         time.Time
	RequestCurrentUsage    int64
	RequestLastReset       time.Time
}

// budgetDumpRow is one budget's persisted usage and override state for a dump write.
type budgetDumpRow struct {
	UsageResetEpoch         int64
	ID                      string
	CurrentUsage            float64
	LastReset               time.Time
	OverrideAmount          float64
	OverrideMode            configstoreTables.BudgetOverrideMode
	OverrideCyclesRemaining int
	OverrideCyclesTotal     int
	OverrideAnchorReset     *time.Time
}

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

// supportsBatchedDump reports whether the dialect supports the
// UPDATE ... FROM (VALUES ...) form the batched writes use. Only PostgreSQL
// does here; every other dialect takes the per-row fallback.
func supportsBatchedDump(tx *gorm.DB) bool {
	return tx.Dialector.Name() == "postgres"
}

// dumpValues renders rows as the body of a VALUES list, one tuple per row, with its args.
func dumpValues[T any](rows []T, tuple string, args func(T) []any) (string, []any) {
	var sb strings.Builder
	out := make([]any, 0, len(rows)*strings.Count(tuple, "?"))
	for i, row := range rows {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(tuple)
		out = append(out, args(row)...)
	}
	return sb.String(), out
}

// lockChangedDumpRows locks, in byte order of id and FOR NO KEY UPDATE, the rows of a batch that
// currently match changed, the batch UPDATE's condition over t (the row) and v (the batch values, with
// the given columns). The startup config sync locks in the same order, so the common case cannot deadlock
// with it, idle rows stay unlocked and FK checks on them are not blocked. Callers still run their UPDATE
// over the whole batch with its own filter, so a row that changed after the lock is written as before
// (the final dump at shutdown must not leave stale usage); only that row is locked out of id order, and a
// deadlock there is retryable: the dump retries next tick and the sync retries.
func lockChangedDumpRows[T any](ctx context.Context, tx *gorm.DB, table string, batch []T, id func(T) string, tuple, columns string, args func(T) []any, changed string) error {
	if tx.DryRun {
		// A dry run executes nothing, so there is nothing to lock.
		return nil
	}
	byID := make(map[string]T, len(batch))
	ids := make([]string, 0, len(batch))
	for _, row := range batch {
		byID[id(row)] = row
		ids = append(ids, id(row))
	}
	_, err := configstore.LockRowsInIDOrder(ctx, tx, table, ids, configstore.LockForNoKeyUpdate, func(chunk []string) (string, []any) {
		rows := make([]T, 0, len(chunk))
		for _, rowID := range chunk {
			rows = append(rows, byID[rowID])
		}
		values, valueArgs := dumpValues(rows, tuple, args)
		return "EXISTS (SELECT 1 FROM (VALUES " + values + ") AS v(" + columns + ") WHERE v.id = t.id AND (" + changed + "))", valueArgs
	})
	return err
}

// rateLimitDumpChanged matches a rate limit when some counter the dump may write would change: an UPDATE
// that matches writes a new row version even when nothing changes, and every dump sends every row. The
// last_reset and epoch bounds keep a counter captured in an older window, or before newer reset
// evidence, here or on another node, from rolling a persisted reset back.
const rateLimitDumpChanged = "(t.token_last_reset <= v.tlr AND t.token_usage_reset_epoch <= v.tue" +
	" AND (t.token_current_usage, t.token_last_reset, t.token_usage_reset_epoch) IS DISTINCT FROM (v.tcu, v.tlr, v.tue))" +
	" OR (t.request_last_reset <= v.rlr AND t.request_usage_reset_epoch <= v.rue" +
	" AND (t.request_current_usage, t.request_last_reset, t.request_usage_reset_epoch) IS DISTINCT FROM (v.rcu, v.rlr, v.rue))"

const (
	rateLimitDumpTuple   = "(?::varchar,?::bigint,?::timestamptz,?::bigint,?::timestamptz,?::bigint,?::bigint)"
	rateLimitDumpColumns = "id, tcu, tlr, rcu, rlr, tue, rue"
)

// rateLimitDumpArgs is the VALUES row of one rate limit, in rateLimitDumpColumns order.
func rateLimitDumpArgs(row rateLimitDumpRow) []any {
	return []any{row.ID, row.TokenCurrentUsage, row.TokenLastReset, row.RequestCurrentUsage, row.RequestLastReset,
		row.TokenUsageResetEpoch, row.RequestUsageResetEpoch}
}

// dumpRateLimitBatch persists one batch of rate-limit counters, as a single
// multi-row statement on PostgreSQL and as per-row updates elsewhere.
func (gs *LocalGovernanceStore) dumpRateLimitBatch(ctx context.Context, tx *gorm.DB, batch []rateLimitDumpRow) error {
	if !supportsBatchedDump(tx) {
		for _, row := range batch {
			updates := make(map[string]interface{}, 6)
			var guards [2]clause.Expression
			for i, dimension := range []struct {
				prefix   string
				usage    int64
				boundary time.Time
				epoch    int64
			}{
				{"token", row.TokenCurrentUsage, row.TokenLastReset, row.TokenUsageResetEpoch},
				{"request", row.RequestCurrentUsage, row.RequestLastReset, row.RequestUsageResetEpoch},
			} {
				// SQLite stores time values with their original offsets. Compare instants.
				guard := "julianday(" + dimension.prefix + "_last_reset) <= julianday(?) AND " + dimension.prefix + "_usage_reset_epoch <= ?"
				guards[i] = gorm.Expr(guard, dimension.boundary, dimension.epoch)
				for column, value := range map[string]interface{}{
					dimension.prefix + "_current_usage":     dimension.usage,
					dimension.prefix + "_last_reset":        dimension.boundary,
					dimension.prefix + "_usage_reset_epoch": dimension.epoch,
				} {
					updates[column] = gorm.Expr("CASE WHEN "+guard+" THEN ? ELSE "+column+" END", dimension.boundary, dimension.epoch, value)
				}
			}
			if err := tx.WithContext(ctx).Session(&gorm.Session{SkipHooks: true}).Model(&configstoreTables.TableRateLimit{}).
				Where("id = ?", row.ID).Where(clause.Or(guards[:]...)).Updates(updates).Error; err != nil {
				return fmt.Errorf("failed to dump rate limit %s: %w", row.ID, err)
			}
		}
		return nil
	}
	table := configstoreTables.TableRateLimit{}.TableName()
	if err := lockChangedDumpRows(ctx, tx, table, batch, func(row rateLimitDumpRow) string { return row.ID },
		rateLimitDumpTuple, rateLimitDumpColumns, rateLimitDumpArgs, rateLimitDumpChanged); err != nil {
		return err
	}
	values, args := dumpValues(batch, rateLimitDumpTuple, rateLimitDumpArgs)
	var statement strings.Builder
	statement.WriteString("UPDATE " + table + " AS t SET ")
	for index, dimension := range []struct{ prefix, usage, boundary, epoch string }{
		{"token", "tcu", "tlr", "tue"}, {"request", "rcu", "rlr", "rue"},
	} {
		if index > 0 {
			statement.WriteString(", ")
		}
		guard := "t." + dimension.prefix + "_last_reset <= v." + dimension.boundary + " AND t." + dimension.prefix + "_usage_reset_epoch <= v." + dimension.epoch
		for columnIndex, column := range []struct{ suffix, value string }{
			{"current_usage", dimension.usage}, {"last_reset", dimension.boundary}, {"usage_reset_epoch", dimension.epoch},
		} {
			if columnIndex > 0 {
				statement.WriteString(", ")
			}
			name := dimension.prefix + "_" + column.suffix
			statement.WriteString(name + " = CASE WHEN " + guard + " THEN v." + column.value + " ELSE t." + name + " END")
		}
	}
	statement.WriteString(" FROM (VALUES " + values + ") AS v(" + rateLimitDumpColumns + ") WHERE t.id = v.id AND (" + rateLimitDumpChanged + ")")
	if err := tx.WithContext(ctx).Exec(statement.String(), args...).Error; err != nil {
		return fmt.Errorf("failed to dump %d rate limits: %w", len(batch), err)
	}
	return nil
}

// writeBudgetBatch persists one batch of budget override state and usage counters.
//
// The override write runs first and is guarded on a strictly older last_reset,
// exactly as the per-row path was: it must only fire when this node performed a
// reset the database has not seen. The usage write advances last_reset and so
// would close that guard if it ran first.
//
// usageGuard is the comparison the usage write comes under and differs by
// caller. The dump passes "<=" because in steady state the persisted boundary
// equals the in-memory one, and "<" would match zero rows so usage would never
// persist at all. The reset path passes "<" so that its two statements share one
// guard: a snapshot that lost the override race must not advance last_reset on
// its own, which is exactly the split that lets a window's override cycle go
// unspent.
func (gs *LocalGovernanceStore) writeBudgetBatch(ctx context.Context, tx *gorm.DB, batch []budgetDumpRow, usageGuard string) error {
	if !supportsBatchedDump(tx) {
		for _, row := range batch {
			if err := tx.WithContext(ctx).
				Session(&gorm.Session{SkipHooks: true}).
				Model(&configstoreTables.TableBudget{}).
				Where("id = ? AND julianday(last_reset) < julianday(?) AND usage_reset_epoch <= ?", row.ID, row.LastReset, row.UsageResetEpoch).
				Updates(map[string]interface{}{
					"override_amount":           row.OverrideAmount,
					"override_mode":             row.OverrideMode,
					"override_cycles_remaining": row.OverrideCyclesRemaining,
					"override_cycles_total":     row.OverrideCyclesTotal,
					"override_anchor_reset":     row.OverrideAnchorReset,
				}).Error; err != nil {
				return fmt.Errorf("failed to update budget override lifecycle %s: %w", row.ID, err)
			}
			if err := tx.WithContext(ctx).
				Session(&gorm.Session{SkipHooks: true}).
				Model(&configstoreTables.TableBudget{}).
				Where("id = ? AND julianday(last_reset) "+usageGuard+" julianday(?) AND usage_reset_epoch <= ?", row.ID, row.LastReset, row.UsageResetEpoch).
				Updates(map[string]interface{}{
					"current_usage":     row.CurrentUsage,
					"last_reset":        row.LastReset,
					"usage_reset_epoch": row.UsageResetEpoch,
				}).Error; err != nil {
				return fmt.Errorf("failed to update budget %s: %w", row.ID, err)
			}
		}
		return nil
	}

	table := configstoreTables.TableBudget{}.TableName()
	// The override write needs a strictly older last_reset; IS DISTINCT FROM keeps an unchanged row from
	// getting a new row version. Both writes also need reset evidence no newer than the row's.
	overrideChanged := "t.last_reset < v.lr AND t.usage_reset_epoch <= v.ure AND (t.override_amount, t.override_mode," +
		" t.override_cycles_remaining, t.override_cycles_total, t.override_anchor_reset) IS DISTINCT FROM (v.oa, v.om, v.ocr, v.oct, v.oar)"
	usageChanged := "t.last_reset " + usageGuard + " v.lr AND t.usage_reset_epoch <= v.ure" +
		" AND (t.current_usage, t.last_reset, t.usage_reset_epoch) IS DISTINCT FROM (v.cu, v.lr, v.ure)"
	const tuple = "(?::varchar,?::double precision,?::timestamptz,?::bigint,?::double precision,?::varchar,?::integer,?::integer,?::timestamptz)"
	const columns = "id, cu, lr, ure, oa, om, ocr, oct, oar"
	args := func(row budgetDumpRow) []any {
		return []any{row.ID, row.CurrentUsage, row.LastReset, row.UsageResetEpoch, row.OverrideAmount, string(row.OverrideMode),
			row.OverrideCyclesRemaining, row.OverrideCyclesTotal, row.OverrideAnchorReset}
	}
	if err := lockChangedDumpRows(ctx, tx, table, batch, func(row budgetDumpRow) string { return row.ID },
		tuple, columns, args, "("+overrideChanged+") OR ("+usageChanged+")"); err != nil {
		return err
	}
	values, valueArgs := dumpValues(batch, tuple, args)

	if err := tx.WithContext(ctx).Exec("UPDATE "+table+" AS t SET "+
		"override_amount = v.oa, override_mode = v.om, override_cycles_remaining = v.ocr, "+
		"override_cycles_total = v.oct, override_anchor_reset = v.oar "+
		"FROM (VALUES "+values+") AS v("+columns+") WHERE t.id = v.id AND "+overrideChanged, valueArgs...).Error; err != nil {
		return fmt.Errorf("failed to update budget override lifecycle for %d budgets: %w", len(batch), err)
	}
	if err := tx.WithContext(ctx).Exec("UPDATE "+table+" AS t SET current_usage = v.cu, last_reset = v.lr, usage_reset_epoch = v.ure "+
		"FROM (VALUES "+values+") AS v("+columns+") WHERE t.id = v.id AND "+usageChanged, valueArgs...).Error; err != nil {
		return fmt.Errorf("failed to update %d budgets: %w", len(batch), err)
	}
	return nil
}

// rateLimitBoundaryRow is one rate limit's new boundary for a single counter
// dimension. Token and request counters expire independently, so a reset batch
// is built per dimension rather than per row.
type rateLimitBoundaryRow struct {
	UsageResetEpoch int64
	ID              string
	Boundary        time.Time
}

// resetRateLimitDimensionBatch zeroes one counter dimension for a batch of rate
// limits and advances its boundary column.
//
// A strict boundary guard protects usage already dumped for this window or a
// newer window. The epoch guard protects newer reset evidence. Current usage
// cannot identify a reset because traffic may already have bumped the counter.
func (gs *LocalGovernanceStore) resetRateLimitDimensionBatch(ctx context.Context, tx *gorm.DB, usageColumn, boundaryColumn string, batch []rateLimitBoundaryRow) error {
	epochColumn := strings.TrimSuffix(usageColumn, "current_usage") + "usage_reset_epoch"
	if len(batch) == 0 {
		return nil
	}
	if !supportsBatchedDump(tx) {
		for _, row := range batch {
			if err := tx.WithContext(ctx).
				Session(&gorm.Session{SkipHooks: true}).
				Model(&configstoreTables.TableRateLimit{}).
				Where("id = ? AND julianday("+boundaryColumn+") < julianday(?) AND "+epochColumn+" <= ?", row.ID, row.Boundary, row.UsageResetEpoch).
				Updates(map[string]interface{}{
					usageColumn:    0,
					boundaryColumn: row.Boundary,
					epochColumn:    row.UsageResetEpoch,
				}).Error; err != nil {
				return fmt.Errorf("failed to reset rate limit %s %s: %w", row.ID, boundaryColumn, err)
			}
		}
		return nil
	}

	table := configstoreTables.TableRateLimit{}.TableName()
	const tuple = "(?::varchar,?::timestamptz,?::bigint)"
	changed := "t." + boundaryColumn + " < v.b AND t." + epochColumn + " <= v.e"
	args := func(row rateLimitBoundaryRow) []any { return []any{row.ID, row.Boundary, row.UsageResetEpoch} }
	if err := lockChangedDumpRows(ctx, tx, table, batch, func(row rateLimitBoundaryRow) string { return row.ID },
		tuple, "id, b, e", args, changed); err != nil {
		return err
	}
	values, valueArgs := dumpValues(batch, tuple, args)
	if err := tx.WithContext(ctx).Exec("UPDATE "+table+" AS t SET "+usageColumn+" = 0, "+boundaryColumn+" = v.b, "+epochColumn+" = v.e "+
		"FROM (VALUES "+values+") AS v(id, b, e) WHERE t.id = v.id AND "+changed, valueArgs...).Error; err != nil {
		return fmt.Errorf("failed to reset %s for %d rate limits: %w", boundaryColumn, len(batch), err)
	}
	return nil
}

// GetRateLimitDumper captures rate-limit counters plus the supplied baselines and returns
// their database writer. Callers can release accounting locks before invoking
// the writer; capture itself does not perform database I/O.
func (gs *LocalGovernanceStore) GetRateLimitDumper(ctx context.Context, tokenBaselines map[string]int64, requestBaselines map[string]int64) func(context.Context) error {
	if gs.configStore == nil {
		return func(context.Context) error { return nil }
	}
	// This is to prevent nil pointer dereference
	if tokenBaselines == nil {
		tokenBaselines = map[string]int64{}
	}
	if requestBaselines == nil {
		requestBaselines = map[string]int64{}
	}
	// Range over ALL rate limits in memory (mirrors GetBudgetDumper pattern).
	// This covers rate limits from every source: virtual keys, model configs,
	// providers, teams, customers, AND access profiles — whose IDs were
	// previously missing, causing AP rate-limit usage to never reach the DB.
	var rateLimitUpdates []rateLimitDumpRow
	gs.rateLimitUsage.Range(func(id string, st *LimitState) bool {
		settings, ok := gs.rateLimitSettings(id)
		if !ok {
			return true
		}
		rateLimit := rateLimitView(settings, st)
		update := rateLimitDumpRow{
			ID:                     rateLimit.ID,
			TokenCurrentUsage:      rateLimit.TokenCurrentUsage,
			TokenLastReset:         rateLimit.TokenLastReset,
			TokenUsageResetEpoch:   rateLimit.TokenUsageResetEpoch,
			RequestUsageResetEpoch: rateLimit.RequestUsageResetEpoch,
			RequestCurrentUsage:    rateLimit.RequestCurrentUsage,
			RequestLastReset:       rateLimit.RequestLastReset,
		}
		if tokenBaseline, exists := tokenBaselines[rateLimit.ID]; exists {
			update.TokenCurrentUsage += tokenBaseline
		}
		if requestBaseline, exists := requestBaselines[rateLimit.ID]; exists {
			update.RequestCurrentUsage += requestBaseline
		}
		rateLimitUpdates = append(rateLimitUpdates, update)
		return true
	})
	sort.Slice(rateLimitUpdates, func(i, j int) bool {
		return rateLimitUpdates[i].ID < rateLimitUpdates[j].ID
	})
	return func(ctx context.Context) error {
		return gs.writeRateLimitRows(ctx, rateLimitUpdates)
	}
}

// writeRateLimitRows persists the captured rate-limit counters.
func (gs *LocalGovernanceStore) writeRateLimitRows(ctx context.Context, rateLimitUpdates []rateLimitDumpRow) error {
	// Save all updated rate limits to database using direct UPDATE to avoid overwriting config fields.
	// Written in batches so row locks are released between chunks rather than
	// held for the whole sweep, and so each chunk costs one round trip instead
	// of one per row.
	for start := 0; start < len(rateLimitUpdates); start += dumpBatchSize {
		end := min(start+dumpBatchSize, len(rateLimitUpdates))
		batch := rateLimitUpdates[start:end]
		if err := gs.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			return gs.dumpRateLimitBatch(ctx, tx, batch)
		}); err != nil {
			if isDumpDeadlock(err) {
				// Another node wrote these rows first. Our usage is still in
				// memory and in the gossip baselines, so skip this chunk and let
				// the next cycle persist it.
				gs.logger.Debug("Rate limit dump chunk encountered deadlock (another node is updating) - will retry next cycle")
				continue
			}
			return fmt.Errorf("failed to dump rate limits to database: %w", err)
		}
	}
	return nil
}

// dumpBudgetGeneration includes operator resets, which preserve LastReset.
type dumpBudgetGeneration struct {
	reset    uint64
	boundary time.Time
	epoch    int64
}

// dumpRateGeneration tracks independently advancing token and request windows.
type dumpRateGeneration struct {
	tokens       time.Time
	requests     time.Time
	tokenEpoch   int64
	requestEpoch int64
}

// PermitGeneration counts changes to the providers, MCP clients and virtual MCPs a permit view reads.
// A view a build derives from those records the same way is stale once the count moves, so it can
// key its own views to this count instead of following the records itself.
func (gs *LocalGovernanceStore) PermitGeneration() uint64 {
	return gs.permitGen.Load()
}

// CaptureDumpResetGeneration returns a check for resets or calendar adoption
// since capture. Call it before reading remote baselines and check it after
// capturing local dump rows. Each limit's state is one immutable value, so one
// read of it gives a consistent reset view without any lock, and no read spans a
// scan, sort, or database operation. Ordinary charges do not invalidate the
// capture. Reset and adoption boundaries advance monotonically.
func (gs *LocalGovernanceStore) CaptureDumpResetGeneration() func() bool {
	budgets := make(map[string]dumpBudgetGeneration)
	gs.budgetUsage.Range(func(id string, _ *LimitState) bool {
		if generation, ok := gs.dumpBudgetGeneration(id); ok {
			budgets[id] = generation
		}
		return true
	})
	rateLimitDeletions := gs.rateLimitDeletions.Load()
	rates := make(map[string]dumpRateGeneration)
	gs.rateLimitUsage.Range(func(id string, _ *LimitState) bool {
		if generation, ok := gs.dumpRateGeneration(id); ok {
			rates[id] = generation
		}
		return true
	})
	return func() bool {
		for id, before := range budgets {
			if after, ok := gs.dumpBudgetGeneration(id); !ok || before != after {
				return false
			}
		}
		for id, before := range rates {
			if after, ok := gs.dumpRateGeneration(id); !ok || before != after {
				return false
			}
		}
		return rateLimitDeletions == gs.rateLimitDeletions.Load()
	}
}

// dumpBudgetGeneration reads a held budget's reset generation and boundary from one state, so
// both belong to the same moment.
func (gs *LocalGovernanceStore) dumpBudgetGeneration(id string) (dumpBudgetGeneration, bool) {
	_, st, ok := gs.budgetAt(id)
	if !ok {
		return dumpBudgetGeneration{}, false
	}
	return dumpBudgetGeneration{reset: st.ResetGen, boundary: st.lastResetAt(BudgetSlot), epoch: st.ResetEpoch[BudgetSlot]}, true
}

// dumpRateGeneration reads a held rate limit's token and request boundaries from one state.
func (gs *LocalGovernanceStore) dumpRateGeneration(id string) (dumpRateGeneration, bool) {
	_, st, ok := gs.rateLimitAt(id)
	if !ok {
		return dumpRateGeneration{}, false
	}
	return dumpRateGeneration{
		tokens:       st.lastResetAt(TokenSlot),
		requests:     st.lastResetAt(RequestSlot),
		tokenEpoch:   st.ResetEpoch[TokenSlot],
		requestEpoch: st.ResetEpoch[RequestSlot],
	}, true
}

// GetBudgetDumper captures usage, baselines, and reset generations, then returns
// their database writer. Callers can release accounting locks before invoking
// the writer; capture itself does not perform database I/O.
func (gs *LocalGovernanceStore) GetBudgetDumper(ctx context.Context, baselines map[string]float64) func(context.Context) error {
	if gs.configStore == nil {
		return func(context.Context) error { return nil }
	}
	rows, gens := gs.snapshotBudgetRows(baselines)
	return func(ctx context.Context) error { return gs.writeBudgetRows(ctx, rows, gens) }
}

// snapshotBudgetRows captures every budget's current usage as dump rows, together
// with the reset generation each row was read at, which writeBudgetRows compares
// before writing.
func (gs *LocalGovernanceStore) snapshotBudgetRows(baselines map[string]float64) ([]budgetDumpRow, map[string]uint64) {
	// This is to prevent nil pointer dereference
	if baselines == nil {
		baselines = map[string]float64{}
	}
	// Each row's usage and reset generation come from the same state, so a reset
	// racing this snapshot is either fully visible in the row or shows up as a moved
	// generation when the row is written; it can never look unchanged while the
	// usage read was stale.
	budgets := make(map[string]*configstoreTables.TableBudget)
	gens := make(map[string]uint64)
	gs.budgetUsage.Range(func(id string, st *LimitState) bool {
		settings, ok := gs.budgetSettings(id)
		if !ok {
			return true
		}
		budget := budgetView(settings, st)
		budgets[id] = &budget
		gens[budget.ID] = st.ResetGen
		return true
	})
	rows := make([]budgetDumpRow, 0, len(budgets))
	for _, budget := range budgets {
		// Fold this node's view of remote usage in before writing so every node
		// persists the same cluster-wide total.
		newUsage := budget.CurrentUsage
		if baseline, exists := baselines[budget.ID]; exists {
			newUsage += baseline
		}
		rows = append(rows, budgetDumpRow{
			ID:                      budget.ID,
			CurrentUsage:            newUsage,
			LastReset:               budget.LastReset,
			UsageResetEpoch:         budget.UsageResetEpoch,
			OverrideAmount:          budget.OverrideAmount,
			OverrideMode:            budget.OverrideMode,
			OverrideCyclesRemaining: budget.OverrideCyclesRemaining,
			OverrideCyclesTotal:     budget.OverrideCyclesTotal,
			OverrideAnchorReset:     budget.OverrideAnchorReset,
		})
	}
	// Stable ID order keeps concurrent dumpers taking row locks in the same
	// sequence, which is what keeps them deadlock-free rather than merely lucky.
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, gens
}

// writeBudgetRows persists a snapshot taken by snapshotBudgetRows.
func (gs *LocalGovernanceStore) writeBudgetRows(ctx context.Context, rows []budgetDumpRow, gens map[string]uint64) error {
	if gs.configStore == nil {
		return nil
	}
	// Written in batches so row locks are released between chunks rather than
	// held for the whole sweep, and so each chunk costs one round trip instead
	// of two per row.
	for start := 0; start < len(rows); start += dumpBatchSize {
		end := min(start+dumpBatchSize, len(rows))
		batch := gs.keepUnresetRows(rows[start:end], gens)
		if len(batch) == 0 {
			continue
		}
		if err := gs.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			return gs.writeBudgetBatch(ctx, tx, batch, "<=")
		}); err != nil {
			if isDumpDeadlock(err) {
				// Another node wrote these rows first. Our usage is still in
				// memory and in the gossip baselines, so skip this chunk and let
				// the next cycle persist it.
				gs.logger.Debug("Budget dump chunk encountered deadlock (another node is updating) - will retry next cycle")
				continue
			}
			return fmt.Errorf("failed to dump budgets to database: %w", err)
		}
	}
	return nil
}

// counterPageSize is how many saved counters one read at startup returns.
const counterPageSize = 5000

// limitCounterKeyColumns is the primary key of a saved counter.
const limitCounterKeyColumns = "window_id, consumer_type, consumer_id"

// loadLimitCounters reads the saved counters of the windows the live store holds, page by page in key
// order, and queues the others' for CleanUpLimitCounters. It fails rather than start a counter it could not read at zero, since the next save would then
// write that zero over the usage already spent.
func (gs *LocalGovernanceStore) loadLimitCounters(ctx context.Context) error {
	if gs.configStore == nil {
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

// LoadLimitCounters reads the saved counters of one consumer on the given windows and keeps those
// memory holds none for, marked with when they were read (CounterState.LoadedAt); an empty type and ID name the
// limits' owner. It is for a consumer, or an owner's new window, that begins with usage it was given: a caller loads
// it before it publishes the consumer or the window, so no request is counted from zero first.
func (gs *LocalGovernanceStore) LoadLimitCounters(ctx context.Context, consumerType, consumerID string, windowIDs []string) error {
	if gs.configStore == nil || len(windowIDs) == 0 {
		return nil
	}
	var rows []configstoreTables.TableLimitCounter
	db := gs.configStore.DB().WithContext(ctx)
	if err := db.Where(queryscope.InStrings(db, "window_id", windowIDs)).
		Where("consumer_type = ? AND consumer_id = ?", consumerType, consumerID).Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to load the limit counters of %s %s: %w", consumerType, consumerID, err)
	}
	for i := range rows {
		key := CounterKey{WindowID: rows[i].WindowID, ConsumerType: consumerType, ConsumerID: consumerID}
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
			if began, ok := gs.consumerBegan(w, key); ok {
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
	t := timeOfNanos(nanos, time.UTC)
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

// limitIDsOf names the limits of several lists as one deduplicated list of identifiers, in the order
// first seen. A limit reached twice is one limit, and charging it twice for one request would bill
// the same budget twice.
func limitIDsOf(lists ...[]schemas.Limit) []string {
	ids := []string{}
	seen := map[string]bool{}
	for _, list := range lists {
		for _, limit := range list {
			if limit.ID == "" || seen[limit.ID] {
				continue
			}
			seen[limit.ID] = true
			ids = append(ids, limit.ID)
		}
	}
	return ids
}

// CollectModelScopedGovernanceIDs returns only the model-config-owned IDs for a
// (provider, model) pair, across the global and virtual-key scopes plus whatever
// scopes a registered resolver derives from the IDs (see RegisterExtraScopedIDsResolver).
//
// It exists for delayed settlement. A request's limits are settled while it is in
// flight, and a batch create carries no top-level model (each input-file row names
// its own), so collectModelConfigsFor matches only the all-models wildcards and
// never the exact-model configs. Those are precisely where
// a model-level budget lives (an access profile's per-model limits materialise as
// user-scoped configs naming one model and provider), so batch spend never reached
// them. Settlement does know the models, and calls this per model to charge what
// the create-time collection could not see.
//
// Callers must subtract the IDs already charged for the request: the wildcard tiers
// returned here overlap what was settled at create time by design, since both walk
// the same four tiers.
func (gs *LocalGovernanceStore) CollectModelScopedGovernanceIDs(ctx context.Context, virtualKeyID string, userID string, provider schemas.ModelProvider, model string) (budgetIDs []string, rateLimitIDs []string) {
	seenBudgets := map[string]bool{}
	seenRateLimits := map[string]bool{}

	var providerStr *string
	if provider != "" {
		p := string(provider)
		providerStr = &p
	}
	addModelConfigIDs := func(mc *registry.ModelConfig) {
		for _, id := range mc.BudgetIDs {
			if !seenBudgets[id] {
				budgetIDs = append(budgetIDs, id)
				seenBudgets[id] = true
			}
		}
		if mc.RateLimitID != "" && !seenRateLimits[mc.RateLimitID] {
			rateLimitIDs = append(rateLimitIDs, mc.RateLimitID)
			seenRateLimits[mc.RateLimitID] = true
		}
	}

	targets := gs.aliasTargets(ctx, providerStr, model)
	scopes := []struct{ name, id string }{
		{configstoreTables.ModelConfigScopeGlobal, ""},
		{configstoreTables.ModelConfigScopeVirtualKey, virtualKeyID},
	}
	for _, scope := range scopes {
		if scope.name != configstoreTables.ModelConfigScopeGlobal && scope.id == "" {
			continue
		}
		for _, mc := range gs.collectModelConfigsFor(ctx, scope.name, scope.id, model, providerStr, targets) {
			addModelConfigIDs(mc)
		}
	}
	// Downstream-registered scopes (e.g. enterprise's per-access-profile per-model
	// budgets, keyed by a user-access-profile association ID rather than the raw
	// user/VK ID) — see RegisterExtraScopedIDsResolver.
	for _, pair := range collectExtraScopedIDs(ctx, virtualKeyID, userID) {
		if !schemas.CountsForOwner(pair.ConsumerType, pair.ConsumerID) {
			continue // a consumer counts on limits with windows only
		}
		for _, mc := range gs.collectModelConfigsFor(ctx, pair.Scope, pair.ScopeID, model, providerStr, targets) {
			addModelConfigIDs(mc)
		}
	}
	return budgetIDs, rateLimitIDs
}

// ScopedID names a (scope, scope_id) pair for a model-config lookup, and the owner kind its
// per-model limits are attributed to when the scope is enforced by name (see ScopedModelLimits).
// Left empty by a caller that only wants CollectModelScopedGovernanceIDs's budget/rate-limit IDs,
// since that path never attributes a limit to an owner.
type ScopedID struct {
	Scope   string
	ScopeID string
	Kind    grant.LimitOwnerKind
	// ConsumerType and ConsumerID are whose usage the scope's limits with windows count, when the scope is
	// a template several consumers share. Such a scope has no model configs.
	ConsumerType string
	ConsumerID   string
}

// ExtraScopedIDsResolver returns additional (scope, scope_id) pairs to check for
// model-config-based budgets/rate-limits on a request, given its virtual key and
// user IDs. Lets downstream consumers (e.g. enterprise access profiles) graft
// extra scopes onto CollectModelScopedGovernanceIDs's built-in global/
// virtual_key set without this package needing to know their scope semantics.
// Must be fast and non-blocking (in-memory only) — called on every request.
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
// CollectModelScopedGovernanceIDs. Intended to be called once at process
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

// ScopedModelConfigs returns the model configs of one scope and scope ID, in ID order. The records
// are shared and must be treated as read-only.
func (gs *LocalGovernanceStore) ScopedModelConfigs(scope, scopeID string) []*registry.ModelConfig {
	return gs.live.Collections.ModelConfigs.List(registry.ModelConfigByScope, registry.ModelConfigScopeKey(scope, scopeID))
}

// Helper functions

// GatherLimits assembles every limit an attempt answers to: the deployment's own for the pair; for
// every permit the request carries, what funds the owner and the owner's own model limits; and
// for every permit that pays for the pair, what funds its use of the provider.
//
// An owner's own limits bind whatever the request does, whichever permit admits the pair: a key
// whose budget is spent is spent, however the request reached the provider. Only what is funded
// per provider follows the pair, and which permits pay for it is the access's to say (see
// PermitsForModel).
//
// The deployment's own come first, because that is the order refusals report in: what the
// deployment imposes before what the owner is funded by. Every carried permit is gathered: this
// store resolves one permit per credential, so there is nothing to pick between, and one limit
// reached twice is still one limit once the list is settled.
//
// Each owner's limits are added in that order, which Add records on them: a refusal names the first spent
// one whichever list it is in.
func (gs *LocalGovernanceStore) GatherLimits(ctx *schemas.BifrostContext, access schemas.Access, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit, err error) {
	// A request naming no provider and no model (a relay call, an MCP tool execution) still walks
	// the model-config scopes: only the all-models, all-providers tier can match then, and that
	// tier is where a key's own budget and rate limit live since the model-config migration.
	// Provider- and model-specific tiers cannot match an empty pair, so they never reach it.
	var held GatheredLimits
	held.Add(gs.GlobalProviderLimits(ctx, provider))
	targets := gs.aliasTargets(ctx, providerPtrFor(provider), model)
	// Recorded for limitsForKeyThatRan, but not by its own charge-time walk: the record is what the
	// check answered to.
	if len(targets) > 0 && ctx != nil && ctx.Value(chargedKeyContext) == nil {
		ctx.SetValue(aliasLimitTargetsContext, settledAliasTargets{provider: provider, model: model, targets: targets})
	}
	held.Add(gs.globalModelLimits(ctx, provider, model, targets))
	if access == nil {
		return held.Budgets, held.RateLimits, held.Limits, nil
	}
	carried := access.Bases()
	if scoping := access.Scoping(); scoping != nil {
		carried = append(carried, scoping)
	}
	for _, permit := range carried {
		held.Add(gs.OwnerLimits(ctx, permit))
		// The owner's own model limits, gathered per permit because they are keyed by the
		// permit's identity.
		held.Add(gs.permitModelLimits(ctx, permit, provider, model, targets))
	}
	for _, permit := range access.PermitsForModel(string(provider), model) {
		held.Add(gs.PermitProviderLimits(ctx, permit, provider))
	}
	return held.Budgets, held.RateLimits, held.Limits, nil
}

// GetBudgetAndRateLimitStatus implements GovernanceStore. It gathers what the request would answer to
// for the pair, from the store and the access on its grant, and reports the fullest budget and rate
// limit among them. A request with no access still answers to the deployment's own limits.
func (gs *LocalGovernanceStore) GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *BudgetAndRateLimitStatus {
	budgets, rateLimits, limits, _ := gs.GatherLimits(ctx, ctx.Grant().Access(), provider, model)
	status := &BudgetAndRateLimitStatus{}
	gs.AddLimitStatus(status, limits, nil)

	for _, limit := range budgets {
		settings, st, ok := gs.budgetAt(limit.ID)
		if !ok {
			continue
		}
		budget := budgetView(settings, st)
		maxLimit := budget.EffectiveMaxLimit()
		if maxLimit <= 0 {
			continue
		}
		if percent := (budget.CurrentUsage + budgetBaselines[budget.ID]) / maxLimit * 100; percent > status.BudgetPercentUsed {
			status.BudgetPercentUsed = percent
		}
	}

	for _, limit := range rateLimits {
		settings, st, ok := gs.rateLimitAt(limit.ID)
		if !ok {
			continue
		}
		rateLimit := rateLimitView(settings, st)
		if rateLimit.TokenMaxLimit != nil && *rateLimit.TokenMaxLimit > 0 {
			used := float64(rateLimit.TokenCurrentUsage+tokenBaselines[rateLimit.ID]) / float64(*rateLimit.TokenMaxLimit) * 100
			if used > status.RateLimitTokenPercentUsed {
				status.RateLimitTokenPercentUsed = used
			}
		}
		if rateLimit.RequestMaxLimit != nil && *rateLimit.RequestMaxLimit > 0 {
			used := float64(rateLimit.RequestCurrentUsage+requestBaselines[rateLimit.ID]) / float64(*rateLimit.RequestMaxLimit) * 100
			if used > status.RateLimitRequestPercentUsed {
				status.RateLimitRequestPercentUsed = used
			}
		}
	}

	return status
}

// GlobalProviderLimits reports the deployment's own limits on a provider: unscoped to any owner,
// the way ModelConfigScopeGlobal names the model configs nobody owns. Every request to the provider
// counts against them, whatever granted it, and they are the only limits besides a permit's own
// provider configs that can tell one provider apart from another, which is what makes them the pair
// load balancing asks about.
//
// Exported alongside the other gather primitives so a store that answers ResolvePermits from
// something other than a key can ask the same narrow question over its own baseline-aware checks,
// which this package's cannot answer for it. GlobalModelLimits answers with every model-config
// tier, including the ones that cover every provider, and those cannot tell one candidate from
// another; the model-config limits that can are ProviderScopedModelLimits's to report. That includes a
// limit with windows on everything a provider serves, so none is reported here.
func (gs *LocalGovernanceStore) GlobalProviderLimits(ctx context.Context, provider schemas.ModelProvider) (budgets, rateLimits, limits []schemas.Limit) {
	providerName := string(provider)
	p, ok := gs.live.Collections.Providers.Get(providerName)
	if !ok {
		return nil, nil, nil
	}
	return grant.LimitsOwnedBy(grant.LimitOwnerProvider, providerName, providerName, providerName, "", idList(p.BudgetID)...),
		grant.LimitsOwnedBy(grant.LimitOwnerProvider, providerName, providerName, providerName, "", idList(p.RateLimitID)...), nil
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
func (gs *LocalGovernanceStore) ProviderScopedModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit) {
	return gs.modelLimitsInScope(modelConfigScopeOf(permit), provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), true)
}

// ProviderScopedModelLimitsInScope is ProviderScopedModelLimits over one named scope, attributed to
// the given owner kind: the routing-side counterpart of ScopedModelLimits, and there for the same
// reason. A store layered on this one may impose per-model limits on the caller themselves, under
// a scope no permit stands for, and a provider-scoped one of those prices the caller out of that
// provider exactly as a permit's would. Load balancing has to ask about it the same way, or it
// routes to a provider the funnel then refuses.
func (gs *LocalGovernanceStore) ProviderScopedModelLimitsInScope(ctx context.Context, scope, scopeID string, kind grant.LimitOwnerKind, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit) {
	if scope == "" || scopeID == "" {
		return nil, nil, nil
	}
	return gs.modelLimitsInScope(limitScope{name: scope, id: scopeID, kind: kind}, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), true)
}

// modelLimitsInScope names the limits of one scope covering the pair, its model configs' budgets and rate
// limits and its limits with windows, each list most specific first as eachPlaceFor walks the places: exact
// pair, exact model on any provider, any model on this provider, any model anywhere. onProviderOnly keeps
// the ones that name the provider, so routing's subset cannot drift from what a request is held to. Each
// limit's Place is the visit that found it, since the lists alone do not say which came first.
//
// A request with no model still walks the scope: only the wildcard places can match then, and an
// all-models budget covers a request whatever it runs. Batch creation is the case that carries no
// top-level model, and skipping the walk there left the unscoped budget a key was created with
// unchecked and never bumped.
func (gs *LocalGovernanceStore) modelLimitsInScope(scope limitScope, provider schemas.ModelProvider, model string, targets []string, onProviderOnly bool) (budgets, rateLimits, limits []schemas.Limit) {
	providerName := string(provider)
	var configs []string // the model configs already named
	place := -1
	gs.eachPlaceFor(model, providerPtrFor(provider), targets, func(modelKey string, prov *string) {
		place++
		if onProviderOnly && prov == nil {
			return
		}
		if mc := gs.modelConfigAt(modelConfigStoreKey(scope.name, scope.id, modelKey, prov)); mc != nil && !slices.Contains(configs, mc.ID) {
			configs = append(configs, mc.ID)
			found := schemas.Limit{OwnerKind: string(scope.kind), OwnerID: mc.ID, OwnerName: modelConfigDisplayName(mc), Provider: providerName, Model: model, Place: place}
			for _, found.ID = range mc.BudgetIDs {
				if found.ID != "" {
					budgets = append(budgets, found)
				}
			}
			if found.ID = mc.RateLimitID; found.ID != "" {
				rateLimits = append(rateLimits, found)
			}
		}
		if scope.profile {
			return
		}
		l := gs.limitAt(scope.name, scope.id, modelKey, prov)
		if l == nil || slices.ContainsFunc(limits, func(held schemas.Limit) bool { return held.ID == l.ID }) {
			return
		}
		limits = append(limits, schemas.Limit{
			ID: l.ID, OwnerKind: string(scope.kind), OwnerID: l.ID, OwnerName: modelLimitName(l.Model, l.Provider), Provider: providerName, Model: model, Place: place,
		})
	})
	return budgets, rateLimits, limits
}

// GlobalModelLimits reports the deployment's own model-config limits covering the pair.
//
// Resolved per attempt rather than carried on the grant. A grant is built before a provider is
// chosen, and an attempt can fail over to a different provider or have its model rewritten, so
// which configs apply is a fact about the attempt. Resolving them here costs four keyed lookups
// per scope instead of a scan over every model config the deployment has. The caller gathers these
// into the attempt's settled limits rather than storing them anywhere longer-lived, so one
// attempt's limits are never charged to the next.
func (gs *LocalGovernanceStore) GlobalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit) {
	return gs.globalModelLimits(ctx, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model))
}

// globalModelLimits is GlobalModelLimits with the alias targets already resolved, so a caller
// gathering several scopes for one attempt resolves them once.
func (gs *LocalGovernanceStore) globalModelLimits(ctx context.Context, provider schemas.ModelProvider, model string, targets []string) (budgets, rateLimits, limits []schemas.Limit) {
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
func (gs *LocalGovernanceStore) PermitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit) {
	if permit == nil || permit.ID() == "" {
		return nil, nil, nil
	}
	return gs.permitModelLimits(ctx, permit, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model))
}

// permitModelLimits is PermitModelLimits with the alias targets already resolved.
func (gs *LocalGovernanceStore) permitModelLimits(ctx context.Context, permit schemas.Permit, provider schemas.ModelProvider, model string, targets []string) (budgets, rateLimits, limits []schemas.Limit) {
	if permit == nil || permit.ID() == "" {
		// A permit selects the scope, so no permit selects nothing: falling through would answer
		// with the deployment's rows under a method that promised one owner's.
		return nil, nil, nil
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
func (gs *LocalGovernanceStore) ScopedModelLimits(ctx context.Context, scope, scopeID string, kind grant.LimitOwnerKind, provider schemas.ModelProvider, model string) (budgets, rateLimits, limits []schemas.Limit) {
	if scope == "" || scopeID == "" {
		return nil, nil, nil
	}
	return gs.modelLimitsInScope(limitScope{name: scope, id: scopeID, kind: kind}, provider, model, gs.aliasTargets(ctx, providerPtrFor(provider), model), false)
}

// limitScope is one model-config scope to resolve limits from, with the owner kind its limits are
// attributed to.
type limitScope struct {
	name string
	id   string
	kind grant.LimitOwnerKind
	// profile marks the scope of an access profile's permit. Its limits with windows belong to the profile and
	// count under each holder, neither of which the permit's ID names, so the store that knows the holders
	// gathers them.
	profile bool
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
	scope.profile = scope.name == configstoreTables.ModelConfigScopeAccessProfile || scope.name == configstoreTables.ModelConfigScopeEntityAccessProfile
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

// modelConfigDisplayName is what a refusal calls a model config's limit.
func modelConfigDisplayName(mc *registry.ModelConfig) string {
	return modelLimitName(mc.ModelName, mc.Provider)
}

// modelLimitName is what a refusal calls a limit on model, on provider when it names one.
func modelLimitName(model string, provider *string) string {
	if provider != nil && *provider != "" {
		return model + " on " + *provider
	}
	return model
}

// CheckBudgets reports whether any of the given budgets is exhausted.
//
// It is the only budget check: what to check is decided by whoever assembled the limits (an attempt's
// resolved set, filtered to the owner kinds in force), and this evaluates whatever it is handed. That
// is what lets a caller stop knowing whether a virtual key, a team, an access profile or a model
// config is paying.
//
// Budgets are evaluated in the order given, each read on the stack, so a check copies no budget to
// the heap. The first exhausted one is reported.
//
// A budget applies once the store has seeded its usage state, which it does in the same publish
// that brings in the budget's record, right after it. A check in that moment skips the budget, as a
// charge then leaves no usage on it, so checks and charges see a new budget at the same time.
func (gs *LocalGovernanceStore) CheckBudgets(ctx context.Context, limits []schemas.Limit, baselines map[string]float64) (Decision, error) {
	now := time.Now()
	for _, limit := range limits {
		settings, st, ok := gs.budgetAt(limit.ID)
		if !ok {
			continue
		}
		budget := budgetView(settings, st)
		if decision, err := gs.checkBudget(limitLabel(limit), &budget, baselines, now); err != nil {
			return decision, err
		}
	}
	return DecisionAllow, nil
}

// CheckRateLimits is CheckBudgets for rate limits: a rate limit applies once its usage state is
// seeded, to checks and charges alike.
func (gs *LocalGovernanceStore) CheckRateLimits(ctx context.Context, limits []schemas.Limit, tokensBaselines map[string]int64, requestsBaselines map[string]int64) (Decision, error) {
	if len(limits) == 0 {
		return DecisionAllow, nil
	}
	sessionContinuation := isLiveSessionContinuation(ctx)
	now := time.Now()
	for _, limit := range limits {
		settings, st, ok := gs.rateLimitAt(limit.ID)
		if !ok {
			continue
		}
		rateLimit := rateLimitView(settings, st)
		if decision, err := gs.checkRateLimit(limitLabel(limit), &rateLimit, tokensBaselines, requestsBaselines, sessionContinuation, now); err != nil {
			return decision, err
		}
	}
	return DecisionAllow, nil
}

// ChargeBudgets bills a cost to every budget it is handed. The list is the one the check read, so a
// request is billed to exactly what it was checked against.
func (gs *LocalGovernanceStore) ChargeBudgets(ctx context.Context, limits []schemas.Limit, cost float64) error {
	for _, budgetID := range limitIDsOf(limits) {
		if err := gs.BumpBudgetUsage(ctx, budgetID, cost); err != nil {
			return err
		}
	}
	return nil
}

// ChargeRateLimits counts a request against every rate limit it is handed, for the same reason as
// ChargeBudgets.
func (gs *LocalGovernanceStore) ChargeRateLimits(ctx context.Context, limits []schemas.Limit, tokensUsed int64, shouldUpdateTokens, shouldUpdateRequests bool) error {
	for _, rateLimitID := range limitIDsOf(limits) {
		if err := gs.BumpRateLimitUsage(ctx, rateLimitID, tokensUsed, shouldUpdateTokens, shouldUpdateRequests); err != nil {
			return err
		}
	}
	return nil
}

// limitLabel names a limit's owner for the log lines and refusals the check emits. It is what the
// per-owner checks used to hardcode, now read off the limit itself.
func limitLabel(limit schemas.Limit) string {
	if limit.OwnerName != "" {
		return fmt.Sprintf("%s %s", limit.OwnerKind, limit.OwnerName)
	}
	return string(limit.OwnerKind)
}
