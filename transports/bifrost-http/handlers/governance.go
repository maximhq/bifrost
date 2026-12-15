// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains all governance management functionality including CRUD operations for VKs, Rules, and configs.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// dbForUpdate adds a PostgreSQL row-level update lock to the query.
func dbForUpdate(db *gorm.DB) *gorm.DB {
	if db.Dialector.Name() != "postgres" {
		return db
	}
	return db.Clauses(clause.Locking{Strength: "UPDATE"})
}

// GovernanceManager applies saved governance changes (virtual keys, teams, customers, limits,
// model configs, Virtual MCPs) to memory.
type GovernanceManager interface {
	GetGovernanceData(ctx context.Context) *governance.GovernanceData
	// LoadRateLimit returns the governance store's live copy of one rate limit, or nil when the
	// store does not hold it. Read only; it does not clone the store as GetGovernanceData does.
	LoadRateLimit(ctx context.Context, id string) *configstoreTables.TableRateLimit
	// ReloadRateLimit re-reads one rate limit into memory, with retries.
	ReloadRateLimit(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	// ReloadVirtualKey, ReloadTeam, ReloadCustomer and ReloadModelConfig bring a written owner into
	// memory and return its row as the database holds it; a response that shows the row's limits
	// gives them live usage through OverlayLiveUsage. A write that switches calendar
	// alignment on, for the owner or for one of a key's tiers, has the open windows of its limits
	// moved onto the calendar grid before the refresh brings them in aligned. A failure means memory
	// did not follow the saved write.
	ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableVirtualKey, error)
	// ResetBudgetUsageInMemory clears usage for the given budgets in the store that
	// enforces spend, leaving each reset boundary untouched. Enterprise also
	// propagates the reset to cluster peers, which is what owner addresses.
	ResetBudgetUsageInMemory(ctx context.Context, owner BudgetUsageResetOwner, budgetIDs []string) error
	// AdoptCalendarAlignmentInMemory re-anchors the given budgets and rate limit
	// onto the calendar boundaries they have just been told to follow, preserving
	// their usage. Called only on the transition from rolling to calendar-aligned;
	// without it that switch clears the usage of every window that opened before
	// the current boundary.
	AdoptCalendarAlignmentInMemory(ctx context.Context, owner BudgetUsageResetOwner, budgetIDs []string, rateLimitIDs []string) error
	// RemoveVirtualKey, RemoveTeam, RemoveCustomer, RemoveModelConfig and RemoveVirtualMCP make memory
	// follow a delete the handler committed: the deleted record is dropped without reading its row,
	// and the live store follows its links in the same refresh, removing the records it owns and
	// re-reading the records that named it; the caches bound to the record are evicted on every exit.
	// A failure means memory did not follow the saved delete.
	RemoveVirtualKey(ctx context.Context, id string) error
	// OverlayLiveUsage gives the budgets and rate limits a response shows, rows read from the
	// database, the usage the governance store counts for them (see GovernanceStore.OverlayLiveUsage),
	// changing them in place, and reports whether a governance store was loaded to read it from;
	// without one nothing changes.
	OverlayLiveUsage(ctx context.Context, budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit) bool
	ReloadTeam(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableTeam, error)
	RemoveTeam(ctx context.Context, id string) error
	ReloadCustomer(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableCustomer, error)
	RemoveCustomer(ctx context.Context, id string) error
	ReloadModelConfig(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableModelConfig, error)
	RemoveModelConfig(ctx context.Context, id string) error
	// ModelConfigIndexKey is the spelling the governance store indexes a config for
	// (model, provider) under; two configs with the same key shadow each other.
	ModelConfigIndexKey(model string, provider *string) string
	UpsertPricingOverride(ctx context.Context, override *configstoreTables.TablePricingOverride, opts ...livestore.RefreshOption) error
	DeletePricingOverride(ctx context.Context, id string) error
	// Virtual MCP cache refresh after a write, surgically per operation (mirrors the VK/team callbacks).
	ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error
	RemoveVirtualMCP(ctx context.Context, id uint) error
	ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error
	// ReloadVirtualKeys reloads many virtual keys exactly as ReloadVirtualKey
	// reloads one, from batched reads. Enterprise also propagates the reload to
	// cluster peers. An error means nothing was reloaded, and the caller falls
	// back to ReloadVirtualKey per key.
	ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error
}

// BudgetUsageResetOwner identifies the entity whose budgets had their usage reset.
//
// Enterprise needs this to address the cluster broadcast: a peer has to reload the
// right entity and then apply the reset, because a plain reload deliberately
// preserves that peer's cached usage. Kind deliberately uses the same strings as
// the enterprise cluster entity types ("virtual_key", "team", "customer",
// "model_config", "provider") so the mapping is a direct conversion rather than a
// lookup table that can drift.
type BudgetUsageResetOwner struct {
	Kind string
	ID   string
}

// Budget owner kinds, matching the enterprise cluster entity type values.
const (
	BudgetOwnerVirtualKey  = "virtual_key"
	BudgetOwnerTeam        = "team"
	BudgetOwnerCustomer    = "customer"
	BudgetOwnerModelConfig = "model_config"
)

// GovernanceHandler manages HTTP requests for governance operations
// ScopeNameResolver returns the human-readable name for a non-global model
// config scope target (e.g. a virtual key's Name given its ID). The second
// return value is false when no name could be resolved; the UI then falls
// back to rendering the raw scope_id. Implementations must be safe to call
// concurrently.
type ScopeNameResolver func(ctx context.Context, scopeID string) (string, bool)

// scopeNameResolvers is the package-level registry consulted by
// resolveModelConfigScopeName. OSS seeds it (virtual_key) the first time a
// GovernanceHandler is constructed; downstream builds extend it via
// RegisterScopeNameResolver at startup. Guarded by scopeNameResolversMu.
var (
	scopeNameResolversMu sync.RWMutex
	scopeNameResolvers   = map[string]ScopeNameResolver{}
)

// RegisterScopeNameResolver wires a resolver for a model_config scope value.
// Intended to be called once at process startup, before serving requests
// (e.g. an enterprise build registering a "user" resolver). Overwrites any
// previously registered resolver for the same scope. Safe to call
// concurrently.
//
// A per-id registration also drops any batch resolver registered for the same
// scope: the batch resolver is consulted first, so leaving it in place would
// silently shadow the resolver the caller just installed.
func RegisterScopeNameResolver(scope string, fn ScopeNameResolver) {
	if scope == "" || fn == nil {
		return
	}
	scopeNameResolversMu.Lock()
	scopeNameResolvers[scope] = fn
	delete(scopeNameBatchResolvers, scope)
	scopeNameResolversMu.Unlock()
}

// lookupScopeNameResolver returns the per-id resolver registered for scope.
func lookupScopeNameResolver(scope string) (ScopeNameResolver, bool) {
	scopeNameResolversMu.RLock()
	defer scopeNameResolversMu.RUnlock()
	fn, ok := scopeNameResolvers[scope]
	return fn, ok
}

// ScopeNameBatchResolver resolves the names of many scope targets of one scope
// in a single lookup. The map holds only the ids that resolved; an id missing
// from it has no name. The bool is false when the lookup itself failed, in
// which case callers fall back to the per-id ScopeNameResolver.
type ScopeNameBatchResolver func(ctx context.Context, scopeIDs []string) (map[string]string, bool)

// scopeNameBatchResolvers holds the optional batch form of a scope's resolver.
// The model-config list is polled by the UI, so resolving a page of names one
// fully preloaded entity read at a time is a real load; a batch resolver turns
// that into one query per scope per page. Guarded by scopeNameResolversMu.
var scopeNameBatchResolvers = map[string]ScopeNameBatchResolver{}

// RegisterScopeNameBatchResolver wires a batch resolver for a scope. Register
// it after the scope's per-id resolver, because RegisterScopeNameResolver
// clears the batch form for its scope.
func RegisterScopeNameBatchResolver(scope string, fn ScopeNameBatchResolver) {
	if scope == "" || fn == nil {
		return
	}
	scopeNameResolversMu.Lock()
	scopeNameBatchResolvers[scope] = fn
	scopeNameResolversMu.Unlock()
}

// lookupScopeNameBatchResolver returns the batch resolver registered for scope.
func lookupScopeNameBatchResolver(scope string) (ScopeNameBatchResolver, bool) {
	scopeNameResolversMu.RLock()
	defer scopeNameResolversMu.RUnlock()
	fn, ok := scopeNameBatchResolvers[scope]
	return fn, ok
}

// ManagedByResolver returns a human-readable label for what externally manages
// a non-global model config's scope target (e.g. the access profile that
// materialized it), distinct from ScopeNameResolver's "who this applies to"
// name. The second return value is false when no managing entity applies; the
// UI then renders nothing extra. Implementations must be safe to call
// concurrently.
type ManagedByResolver func(ctx context.Context, scopeID string) (configstoreTables.SourceRef, bool)

// managedByResolvers is the package-level registry consulted by
// resolveModelConfigManagedBy. Empty by default in OSS; downstream builds
// register resolvers at startup via RegisterManagedByResolver. Guarded by
// managedByResolversMu.
var (
	managedByResolversMu sync.RWMutex
	managedByResolvers   = map[string]ManagedByResolver{}
)

// RegisterManagedByResolver wires a managed-by resolver for a model_config
// scope value. Intended to be called once at process startup, before serving
// requests. Overwrites any previously registered resolver for the same scope.
// Safe to call concurrently.
func RegisterManagedByResolver(scope string, fn ManagedByResolver) {
	if scope == "" || fn == nil {
		return
	}
	managedByResolversMu.Lock()
	managedByResolvers[scope] = fn
	managedByResolversMu.Unlock()
}

func lookupManagedByResolver(scope string) (ManagedByResolver, bool) {
	managedByResolversMu.RLock()
	defer managedByResolversMu.RUnlock()
	fn, ok := managedByResolvers[scope]
	return fn, ok
}

// ExternalQuotaBudgetResolver returns budgets that govern a VK but whose usage is
// tracked OUTSIDE the VK's own budget rows
type ExternalQuotaBudgetResolver func(ctx context.Context, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error)

// ExternalGovernance is the budgets and effective rate limit that govern a key or an entity from
// elsewhere, such as an access profile.
type ExternalGovernance struct {
	Budgets   []configstoreTables.TableBudget
	RateLimit *configstoreTables.TableRateLimit
}

// ExternalGovernanceBatchResolver is ExternalQuotaBudgetResolver's budgets and rate limit for many
// keys at once. The map holds an entry for every key governed from elsewhere; keys absent from it
// keep their own.
type ExternalGovernanceBatchResolver func(ctx context.Context, vks []*configstoreTables.TableVirtualKey) (map[string]ExternalGovernance, error)

// ExternalEntityGovernanceResolver returns, keyed by entity id, the governance of the given teams,
// customers or business units that comes from elsewhere (enterprise: the entity access profile a
// list row shows in place of the entity's own limits). Entities absent from the map keep their own.
// kind is "team", "customer" or "business_unit".
type ExternalEntityGovernanceResolver func(ctx context.Context, kind string, ids []string) (map[string]ExternalGovernance, error)

// VirtualKeyAssigneeResolver returns the user each of the given virtual keys is
// assigned to, keyed by virtual key ID. Keys with no assignee are simply absent
// from the map. Batched rather than per-key because the list endpoint resolves a
// whole page at once, and a per-key hook would reintroduce the N+1 the UI used to
// do over the /virtual-keys/{id}/users endpoint.
type VirtualKeyAssigneeResolver func(ctx context.Context, vkIDs []string) (map[string]*configstoreTables.AssignedUser, error)

// VirtualKeyBusinessUnitResolver returns the business units with the given IDs, keyed by ID.
// Unknown IDs are simply absent. Batched over the distinct owners of a page, like
// VirtualKeyAssigneeResolver.
type VirtualKeyBusinessUnitResolver func(ctx context.Context, businessUnitIDs []string) (map[string]*configstoreTables.VirtualKeyBusinessUnit, error)

// SourcedBudget pairs a budget with what governs it (e.g. an access profile), for
// quota responses that can be composed from more than one source. The embedded
// SourceRef is the same one model configs carry, so both APIs describe an origin
// with identical keys. All three fields are empty when there is nothing to
// disambiguate, e.g. a virtual key's own budget rows.
type SourcedBudget struct {
	configstoreTables.TableBudget
	configstoreTables.SourceRef
}

// SourcedRateLimit is SourcedBudget's counterpart for rate limits.
type SourcedRateLimit struct {
	configstoreTables.TableRateLimit
	configstoreTables.SourceRef
}

// ExternalQuotaBudgetResult is what an external resolver returns for a VK whose
// authoritative usage lives outside its own budget rows.
type ExternalQuotaBudgetResult struct {
	// Budgets replaces the VK's own budget rows in the quota response, each tagged
	// with what governs it.
	Budgets []SourcedBudget
	// RateLimit, when non-nil, replaces the VK's own rate-limit row (enterprise: the
	// single effective, tightest-per-dimension rate limit that carries the real
	// usage for an AP-managed VK). Kept for backward compatibility with existing
	// readers of this field.
	RateLimit *configstoreTables.TableRateLimit
	// RateLimits lists every rate limit RateLimit was merged from, each tagged with
	// its source, so a caller can see which one is actually binding instead of only
	// the merged result. Empty when there's at most one source.
	RateLimits    []SourcedRateLimit
	RequestLimits []configstoreTables.TableRateLimit // Request limits that govern the key, each with its scope and live usage
	// Managed reports that the VK is access-profile-managed. Set independently of
	// Budgets/RateLimit so the flag reaches the response even when the profile has
	// neither — it drives the managed-key UI (lock + notice).
	Managed bool
	// UsageUserID, when non-empty, scopes the per_model_usage query to this user id
	// instead of the VK id.
	UsageUserID string
}

type GovernanceHandler struct {
	configStore configstore.ConfigStore
	manager     GovernanceManager
	// live holds the client settings, read for the rotation cooldown and the expired-key cleanup
	// default.
	live *livestore.Store
	// logManager sources actual per-model usage (from request logs) for the quota
	// endpoint's model_usage breakdown. Optional: nil when the logging plugin is
	// not enabled, in which case the breakdown is simply omitted.
	logManager logging.LogManager
	// externalQuotaBudgetResolver, when non-nil, supplies budgets that govern a VK
	// but whose usage lives outside the VK's own budget rows (enterprise
	// access-profile-managed VKs). Injected at construction; nil on OSS builds.
	externalQuotaBudgetResolver ExternalQuotaBudgetResolver
	// externalGovernanceBatchResolver, when non-nil, answers externalQuotaBudgetResolver for a whole
	// key list; the usage sorts use it. Nil on OSS builds.
	externalGovernanceBatchResolver ExternalGovernanceBatchResolver
	// externalEntityGovernanceResolver, when non-nil, supplies the entity profile limits the team and
	// customer usage sorts order by. Nil on OSS builds.
	externalEntityGovernanceResolver ExternalEntityGovernanceResolver
	// virtualKeyAssigneeResolver, when non-nil, supplies the user each VK is
	// assigned to (enterprise: the enterprise_virtual_key_users link). Injected at
	// construction; nil on OSS builds, which have no user directory.
	virtualKeyAssigneeResolver VirtualKeyAssigneeResolver
	// virtualKeyBusinessUnitResolver, when non-nil, names each VK's owning business unit.
	// Injected at construction; nil on OSS builds, which have no business unit table.
	virtualKeyBusinessUnitResolver VirtualKeyBusinessUnitResolver
	// sidekiq and notify back the daily expired-key cleanup job; see virtualkeyexpiry.go.
	sidekiq           *sidekiq.Runner
	notify            schemas.NotificationPublisher
	expiryCleanupStop context.CancelFunc
	// now is the clock, overridden in tests.
	now func() time.Time
}

// GovernanceRouteRegistrar registers one replaceable governance route family.
type GovernanceRouteRegistrar func(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware)

// GovernanceTeamRouteOverrides replaces selected Team handlers and registers edition-specific extensions.
type GovernanceTeamRouteOverrides struct {
	List       fasthttp.RequestHandler
	Get        fasthttp.RequestHandler
	Create     fasthttp.RequestHandler
	Update     fasthttp.RequestHandler
	Delete     fasthttp.RequestHandler
	Extensions GovernanceRouteRegistrar
}

// GovernanceRouteOverrides allows downstream editions to own selected governance route families.
type GovernanceRouteOverrides struct {
	Teams *GovernanceTeamRouteOverrides
}

// NewGovernanceHandler creates a new governance handler instance.
// logManager is optional (may be nil); when supplied it powers the quota
// endpoint's per-budget actual per-model usage breakdown.
// externalQuotaBudgetResolver is optional (may be nil); when supplied the quota
// endpoint uses it to resolve budgets/usage for VKs whose authoritative usage
// is tracked outside their own budget rows.
// virtualKeyAssigneeResolver is optional (may be nil); when supplied the virtual
// key read paths use it to fill in each key's assigned user.
// virtualKeyBusinessUnitResolver is optional (may be nil); when supplied the same
// read paths use it to name each key's owning business unit.
// configStore is nil when the config store is disabled; the handler's routes then answer 503
// from RequireConfigStoreMiddleware.
// live is the live store the client settings are read from and is required.
// Side effect: with a config store, ensures the default virtual_key scope-name resolver is
// registered against it, so resolveModelConfigScopeName can render VK names for OSS-only
// builds without further wiring.
func NewGovernanceHandler(manager GovernanceManager, configStore configstore.ConfigStore, live *livestore.Store, logManager logging.LogManager, externalQuotaBudgetResolver ExternalQuotaBudgetResolver, virtualKeyAssigneeResolver VirtualKeyAssigneeResolver, virtualKeyBusinessUnitResolver VirtualKeyBusinessUnitResolver) (*GovernanceHandler, error) {
	if manager == nil {
		return nil, MissingDependency("governance", "manager")
	}
	if live == nil {
		return nil, MissingDependency("governance", "live")
	}
	if live.Singletons.ClientSettings.Get() == nil {
		return nil, fmt.Errorf("governance handler: %w", livestore.ErrNoClientSettings)
	}
	if configStore != nil {
		RegisterScopeNameResolver(configstoreTables.ModelConfigScopeVirtualKey, func(ctx context.Context, scopeID string) (string, bool) {
			vk, err := configStore.GetVirtualKey(ctx, scopeID)
			if err != nil || vk == nil {
				return "", false
			}
			return vk.Name, true
		})
		// Batch form: one id+name read for every VK on a page. GetRedactedVirtualKeys
		// returns ALL keys for an empty id list, so the empty case never reaches it.
		RegisterScopeNameBatchResolver(configstoreTables.ModelConfigScopeVirtualKey, func(ctx context.Context, scopeIDs []string) (map[string]string, bool) {
			if len(scopeIDs) == 0 {
				return map[string]string{}, true
			}
			vks, err := configStore.GetRedactedVirtualKeys(ctx, scopeIDs)
			if err != nil {
				return nil, false
			}
			names := make(map[string]string, len(vks))
			for i := range vks {
				names[vks[i].ID] = vks[i].Name
			}
			return names, true
		})
	}
	return &GovernanceHandler{
		manager:                     manager,
		configStore:                 configStore,
		live:                        live,
		logManager:                  logManager,
		externalQuotaBudgetResolver: externalQuotaBudgetResolver,
		virtualKeyAssigneeResolver:  virtualKeyAssigneeResolver,

		virtualKeyBusinessUnitResolver: virtualKeyBusinessUnitResolver,
	}, nil
}

// CreateVirtualKeyRequest represents the request body for creating a virtual key
type CreateVirtualKeyRequest struct {
	Name            string `json:"name" validate:"required"`
	Description     string `json:"description,omitempty"`
	ProviderConfigs []struct {
		Provider          string                  `json:"provider" validate:"required"`
		Weight            *float64                `json:"weight,omitempty"`
		AllowedModels     schemas.WhiteList       `json:"allowed_models,omitempty"`     // ["*"] allows all models; empty denies all
		BlacklistedModels schemas.BlackList       `json:"blacklisted_models,omitempty"` // ["*"] blocks all models; empty blocks none
		Budgets           []CreateBudgetRequest   `json:"budgets,omitempty"`            // Multi-budget for provider config
		RateLimit         *CreateRateLimitRequest `json:"rate_limit,omitempty"`         // Provider-level rate limit
		RequestLimits     []RequestLimitRequest   `json:"request_limits,omitempty"`     // Provider-level request limits (scope shared or model)
		ModelBudgets      []vkModelBudgetRequest  `json:"model_budgets,omitempty"`      // Per-model budgets/rate-limits under this provider
		KeyIDs            schemas.WhiteList       `json:"key_ids,omitempty"`            // List of DBKey UUIDs to associate with this provider config
	} `json:"provider_configs,omitempty"` // Empty means no providers allowed (deny-by-default)
	MCPConfigs []struct {
		MCPClientName  string            `json:"mcp_client_name" validate:"required"`
		ToolsToExecute schemas.WhiteList `json:"tools_to_execute,omitempty"`
	} `json:"mcp_configs,omitempty"` // Empty means no MCP clients allowed (deny-by-default)
	TeamID     *string `json:"team_id,omitempty"`     // Mutually exclusive with CustomerID and BusinessUnitID
	CustomerID *string `json:"customer_id,omitempty"` // Mutually exclusive with TeamID and BusinessUnitID
	// BusinessUnitID is the third owner a key can have. Business units are an enterprise table this
	// handler does not model, so the id is stored as given; whoever owns business units validates it.
	BusinessUnitID    *string                 `json:"business_unit_id,omitempty"`
	Budgets           []CreateBudgetRequest   `json:"budgets,omitempty"` // Multi-budget: each must have a unique reset_duration
	RateLimit         *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits     []RequestLimitRequest   `json:"request_limits,omitempty"` // One per reset period and scope, on the key's holder-level model config
	IsActive          *bool                   `json:"is_active,omitempty"`
	CalendarAligned   bool                    `json:"calendar_aligned,omitempty"`    // When true, all budgets reset at clean calendar boundaries
	AllowAllProviders bool                    `json:"allow_all_providers,omitempty"` // When true, all providers are allowed; provider_configs remain optional overrides
	ExpiresAt         *time.Time              `json:"expires_at,omitempty"`          // Optional expiry; nil means never expires
	DeleteAfterExpire *bool                   `json:"delete_after_expire,omitempty"` // Omit to inherit client.delete_expired_virtual_keys; true/false override it. Requires expires_at
	// DisableContentLogging is the key's own content-logging decision. Omit to inherit
	// client.disable_content_logging; true forces content off for this key's traffic, false forces
	// it on for the log store. A project a request is scoped to can override it either way.
	DisableContentLogging *bool `json:"disable_content_logging,omitempty"`
	// Metadata is free-form key/value attribution (cost center, owner, ...). See
	// configstoreTables.ValidateVirtualKeyMetadata for the rules.
	Metadata    map[string]string `json:"metadata,omitempty"`
	AgentGrants []struct {
		AgentName string `json:"agent_name" validate:"required"`
	} `json:"agent_grants,omitempty"` // Empty means no agents allowed (deny-by-default)
	// RelayConfigs names the relays the key may call. Empty means no relay (deny-by-default).
	RelayConfigs []relayConfigBody `json:"relay_configs,omitempty"`
	// Deprecated: use RelayConfigs. Each relay named is granted on every route; ignored when
	// relay_configs is sent.
	RelayGrants []relayGrantBody `json:"relay_grants,omitempty"`
}

// relayConfigBody is one relay a virtual key may call, and which of its routes, as allowed_models
// names models: ["*"] for every route, route IDs for those routes, and none when omitted or empty.
type relayConfigBody struct {
	RelayName string            `json:"relay_name" validate:"required"`
	Routes    schemas.WhiteList `json:"routes,omitempty"`
}

// relayGrantBody is one entry of the deprecated relay_grants: a relay granted on every route.
type relayGrantBody struct {
	RelayName string `json:"relay_name" validate:"required"`
}

// vkModelBudgetRequest is one per-model budget/rate-limit group under a provider config
// on VK create. model_name must be a concrete model (not the "*" wildcard, which is the
// provider-level tier).
type vkModelBudgetRequest struct {
	ModelName     string                  `json:"model_name" validate:"required"`
	Budgets       []CreateBudgetRequest   `json:"budgets,omitempty"`
	RateLimit     *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits []RequestLimitRequest   `json:"request_limits,omitempty"`
}

// vkModelBudgetUpdateRequest mirrors vkModelBudgetRequest for VK update (removable rate limit).
type vkModelBudgetUpdateRequest struct {
	ModelName     string                  `json:"model_name" validate:"required"`
	Budgets       []CreateBudgetRequest   `json:"budgets,omitempty"`
	RateLimit     *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits []RequestLimitRequest   `json:"request_limits,omitempty"`
}

// UpdateVirtualKeyRequest represents the request body for updating a virtual key
type UpdateVirtualKeyRequest struct {
	Name            *string `json:"name,omitempty"`
	Description     *string `json:"description,omitempty"`
	ProviderConfigs []struct {
		ID                *uint                        `json:"id,omitempty"` // null for new entries
		Provider          string                       `json:"provider" validate:"required"`
		Weight            *float64                     `json:"weight,omitempty"`
		AllowedModels     schemas.WhiteList            `json:"allowed_models,omitempty"`     // ["*"] allows all models; empty denies all
		BlacklistedModels schemas.BlackList            `json:"blacklisted_models,omitempty"` // ["*"] blocks all models; empty blocks none
		Budgets           []CreateBudgetRequest        `json:"budgets,omitempty"`            // Multi-budget for provider config
		RateLimit         *UpdateRateLimitRequest      `json:"rate_limit,omitempty"`         // Provider-level rate limit
		RequestLimits     []RequestLimitRequest        `json:"request_limits,omitempty"`     // Provider-level request limits; omitted leaves them unchanged unless rate_limit is sent
		ModelBudgets      []vkModelBudgetUpdateRequest `json:"model_budgets,omitempty"`      // Per-model budgets/rate-limits under this provider (full desired set when provider_configs is supplied)
		KeyIDs            schemas.WhiteList            `json:"key_ids,omitempty"`            // List of DBKey UUIDs to associate with this provider config
	} `json:"provider_configs,omitempty"`
	MCPConfigs []struct {
		ID             *uint             `json:"id,omitempty"` // null for new entries
		MCPClientName  string            `json:"mcp_client_name" validate:"required"`
		ToolsToExecute schemas.WhiteList `json:"tools_to_execute,omitempty"`
	} `json:"mcp_configs,omitempty"`
	TeamID            schemas.OptionalJSON[string] `json:"team_id,omitempty"`
	CustomerID        schemas.OptionalJSON[string] `json:"customer_id,omitempty"`
	BusinessUnitID    schemas.OptionalJSON[string] `json:"business_unit_id,omitempty"`
	Budgets           []CreateBudgetRequest        `json:"budgets,omitempty"` // Multi-budget: replaces all VK-level budgets
	RateLimit         *UpdateRateLimitRequest      `json:"rate_limit,omitempty"`
	RequestLimits     []RequestLimitRequest        `json:"request_limits,omitempty"` // [] removes all; omitted leaves them unchanged unless rate_limit is sent
	IsActive          *bool                        `json:"is_active,omitempty"`
	CalendarAligned   *bool                        `json:"calendar_aligned,omitempty"`    // When true, all budgets reset at clean calendar boundaries
	AllowAllProviders *bool                        `json:"allow_all_providers,omitempty"` // When true, all providers are allowed; nil means leave unchanged
	ResetBudgetUsage  *bool                        `json:"reset_budget_usage,omitempty"`
	ExpiresAt         *string                      `json:"expires_at,omitempty"` // RFC3339 timestamp sets a new expiry, "" clears it, omitted leaves it unchanged
	// DeleteAfterExpire is tri-state on the wire: omitted leaves the current value, null
	// clears it back to inheriting client.delete_expired_virtual_keys, true/false set it.
	// A value requires an expiry.
	DeleteAfterExpire schemas.OptionalJSON[bool] `json:"delete_after_expire,omitempty"`
	// DisableContentLogging is tri-state on the wire: omitted leaves the current decision, null
	// clears it back to inheriting client.disable_content_logging, true/false set it.
	DisableContentLogging schemas.OptionalJSON[bool] `json:"disable_content_logging,omitempty"`
	// Metadata replaces the key's metadata as a whole: omitted (or null) leaves it unchanged,
	// {} clears it, and any other object becomes the new metadata.
	Metadata    *map[string]string `json:"metadata,omitempty"`
	AgentGrants []struct {
		AgentName string `json:"agent_name" validate:"required"`
	} `json:"agent_grants,omitempty"` // Omitted leaves grants unchanged; [] clears all grants
	RelayConfigs []relayConfigBody `json:"relay_configs,omitempty"` // Omitted leaves grants unchanged; [] clears them
	// Deprecated: use RelayConfigs. Each relay named is granted on every route; ignored when
	// relay_configs is sent.
	RelayGrants []relayGrantBody `json:"relay_grants,omitempty"`
}

var errVirtualKeyDualAssociation = errors.New("VirtualKey cannot be attached to more than one of Team, Customer or Business Unit")

// optionalJSONStringHasValue reports whether a presence-aware string names something. Blank is not
// a name, and neither is whitespace: an update saying `"team_id": " "` means the same thing as one
// saying `"team_id": ""` - clear the owner - which is also what create makes of it, and what
// BeforeSave persists. Counting it as a named owner would refuse an update that named one real
// owner beside a blank one, while the identical create succeeded.
func optionalJSONStringHasValue(value schemas.OptionalJSON[string]) bool {
	return value.Set && !value.Null && strings.TrimSpace(value.Value) != ""
}

// virtualKeyOwnerCount counts the owners a create request names. A key belongs to at most one.
func virtualKeyOwnerCount(owners ...*string) int {
	count := 0
	for _, owner := range owners {
		if owner != nil {
			count++
		}
	}
	return count
}

// namedVirtualKeyOwners counts the owners an update request sets to a value.
func namedVirtualKeyOwners(req *UpdateVirtualKeyRequest) int {
	named := 0
	for _, owner := range []schemas.OptionalJSON[string]{req.TeamID, req.CustomerID, req.BusinessUnitID} {
		if optionalJSONStringHasValue(owner) {
			named++
		}
	}
	return named
}

// applyVirtualKeyOwnershipUpdate applies presence-aware team/customer/business-unit ownership
// changes. Naming one owner clears the other two, because a key belongs to at most one.
// applyVirtualKeyContentLoggingUpdate applies the tri-state disable_content_logging field of an
// update: omitted leaves the key's decision as it is, null clears it back to inheriting the client
// setting, true or false set it. Kept apart from the field-by-field block in updateVirtualKey
// because "omitted" and "null" must not collapse into one.
func applyVirtualKeyContentLoggingUpdate(vk *configstoreTables.TableVirtualKey, req *UpdateVirtualKeyRequest) {
	if !req.DisableContentLogging.Set {
		return
	}
	if req.DisableContentLogging.Null {
		vk.DisableContentLogging = nil
		return
	}
	vk.DisableContentLogging = new(req.DisableContentLogging.Value)
}

// applyVirtualKeyDeleteAfterExpireUpdate applies the tri-state delete_after_expire field.
// A value needs an expiry, and clearing the expiry resets the flag to inherit, since it
// means nothing without one.
func applyVirtualKeyDeleteAfterExpireUpdate(vk *configstoreTables.TableVirtualKey, req *UpdateVirtualKeyRequest) error {
	if req.DeleteAfterExpire.Set {
		if req.DeleteAfterExpire.Null {
			vk.DeleteAfterExpire = nil
		} else {
			if vk.ExpiresAt == nil {
				return errors.New("delete_after_expire requires expires_at")
			}
			vk.DeleteAfterExpire = new(req.DeleteAfterExpire.Value)
		}
	}
	if vk.ExpiresAt == nil {
		vk.DeleteAfterExpire = nil
	}
	return nil
}

func applyVirtualKeyOwnershipUpdate(vk *configstoreTables.TableVirtualKey, req *UpdateVirtualKeyRequest) error {
	if namedVirtualKeyOwners(req) > 1 {
		return errVirtualKeyDualAssociation
	}
	switch {
	case optionalJSONStringHasValue(req.TeamID):
		vk.TeamID, vk.CustomerID, vk.BusinessUnitID = new(req.TeamID.Value), nil, nil
	case optionalJSONStringHasValue(req.CustomerID):
		vk.TeamID, vk.CustomerID, vk.BusinessUnitID = nil, new(req.CustomerID.Value), nil
	case optionalJSONStringHasValue(req.BusinessUnitID):
		vk.TeamID, vk.CustomerID, vk.BusinessUnitID = nil, nil, new(req.BusinessUnitID.Value)
	case req.TeamID.Set || req.CustomerID.Set || req.BusinessUnitID.Set:
		vk.TeamID, vk.CustomerID, vk.BusinessUnitID = nil, nil, nil
	}
	return nil
}

type BulkRotateVirtualKeysRequest struct {
	IDs []string `json:"ids"`
}

// CreateBudgetRequest represents the request body for creating a budget
type CreateBudgetRequest struct {
	ID            string  `json:"id,omitempty"`
	MaxLimit      float64 `json:"max_limit" validate:"required"`      // Maximum budget in dollars
	ResetDuration string  `json:"reset_duration" validate:"required"` // e.g., "30s", "5m", "1h", "1d", "1w", "1M", "1Q"
	// ResetConfig carries window settings the duration cannot express, currently
	// the fiscal quarter start. Only valid on a quarterly reset duration.
	ResetConfig *configstoreTables.BudgetResetConfig `json:"reset_config,omitempty"`
	// Scope selects the traffic the budget is charged by: "shared" (default), "model" or "mcp".
	Scope configstoreTables.LimitScope `json:"scope,omitempty"`
}

// validateBudgetRequestScope checks a budget request's scope is known and that the owner can be
// charged by it. holderLevel says the owner covers every model on every provider: a virtual key's
// own budget, a team's, a customer's, or such a model config. A scope whose traffic names no model
// (NeedsAllModelsOwner, as "mcp") would never be charged on a narrower owner, so it is refused there
// rather than stored as a setting that does nothing.
func validateBudgetRequestScope(b CreateBudgetRequest, holderLevel bool) error {
	if !b.Scope.IsValid() {
		return &badRequestError{err: fmt.Errorf("invalid budget scope: %s (must be one of shared, model, mcp)", b.Scope)}
	}
	if !holderLevel && b.Scope.NeedsAllModelsOwner() {
		return &badRequestError{err: fmt.Errorf("budget scope %s is only supported on budgets that apply to all models and providers", b.Scope)}
	}
	return nil
}

// duplicateBudgetPeriodError reports two budgets of one owner sharing a reset period and scope.
func duplicateBudgetPeriodError(b CreateBudgetRequest) error {
	return &badRequestError{err: fmt.Errorf("duplicate reset_duration %s for scope %s in budgets", b.ResetDuration, b.Scope.Normalize())}
}

// RequestLimitRequest is one request limit: at most MaxLimit requests per ResetDuration, counted
// for the traffic Scope selects. A holder may carry several, one per reset period and scope.
type RequestLimitRequest struct {
	ID            string                       `json:"id,omitempty"`
	MaxLimit      int64                        `json:"max_limit"`
	ResetDuration string                       `json:"reset_duration"`
	Scope         configstoreTables.LimitScope `json:"scope,omitempty"` // "shared" (default), "model" or "mcp"
	// keepStoredWindow marks a legacy rate_limit update that sent a maximum without a reset duration,
	// which keeps the window the holder's request limit already has; see reconcileRequestLimits.
	keepStoredWindow bool
}

// validateRequestLimitScope is validateBudgetRequestScope for request limits: the scope must be known
// and, on an owner that is not holder-level, one its traffic can reach (LimitScope.NeedsAllModelsOwner).
func validateRequestLimitScope(r RequestLimitRequest, holderLevel bool) error {
	if !r.Scope.IsValid() {
		return &badRequestError{err: fmt.Errorf("invalid request limit scope: %s (must be one of shared, model, mcp)", r.Scope)}
	}
	if !holderLevel && r.Scope.NeedsAllModelsOwner() {
		return &badRequestError{err: fmt.Errorf("request limit scope %s is only supported on request limits that apply to all models and providers", r.Scope)}
	}
	return nil
}

// splitLegacyRateLimitRequest separates the request fields of a rate_limit payload from its token fields,
// since rate_limit now carries the token limit only and request limits live in request_limits.
//
// A client that predates request_limits keeps working: a rate_limit sent without request_limits is
// read as the full combined state it used to be, so its request fields become one request limit of
// the default scope and, when it names no request maximum, the holder's request limits are removed. Sending both
// forms is refused, since they would disagree. The returned rate limit is nil when rl is nil, and
// otherwise holds rl's token fields, so naming none of them is a removal. requestLimits stays nil,
// leaving the holder's request limits untouched, only when neither rate_limit nor request_limits is sent.
func splitLegacyRateLimitRequest(rl *UpdateRateLimitRequest, requestLimits []RequestLimitRequest) (*UpdateRateLimitRequest, []RequestLimitRequest, error) {
	if rl == nil {
		return nil, requestLimits, nil
	}
	if requestLimits != nil && (rl.RequestMaxLimit != nil || rl.RequestResetDuration != nil) {
		return nil, nil, &badRequestError{err: errors.New("rate_limit.request_max_limit and rate_limit.request_reset_duration cannot be combined with request_limits; send request limits in request_limits")}
	}
	// Every token field is kept, so each route reads a body naming only reset durations as it did before
	// request limits: a removal on some routes, a limit left with no caps on others.
	tokens := &UpdateRateLimitRequest{TokenMaxLimit: rl.TokenMaxLimit, TokenResetDuration: rl.TokenResetDuration, ExcludeCachedReadTokens: rl.ExcludeCachedReadTokens}
	switch {
	case requestLimits != nil:
	case rl.RequestMaxLimit != nil && rl.RequestResetDuration == nil:
		// An update sending only the maximum keeps the stored window, as it did before request limits.
		requestLimits = []RequestLimitRequest{{MaxLimit: *rl.RequestMaxLimit, keepStoredWindow: true}}
	case rl.RequestMaxLimit != nil:
		requestLimits = []RequestLimitRequest{{MaxLimit: *rl.RequestMaxLimit, ResetDuration: *rl.RequestResetDuration}}
	default:
		requestLimits = []RequestLimitRequest{}
	}
	return tokens, requestLimits, nil
}

// errLegacyRequestWindowRequired refuses a legacy request maximum with no reset duration and no stored
// window to keep.
var errLegacyRequestWindowRequired = &badRequestError{err: errors.New("rate limit request reset duration is required")}

// storedRequestWindow is the reset duration a legacy maximum-only update keeps: that of the combined
// rate limit the holder is leaving (carry), else of the holder's one shared request limit. It is ""
// when the holder has no such window, or several shared ones to choose between.
func storedRequestWindow(existing []configstoreTables.TableRateLimit, carry *configstoreTables.TableRateLimit) string {
	if carry != nil && carry.RequestResetDuration != nil {
		return *carry.RequestResetDuration
	}
	window := ""
	for _, rl := range existing {
		if rl.Scope.Normalize() != configstoreTables.LimitScopeShared || rl.RequestResetDuration == nil {
			continue
		}
		if window != "" {
			return ""
		}
		window = *rl.RequestResetDuration
	}
	return window
}

// splitLegacyCreateRateLimitRequest is splitLegacyRateLimitRequest for a create payload, where a rate limit with
// no token limit left is no rate limit at all.
func splitLegacyCreateRateLimitRequest(rl *CreateRateLimitRequest, requestLimits []RequestLimitRequest) (*CreateRateLimitRequest, []RequestLimitRequest, error) {
	// A new holder has no window to keep.
	if rl != nil && rl.RequestMaxLimit != nil && rl.RequestResetDuration == nil && requestLimits == nil {
		return nil, nil, errLegacyRequestWindowRequired
	}
	tokens, requestLimits, err := splitLegacyRateLimitRequest((*UpdateRateLimitRequest)(rl), requestLimits)
	if err != nil || tokens == nil || tokens.TokenMaxLimit == nil {
		return nil, requestLimits, err
	}
	return (*CreateRateLimitRequest)(tokens), requestLimits, nil
}

// holderRateLimitUpdate is how updateHolderRateLimit left a holder's rate_limit_id.
type holderRateLimitUpdate struct {
	rateLimitID *string                           // the holder's rate_limit_id from now on
	rateLimit   *configstoreTables.TableRateLimit // the row it names
	deleteID    string                            // a row to delete once the holder no longer names it
	carry       *configstoreTables.TableRateLimit // a combined row's request part; see reconcileRequestLimits
	sharedID    string                            // a shared combined row the holder moved off; see restoreSharedRateLimit
}

// updateHolderRateLimit applies an update that sets a holder's rate limit or request limits to the
// row its rate_limit_id names. tokens is the token-only rate_limit, or nil when only request_limits
// were sent, which leaves the token limit as it is.
//
// A combined row, carrying a request limit an earlier release left on it (a row several holders
// share, which the migration could not split, or one propagated so), stops speaking for this holder's
// requests: the holder's request limits are exactly its request limits from now on. A row only this
// holder names drops its request fields; a shared row is left as it is for its other holders, and
// this holder moves to a token-only copy of it. Either way the row's request part is returned as
// carry, so a new request limit of the same period takes over its counter, and its live usage is
// written to the store first so the other holders reload it intact. A row left with no limit at all
// is deleted, or for a shared row simply not copied, except that keepsUncapped keeps (or copies) a
// row whose update still names a reset duration, as the virtual key and provider routes always have.
func (h *GovernanceHandler) updateHolderRateLimit(ctx context.Context, tx *gorm.DB, rateLimitID string, tokens *UpdateRateLimitRequest, keepsUncapped bool) (holderRateLimitUpdate, error) {
	row := configstoreTables.TableRateLimit{}
	if err := tx.First(&row, "id = ?", rateLimitID).Error; err != nil {
		return holderRateLimitUpdate{}, err
	}
	combined := row.RequestMaxLimit != nil && !row.IsRequestLimit()
	if !combined && tokens == nil {
		return holderRateLimitUpdate{rateLimitID: &row.ID, rateLimit: &row}, nil
	}
	tokenMax, tokenDur := row.TokenMaxLimit, row.TokenResetDuration
	if tokens != nil {
		tokenMax, tokenDur = tokens.TokenMaxLimit, tokens.TokenResetDuration
		if tokenMax != nil && tokenDur == nil {
			// An update sending only the maximum keeps the window, as applyRateLimitUpdate does.
			tokenDur = row.TokenResetDuration
		}
	}
	var update holderRateLimitUpdate
	shared := false
	if combined {
		// Without a live copy the stored usage stands.
		if live := h.manager.LoadRateLimit(ctx, row.ID); live != nil {
			row.TokenCurrentUsage, row.TokenLastReset = live.TokenCurrentUsage, live.TokenLastReset
			row.RequestCurrentUsage, row.RequestLastReset = live.RequestCurrentUsage, live.RequestLastReset
			row.RequestUsageResetEpoch = live.RequestUsageResetEpoch
			// Usage is the process's own state, so it is written straight to its columns.
			if err := tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", row.ID).Updates(map[string]any{
				"token_current_usage": row.TokenCurrentUsage, "request_current_usage": row.RequestCurrentUsage,
			}).Error; err != nil {
				return holderRateLimitUpdate{}, fmt.Errorf("failed to store the live usage of rate limit %s: %w", row.ID, err)
			}
			// The counters belong to the live windows, so their starts are stored with them, never moving
			// a stored start backward.
			for column, at := range map[string]time.Time{"token_last_reset": row.TokenLastReset, "request_last_reset": row.RequestLastReset} {
				if at.IsZero() {
					continue
				}
				if err := tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ? AND "+column+" < ?", row.ID, at).UpdateColumn(column, at).Error; err != nil {
					return holderRateLimitUpdate{}, fmt.Errorf("failed to store the live %s of rate limit %s: %w", column, row.ID, err)
				}
			}
		}
		carry := row
		update.carry = &carry
		// Counted as the migration split_request_limits_from_rate_limits counts them: across every
		// table with a rate_limit_id column, so a row any other table names is shared.
		references, err := configstore.CountRateLimitReferences(tx, []string{row.ID})
		if err != nil {
			return holderRateLimitUpdate{}, fmt.Errorf("failed to count the holders of rate limit %s: %w", row.ID, err)
		}
		shared = references[row.ID] > 1
	}
	// A holder left with no token cap keeps no row, unless its route keeps an uncapped one its update
	// still names a reset duration for.
	dropsRow := tokenMax == nil && (!keepsUncapped || tokens == nil || isRateLimitRemovalRequest(tokens))
	if shared {
		update.sharedID = row.ID
		if dropsRow {
			return update, nil
		}
		tokenCopy := configstoreTables.TableRateLimit{
			ID:                      uuid.NewString(),
			TokenMaxLimit:           tokenMax,
			TokenResetDuration:      tokenDur,
			TokenCurrentUsage:       row.TokenCurrentUsage,
			TokenLastReset:          row.TokenLastReset,
			RequestLastReset:        time.Now(),
			ExcludeCachedReadTokens: row.ExcludeCachedReadTokens,
			CreatedAt:               row.CreatedAt, // the window's lattice anchor, so an aligned copy keeps its boundaries
		}
		if tokens != nil && tokens.ExcludeCachedReadTokens != nil {
			tokenCopy.ExcludeCachedReadTokens = *tokens.ExcludeCachedReadTokens
		}
		if err := validateRateLimit(&tokenCopy); err != nil {
			return holderRateLimitUpdate{}, err
		}
		if err := h.configStore.CreateRateLimit(ctx, &tokenCopy, tx); err != nil {
			return holderRateLimitUpdate{}, err
		}
		update.rateLimitID, update.rateLimit = &tokenCopy.ID, &tokenCopy
		return update, nil
	}
	row.TokenMaxLimit, row.TokenResetDuration = tokenMax, tokenDur
	row.RequestMaxLimit, row.RequestResetDuration = nil, nil
	if dropsRow {
		update.deleteID = row.ID
		return update, nil
	}
	var exclude *bool
	if tokens != nil {
		exclude = tokens.ExcludeCachedReadTokens
	}
	applyExcludeCachedReadTokens(&row, exclude)
	if err := validateRateLimit(&row); err != nil {
		return holderRateLimitUpdate{}, err
	}
	if err := h.configStore.UpdateRateLimit(ctx, &row, tx); err != nil {
		return holderRateLimitUpdate{}, err
	}
	update.rateLimitID, update.rateLimit = &row.ID, &row
	return update, nil
}

// restoreSharedRateLimit puts a shared rate limit back in memory after a holder moved off it. The
// live store keeps a rate limit under one holder and drops it once that holder no longer names it,
// though the row's other holders still do; reading the row again puts it back under one of them, with
// the usage updateHolderRateLimit stored. The caller answers a failed reload as saved but not loaded.
func (h *GovernanceHandler) restoreSharedRateLimit(ctx context.Context, rateLimitID string) error {
	if rateLimitID == "" {
		return nil
	}
	return h.manager.ReloadRateLimit(ctx, rateLimitID)
}

// reconcileRequestLimits makes a holder's request limits the requested set, the way the budget
// reconcilers do for budgets: each request is validated and scoped (holderLevel says whether the holder covers every model on every provider, see validateRequestLimitScope), two requests
// sharing a reset period and scope are refused, and a request matches an existing rule by ID, else
// by reset period and scope. A matched rule is updated in place, which keeps its counter; an
// unmatched request creates a rule, owned through setOwner; an existing rule nothing matched is
// deleted. A created rule of the same reset period as carry, the request part of a combined rate
// limit the holder just left (see updateHolderRateLimit), and scope shared takes over its counter.
// It returns the reconciled rules for the caller to set on the holder before saving it.
func (h *GovernanceHandler) reconcileRequestLimits(ctx context.Context, tx *gorm.DB, existing []configstoreTables.TableRateLimit, requests []RequestLimitRequest, holderLevel bool, setOwner func(*configstoreTables.TableRateLimit), carry *configstoreTables.TableRateLimit) ([]configstoreTables.TableRateLimit, error) {
	requests = append([]RequestLimitRequest(nil), requests...)
	seen := make(map[string]bool, len(requests))
	claimedIDs := make(map[string]bool, len(requests))
	for i := range requests {
		r := &requests[i]
		if r.keepStoredWindow {
			if r.ResetDuration = storedRequestWindow(existing, carry); r.ResetDuration == "" {
				return nil, errLegacyRequestWindowRequired
			}
		}
		if err := validateRequestLimitScope(*r, holderLevel); err != nil {
			return nil, err
		}
		r.Scope = r.Scope.Normalize()
		if r.MaxLimit <= 0 {
			return nil, &badRequestError{err: fmt.Errorf("request limit max_limit must be greater than zero: %d", r.MaxLimit)}
		}
		if d, err := configstoreTables.ParseDuration(r.ResetDuration); err != nil || d <= 0 {
			return nil, &badRequestError{err: fmt.Errorf("invalid request limit reset duration (must be a positive duration): %s", r.ResetDuration)}
		}
		key := configstoreTables.LimitPeriodKey(r.ResetDuration, r.Scope)
		if seen[key] {
			return nil, &badRequestError{err: fmt.Errorf("duplicate reset_duration %s for scope %s in request_limits", r.ResetDuration, r.Scope)}
		}
		seen[key] = true
		if r.ID != "" {
			claimedIDs[r.ID] = true
		}
	}
	// As in buildBudgetLookup, a rule claimed by ID is never matched by period.
	byID := make(map[string]configstoreTables.TableRateLimit, len(existing))
	byPeriod := make(map[string]configstoreTables.TableRateLimit, len(existing))
	for _, rl := range existing {
		byID[rl.ID] = rl
		if !claimedIDs[rl.ID] {
			byPeriod[rl.RequestPeriodKey()] = rl
		}
	}
	reconciled := make([]configstoreTables.TableRateLimit, 0, len(requests))
	matched := make(map[string]bool, len(existing))
	now := time.Now()
	for _, r := range requests {
		maxLimit, duration := r.MaxLimit, r.ResetDuration
		var row configstoreTables.TableRateLimit
		found := false
		if r.ID != "" {
			if row, found = byID[r.ID]; !found {
				return nil, &badRequestError{err: fmt.Errorf("request limit %s does not belong to this entity", r.ID)}
			}
		} else {
			row, found = byPeriod[configstoreTables.LimitPeriodKey(r.ResetDuration, r.Scope)]
		}
		if found {
			delete(byID, row.ID)
			delete(byPeriod, row.RequestPeriodKey())
			row.RequestMaxLimit, row.RequestResetDuration, row.Scope = &maxLimit, &duration, r.Scope
			if err := h.configStore.UpdateRateLimit(ctx, &row, tx); err != nil {
				return nil, err
			}
			matched[row.ID] = true
		} else {
			row = configstoreTables.TableRateLimit{
				ID:                   uuid.NewString(),
				RequestMaxLimit:      &maxLimit,
				RequestResetDuration: &duration,
				Scope:                r.Scope,
				TokenLastReset:       now,
				RequestLastReset:     now,
			}
			setOwner(&row)
			if carry != nil && carry.RequestResetDuration != nil && r.Scope == configstoreTables.LimitScopeShared && *carry.RequestResetDuration == r.ResetDuration {
				row.RequestCurrentUsage, row.RequestLastReset = carry.RequestCurrentUsage, carry.RequestLastReset
				row.RequestUsageResetEpoch = carry.RequestUsageResetEpoch // the counter's reset evidence moves with it
				// CreatedAt anchors the reset windows, so the rule keeps the combined row's.
				if !carry.CreatedAt.IsZero() {
					row.CreatedAt = carry.CreatedAt
				}
				carry = nil
			}
			if err := h.configStore.CreateRateLimit(ctx, &row, tx); err != nil {
				return nil, err
			}
		}
		reconciled = append(reconciled, row)
	}
	for _, rl := range existing {
		if !matched[rl.ID] {
			if err := h.configStore.DeleteRateLimit(ctx, rl.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return nil, fmt.Errorf("failed to delete removed request limit: %w", err)
			}
		}
	}
	return reconciled, nil
}

// UpdateBudgetRequest represents the request body for updating a budget
type UpdateBudgetRequest struct {
	MaxLimit      *float64                             `json:"max_limit,omitempty"`
	ResetDuration *string                              `json:"reset_duration,omitempty"`
	ResetConfig   *configstoreTables.BudgetResetConfig `json:"reset_config,omitempty"`
}

// BudgetOverrideRequest replaces the active override on one budget.
type BudgetOverrideRequest struct {
	Amount float64                              `json:"amount"`
	Mode   configstoreTables.BudgetOverrideMode `json:"mode"`
	Cycles int                                  `json:"cycles,omitempty"`
}

// BudgetOverrideResponse returns the persisted budget and its additive effective limit.
type BudgetOverrideResponse struct {
	Budget            *configstoreTables.TableBudget `json:"budget"`
	EffectiveMaxLimit float64                        `json:"effective_max_limit"`
}

// CreateRateLimitRequest represents the request body for creating a rate limit using flexible approach
type CreateRateLimitRequest struct {
	TokenMaxLimit        *int64  `json:"token_max_limit,omitempty"`        // Maximum tokens allowed
	TokenResetDuration   *string `json:"token_reset_duration,omitempty"`   // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	RequestMaxLimit      *int64  `json:"request_max_limit,omitempty"`      // Maximum requests allowed
	RequestResetDuration *string `json:"request_reset_duration,omitempty"` // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	// ExcludeCachedReadTokens leaves prompt cache reads out of the token count.
	// A new rate limit counts cached reads when it is omitted.
	ExcludeCachedReadTokens *bool `json:"exclude_cached_read_tokens,omitempty"`
}

// UpdateRateLimitRequest represents the request body for updating a rate limit using flexible approach
type UpdateRateLimitRequest struct {
	TokenMaxLimit        *int64  `json:"token_max_limit,omitempty"`        // Maximum tokens allowed
	TokenResetDuration   *string `json:"token_reset_duration,omitempty"`   // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	RequestMaxLimit      *int64  `json:"request_max_limit,omitempty"`      // Maximum requests allowed
	RequestResetDuration *string `json:"request_reset_duration,omitempty"` // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	// ExcludeCachedReadTokens leaves prompt cache reads out of the token count.
	// Omitted keeps the stored value, false clears it, and a rate limit created by the update counts cached reads.
	ExcludeCachedReadTokens *bool `json:"exclude_cached_read_tokens,omitempty"`
}

// teamUpdateSetsOwnLimits reports whether this update would leave the team with a budget or a rate
// limit of its own.
//
// An empty budget list, or a rate limit carrying neither maximum, clears rather than sets: that is
// what an operator sends to take a team off its own limits, usually just before attaching an access
// profile, so it must not be read as setting one.
func teamUpdateSetsOwnLimits(req *UpdateTeamRequest) bool {
	if len(req.Budgets) > 0 || len(req.RequestLimits) > 0 {
		return true
	}
	return req.RateLimit != nil && (req.RateLimit.TokenMaxLimit != nil || req.RateLimit.RequestMaxLimit != nil)
}

// customerUpdateSetsOwnLimits reports whether this update would leave the customer with a budget or a
// rate limit of its own. It looks at all three ways an update can carry one: the budget list, the
// deprecated single budget, and the rate limit.
//
// Only an outright removal does not count - an empty list, a rate limit with neither maximum, or a
// deprecated budget carrying neither field. A deprecated budget that names just one field is not a
// removal: BudgetsFromSingleBudgetUpdate merges it with the stored budget and keeps the maximum already there.
func customerUpdateSetsOwnLimits(req *UpdateCustomerRequest) bool {
	if (req.Budgets != nil && len(*req.Budgets) > 0) || len(req.RequestLimits) > 0 {
		return true
	}
	if req.Budget != nil && !isBudgetRemovalRequest(req.Budget) {
		return true
	}
	return req.RateLimit != nil && (req.RateLimit.TokenMaxLimit != nil || req.RateLimit.RequestMaxLimit != nil)
}

// isBudgetRemovalRequest reports whether a deprecated single-budget update asks for the budget to be
// removed, which it does by naming no field at all. A request that names any field - including only
// reset_config - is an edit of the budget that is there, not a removal of it.
func isBudgetRemovalRequest(req *UpdateBudgetRequest) bool {
	return req != nil && req.MaxLimit == nil && req.ResetDuration == nil && req.ResetConfig == nil
}

// budgetLastReset returns the appropriate LastReset for a new budget.
// When calendarAligned is true it snaps to the start of the current calendar period
// (e.g. midnight on the 1st of the month for "1M"), otherwise it returns time.Now().
//
// Takes the budget rather than a bare duration string so a quarterly window snaps
// to the budget's own fiscal quarter. Passing only the duration would silently
// produce January quarters for a budget configured to start in any other month.
func budgetLastReset(calendarAligned bool, budget *configstoreTables.TableBudget) time.Time {
	if calendarAligned && budget != nil {
		return configstoreTables.GetCalendarPeriodStart(budget.ResetDuration, time.Now(), budget.QuarterStartMonth())
	}
	return time.Now()
}

// newBudgetFromRequest builds a fresh budget row from a create request, snapping
// LastReset to the owner's current calendar period when the owner is
// calendar-aligned. The caller sets the owner FK on the returned value.
//
// Every reconciler shares this one constructor rather than repeating the struct
// literal. Five near-identical literals is how a newly added field gets carried
// at four sites and quietly dropped at the fifth, and for a budget that failure
// is invisible: the row saves, the API returns it, and only the reset boundary
// is wrong.
func newBudgetFromRequest(req CreateBudgetRequest, calendarAligned bool) configstoreTables.TableBudget {
	budget := configstoreTables.TableBudget{
		ID:            uuid.NewString(),
		MaxLimit:      req.MaxLimit,
		ResetDuration: req.ResetDuration,
		ResetConfig:   req.ResetConfig,
		Scope:         req.Scope.Normalize(),
		CurrentUsage:  0,
	}
	budget.LastReset = budgetLastReset(calendarAligned, &budget)
	return budget
}

// applyResetConfigToExistingBudget copies a request's quarter definition onto an
// existing budget. The quarter start is configuration, so the request wins,
// exactly as it does for max_limit and reset_duration.
//
// It deliberately does NOT move LastReset onto the new fiscal boundary, for two
// reasons. UpdateBudget cannot persist such a move: it carries CurrentUsage and
// LastReset forward from the stored row on every config write, so that a
// config.json force-sync cannot replay stale zeroes over live accounting. Any
// boundary written here would be silently discarded, which is worse than not
// writing it.
//
// And it is unnecessary, because the reset path converges on its own. A budget
// is due when WindowStart(now) is after LastReset, and WindowStart already reads
// the new quarter start the moment this config lands. Moving a January-start
// budget to a February start on 9 August leaves LastReset on 1 July while
// WindowStart becomes 1 August, so the next reset tick - at most ten seconds
// later - resets it and stamps the new boundary through the runtime-owned path
// that is allowed to move it. Usage is zeroed by that reset, which is the honest
// outcome: under the new calendar the quarter genuinely began on 1 August.
func applyResetConfigToExistingBudget(budget *configstoreTables.TableBudget, req CreateBudgetRequest) {
	budget.ResetConfig = req.ResetConfig
}

func resetBudgetUsageIfRequested(budget *configstoreTables.TableBudget, reset bool, calendarAligned bool) {
	if !reset {
		return
	}
	budget.CurrentUsage = 0
	budget.LastReset = budgetLastReset(calendarAligned, budget)
}

func compareBudgetRequestDurations(left, right CreateBudgetRequest) bool {
	leftDuration, leftErr := configstoreTables.ParseDuration(left.ResetDuration)
	rightDuration, rightErr := configstoreTables.ParseDuration(right.ResetDuration)
	if leftErr == nil && rightErr == nil && leftDuration != rightDuration {
		return leftDuration < rightDuration
	}
	return left.ResetDuration < right.ResetDuration
}

func inheritUsageFromClosestShorterBudget(budget *configstoreTables.TableBudget, existing []configstoreTables.TableBudget, reset bool) {
	if reset {
		return
	}
	targetDuration, err := configstoreTables.ParseDuration(budget.ResetDuration)
	if err != nil {
		return
	}

	var closest *configstoreTables.TableBudget
	var closestDuration time.Duration
	for i := range existing {
		candidate := &existing[i]
		// Spend of one scope is not spend of another: an MCP budget must not open
		// already charged with model usage.
		if candidate.Scope.Normalize() != budget.Scope.Normalize() {
			continue
		}
		candidateDuration, err := configstoreTables.ParseDuration(candidate.ResetDuration)
		if err != nil || candidateDuration >= targetDuration {
			continue
		}
		if closest == nil || candidateDuration > closestDuration {
			closest = candidate
			closestDuration = candidateDuration
		}
	}
	if closest == nil {
		return
	}
	budget.CurrentUsage = closest.CurrentUsage
}

// buildBudgetLookup builds ID- and duration-keyed maps of existing budgets for
// the reconciliation pass. Rows whose ID is explicitly claimed by an
// ID-specified entry in requests are omitted from byDuration so a
// duration-only entry that sorts earlier cannot steal the row reserved for an
// ID-based rename (e.g. payload [{new 1d}, {ID:X→1w}] against existing
// {ID:X, "1d"}).
func buildBudgetLookup(existing []configstoreTables.TableBudget, requests []CreateBudgetRequest) (map[string]configstoreTables.TableBudget, map[string]configstoreTables.TableBudget) {
	claimedIDs := make(map[string]struct{}, len(requests))
	for _, r := range requests {
		if r.ID != "" {
			claimedIDs[r.ID] = struct{}{}
		}
	}
	byID := make(map[string]configstoreTables.TableBudget, len(existing))
	byDuration := make(map[string]configstoreTables.TableBudget, len(existing))
	for _, budget := range existing {
		if budget.ID != "" {
			byID[budget.ID] = budget
		}
		if _, claimed := claimedIDs[budget.ID]; claimed {
			continue
		}
		byDuration[configstoreTables.LimitPeriodKey(budget.ResetDuration, budget.Scope)] = budget
	}
	return byID, byDuration
}

func findExistingBudget(request CreateBudgetRequest, byID map[string]configstoreTables.TableBudget, byDuration map[string]configstoreTables.TableBudget) (configstoreTables.TableBudget, bool, error) {
	if request.ID != "" {
		existing, found := byID[request.ID]
		if !found {
			return configstoreTables.TableBudget{}, false, &badRequestError{err: fmt.Errorf("budget %s does not belong to this entity", request.ID)}
		}
		// Consume the matched row from both maps so a later iteration cannot
		// reuse it (e.g. renaming an existing budget by ID while the same
		// payload adds a new budget with the old duration).
		delete(byID, existing.ID)
		delete(byDuration, configstoreTables.LimitPeriodKey(existing.ResetDuration, existing.Scope))
		return existing, true, nil
	}
	existing, found := byDuration[configstoreTables.LimitPeriodKey(request.ResetDuration, request.Scope)]
	if found {
		delete(byID, existing.ID)
		delete(byDuration, configstoreTables.LimitPeriodKey(existing.ResetDuration, existing.Scope))
	}
	return existing, found, nil
}

// BudgetsFromSingleBudgetUpdate turns the deprecated single "budget" field of an update into the
// budget list the reconciler takes, so it is handled exactly as a "budgets" list would be. Fields
// the request leaves out are taken from existing, the one budget the owner holds (nil when it holds
// none). A request naming no field at all asks for the budget to be removed and yields an empty
// list. Returns nil when the merged budget would still lack a maximum or a window - a create that
// names only one of them - which callers answer as a bad request.
//
// Exported for routes outside this package that still accept the deprecated field.
func BudgetsFromSingleBudgetUpdate(req *UpdateBudgetRequest, existing *configstoreTables.TableBudget) *[]CreateBudgetRequest {
	if isBudgetRemovalRequest(req) {
		empty := []CreateBudgetRequest{}
		return &empty
	}
	b := CreateBudgetRequest{}
	if existing != nil {
		b.ID = existing.ID
		b.MaxLimit = existing.MaxLimit
		b.ResetDuration = existing.ResetDuration
		// Carried like the other two: an update that names only one field keeps the rest of the budget
		// as it is, and dropping the window settings here would silently move a quarterly budget's
		// fiscal start back to the default.
		b.ResetConfig = existing.ResetConfig
		b.Scope = existing.Scope
	}
	if req.MaxLimit != nil {
		b.MaxLimit = *req.MaxLimit
	}
	if req.ResetDuration != nil {
		b.ResetDuration = *req.ResetDuration
	}
	if req.ResetConfig != nil {
		b.ResetConfig = req.ResetConfig
	} else if !configstoreTables.IsQuarterlyDuration(b.ResetDuration) {
		// The kept quarter setting only means something on a quarterly window. An update that moves
		// the budget to another window without naming reset_config leaves it behind, rather than
		// carry it onto a window it is invalid for and have the save refuse the whole request.
		b.ResetConfig = nil
	}
	if b.MaxLimit == 0 || b.ResetDuration == "" {
		return nil
	}
	result := []CreateBudgetRequest{b}
	return &result
}

// IsBudgetRemovalRequest is the exported form of isBudgetRemovalRequest.
func IsBudgetRemovalRequest(req *UpdateBudgetRequest) bool {
	return isBudgetRemovalRequest(req)
}

// ValidateRateLimit is the exported form of validateRateLimit: a limit set to zero or below, or a
// window missing or unparsable on a set limit, is refused.
func ValidateRateLimit(rateLimit *configstoreTables.TableRateLimit) error {
	return validateRateLimit(rateLimit)
}

// applyRateLimitUpdate applies an update's rate limit onto the stored one. The request states the
// limits the owner keeps: a maximum left out is cleared along with its window, which is how an
// editor drops one limit and keeps the other. A maximum sent without a window keeps the window
// already stored rather than leaving the limit with none, which validation would refuse.
func applyRateLimitUpdate(rateLimit *configstoreTables.TableRateLimit, req *UpdateRateLimitRequest) {
	rateLimit.TokenMaxLimit = req.TokenMaxLimit
	if req.TokenMaxLimit == nil {
		rateLimit.TokenResetDuration = nil
	} else if req.TokenResetDuration != nil {
		rateLimit.TokenResetDuration = req.TokenResetDuration
	}
	rateLimit.RequestMaxLimit = req.RequestMaxLimit
	if req.RequestMaxLimit == nil {
		rateLimit.RequestResetDuration = nil
	} else if req.RequestResetDuration != nil {
		rateLimit.RequestResetDuration = req.RequestResetDuration
	}
	applyExcludeCachedReadTokens(rateLimit, req.ExcludeCachedReadTokens)
}

// applyExcludeCachedReadTokens sets a stored rate limit's cached read flag when a request names
// it. nil keeps the stored value: the update then takes the flag from the row it reads under its
// lock, so a flag saved after this handler read the row is not overwritten with the older copy.
func applyExcludeCachedReadTokens(rateLimit *configstoreTables.TableRateLimit, exclude *bool) {
	rateLimit.KeepStoredExcludeCachedReadTokens = exclude == nil
	if exclude != nil {
		rateLimit.ExcludeCachedReadTokens = *exclude
	}
}

// excludeCachedReadTokensOrDefault returns the cached read flag a new rate limit takes: the
// request's value, or false (cached reads count) when the request names none.
func excludeCachedReadTokensOrDefault(exclude *bool) bool {
	return exclude != nil && *exclude
}

func isRateLimitRemovalRequest(req *UpdateRateLimitRequest) bool {
	return req != nil && req.TokenMaxLimit == nil && req.RequestMaxLimit == nil &&
		req.TokenResetDuration == nil && req.RequestResetDuration == nil
}

// budgetUsageReset carries an operator's explicit "reset usage" choice through
// budget reconciliation and collects the budgets it was applied to.
//
// Two things make this necessary rather than a plain bool. UpdateBudget cannot
// clear usage - it copies CurrentUsage and LastReset back from the stored row on
// every config write, deliberately, so a config.json sync cannot replay stale
// values over live accounting - so the reset has to go through UpdateBudgetUsage,
// the store method that owns that column. And the in-memory governance store is
// what actually enforces spend, so the caller needs the list of budgets to clear
// there once the transaction has committed.
//
// A nil pointer means the caller is not resetting anything.
type budgetUsageReset struct {
	requested bool
	budgetIDs []string
}

// BudgetUsageReset is the exported name of the usage-reset carrier, for builds that reconcile
// budgets on owners of their own through ReconcileOwnedBudgets.
type BudgetUsageReset = budgetUsageReset

// NewBudgetUsageReset builds a carrier that zeroes usage on every reconciled budget when requested
// is true, and does nothing otherwise.
func NewBudgetUsageReset(requested bool) *BudgetUsageReset {
	return &budgetUsageReset{requested: requested}
}

// BudgetIDs lists the budgets whose persisted usage was zeroed, for the in-memory pass that follows
// the transaction. Empty when nothing was reset.
func (r *budgetUsageReset) BudgetIDs() []string {
	if r == nil {
		return nil
	}
	return r.budgetIDs
}

// apply zeroes one budget's persisted usage and records it for the in-memory
// pass. No-op when the operator did not ask for a reset.
func (r *budgetUsageReset) apply(ctx context.Context, store configstore.ConfigStore, budgetID string, tx *gorm.DB) error {
	if r == nil || !r.requested {
		return nil
	}
	if err := store.UpdateBudgetUsage(ctx, budgetID, 0, tx); err != nil {
		return fmt.Errorf("failed to reset usage for budget %s: %w", budgetID, err)
	}
	r.budgetIDs = append(r.budgetIDs, budgetID)
	return nil
}

// adoptCalendarAlignment re-anchors an owner's open windows after calendar
// alignment was switched on, and is a no-op on every other write.
//
// The switch is otherwise destructive. The reset sweep treats a window as due
// whenever its boundary is later than its last reset, and a freshly aligned window
// is measured against the most recent calendar boundary, so anything that opened
// before that boundary is due immediately and its usage is cleared on the next
// tick. For a monthly budget that is most of the month.
//
// Adoption moves each window's boundary forward onto the grid instead, which the
// forward-only guard permits, so the window reads as current and its usage
// survives until the next real boundary. Every window is judged on its own
// duration, so a monthly budget can adopt while an hourly counter beside it stays
// rolling untouched.
//
// Runs after the in-memory reload, for the same reason the usage reset does: the
// reload carries cached values forward and would otherwise overwrite the change.
func (h *GovernanceHandler) adoptCalendarAlignment(ctx context.Context, switchedOn bool, owner BudgetUsageResetOwner, budgets []configstoreTables.TableBudget, rateLimitID *string, requestLimits []configstoreTables.TableRateLimit) error {
	if !switchedOn {
		return nil
	}
	budgetIDs := make([]string, 0, len(budgets))
	for _, budget := range budgets {
		budgetIDs = append(budgetIDs, budget.ID)
	}
	var rateLimitIDs []string
	if rateLimitID != nil && *rateLimitID != "" {
		rateLimitIDs = append(rateLimitIDs, *rateLimitID)
	}
	for _, rl := range requestLimits {
		rateLimitIDs = append(rateLimitIDs, rl.ID)
	}
	return h.manager.AdoptCalendarAlignmentInMemory(ctx, owner, budgetIDs, rateLimitIDs)
}

// withRequestLimits lists a holder's rate limit and request limits for OverlayLiveUsage, which
// changes them in place.
func withRequestLimits(rateLimit *configstoreTables.TableRateLimit, requestLimits []configstoreTables.TableRateLimit) []*configstoreTables.TableRateLimit {
	rateLimits := make([]*configstoreTables.TableRateLimit, 0, len(requestLimits)+1)
	rateLimits = append(rateLimits, rateLimit)
	for i := range requestLimits {
		rateLimits = append(rateLimits, &requestLimits[i])
	}
	return rateLimits
}

// overlayVirtualKeyUsage is the manager's OverlayLiveUsage over every tier a key's response shows: the key's own
// limits, each provider config's and those of each per-model budget under it.
func (h *GovernanceHandler) overlayVirtualKeyUsage(ctx context.Context, vk *configstoreTables.TableVirtualKey) {
	if vk == nil {
		return
	}
	budgets := [][]configstoreTables.TableBudget{vk.Budgets}
	rateLimits := withRequestLimits(vk.RateLimit, vk.RequestLimits)
	for i := range vk.ProviderConfigs {
		pc := &vk.ProviderConfigs[i]
		budgets = append(budgets, pc.Budgets)
		rateLimits = append(rateLimits, withRequestLimits(pc.RateLimit, pc.RequestLimits)...)
		for j := range pc.ModelBudgets {
			budgets = append(budgets, pc.ModelBudgets[j].Budgets)
			rateLimits = append(rateLimits, withRequestLimits(pc.ModelBudgets[j].RateLimit, pc.ModelBudgets[j].RequestLimits)...)
		}
	}
	h.manager.OverlayLiveUsage(ctx, budgets, rateLimits)
}

// NewBudgetUsage says what usage a budget the reconciler creates starts with.
type NewBudgetUsage int

const (
	// NewBudgetStartsAtZero starts every new budget at zero usage. Teams have always worked this way.
	NewBudgetStartsAtZero NewBudgetUsage = iota
	// NewBudgetInheritsShorterWindow starts a new budget with the usage of the owner's closest shorter
	// window, since that spend happened inside the new window too. Customers and model configs have
	// always worked this way.
	NewBudgetInheritsShorterWindow
)

// ReconcileOwnedBudgets upserts the desired set of budgets one owner holds, preserving usage on
// matched rows (by id, else by reset window), starting new rows as newBudgetUsage says, and deleting
// rows the request no longer names. It returns the reconciled set; the caller stores it on the owner.
// setOwner stamps the owner column on every newly created row.
//
// Exported for builds whose owners live outside this package: an owner reconciled through this one
// path gets the same matching, validation and usage-reset rules a team or customer does, so a field
// added here is carried for every owner rather than for the ones someone remembered.
//
// The request-shape checks (a negative limit, an unparsable or repeated window, an id the owner does
// not hold) come back as bad-request errors (see IsBadRequestError), exactly as the customer and
// model-config routes have always answered them. A row the store's own validation refuses comes back
// as returned, as it always has; a caller wanting a 400 for that validates the request first.
//
// Must run inside the caller's transaction, the one that saves the owner: the budget writes and the
// owner's row commit or roll back together. A nil tx is refused rather than handed to the store, which
// reads an explicit nil as a transaction it was given and would dereference it.
func ReconcileOwnedBudgets(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, existing []configstoreTables.TableBudget, requests []CreateBudgetRequest, calendarAligned bool, setOwner func(*configstoreTables.TableBudget), usageReset *BudgetUsageReset, newBudgetUsage NewBudgetUsage) ([]configstoreTables.TableBudget, error) {
	if tx == nil {
		return nil, errors.New("reconciling an owner's budgets requires the transaction that saves the owner")
	}
	seenDurations := make(map[string]bool, len(requests))
	for _, b := range requests {
		// Zero is refused here too: the row validation below refuses it anyway, but as a plain error that
		// routes answer with 500, and a zero limit is the caller's mistake, not the server's.
		if b.MaxLimit <= 0 {
			return nil, &badRequestError{err: fmt.Errorf("budget max_limit must be greater than zero: %.2f", b.MaxLimit)}
		}
		if d, err := configstoreTables.ParseDuration(b.ResetDuration); err != nil || d <= 0 {
			return nil, &badRequestError{err: fmt.Errorf("invalid reset duration (must be a positive duration): %s", b.ResetDuration)}
		}
		if err := validateBudgetRequestScope(b, true); err != nil {
			return nil, err
		}
		// A reset period may appear once per scope: a shared and an mcp budget may share one.
		key := configstoreTables.LimitPeriodKey(b.ResetDuration, b.Scope)
		if seenDurations[key] {
			return nil, duplicateBudgetPeriodError(b)
		}
		seenDurations[key] = true
	}

	existingByID, existingByDuration := buildBudgetLookup(existing, requests)
	var reconciled []configstoreTables.TableBudget
	matchedIDs := make(map[string]bool)
	for _, b := range requests {
		match, found, err := findExistingBudget(b, existingByID, existingByDuration)
		if err != nil {
			return nil, err
		}
		if found {
			match.MaxLimit = b.MaxLimit
			match.ResetDuration = b.ResetDuration
			match.Scope = b.Scope.Normalize()
			applyResetConfigToExistingBudget(&match, b)
			if err := validateBudget(&match); err != nil {
				return nil, err
			}
			if err := store.UpdateBudget(ctx, &match, tx); err != nil {
				return nil, err
			}
			// Usage is runtime-owned, so UpdateBudget above cannot clear it. Route
			// the operator's explicit choice through the method that owns the column.
			if err := usageReset.apply(ctx, store, match.ID, tx); err != nil {
				return nil, err
			}
			if usageReset != nil && usageReset.requested {
				match.CurrentUsage = 0
			}
			reconciled = append(reconciled, match)
			matchedIDs[match.ID] = true
		} else {
			budget := newBudgetFromRequest(b, calendarAligned)
			if setOwner != nil {
				setOwner(&budget)
			}
			// When the owner inherits, a new window starts with the spend already counted in the closest
			// shorter window it contains, since that money was spent inside it too - unless the operator
			// chose to reset usage on this edit, which starts every budget it touches, new ones included,
			// at zero.
			if newBudgetUsage == NewBudgetInheritsShorterWindow {
				inheritUsageFromClosestShorterBudget(&budget, existing, usageReset != nil && usageReset.requested)
			}
			if err := validateBudget(&budget); err != nil {
				return nil, err
			}
			if err := store.CreateBudget(ctx, &budget, tx); err != nil {
				return nil, err
			}
			reconciled = append(reconciled, budget)
		}
	}
	// Delete budgets no longer present.
	for _, old := range existing {
		if !matchedIDs[old.ID] {
			if err := store.DeleteBudget(ctx, old.ID, tx); err != nil {
				return nil, fmt.Errorf("failed to delete removed budget: %w", err)
			}
		}
	}
	return reconciled, nil
}

// reconcileModelConfigBudgets upserts the desired set of budgets owned by a model config
// (via TableBudget.ModelConfigID), preserving usage on matched rows and deleting removed
// ones. It mutates mc.Budgets to the reconciled set. The model config row must already
// exist (callers create it first). Mirrors the VK/team multi-budget reconciliation.
func (h *GovernanceHandler) reconcileModelConfigBudgets(ctx context.Context, tx *gorm.DB, mc *configstoreTables.TableModelConfig, requests []CreateBudgetRequest, usageReset *budgetUsageReset) error {
	// MCP tool executions are charged only by a holder-level row (model "*", no provider), so an mcp
	// budget is refused on any other; the shared reconciler accepts it for every owner it serves.
	if !mc.IsHolderLevel() {
		for _, b := range requests {
			if err := validateBudgetRequestScope(b, false); err != nil {
				return err
			}
		}
	}
	reconciled, err := ReconcileOwnedBudgets(ctx, h.configStore, tx, mc.Budgets, requests, mc.CalendarAligned, func(b *configstoreTables.TableBudget) {
		b.ModelConfigID = &mc.ID
	}, usageReset, NewBudgetInheritsShorterWindow)
	if err != nil {
		return err
	}
	mc.Budgets = reconciled
	return nil
}

// reconcileModelConfigRequestLimits makes a model config's request limits the requested set, scoped
// by the config's tier (any scope on the holder-level row, shared or model elsewhere). The model config row
// must already exist. It mutates mc.RequestLimits to the reconciled set.
func (h *GovernanceHandler) reconcileModelConfigRequestLimits(ctx context.Context, tx *gorm.DB, mc *configstoreTables.TableModelConfig, requests []RequestLimitRequest, carry *configstoreTables.TableRateLimit) error {
	reconciled, err := h.reconcileRequestLimits(ctx, tx, mc.RequestLimits, requests, mc.IsHolderLevel(),
		func(rl *configstoreTables.TableRateLimit) { rl.ModelConfigID = &mc.ID }, carry)
	if err != nil {
		return err
	}
	mc.RequestLimits = reconciled
	return nil
}

// reconcileCustomerBudgets upserts the desired set of budgets owned by a customer
// (via TableBudget.CustomerID), preserving usage on matched rows and deleting removed ones.
// It mutates customer.Budgets to the reconciled set. Mirrors reconcileModelConfigBudgets.
func (h *GovernanceHandler) reconcileCustomerBudgets(ctx context.Context, tx *gorm.DB, customer *configstoreTables.TableCustomer, requests []CreateBudgetRequest, usageReset *budgetUsageReset) error {
	cid := customer.ID
	reconciled, err := ReconcileOwnedBudgets(ctx, h.configStore, tx, customer.Budgets, requests, customer.CalendarAligned, func(b *configstoreTables.TableBudget) {
		b.CustomerID = &cid
	}, usageReset, NewBudgetInheritsShorterWindow)
	if err != nil {
		return err
	}
	customer.Budgets = reconciled
	return nil
}

// vkModelConfigDesired is the desired governance state for one VK-scoped model config tier
// (provider=nil for the VK top-level, or a specific provider). The *Provided flags distinguish
// "leave unchanged" (false, used by partial VK updates) from "set to the given value" (true).
// The rateLimit carries only the limit/duration fields (no ID/usage).
type vkModelConfigDesired struct {
	provider *string
	// modelName is the model tier this config governs. Empty defaults to the "*" all-models
	// tier (VK top-level / per-provider); a concrete model name targets a per-model budget.
	modelName             string
	budgetsProvided       bool
	budgets               []CreateBudgetRequest
	rateLimitProvided     bool
	rateLimitRemove       bool
	rateLimit             *UpdateRateLimitRequest
	requestLimitsProvided bool // like budgetsProvided: false leaves the request limits unchanged
	requestLimits         []RequestLimitRequest
	// reconcileModelBudgets applies to a provider's "*" tier entry: when true the request's
	// per-model budgets for this provider are authoritative and configs absent from them are
	// pruned; when false (model_budgets omitted) existing per-model configs are left untouched.
	reconcileModelBudgets bool
}

// modelNameOrAll returns the desired model tier, defaulting to the "*" all-models tier.
func (d vkModelConfigDesired) modelNameOrAll() string {
	if d.modelName == "" {
		return configstoreTables.ModelConfigAllModels
	}
	return d.modelName
}

// syncVKGovernanceToModelConfigs folds a virtual key's governance (top-level + per-provider
// budgets/rate-limits) into VK-scoped model configs, the single source of truth. It reconciles
// the top-level and per-provider configs and removes configs for providers no longer configured.
// Must run inside the VK create/update transaction. reconcileProviders controls per-provider
// handling: true treats perProvider as the full desired set (reconciling and removing absent
// providers); false leaves all per-provider configs untouched (for a partial VK update that
// omits provider_configs).
// shared, when not nil, collects the shared rate limits the key's tiers moved off, for the caller to
// restore once the key is reloaded (restoreSharedRateLimit).
func (h *GovernanceHandler) syncVKGovernanceToModelConfigs(ctx context.Context, tx *gorm.DB, vk *configstoreTables.TableVirtualKey, top vkModelConfigDesired, perProvider []vkModelConfigDesired, reconcileProviders bool, usageReset *budgetUsageReset, shared *[]string) error {
	if err := h.reconcileVKModelConfig(ctx, tx, vk, top, usageReset, shared); err != nil {
		return err
	}
	if !reconcileProviders {
		return nil
	}
	// Keyed by provider + model tier so both the per-provider "*" config and each per-model
	// config are retained; everything else under this VK's providers is reconciled away.
	keep := make(map[string]bool, len(perProvider))
	configuredProviders := make(map[string]bool)
	pruneModelBudgets := make(map[string]bool)
	for _, pg := range perProvider {
		if pg.provider == nil {
			continue
		}
		keep[*pg.provider+"\x00"+pg.modelNameOrAll()] = true
		if pg.modelName == "" {
			configuredProviders[*pg.provider] = true
			if pg.reconcileModelBudgets {
				pruneModelBudgets[*pg.provider] = true
			}
		}
		if err := h.reconcileVKModelConfig(ctx, tx, vk, pg, usageReset, shared); err != nil {
			return err
		}
	}
	// Delete VK-scoped provider model configs that are no longer desired: all tiers for a
	// provider dropped from the VK, plus per-model configs pruned from a provider whose
	// model_budgets set was supplied. Per-model configs of a still-configured provider whose
	// model_budgets were omitted are left untouched (e.g. ones set via the model-config API).
	var existing []configstoreTables.TableModelConfig
	if err := tx.Preload("Budgets").Preload("RequestLimits").
		Where("scope = ? AND scope_id = ? AND provider IS NOT NULL",
			configstoreTables.ModelConfigScopeVirtualKey, vk.ID).
		Find(&existing).Error; err != nil {
		return err
	}
	for i := range existing {
		mc := &existing[i]
		if mc.Provider == nil || keep[*mc.Provider+"\x00"+mc.ModelName] {
			continue
		}
		isModelTier := mc.ModelName != configstoreTables.ModelConfigAllModels
		if isModelTier && configuredProviders[*mc.Provider] && !pruneModelBudgets[*mc.Provider] {
			continue
		}
		if err := h.deleteVKModelConfig(ctx, tx, mc); err != nil {
			return err
		}
	}
	return nil
}

// reconcileVKModelConfig reconciles a single VK-scoped model config to the desired state.
func (h *GovernanceHandler) reconcileVKModelConfig(ctx context.Context, tx *gorm.DB, vk *configstoreTables.TableVirtualKey, d vkModelConfigDesired, usageReset *budgetUsageReset, shared *[]string) error {
	modelName := d.modelNameOrAll()
	q := tx.Preload("Budgets").Preload("RequestLimits").Where("scope = ? AND scope_id = ? AND model_name = ?",
		configstoreTables.ModelConfigScopeVirtualKey, vk.ID, modelName)
	if d.provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *d.provider)
	}
	var existingList []configstoreTables.TableModelConfig
	if err := q.Limit(1).Find(&existingList).Error; err != nil {
		return err
	}
	isNew := len(existingList) == 0

	var mc configstoreTables.TableModelConfig
	if isNew {
		mc = configstoreTables.TableModelConfig{
			ID:              uuid.NewString(),
			ModelName:       modelName,
			Provider:        d.provider,
			Scope:           configstoreTables.ModelConfigScopeVirtualKey,
			ScopeID:         &vk.ID,
			CalendarAligned: vk.CalendarAligned,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}
	} else {
		mc = existingList[0]
		mc.CalendarAligned = vk.CalendarAligned // keep in sync with the owning VK
	}

	// Rate limit (mc references it via RateLimitID, so resolve before persisting the mc).
	var rateLimitIDToDelete string
	var requestLimitCarry *configstoreTables.TableRateLimit
	if mc.RateLimitID != nil && (d.rateLimitProvided || d.requestLimitsProvided) {
		// The token limit lands on the existing row; see updateHolderRateLimit.
		var tokens *UpdateRateLimitRequest
		if d.rateLimitProvided {
			tokens = &UpdateRateLimitRequest{}
			if !d.rateLimitRemove {
				tokens.TokenMaxLimit, tokens.TokenResetDuration = d.rateLimit.TokenMaxLimit, d.rateLimit.TokenResetDuration
				tokens.ExcludeCachedReadTokens = d.rateLimit.ExcludeCachedReadTokens
			}
		}
		update, err := h.updateHolderRateLimit(ctx, tx, *mc.RateLimitID, tokens, true)
		if err != nil {
			return err
		}
		mc.RateLimitID, mc.RateLimit = update.rateLimitID, update.rateLimit
		rateLimitIDToDelete, requestLimitCarry = update.deleteID, update.carry
		if update.sharedID != "" && shared != nil {
			*shared = append(*shared, update.sharedID)
		}
	} else if d.rateLimitProvided && !d.rateLimitRemove {
		// Adopt the VK's existing rate limit (config.json flow) instead of creating a duplicate.
		if isNew && vk.RateLimitID != nil {
			rl := configstoreTables.TableRateLimit{}
			if err := tx.First(&rl, "id = ?", *vk.RateLimitID).Error; err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			} else {
				rl.TokenMaxLimit = d.rateLimit.TokenMaxLimit
				rl.TokenResetDuration = d.rateLimit.TokenResetDuration
				rl.RequestMaxLimit = d.rateLimit.RequestMaxLimit
				rl.RequestResetDuration = d.rateLimit.RequestResetDuration
				applyExcludeCachedReadTokens(&rl, d.rateLimit.ExcludeCachedReadTokens)
				if err := validateRateLimit(&rl); err != nil {
					return err
				}
				if err := h.configStore.UpdateRateLimit(ctx, &rl, tx); err != nil {
					return err
				}
				if err := tx.Model(&configstoreTables.TableVirtualKey{}).
					Where("id = ?", vk.ID).
					Update("rate_limit_id", nil).Error; err != nil {
					return fmt.Errorf("failed to clear VK rate limit reference: %w", err)
				}
				vk.RateLimitID = nil
				mc.RateLimitID = &rl.ID
				mc.RateLimit = &rl
			}
		}
		if mc.RateLimitID == nil {
			rl := configstoreTables.TableRateLimit{
				ID:                      uuid.NewString(),
				TokenMaxLimit:           d.rateLimit.TokenMaxLimit,
				TokenResetDuration:      d.rateLimit.TokenResetDuration,
				RequestMaxLimit:         d.rateLimit.RequestMaxLimit,
				RequestResetDuration:    d.rateLimit.RequestResetDuration,
				ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(d.rateLimit.ExcludeCachedReadTokens),
				TokenLastReset:          time.Now(),
				RequestLastReset:        time.Now(),
			}
			if err := validateRateLimit(&rl); err != nil {
				return err
			}
			if err := h.configStore.CreateRateLimit(ctx, &rl, tx); err != nil {
				return err
			}
			mc.RateLimitID = &rl.ID
			mc.RateLimit = &rl
		}
	}

	// Resulting budget count: the desired set if provided, else the existing set.
	finalBudgetCount := len(mc.Budgets)
	if d.budgetsProvided {
		finalBudgetCount = len(d.budgets)
	}
	finalRequestLimitCount := len(mc.RequestLimits)
	if d.requestLimitsProvided {
		finalRequestLimitCount = len(d.requestLimits)
	}
	hasGovernance := mc.RateLimitID != nil || finalBudgetCount > 0 || finalRequestLimitCount > 0

	if !hasGovernance {
		// No governance left → drop the model config (and its budgets and request limits) if it existed.
		if !isNew {
			for i := range mc.Budgets {
				if err := h.configStore.DeleteBudget(ctx, mc.Budgets[i].ID, tx); err != nil {
					return err
				}
			}
			for i := range mc.RequestLimits {
				if err := h.configStore.DeleteRateLimit(ctx, mc.RequestLimits[i].ID, tx); err != nil {
					return err
				}
			}
			if err := tx.Delete(&configstoreTables.TableModelConfig{}, "id = ?", mc.ID).Error; err != nil {
				return err
			}
		}
		if rateLimitIDToDelete != "" {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
				return err
			}
		}
		return nil
	}

	// Persist the mc (create or update) before touching budgets, which FK to it.
	if isNew {
		if err := h.configStore.CreateModelConfig(ctx, &mc, tx); err != nil {
			return err
		}
		// Adopt standalone VK budgets (config.json flow) into this MC so UpdateBudget sees the correct owner.
		if len(vk.Budgets) > 0 && d.provider == nil {
			ids := make([]string, len(vk.Budgets))
			for i, b := range vk.Budgets {
				ids[i] = b.ID
			}
			// Only the owner moves. Skip hooks: TableBudget.BeforeSave would validate the zero-value
			// model passed to Model() and reject its empty ResetDuration.
			if err := tx.Session(&gorm.Session{SkipHooks: true}).Model(&configstoreTables.TableBudget{}).
				Where("id IN ? AND virtual_key_id = ?", ids, vk.ID).
				Updates(map[string]interface{}{
					"model_config_id": mc.ID,
					"virtual_key_id":  nil,
					"updated_at":      time.Now(),
				}).Error; err != nil {
				return fmt.Errorf("failed to adopt standalone VK budgets into model config: %w", err)
			}
			if err := tx.Where("model_config_id = ?", mc.ID).Find(&mc.Budgets).Error; err != nil {
				return fmt.Errorf("failed to reload adopted budgets for model config: %w", err)
			}
		}
	} else {
		mc.UpdatedAt = time.Now()
		if err := h.configStore.UpdateModelConfig(ctx, &mc, tx); err != nil {
			return err
		}
	}

	if d.budgetsProvided {
		if err := h.reconcileModelConfigBudgets(ctx, tx, &mc, d.budgets, usageReset); err != nil {
			return err
		}
	}
	if d.requestLimitsProvided {
		if err := h.reconcileModelConfigRequestLimits(ctx, tx, &mc, d.requestLimits, requestLimitCarry); err != nil {
			return err
		}
	}

	if rateLimitIDToDelete != "" {
		if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
			return err
		}
	}
	return nil
}

// deleteVKModelConfig removes a VK-scoped model config and its owned
// budgets/rate-limit (used when a provider config is removed from the VK).
func (h *GovernanceHandler) deleteVKModelConfig(ctx context.Context, tx *gorm.DB, mc *configstoreTables.TableModelConfig) error {
	for i := range mc.Budgets {
		if err := h.configStore.DeleteBudget(ctx, mc.Budgets[i].ID, tx); err != nil {
			return err
		}
	}
	for i := range mc.RequestLimits {
		if err := h.configStore.DeleteRateLimit(ctx, mc.RequestLimits[i].ID, tx); err != nil {
			return err
		}
	}
	rlID := mc.RateLimitID
	if err := tx.Delete(&configstoreTables.TableModelConfig{}, "id = ?", mc.ID).Error; err != nil {
		return err
	}
	if rlID != nil {
		if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", *rlID).Error; err != nil {
			return err
		}
	}
	return nil
}

// tokenRateLimit builds the transient rate limit settings the VK governance sync applies, carrying a
// token limit only: request limits live in request_limits, not on the rate limit. A nil exclude keeps
// a stored limit's cached read flag and leaves a new one counting cached reads.
func tokenRateLimit(tokenMax *int64, tokenDur *string, exclude *bool) *UpdateRateLimitRequest {
	return &UpdateRateLimitRequest{
		TokenMaxLimit:           tokenMax,
		TokenResetDuration:      tokenDur,
		ExcludeCachedReadTokens: exclude,
	}
}

// maxVKModelBudgetsPerProvider bounds how many per-model budget groups a single provider
// config on a VK may declare. Mirrors the access-profile limit.
const maxVKModelBudgetsPerProvider = 100

// validateVKModelBudgetNames enforces the per-provider model-budget invariants: at most
// maxVKModelBudgetsPerProvider groups, and non-empty, unique (trimmed), non-wildcard model names.
func validateVKModelBudgetNames(provider string, names []string) error {
	if len(names) > maxVKModelBudgetsPerProvider {
		return &badRequestError{err: fmt.Errorf("model_budgets for provider %s exceeds maximum of %d", provider, maxVKModelBudgetsPerProvider)}
	}
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		name := strings.TrimSpace(n)
		if name == "" {
			return &badRequestError{err: fmt.Errorf("model_budgets for provider %s contains an entry with an empty model name", provider)}
		}
		if name == configstoreTables.ModelConfigAllModels {
			return &badRequestError{err: fmt.Errorf("model_budgets for provider %s cannot target the %q wildcard tier", provider, configstoreTables.ModelConfigAllModels)}
		}
		if _, dup := seen[name]; dup {
			return &badRequestError{err: fmt.Errorf("model_budgets for provider %s contains duplicate model %q", provider, name)}
		}
		seen[name] = struct{}{}
	}
	return nil
}

// buildVKCreateModelBudgets validates and folds a provider config's per-model budgets (create form)
// into per-model desired model-config states under the given provider.
func buildVKCreateModelBudgets(provider *string, providerName string, mbs []vkModelBudgetRequest) ([]vkModelConfigDesired, error) {
	names := make([]string, len(mbs))
	for i := range mbs {
		names[i] = mbs[i].ModelName
	}
	if err := validateVKModelBudgetNames(providerName, names); err != nil {
		return nil, err
	}
	out := make([]vkModelConfigDesired, 0, len(mbs))
	for _, mb := range mbs {
		tokenLimit, requestLimits, err := splitLegacyCreateRateLimitRequest(mb.RateLimit, mb.RequestLimits)
		if err != nil {
			return nil, err
		}
		var rl *UpdateRateLimitRequest
		if tokenLimit != nil {
			rl = tokenRateLimit(tokenLimit.TokenMaxLimit, tokenLimit.TokenResetDuration, tokenLimit.ExcludeCachedReadTokens)
		}
		out = append(out, vkModelConfigDesired{
			provider:              provider,
			modelName:             strings.TrimSpace(mb.ModelName),
			budgetsProvided:       true,
			budgets:               mb.Budgets,
			rateLimitProvided:     tokenLimit != nil,
			rateLimit:             rl,
			requestLimitsProvided: true,
			requestLimits:         requestLimits,
		})
	}
	return out, nil
}

// buildVKUpdateModelBudgets is buildVKCreateModelBudgets for the update form, where a rate limit
// may be explicitly removed. The supplied list is the full desired set for the provider; models
// absent from it are reconciled away by syncVKGovernanceToModelConfigs. A model's request limits
// are left as they are when its entry sends neither request_limits nor rate_limit.
func buildVKUpdateModelBudgets(provider *string, providerName string, mbs []vkModelBudgetUpdateRequest) ([]vkModelConfigDesired, error) {
	names := make([]string, len(mbs))
	for i := range mbs {
		names[i] = mbs[i].ModelName
	}
	if err := validateVKModelBudgetNames(providerName, names); err != nil {
		return nil, err
	}
	out := make([]vkModelConfigDesired, 0, len(mbs))
	for _, mb := range mbs {
		tokenLimit, requestLimits, err := splitLegacyRateLimitRequest(mb.RateLimit, mb.RequestLimits)
		if err != nil {
			return nil, err
		}
		rlRemove := false
		var rl *UpdateRateLimitRequest
		if tokenLimit != nil {
			if isRateLimitRemovalRequest(tokenLimit) {
				rlRemove = true
			} else {
				rl = tokenRateLimit(tokenLimit.TokenMaxLimit, tokenLimit.TokenResetDuration, tokenLimit.ExcludeCachedReadTokens)
			}
		}
		out = append(out, vkModelConfigDesired{
			provider:              provider,
			modelName:             strings.TrimSpace(mb.ModelName),
			budgetsProvided:       true,
			budgets:               mb.Budgets,
			rateLimitProvided:     tokenLimit != nil,
			rateLimitRemove:       rlRemove,
			rateLimit:             rl,
			requestLimitsProvided: requestLimits != nil,
			requestLimits:         requestLimits,
		})
	}
	return out, nil
}

// vkModelConfigIndexKey builds a lookup key for a VK-scoped model config by scope target + provider.
func vkModelConfigIndexKey(scopeID string, provider *string) string {
	if provider == nil {
		return scopeID + "|"
	}
	return scopeID + "|" + *provider
}

// applyVKGovernanceFromModelConfigs repopulates a VK's (and each provider config's) budgets and
// rate-limit from the VK-scoped model configs that own them — for serialization only (so the VK
// sheet still renders the governance it edits). byKey holds the "*" (all-models) configs keyed by
// vkModelConfigIndexKey; perModelByKey holds each provider's per-model budgets keyed the same way.
// The reverse of syncVKGovernanceToModelConfigs.
func applyVKGovernanceFromModelConfigs(vk *configstoreTables.TableVirtualKey, byKey map[string]*configstoreTables.TableModelConfig, perModelByKey map[string][]configstoreTables.VKProviderModelBudget) {
	if mc := byKey[vkModelConfigIndexKey(vk.ID, nil)]; mc != nil {
		vk.Budgets = mc.Budgets
		vk.RateLimit = mc.RateLimit
		vk.RateLimitID = mc.RateLimitID
		vk.RequestLimits = mc.RequestLimits
	}
	for i := range vk.ProviderConfigs {
		pc := &vk.ProviderConfigs[i]
		if mc := byKey[vkModelConfigIndexKey(vk.ID, &pc.Provider)]; mc != nil {
			pc.Budgets = mc.Budgets
			pc.RateLimit = mc.RateLimit
			pc.RateLimitID = mc.RateLimitID
			pc.RequestLimits = mc.RequestLimits
		}
		pc.ModelBudgets = perModelByKey[vkModelConfigIndexKey(vk.ID, &pc.Provider)]
	}
}

// buildVKModelBudgetsIndex groups the specific-model VK-scoped model configs by
// vkModelConfigIndexKey(vkID, provider), sorted by model name for stable output.
func buildVKModelBudgetsIndex(mcs []*configstoreTables.TableModelConfig) map[string][]configstoreTables.VKProviderModelBudget {
	byKey := make(map[string][]configstoreTables.VKProviderModelBudget)
	for _, mc := range mcs {
		if mc == nil || mc.Scope != configstoreTables.ModelConfigScopeVirtualKey || mc.ScopeID == nil {
			continue
		}
		if mc.ModelName == configstoreTables.ModelConfigAllModels || mc.Provider == nil {
			continue
		}
		key := vkModelConfigIndexKey(*mc.ScopeID, mc.Provider)
		byKey[key] = append(byKey[key], configstoreTables.VKProviderModelBudget{
			ModelName:     mc.ModelName,
			Budgets:       mc.Budgets,
			RateLimit:     mc.RateLimit,
			RequestLimits: mc.RequestLimits,
		})
	}
	for key := range byKey {
		sort.Slice(byKey[key], func(i, j int) bool { return byKey[key][i].ModelName < byKey[key][j].ModelName })
	}
	return byKey
}

// hydrateVKGovernance reverse-maps a single VK's governance (top-level, per-provider, and
// per-model budgets) from its VK-scoped model configs in one bulk load.
func (h *GovernanceHandler) hydrateVKGovernance(ctx context.Context, vk *configstoreTables.TableVirtualKey) {
	hydrateVKGovernanceFromStore(ctx, h.configStore, vk)
}

// vkModelConfigReader is the one store read hydrateVKGovernanceFromStore
// needs, so a caller holding less than a whole ConfigStore (Warp's tests, a
// narrowed reader) can still hydrate a row.
type vkModelConfigReader interface {
	GetModelConfigsByScopeAndScopeIDs(ctx context.Context, scope string, scopeIDs []string, tx ...*gorm.DB) ([]configstoreTables.TableModelConfig, error)
}

// hydrateVKGovernanceFromStore is the store-only form of hydrateVKGovernance so
// producers without a handler (the VirtualKeyRotator) can hydrate a row too.
// It logs and leaves the row alone on a read error; callers that must not
// serve a bare row on a failed read use hydrateVKGovernanceFromStoreErr.
func hydrateVKGovernanceFromStore(ctx context.Context, configStore vkModelConfigReader, vk *configstoreTables.TableVirtualKey) {
	if err := hydrateVKGovernanceFromStoreErr(ctx, configStore, vk); err != nil {
		logger.Error("failed to load model configs for VK governance hydration: %v", err)
	}
}

// hydrateVKGovernanceFromStoreErr is hydrateVKGovernanceFromStore returning
// the read error instead of logging it.
func hydrateVKGovernanceFromStoreErr(ctx context.Context, configStore vkModelConfigReader, vk *configstoreTables.TableVirtualKey) error {
	if vk == nil {
		return nil
	}
	mcs, err := configStore.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vk.ID})
	if err != nil {
		return err
	}
	ptrs := make([]*configstoreTables.TableModelConfig, len(mcs))
	for i := range mcs {
		ptrs[i] = &mcs[i]
	}
	applyVKGovernanceFromModelConfigs(vk, buildVKModelConfigIndex(ptrs), buildVKModelBudgetsIndex(ptrs))
	return nil
}

// buildVKModelConfigIndex builds a lookup map of VK-scoped model configs keyed by
// vkModelConfigIndexKey, from a slice of model-config pointers.
func buildVKModelConfigIndex(mcs []*configstoreTables.TableModelConfig) map[string]*configstoreTables.TableModelConfig {
	byKey := make(map[string]*configstoreTables.TableModelConfig)
	for _, mc := range mcs {
		if mc != nil && mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ModelName == configstoreTables.ModelConfigAllModels && mc.ScopeID != nil {
			byKey[vkModelConfigIndexKey(*mc.ScopeID, mc.Provider)] = mc
		}
	}
	return byKey
}

// vkHydrationChunkSize bounds how many VK ids one scoped model-config load
// carries. The export and unpaginated list paths hand over every VK, and the
// scoped load expands its id list into one bind parameter per id, so an
// unchunked 100k-key list would exceed the Postgres bind-parameter limit.
const vkHydrationChunkSize = 1000

// hydrateVKListGovernance reverse-maps governance for a list of VKs from the VK-scoped
// model configs of exactly those VKs, loaded in bounded id chunks (avoids both
// per-VK/per-provider queries and loading every model config in the database).
// A failed chunk fails the whole hydration: returning the keys without their
// budgets and rate limits would present limited keys as unlimited.
func (h *GovernanceHandler) hydrateVKListGovernance(ctx context.Context, vks []configstoreTables.TableVirtualKey) error {
	if len(vks) == 0 {
		return nil
	}
	ids := make([]string, 0, len(vks))
	seen := make(map[string]struct{}, len(vks))
	for i := range vks {
		if _, dup := seen[vks[i].ID]; dup || vks[i].ID == "" {
			continue
		}
		seen[vks[i].ID] = struct{}{}
		ids = append(ids, vks[i].ID)
	}
	var pageMCs []configstoreTables.TableModelConfig
	for start := 0; start < len(ids); start += vkHydrationChunkSize {
		end := min(start+vkHydrationChunkSize, len(ids))
		mcs, err := h.configStore.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, ids[start:end])
		if err != nil {
			return fmt.Errorf("failed to load model configs for VK governance hydration: %w", err)
		}
		pageMCs = append(pageMCs, mcs...)
	}
	ptrs := make([]*configstoreTables.TableModelConfig, len(pageMCs))
	for i := range pageMCs {
		ptrs[i] = &pageMCs[i]
	}
	byKey := buildVKModelConfigIndex(ptrs)
	perModelByKey := buildVKModelBudgetsIndex(ptrs)
	for i := range vks {
		applyVKGovernanceFromModelConfigs(&vks[i], byKey, perModelByKey)
	}
	return nil
}

// applyExternalBudgets swaps a VK's own budget and rate-limit rows for the ones
// that actually govern its spend when an external resolver supplies them
// (enterprise: the access-profile budgets and rate limit that carry the real usage
// for an AP-managed VK, in place of the VK's own untracked mirror rows). This is the
// same resolution the self-service quota endpoint performs, applied to the admin
// read paths so the VK detail/list responses show the effective limits without the
// caller needing a separate, differently-gated access-profile lookup. No-op in OSS
// (resolver nil) and for non-AP-managed VKs (resolver returns nil). A resolver error
// degrades gracefully to the VK's own rows rather than failing the whole read.
func (h *GovernanceHandler) applyExternalBudgets(ctx context.Context, vk *configstoreTables.TableVirtualKey) {
	if _, err := applyExternalQuotaBudgets(ctx, h.externalQuotaBudgetResolver, vk); err != nil {
		logger.Error("failed to resolve external budgets for VK %s: %v", vk.ID, err)
	}
}

// applyExternalQuotaBudgets overlays a resolver's answer onto a key row, for
// every read path that shows a key's governance - the governance handler and
// Warp's describe_virtual_key alike. It returns the result so a caller can
// name what governs the key (the sources on each budget); nil when the
// resolver had nothing to say or there is no resolver.
func applyExternalQuotaBudgets(ctx context.Context, resolver ExternalQuotaBudgetResolver, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
	if resolver == nil || vk == nil {
		return nil, nil
	}
	ext, err := resolver(ctx, vk)
	if err != nil {
		return nil, err
	}
	if ext == nil {
		return nil, nil
	}
	// The VK is access-profile-managed: its own budget/rate-limit rows are untracked
	// mirrors (reset to current_usage=0 at adoption and never charged), so surface the
	// AP's governance verbatim. An empty budget slice or nil rate limit means the AP has
	// none — we must NOT fall back to the misleading VK rows. This mirrors the UI's
	// managing-profile branch and getVirtualKeyQuota, so all read paths agree.
	vk.IsAccessProfileManaged = ext.Managed
	budgets := make([]configstoreTables.TableBudget, len(ext.Budgets))
	for i := range ext.Budgets {
		budgets[i] = ext.Budgets[i].TableBudget
	}
	vk.Budgets = budgets
	vk.RateLimit = ext.RateLimit
	// The key's own request limits are mirrors too; the resolver's request limits are what govern it.
	vk.RequestLimits = ext.RequestLimits
	return ext, nil
}

// applyAssignees fills in the AssignedUser of each virtual key from the injected
// resolver, in one batched call. A resolver error logs and leaves every AssignedUser
// nil rather than failing the whole read, matching applyExternalBudgets: a missing
// assignee degrades one column, a failed read degrades the page.
//
// It also marks AssigneeResolved, which decides whether assigned_user is serialized at
// all. Every key gets marked on the paths that settle the question - a successful
// lookup, and OSS, where the VK-user link does not exist so "unassigned" is the whole
// truth. Only a resolver error leaves keys unresolved, so the field drops out and the
// UI refetches per key instead of reading nil as "nobody is assigned".
func (h *GovernanceHandler) applyAssignees(ctx context.Context, vks []*configstoreTables.TableVirtualKey) {
	if len(vks) == 0 {
		return
	}
	if h.virtualKeyAssigneeResolver == nil {
		for _, vk := range vks {
			if vk != nil {
				vk.AssigneeResolved = true
			}
		}
		return
	}
	vkIDs := make([]string, 0, len(vks))
	for _, vk := range vks {
		if vk != nil {
			vkIDs = append(vkIDs, vk.ID)
		}
	}
	if len(vkIDs) == 0 {
		return
	}
	assignees, err := h.virtualKeyAssigneeResolver(ctx, vkIDs)
	if err != nil {
		logger.Error("failed to resolve assigned users for %d virtual keys: %v", len(vkIDs), err)
		return
	}
	for _, vk := range vks {
		if vk == nil {
			continue
		}
		vk.AssignedUser = assignees[vk.ID]
		vk.AssigneeResolved = true
	}
}

// applyBusinessUnits names the owning business unit of each virtual key from the injected
// resolver, in one batched call over the distinct owners. Like applyAssignees, a resolver error
// logs and leaves BusinessUnit nil (the UI falls back to "Business unit"), and OSS is a no-op.
func (h *GovernanceHandler) applyBusinessUnits(ctx context.Context, vks []*configstoreTables.TableVirtualKey) {
	if h.virtualKeyBusinessUnitResolver == nil || len(vks) == 0 {
		return
	}
	seen := make(map[string]struct{})
	buIDs := make([]string, 0)
	for _, vk := range vks {
		if vk == nil || vk.BusinessUnitID == nil || *vk.BusinessUnitID == "" {
			continue
		}
		if _, ok := seen[*vk.BusinessUnitID]; !ok {
			seen[*vk.BusinessUnitID] = struct{}{}
			buIDs = append(buIDs, *vk.BusinessUnitID)
		}
	}
	if len(buIDs) == 0 {
		return
	}
	units, err := h.virtualKeyBusinessUnitResolver(ctx, buIDs)
	if err != nil {
		logger.Error("failed to resolve business units for %d virtual keys: %v", len(vks), err)
		return
	}
	for _, vk := range vks {
		if vk != nil && vk.BusinessUnitID != nil {
			vk.BusinessUnit = units[*vk.BusinessUnitID]
		}
	}
}

// virtualKeyPtrs adapts a slice of virtual keys to the pointer slice applyAssignees
// writes through, so the store's value slices are updated in place.
func virtualKeyPtrs(vks []configstoreTables.TableVirtualKey) []*configstoreTables.TableVirtualKey {
	ptrs := make([]*configstoreTables.TableVirtualKey, len(vks))
	for i := range vks {
		ptrs[i] = &vks[i]
	}
	return ptrs
}

func collectProviderConfigDeleteIDs(
	config configstoreTables.TableVirtualKeyProviderConfig,
	budgetIDs []string,
	rateLimitIDs []string,
) ([]string, []string) {
	for _, b := range config.Budgets {
		budgetIDs = append(budgetIDs, b.ID)
	}
	if config.RateLimitID != nil {
		rateLimitIDs = append(rateLimitIDs, *config.RateLimitID)
	}
	return budgetIDs, rateLimitIDs
}

// CreateTeamRequest represents the request body for creating a team
type CreateTeamRequest struct {
	Name            string                  `json:"name" validate:"required"`
	CustomerID      *string                 `json:"customer_id,omitempty"`      // Team can belong to a customer
	Budgets         []CreateBudgetRequest   `json:"budgets,omitempty"`          // Multi-budget: each must have a unique reset_duration
	RateLimit       *CreateRateLimitRequest `json:"rate_limit,omitempty"`       // Team can have its own rate limit
	RequestLimits   []RequestLimitRequest   `json:"request_limits,omitempty"`   // One per reset period and scope
	CalendarAligned bool                    `json:"calendar_aligned,omitempty"` // Team-wide: snap all team budgets and rate-limit resets to calendar boundaries
	// DisableContentLogging is the team's own content-logging decision. Omit to inherit; true forces
	// content off for the team's traffic, false forces it on. It outranks every virtual key and
	// provider key the team's traffic comes in with.
	DisableContentLogging *bool `json:"disable_content_logging,omitempty"`
}

// UpdateTeamRequest represents the request body for updating a team
type UpdateTeamRequest struct {
	Name            *string                 `json:"name,omitempty"`
	CustomerID      *string                 `json:"customer_id,omitempty"`
	Budgets         []CreateBudgetRequest   `json:"budgets,omitempty"` // Multi-budget: replaces all team budgets
	RateLimit       *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits   []RequestLimitRequest   `json:"request_limits,omitempty"`   // [] removes all; omitted leaves them unchanged unless rate_limit is sent
	CalendarAligned *bool                   `json:"calendar_aligned,omitempty"` // Team-wide setting; nil means "leave unchanged"
	// ResetBudgetUsage zeroes current usage on the reconciled budgets when true.
	// The reset boundary is left alone; only accumulated spend is cleared.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
	// DisableContentLogging is tri-state on the wire: omitted leaves the current decision, null
	// clears it back to inheriting, true/false set it.
	DisableContentLogging schemas.OptionalJSON[bool] `json:"disable_content_logging,omitempty"`
}

// applyTeamContentLoggingUpdate applies the tri-state disable_content_logging field of a team
// update: omitted leaves the team's decision as it is, null clears it back to inheriting, true or
// false set it.
func applyTeamContentLoggingUpdate(team *configstoreTables.TableTeam, req *UpdateTeamRequest) {
	if !req.DisableContentLogging.Set {
		return
	}
	if req.DisableContentLogging.Null {
		team.DisableContentLogging = nil
		return
	}
	team.DisableContentLogging = new(req.DisableContentLogging.Value)
}

// CreateCustomerRequest represents the request body for creating a customer
type CreateCustomerRequest struct {
	Name            string                  `json:"name" validate:"required"`
	Budgets         []CreateBudgetRequest   `json:"budgets,omitempty"` // Multi-budget: each must have a unique reset_duration
	Budget          *CreateBudgetRequest    `json:"budget,omitempty"`  // Deprecated: use budgets
	RateLimit       *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits   []RequestLimitRequest   `json:"request_limits,omitempty"` // One per reset period and scope
	CalendarAligned bool                    `json:"calendar_aligned,omitempty"`
}

// UpdateCustomerRequest represents the request body for updating a customer
type UpdateCustomerRequest struct {
	Name            *string                 `json:"name,omitempty"`
	Budgets         *[]CreateBudgetRequest  `json:"budgets,omitempty"` // nil=no change, []=remove all
	Budget          *UpdateBudgetRequest    `json:"budget,omitempty"`  // Deprecated: use budgets
	RateLimit       *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits   []RequestLimitRequest   `json:"request_limits,omitempty"` // [] removes all; omitted leaves them unchanged unless rate_limit is sent
	CalendarAligned *bool                   `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes current usage on the reconciled budgets when true.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// CreateModelConfigRequest represents the request body for creating a model config
type CreateModelConfigRequest struct {
	ModelName string                  `json:"model_name" validate:"required"`
	Provider  *string                 `json:"provider,omitempty"` // Optional provider, nil means all providers
	Scope     string                  `json:"scope,omitempty"`    // Defaults to "global" if not provided
	ScopeID   *string                 `json:"scope_id,omitempty"` // Required for non-global scopes (e.g. the virtual key ID)
	Budgets   []CreateBudgetRequest   `json:"budgets,omitempty"`  // A model config may carry multiple budgets (distinct reset windows)
	RateLimit *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	// RequestLimits are the config's request limits, one per reset period and scope.
	RequestLimits []RequestLimitRequest `json:"request_limits,omitempty"`
}

// UpdateModelConfigRequest represents the request body for updating a model config.
// Scope and scope_id are part of a config's identity and are intentionally not
// editable here (mirroring model_name/provider) — change them by recreating the config.
type UpdateModelConfigRequest struct {
	ModelName *string                 `json:"model_name,omitempty"`
	Provider  *string                 `json:"provider,omitempty"` // Optional provider, nil means no change
	Budgets   []CreateBudgetRequest   `json:"budgets,omitempty"`  // Full desired set of budgets (reconciled against existing)
	RateLimit *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	// RequestLimits is the full desired set of request limits; [] removes all, omitted leaves them unchanged unless rate_limit is sent.
	RequestLimits []RequestLimitRequest `json:"request_limits,omitempty"`
	// ResetBudgetUsage zeroes current usage on the reconciled budgets when true.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// UpdateProviderGovernanceRequest represents the request body for updating provider governance
type UpdateProviderGovernanceRequest struct {
	Budget          *UpdateBudgetRequest    `json:"budget,omitempty"`  // deprecated; use budgets
	Budgets         *[]CreateBudgetRequest  `json:"budgets,omitempty"` // nil=no change, []=remove all
	RateLimit       *UpdateRateLimitRequest `json:"rate_limit,omitempty"`
	RequestLimits   []RequestLimitRequest   `json:"request_limits,omitempty"` // []=remove all, nil=no change unless rate_limit is sent; scope shared or model
	CalendarAligned *bool                   `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes current usage on the reconciled budgets when true.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// RegisterRoutes registers all governance routes with the default OSS family handlers.
func (h *GovernanceHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	h.RegisterRoutesWithOverrides(r, GovernanceRouteOverrides{}, middlewares...)
}

// RegisterRoutesWithOverrides registers governance routes while allowing downstream editions to replace route families.
func (h *GovernanceHandler) RegisterRoutesWithOverrides(r *router.Router, overrides GovernanceRouteOverrides, middlewares ...schemas.BifrostHTTPMiddleware) {
	// Virtual Key CRUD operations
	r.GET("/api/governance/virtual-keys", lib.ChainMiddlewares(h.getVirtualKeys, middlewares...))
	r.POST("/api/governance/virtual-keys", lib.ChainMiddlewares(h.createVirtualKey, middlewares...))
	r.POST("/api/governance/virtual-keys/rotate", lib.ChainMiddlewares(h.rotateVirtualKeys, middlewares...))
	r.GET("/api/governance/virtual-keys/{vk_id}", lib.ChainMiddlewares(h.getVirtualKey, middlewares...))
	r.PUT("/api/governance/virtual-keys/{vk_id}", lib.ChainMiddlewares(h.updateVirtualKey, middlewares...))
	r.POST("/api/governance/virtual-keys/{vk_id}/rotate", lib.ChainMiddlewares(h.rotateVirtualKey, middlewares...))
	r.PUT("/api/governance/virtual-keys/{vk_id}/budgets/{budget_id}/override", lib.ChainMiddlewares(h.updateVirtualKeyBudgetOverride, middlewares...))
	r.DELETE("/api/governance/virtual-keys/{vk_id}/budgets/{budget_id}/override", lib.ChainMiddlewares(h.deleteVirtualKeyBudgetOverride, middlewares...))
	r.DELETE("/api/governance/virtual-keys/{vk_id}", lib.ChainMiddlewares(h.deleteVirtualKey, middlewares...))

	// Team CRUD operations. Enterprise replaces this family with a superset
	// registrar so the router sees exactly one handler per method/path.
	h.registerTeamRoutes(r, overrides.Teams, middlewares...)

	// Customer CRUD operations
	r.GET("/api/governance/customers", lib.ChainMiddlewares(h.getCustomers, middlewares...))
	r.POST("/api/governance/customers", lib.ChainMiddlewares(h.createCustomer, middlewares...))
	r.GET("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.getCustomer, middlewares...))
	r.PUT("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.updateCustomer, middlewares...))
	r.DELETE("/api/governance/customers/{customer_id}", lib.ChainMiddlewares(h.deleteCustomer, middlewares...))

	// Budget and Rate Limit GET operations
	r.GET("/api/governance/budgets", lib.ChainMiddlewares(h.getBudgets, middlewares...))
	r.GET("/api/governance/rate-limits", lib.ChainMiddlewares(h.getRateLimits, middlewares...))

	// Model Config CRUD operations
	r.GET("/api/governance/model-configs", lib.ChainMiddlewares(h.getModelConfigs, middlewares...))
	r.POST("/api/governance/model-configs", lib.ChainMiddlewares(h.createModelConfig, middlewares...))
	r.GET("/api/governance/model-configs/{mc_id}", lib.ChainMiddlewares(h.getModelConfig, middlewares...))
	r.PUT("/api/governance/model-configs/{mc_id}", lib.ChainMiddlewares(h.updateModelConfig, middlewares...))
	r.DELETE("/api/governance/model-configs/{mc_id}", lib.ChainMiddlewares(h.deleteModelConfig, middlewares...))

	// Provider Governance operations
	r.GET("/api/governance/providers", lib.ChainMiddlewares(h.getProviderGovernance, middlewares...))
	r.PUT("/api/governance/providers/{provider_name}", lib.ChainMiddlewares(h.updateProviderGovernance, middlewares...))
	r.DELETE("/api/governance/providers/{provider_name}", lib.ChainMiddlewares(h.deleteProviderGovernance, middlewares...))

	// Pricing override operations
	r.GET("/api/governance/pricing-overrides", lib.ChainMiddlewares(h.getPricingOverrides, middlewares...))
	r.POST("/api/governance/pricing-overrides", lib.ChainMiddlewares(h.createPricingOverride, middlewares...))
	r.PUT("/api/governance/pricing-overrides/{id}", lib.ChainMiddlewares(h.updatePricingOverride, middlewares...))
	r.DELETE("/api/governance/pricing-overrides/{id}", lib.ChainMiddlewares(h.deletePricingOverride, middlewares...))

	// Self-service endpoint — no admin auth, VK in header is the credential.
	// Registered without admin middlewares; only common middlewares (telemetry) are applied. It
	// reads the key's quota from the config store, so it is refused without one.
	r.GET("/api/governance/virtual-keys/quota", lib.ChainMiddlewares(h.getVirtualKeyQuota, RequireConfigStoreMiddleware(h.configStore)))
}

// registerTeamRoutes registers Team CRUD with optional edition-specific handlers.
func (h *GovernanceHandler) registerTeamRoutes(r *router.Router, overrides *GovernanceTeamRouteOverrides, middlewares ...schemas.BifrostHTTPMiddleware) {
	listHandler := h.getTeams
	getHandler := h.getTeam
	createHandler := h.createTeam
	updateHandler := h.updateTeam
	deleteHandler := h.deleteTeam
	if overrides != nil {
		if overrides.List != nil {
			listHandler = overrides.List
		}
		if overrides.Get != nil {
			getHandler = overrides.Get
		}
		if overrides.Create != nil {
			createHandler = overrides.Create
		}
		if overrides.Update != nil {
			updateHandler = overrides.Update
		}
		if overrides.Delete != nil {
			deleteHandler = overrides.Delete
		}
	}

	r.GET("/api/governance/teams", lib.ChainMiddlewares(listHandler, middlewares...))
	r.POST("/api/governance/teams", lib.ChainMiddlewares(createHandler, middlewares...))
	r.GET("/api/governance/teams/{team_id}", lib.ChainMiddlewares(getHandler, middlewares...))
	r.PUT("/api/governance/teams/{team_id}", lib.ChainMiddlewares(updateHandler, middlewares...))
	r.DELETE("/api/governance/teams/{team_id}", lib.ChainMiddlewares(deleteHandler, middlewares...))
	if overrides != nil && overrides.Extensions != nil {
		overrides.Extensions(r, middlewares...)
	}
}

// Virtual Key CRUD Operations

// getVirtualKeys handles GET /api/governance/virtual-keys - Get all virtual keys with relationships
func (h *GovernanceHandler) getVirtualKeys(ctx *fasthttp.RequestCtx) {
	// Check if "from_memory" query parameter is set to true
	fromMemory := string(ctx.QueryArgs().Peek("from_memory")) == "true"
	if fromMemory {
		// The from_memory listing carries no VK↔user assignments, so a user_id filter
		// cannot be applied here. Reject the combination rather than silently dropping
		// the filter: the database path fails closed on user_id, and returning every
		// cached key instead would be the exact inverse of that contract. Metadata
		// filters are applied below; the other filters keep their long-standing
		// ignored-under-from_memory behaviour.
		if len(ctx.QueryArgs().Peek("user_id")) > 0 {
			SendError(ctx, 400, "user_id filter is not supported with from_memory=true; omit from_memory to filter virtual keys by user")
			return
		}
		// Metadata filters are applied to the cached keys too, with the same validation as the
		// database path, so from_memory never returns keys a filter would have excluded.
		metadataFilters, err := parseVirtualKeyMetadataFilters(ctx)
		if err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
		data := h.manager.GetGovernanceData(ctx)
		if data == nil {
			SendError(ctx, 500, "Governance data is not available")
			return
		}
		// Convert map to slice to match the non-memory response format (array)
		virtualKeys := make([]*configstoreTables.TableVirtualKey, 0, len(data.VirtualKeys))
		for _, vk := range data.VirtualKeys {
			if virtualKeyMatchesMetadataFilters(vk, metadataFilters) {
				virtualKeys = append(virtualKeys, vk)
			}
		}
		sort.Slice(virtualKeys, func(i, j int) bool {
			return virtualKeys[i].CreatedAt.Before(virtualKeys[j].CreatedAt)
		})
		byKey := buildVKModelConfigIndex(data.ModelConfigs)
		perModelByKey := buildVKModelBudgetsIndex(data.ModelConfigs)
		hydratedVKs := make([]*configstoreTables.TableVirtualKey, len(virtualKeys))
		for i, vk := range virtualKeys {
			clone := *vk
			pcs := make([]configstoreTables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
			copy(pcs, vk.ProviderConfigs)
			clone.ProviderConfigs = pcs
			applyVKGovernanceFromModelConfigs(&clone, byKey, perModelByKey)
			h.applyExternalBudgets(ctx, &clone)
			hydratedVKs[i] = &clone
		}
		// Resolved here too, even though the rest of this branch is served from the
		// cache: the cache holds no assignments, and emitting an unresolved
		// assigned_user would read as "assigned to nobody" rather than "unknown".
		h.applyAssignees(ctx, hydratedVKs)
		h.applyBusinessUnits(ctx, hydratedVKs)
		if redactValuesRequested(ctx) {
			maskVirtualKeyValues(hydratedVKs)
		}
		SendJSON(ctx, map[string]interface{}{
			"virtual_keys": hydratedVKs,
			"count":        len(hydratedVKs),
			"total_count":  len(hydratedVKs),
			"limit":        len(hydratedVKs),
			"offset":       0,
		})
		return
	}
	// Check for pagination/filter parameters
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))
	customerID := string(ctx.QueryArgs().Peek("customer_id"))
	teamID := string(ctx.QueryArgs().Peek("team_id"))
	businessUnitID := string(ctx.QueryArgs().Peek("business_unit_id"))
	userID := string(ctx.QueryArgs().Peek("user_id"))
	sortBy := string(ctx.QueryArgs().Peek("sort_by"))
	order := string(ctx.QueryArgs().Peek("order"))
	isExport := string(ctx.QueryArgs().Peek("export")) == "true"
	excludeAccessProfileManagedVirtual := string(ctx.QueryArgs().Peek("exclude_access_profile_managed_virtual")) == "true"
	excludeAssignedVirtualKeys := string(ctx.QueryArgs().Peek("exclude_assigned_virtual_keys")) == "true"
	forUserAssignment := string(ctx.QueryArgs().Peek("for_user_assignment")) == "true"
	metadataFilters, err := parseVirtualKeyMetadataFilters(ctx)
	if err != nil {
		SendError(ctx, 400, err.Error())
		return
	}

	if limitStr != "" || offsetStr != "" || search != "" || customerID != "" || teamID != "" || businessUnitID != "" || userID != "" || sortBy != "" || isExport || excludeAccessProfileManagedVirtual || excludeAssignedVirtualKeys || forUserAssignment || len(metadataFilters) > 0 {
		// Paginated/filtered path
		params := configstore.VirtualKeyQueryParams{
			Search:                             search,
			CustomerID:                         customerID,
			TeamID:                             teamID,
			BusinessUnitID:                     businessUnitID,
			UserID:                             userID,
			SortBy:                             sortBy,
			Order:                              order,
			Export:                             isExport,
			ExcludeAccessProfileManagedVirtual: excludeAccessProfileManagedVirtual,
			ExcludeAssignedVirtualKeys:         excludeAssignedVirtualKeys,
			ForUserAssignment:                  forUserAssignment,
			MetadataFilters:                    metadataFilters,
		}
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil {
				SendError(ctx, 400, "Invalid limit parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid limit parameter: must be non-negative")
				return
			}
			params.Limit = n
		}
		if offsetStr != "" {
			n, err := strconv.Atoi(offsetStr)
			if err != nil {
				SendError(ctx, 400, "Invalid offset parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid offset parameter: must be non-negative")
				return
			}
			params.Offset = n
		}

		if !params.Export {
			params.Limit, params.Offset = ClampPaginationParams(params.Limit, params.Offset)
		} else if params.Offset < 0 {
			params.Offset = 0
		}
		var virtualKeys []configstoreTables.TableVirtualKey
		var totalCount int64
		if IsUsageSort(params.SortBy) {
			virtualKeys, totalCount, err = h.getVirtualKeysSortedByUsage(ctx, params)
		} else {
			virtualKeys, totalCount, err = h.configStore.GetVirtualKeysPaginated(ctx, params)
		}
		if err != nil {
			logger.Error("failed to retrieve virtual keys: %v", err)
			SendError(ctx, 500, "Failed to retrieve virtual keys")
			return
		}
		// Reverse-map governance from VK-scoped model configs for display.
		if err := h.hydrateVKListGovernance(ctx, virtualKeys); err != nil {
			logger.Error("%v", err)
			SendError(ctx, 500, "Failed to load virtual key governance")
			return
		}
		for i := range virtualKeys {
			h.applyExternalBudgets(ctx, &virtualKeys[i])
		}
		h.applyAssignees(ctx, virtualKeyPtrs(virtualKeys))
		h.applyBusinessUnits(ctx, virtualKeyPtrs(virtualKeys))
		if redactValuesRequested(ctx) {
			maskVirtualKeyValues(virtualKeyPtrs(virtualKeys))
		}
		SendJSON(ctx, map[string]interface{}{
			"virtual_keys": virtualKeys,
			"count":        len(virtualKeys),
			"total_count":  totalCount,
			"limit":        params.Limit,
			"offset":       params.Offset,
		})
		return
	}

	// Non-paginated path: return all virtual keys
	virtualKeys, err := h.configStore.GetVirtualKeys(ctx)
	if err != nil {
		logger.Error("failed to retrieve virtual keys: %v", err)
		SendError(ctx, 500, "Failed to retrieve virtual keys")
		return
	}
	if err := h.hydrateVKListGovernance(ctx, virtualKeys); err != nil {
		logger.Error("%v", err)
		SendError(ctx, 500, "Failed to load virtual key governance")
		return
	}
	for i := range virtualKeys {
		h.applyExternalBudgets(ctx, &virtualKeys[i])
	}
	h.applyAssignees(ctx, virtualKeyPtrs(virtualKeys))
	h.applyBusinessUnits(ctx, virtualKeyPtrs(virtualKeys))
	if redactValuesRequested(ctx) {
		maskVirtualKeyValues(virtualKeyPtrs(virtualKeys))
	}
	SendJSON(ctx, map[string]interface{}{
		"virtual_keys": virtualKeys,
		"count":        len(virtualKeys),
		"total_count":  len(virtualKeys),
		"limit":        len(virtualKeys),
		"offset":       0,
	})
}

// redactValuesRequested reports whether the request sets redact_values=true.
func redactValuesRequested(ctx *fasthttp.RequestCtx) bool {
	return string(ctx.QueryArgs().Peek("redact_values")) == "true"
}

// maskVirtualKeyValues masks each key's value, keeping the first and last 4 characters.
func maskVirtualKeyValues(vks []*configstoreTables.TableVirtualKey) {
	for _, vk := range vks {
		vk.Value = *vk.Value.Redacted()
	}
}

// parseVirtualKeyMetadataFilters collects metadata_<key>=<value> query parameters, the same
// shape the logs endpoints accept. An invalid key is a 400 rather than a silently ignored
// filter, which would return every key.
func parseVirtualKeyMetadataFilters(ctx *fasthttp.RequestCtx) (map[string]string, error) {
	var filters map[string]string
	// invalidFound is tracked separately from the key's text: an empty key ("metadata_=x") is
	// invalid too, and its text is "".
	var invalid string
	invalidFound := false
	ctx.QueryArgs().VisitAll(func(key, value []byte) { //nolint:staticcheck
		metadataKey, ok := strings.CutPrefix(string(key), "metadata_")
		if !ok {
			return
		}
		if !configstoreTables.IsValidVirtualKeyMetadataKey(metadataKey) {
			if !invalidFound {
				invalid, invalidFound = metadataKey, true
			}
			return
		}
		if filters == nil {
			filters = make(map[string]string)
		}
		filters[metadataKey] = string(value)
	})
	if invalidFound {
		return nil, fmt.Errorf("invalid metadata filter key %q: keys must be 1-%d characters of letters, digits, '.', '_' or '-'", invalid, configstoreTables.MaxVirtualKeyMetadataKeyLength)
	}
	return filters, nil
}

// virtualKeyMatchesMetadataFilters reports whether vk's metadata carries every key/value pair in
// filters (exact value match), the in-memory counterpart of the store's metadata filter.
func virtualKeyMatchesMetadataFilters(vk *configstoreTables.TableVirtualKey, filters map[string]string) bool {
	for key, value := range filters {
		if got, ok := vk.Metadata[key]; !ok || got != value {
			return false
		}
	}
	return true
}

// relayGrantRows turns the request's relay_configs into grant rows, or, when only the deprecated
// relay_grants is sent, grants each relay it names on every route. It refuses a relay given twice;
// the store checks the relays and routes exist.
func relayGrantRows(configs []relayConfigBody, grants []relayGrantBody) ([]configstoreTables.TableVirtualKeyRelayGrant, error) {
	if configs == nil {
		configs = make([]relayConfigBody, 0, len(grants))
		for _, g := range grants {
			configs = append(configs, relayConfigBody{RelayName: g.RelayName, Routes: schemas.WhiteList{"*"}})
		}
	}
	seen := make(map[string]bool, len(configs))
	rows := make([]configstoreTables.TableVirtualKeyRelayGrant, 0, len(configs))
	for _, g := range configs {
		if seen[g.RelayName] {
			return nil, &badRequestError{err: fmt.Errorf("duplicate relay_name: %s", g.RelayName)}
		}
		seen[g.RelayName] = true
		rows = append(rows, configstoreTables.TableVirtualKeyRelayGrant{RelayName: g.RelayName, Routes: g.Routes})
	}
	return rows, nil
}

func classifyRelayGrantError(err error) error {
	if errors.Is(err, configstore.ErrInvalidRelayGrant) {
		return &badRequestError{err: err}
	}
	return err
}

func classifyAgentGrantReplacementError(err error) error {
	if errors.Is(err, configstore.ErrInvalidAgentGrant) {
		return &badRequestError{err: err}
	}
	return err
}

// validateVirtualKeyProviders refuses provider configs that name one provider more than once. A
// virtual key holds one config per provider: its per-provider budgets and rate limits are keyed by
// the provider, and access answers for a provider from that one config's models and keys. Names are
// compared as the configs are stored, with surrounding whitespace trimmed; a blank name is left to
// the provider check that refuses it.
func validateVirtualKeyProviders(providers []string) error {
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		name := strings.TrimSpace(provider)
		if name == "" {
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("provider_configs names provider %q more than once: a virtual key holds one config per provider", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// createVirtualKey handles POST /api/governance/virtual-keys - Create a new virtual key
func (h *GovernanceHandler) createVirtualKey(ctx *fasthttp.RequestCtx) {
	var req CreateVirtualKeyRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	var err error
	if req.RateLimit, req.RequestLimits, err = splitLegacyCreateRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// Validate required fields
	if req.Name == "" {
		SendError(ctx, 400, "Virtual key name is required")
		return
	}
	// A blank owner id is no owner, and is normalized away before it can be counted as one - an
	// update says the same thing by treating "" as a clear. Without this, a create body carrying
	// "team_id": "" would either store an owner nothing resolves, or be refused for naming two.
	req.TeamID = configstoreTables.NormalizeVirtualKeyOwnerID(req.TeamID)
	req.CustomerID = configstoreTables.NormalizeVirtualKeyOwnerID(req.CustomerID)
	req.BusinessUnitID = configstoreTables.NormalizeVirtualKeyOwnerID(req.BusinessUnitID)
	// A key belongs to at most one of a team, a customer or a business unit.
	if virtualKeyOwnerCount(req.TeamID, req.CustomerID, req.BusinessUnitID) > 1 {
		SendError(ctx, 400, errVirtualKeyDualAssociation.Error())
		return
	}
	// Validate budgets if provided
	if len(req.Budgets) > 0 {
		seenDurations := make(map[string]bool)
		for _, b := range req.Budgets {
			if b.MaxLimit < 0 {
				SendError(ctx, 400, fmt.Sprintf("Budget max_limit cannot be negative: %.2f", b.MaxLimit))
				return
			}
			if d, err := configstoreTables.ParseDuration(b.ResetDuration); err != nil || d <= 0 {
				SendError(ctx, 400, fmt.Sprintf("Invalid reset duration (must be a positive duration): %s", b.ResetDuration))
				return
			}
			if err := validateBudgetRequestScope(b, true); err != nil {
				SendError(ctx, 400, err.Error())
				return
			}
			key := configstoreTables.LimitPeriodKey(b.ResetDuration, b.Scope)
			if seenDurations[key] {
				SendError(ctx, 400, duplicateBudgetPeriodError(b).Error())
				return
			}
			seenDurations[key] = true
		}
	}
	// Validate expires_at: must be in the future if provided
	if req.ExpiresAt != nil {
		now := time.Now().UTC()
		if !req.ExpiresAt.After(now) {
			SendError(ctx, 400, "expires_at must be a future timestamp")
			return
		}
	}
	if req.DeleteAfterExpire != nil && req.ExpiresAt == nil {
		SendError(ctx, 400, "delete_after_expire requires expires_at")
		return
	}
	if err := configstoreTables.ValidateVirtualKeyMetadata(req.Metadata); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	createProviders := make([]string, 0, len(req.ProviderConfigs))
	for _, pc := range req.ProviderConfigs {
		createProviders = append(createProviders, pc.Provider)
	}
	if err := validateVirtualKeyProviders(createProviders); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// Set defaults: nil means "use DB default (true)"
	isActive := req.IsActive
	if isActive == nil {
		isActive = new(true)
	}
	// Fetch providers from DB to ensure up-to-date data in cluster mode.
	providerSet := map[schemas.ModelProvider]struct{}{}
	if req.ProviderConfigs != nil {
		var err error
		providerSet, err = h.getConfiguredProviderSet(ctx)
		if err != nil {
			SendError(ctx, 500, fmt.Sprintf("Failed to load providers: %v", err))
			return
		}
	}
	var vk configstoreTables.TableVirtualKey
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		vk = configstoreTables.TableVirtualKey{
			ID:                uuid.NewString(),
			Name:              req.Name,
			Value:             *schemas.NewSecretVar(governance.GenerateVirtualKey()),
			Description:       req.Description,
			TeamID:            req.TeamID,
			CustomerID:        req.CustomerID,
			BusinessUnitID:    req.BusinessUnitID,
			IsActive:          isActive,
			CalendarAligned:   req.CalendarAligned,
			AllowAllProviders: req.AllowAllProviders,
			ExpiresAt:         req.ExpiresAt,
			// Stored as given: nil inherits client.delete_expired_virtual_keys.
			DeleteAfterExpire: req.DeleteAfterExpire,
			// Stored as given: nil is inherit, so no defaulting here.
			DisableContentLogging: req.DisableContentLogging,
			Metadata:              req.Metadata,
		}
		if err := h.configStore.CreateVirtualKey(ctx, &vk, tx); err != nil {
			return err
		}
		// VK top-level and per-provider budgets/rate-limits are stored in VK-scoped model configs,
		// the single source of truth, written via syncVKGovernanceToModelConfigs below.
		// The per-provider desired state is accumulated while creating the provider configs.
		var vkGovProviders []vkModelConfigDesired
		if req.ProviderConfigs != nil {
			for _, pc := range req.ProviderConfigs {
				providerName := schemas.ModelProvider(strings.TrimSpace(pc.Provider))
				if providerName == "" {
					return &badRequestError{err: fmt.Errorf("provider name is required")}
				}
				if _, ok := providerSet[providerName]; !ok {
					return &badRequestError{err: fmt.Errorf("invalid provider name: %s", pc.Provider)}
				}
				if err := pc.AllowedModels.Validate(); err != nil {
					return &badRequestError{err: fmt.Errorf("invalid allowed_models for provider %s: %w", pc.Provider, err)}
				}
				if err := pc.BlacklistedModels.Validate(); err != nil {
					return &badRequestError{err: fmt.Errorf("invalid blacklisted_models for provider %s: %w", pc.Provider, err)}
				}
				if err := pc.KeyIDs.Validate(); err != nil {
					return &badRequestError{err: fmt.Errorf("invalid key_ids for provider %s: %w", pc.Provider, err)}
				}
				if pc.Weight != nil {
					if err := validateWeight(*pc.Weight); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid weight for provider %s: %w", pc.Provider, err)}
					}
				}

				// Get keys for this provider config if specified
				var keys []configstoreTables.TableKey
				allowAllKeys := false
				if pc.KeyIDs.IsUnrestricted() {
					allowAllKeys = true
				} else if !pc.KeyIDs.IsEmpty() {
					var err error
					keys, err = h.configStore.GetKeysByIDs(ctx, pc.KeyIDs)
					if err != nil {
						return fmt.Errorf("failed to get keys by IDs for provider %s: %w", pc.Provider, err)
					}
					if len(keys) != len(pc.KeyIDs) {
						return fmt.Errorf("some keys not found for provider %s: expected %d, found %d", pc.Provider, len(pc.KeyIDs), len(keys))
					}
				}

				providerConfig := &configstoreTables.TableVirtualKeyProviderConfig{
					VirtualKeyID:      vk.ID,
					Provider:          string(providerName),
					Weight:            pc.Weight,
					AllowedModels:     pc.AllowedModels,
					BlacklistedModels: pc.BlacklistedModels,
					AllowAllKeys:      allowAllKeys,
					Keys:              keys,
				}

				if err := h.configStore.CreateVirtualKeyProviderConfig(ctx, providerConfig, tx); err != nil {
					return err
				}
				// Provider-config budgets/rate-limit are stored in the VK-scoped model config
				// for this provider (written by syncVKGovernanceToModelConfigs).
				providerNameStr := string(providerName)
				pcTokenLimit, pcRequestLimits, err := splitLegacyCreateRateLimitRequest(pc.RateLimit, pc.RequestLimits)
				if err != nil {
					return err
				}
				var pcRateLimit *UpdateRateLimitRequest
				if pcTokenLimit != nil {
					pcRateLimit = tokenRateLimit(pcTokenLimit.TokenMaxLimit, pcTokenLimit.TokenResetDuration, pcTokenLimit.ExcludeCachedReadTokens)
				}
				vkGovProviders = append(vkGovProviders, vkModelConfigDesired{
					provider:              &providerNameStr,
					budgetsProvided:       true,
					budgets:               pc.Budgets,
					rateLimitProvided:     pcTokenLimit != nil,
					rateLimit:             pcRateLimit,
					requestLimitsProvided: true,
					requestLimits:         pcRequestLimits,
					reconcileModelBudgets: true,
				})
				modelDesired, err := buildVKCreateModelBudgets(&providerNameStr, providerNameStr, pc.ModelBudgets)
				if err != nil {
					return err
				}
				vkGovProviders = append(vkGovProviders, modelDesired...)
			}
		}
		// Fold VK top-level + per-provider governance into VK-scoped model configs.
		var topRateLimit *UpdateRateLimitRequest
		if req.RateLimit != nil {
			topRateLimit = tokenRateLimit(req.RateLimit.TokenMaxLimit, req.RateLimit.TokenResetDuration, req.RateLimit.ExcludeCachedReadTokens)
		}
		if err := h.syncVKGovernanceToModelConfigs(ctx, tx, &vk, vkModelConfigDesired{
			budgetsProvided:       true,
			budgets:               req.Budgets,
			rateLimitProvided:     req.RateLimit != nil,
			rateLimit:             topRateLimit,
			requestLimitsProvided: true,
			requestLimits:         req.RequestLimits,
		}, vkGovProviders, true, nil, nil); err != nil {
			return err
		}
		if req.MCPConfigs != nil {
			// Check for duplicate MCPClientName values before processing
			seenMCPClientNames := make(map[string]bool)
			for _, mc := range req.MCPConfigs {
				if seenMCPClientNames[mc.MCPClientName] {
					return &badRequestError{err: fmt.Errorf("duplicate mcp_client_name: %s", mc.MCPClientName)}
				}
				seenMCPClientNames[mc.MCPClientName] = true
			}

			for _, mc := range req.MCPConfigs {
				if err := mc.ToolsToExecute.Validate(); err != nil {
					return &badRequestError{err: fmt.Errorf("invalid tools_to_execute for mcp client %s: %w", mc.MCPClientName, err)}
				}
				mcpClient, err := h.configStore.GetMCPClientByName(ctx, mc.MCPClientName)
				if errors.Is(err, configstore.ErrNotFound) {
					return &badRequestError{err: fmt.Errorf("unknown mcp_client_name: %s", mc.MCPClientName)}
				}
				if err != nil {
					return fmt.Errorf("failed to get MCP client: %w", err)
				}
				if err := h.configStore.CreateVirtualKeyMCPConfig(ctx, &configstoreTables.TableVirtualKeyMCPConfig{
					VirtualKeyID:   vk.ID,
					MCPClientID:    mcpClient.ID,
					ToolsToExecute: mc.ToolsToExecute,
				}, tx); err != nil {
					return err
				}
			}
		}
		if req.AgentGrants != nil {
			// Check for duplicate AgentName values before processing
			seenAgentNames := make(map[string]bool)
			agentNames := make([]string, 0, len(req.AgentGrants))
			for _, ag := range req.AgentGrants {
				if seenAgentNames[ag.AgentName] {
					return &badRequestError{err: fmt.Errorf("duplicate agent_name: %s", ag.AgentName)}
				}
				seenAgentNames[ag.AgentName] = true
				agentNames = append(agentNames, ag.AgentName)
			}
			// Grants are written in the same transaction as the rest of the key, and the
			// store validates the names before deleting anything, so unknown or empty
			// names are the caller's fault and surface as 400.
			if err := h.configStore.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, agentNames, tx); err != nil {
				return classifyAgentGrantReplacementError(err)
			}
		}
		if req.RelayConfigs != nil || req.RelayGrants != nil {
			grants, err := relayGrantRows(req.RelayConfigs, req.RelayGrants)
			if err != nil {
				return err
			}
			if err := h.configStore.ReplaceVirtualKeyRelayGrants(ctx, vk.ID, grants, tx); err != nil {
				return classifyRelayGrantError(err)
			}
		}
		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, 409, "A virtual key with this name already exists")
			return
		}
		SendError(ctx, 500, err.Error())
		return
	}
	rec := lib.RecordAuditChange(ctx, "virtual_key.created", "virtual_key", vk.ID, vk.Name, nil, auditVirtualKey(&vk))
	preloadedVk, err := h.manager.ReloadVirtualKey(ctx, vk.ID)
	if err != nil {
		// The committed row lacks the rate limit and budgets saved beside it; record them when the database answers.
		if saved, readErr := h.configStore.GetVirtualKey(ctx, vk.ID); readErr == nil && saved != nil {
			h.hydrateVKGovernance(ctx, saved)
			rec.SetAfter(auditVirtualKey(saved))
		}
		logger.Error("failed to reload virtual key after create: %v", err)
		SendReloadFailure(ctx, "Virtual key created")
		return
	}
	// Reverse-map governance from the model configs just written, for display.
	h.hydrateVKGovernance(ctx, preloadedVk)

	rec.SetAfter(auditVirtualKey(preloadedVk))
	h.overlayVirtualKeyUsage(ctx, preloadedVk)
	SendJSON(ctx, map[string]any{
		"message":     "Virtual key created successfully",
		"virtual_key": preloadedVk,
	})
}

// getVirtualKey handles GET /api/governance/virtual-keys/{vk_id} - Get a specific virtual key
func (h *GovernanceHandler) getVirtualKey(ctx *fasthttp.RequestCtx) {
	vkID := ctx.UserValue("vk_id").(string)
	// Check if "from_memory" query parameter is set to true
	fromMemory := string(ctx.QueryArgs().Peek("from_memory")) == "true"
	if fromMemory {
		data := h.manager.GetGovernanceData(ctx)
		if data == nil {
			SendError(ctx, 500, "Governance data is not available")
			return
		}
		vk := data.VirtualKeys[vkID]
		if vk == nil {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		clone := *vk
		pcs := make([]configstoreTables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
		copy(pcs, vk.ProviderConfigs)
		clone.ProviderConfigs = pcs
		applyVKGovernanceFromModelConfigs(&clone, buildVKModelConfigIndex(data.ModelConfigs), buildVKModelBudgetsIndex(data.ModelConfigs))
		h.applyExternalBudgets(ctx, &clone)
		h.applyAssignees(ctx, []*configstoreTables.TableVirtualKey{&clone})
		h.applyBusinessUnits(ctx, []*configstoreTables.TableVirtualKey{&clone})
		if redactValuesRequested(ctx) {
			maskVirtualKeyValues([]*configstoreTables.TableVirtualKey{&clone})
		}
		SendJSON(ctx, map[string]interface{}{
			"virtual_key": &clone,
		})
		return
	}
	vk, err := h.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve virtual key")
		return
	}
	// Reverse-map governance from VK-scoped model configs for display.
	h.hydrateVKGovernance(ctx, vk)
	// Surface the effective (e.g. access-profile) budgets in place of the VK's own
	// untracked rows so the admin detail panel matches the self-service quota view.
	h.applyExternalBudgets(ctx, vk)
	h.applyAssignees(ctx, []*configstoreTables.TableVirtualKey{vk})
	h.applyBusinessUnits(ctx, []*configstoreTables.TableVirtualKey{vk})

	// The Virtual MCPs this key is assigned to, so the detail view can show and edit them.
	vmcpIDs, err := h.configStore.GetVirtualMCPIDsForVirtualKey(ctx, vkID)
	if err != nil {
		SendError(ctx, 500, "Failed to retrieve virtual key")
		return
	}

	if redactValuesRequested(ctx) {
		maskVirtualKeyValues([]*configstoreTables.TableVirtualKey{vk})
	}
	SendJSON(ctx, map[string]interface{}{
		"virtual_key":     vk,
		"virtual_mcp_ids": vmcpIDs,
	})
}

// loadVirtualKeyBudget resolves only budgets owned by the virtual key's scoped model configs.
func (h *GovernanceHandler) loadVirtualKeyBudget(ctx context.Context, vkID, budgetID string) (*configstoreTables.TableBudget, string, error) {
	vk, err := h.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		return nil, "", err
	}
	modelConfigs, err := h.configStore.GetModelConfigsByScopeAndScopeIDs(
		ctx,
		configstoreTables.ModelConfigScopeVirtualKey,
		[]string{vkID},
	)
	if err != nil {
		return nil, "", err
	}
	for i := range modelConfigs {
		for j := range modelConfigs[i].Budgets {
			if modelConfigs[i].Budgets[j].ID == budgetID {
				return &modelConfigs[i].Budgets[j], vk.Name, nil
			}
		}
	}
	return nil, "", configstore.ErrNotFound
}

// updateVirtualKeyBudgetOverride handles PUT for a standalone virtual-key budget override.
func (h *GovernanceHandler) updateVirtualKeyBudgetOverride(ctx *fasthttp.RequestCtx) {
	h.mutateVirtualKeyBudgetOverride(ctx, false)
}

// deleteVirtualKeyBudgetOverride handles DELETE for a standalone virtual-key budget override.
func (h *GovernanceHandler) deleteVirtualKeyBudgetOverride(ctx *fasthttp.RequestCtx) {
	h.mutateVirtualKeyBudgetOverride(ctx, true)
}

// auditBudgetOverride snapshots only a budget's override fields.
func auditBudgetOverride(b *configstoreTables.TableBudget) map[string]any {
	if b == nil {
		return nil
	}
	return map[string]any{
		"budget_id":                 b.ID,
		"max_limit":                 b.MaxLimit,
		"override_amount":           b.OverrideAmount,
		"override_mode":             b.OverrideMode,
		"override_cycles_remaining": b.OverrideCyclesRemaining,
		"override_cycles_total":     b.OverrideCyclesTotal,
	}
}

// mutateVirtualKeyBudgetOverride replaces or clears an override without changing base budget configuration or usage.
func (h *GovernanceHandler) mutateVirtualKeyBudgetOverride(ctx *fasthttp.RequestCtx, clear bool) {
	vkID := ctx.UserValue("vk_id").(string)
	budgetID := ctx.UserValue("budget_id").(string)
	budget, vkName, err := h.loadVirtualKeyBudget(ctx, vkID, budgetID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "virtual key or budget not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to retrieve virtual key budget")
		return
	}
	before := auditBudgetOverride(budget)

	if clear {
		budget.ClearOverride()
	} else {
		var req BudgetOverrideRequest
		if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid request body")
			return
		}
		if err := budget.SetOverride(req.Amount, req.Mode, req.Cycles); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}

	// IsCalendarAligned was stamped onto the budget by the virtual key's AfterFind
	// during loadVirtualKeyBudget, and the store needs it to anchor a finite grant
	// on the same lattice the budget actually resets on.
	budget, err = h.configStore.UpdateBudgetOverride(
		ctx,
		budget.ID,
		budget.OverrideAmount,
		budget.OverrideMode,
		budget.OverrideCyclesRemaining,
		budget.IsCalendarAligned,
	)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "budget not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to update budget override")
		return
	}
	event := "virtual_key.budget_override_updated"
	if clear {
		event = "virtual_key.budget_override_removed"
	}
	lib.RecordAuditChange(ctx, event, "virtual_key", vkID, vkName, before, auditBudgetOverride(budget))
	if _, err := h.manager.ReloadVirtualKey(ctx, vkID); err != nil {
		logger.Error("failed to reload virtual key after budget override: %v", err)
		if clear {
			SendReloadFailure(ctx, "Budget override removed")
		} else {
			SendReloadFailure(ctx, "Budget override updated")
		}
		return
	}
	shown := []configstoreTables.TableBudget{*budget}
	h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{shown}, nil)
	budget = &shown[0]
	SendJSON(ctx, BudgetOverrideResponse{
		Budget:            budget,
		EffectiveMaxLimit: budget.EffectiveMaxLimit(),
	})
}

// updateVirtualKey handles PUT /api/governance/virtual-keys/{vk_id} - Update a virtual key
func (h *GovernanceHandler) updateVirtualKey(ctx *fasthttp.RequestCtx) {
	vkID := ctx.UserValue("vk_id").(string)
	var req UpdateVirtualKeyRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	tokenLimit, requestLimits, err := splitLegacyRateLimitRequest(req.RateLimit, req.RequestLimits)
	if err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	req.RateLimit, req.RequestLimits = tokenLimit, requestLimits
	// A key belongs to at most one of a team, a customer or a business unit. Checked before anything
	// is read or written; applyVirtualKeyOwnershipUpdate enforces the same rule where it applies it.
	if namedVirtualKeyOwners(&req) > 1 {
		SendError(ctx, 400, errVirtualKeyDualAssociation.Error())
		return
	}
	if req.Metadata != nil {
		if err := configstoreTables.ValidateVirtualKeyMetadata(*req.Metadata); err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
	}
	// provider_configs is the full desired set (configs it leaves out are deleted), so checking the
	// request alone covers what the key will hold.
	updateProviders := make([]string, 0, len(req.ProviderConfigs))
	for _, pc := range req.ProviderConfigs {
		updateProviders = append(updateProviders, pc.Provider)
	}
	if err := validateVirtualKeyProviders(updateProviders); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// The operator's explicit "reset usage" choice, surfaced by the UI's
	// Preserve / Reset dialog. Carried into budget reconciliation and collected
	// there, so the in-memory store can be cleared once the transaction commits.
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	// See adoptCalendarAlignment: captured before the update so open windows are
	// re-anchored rather than reset when alignment is switched on.
	alignmentSwitchedOn := false
	// Parse expires_at when provided: a timestamp must be in the future, "" clears the expiry.
	var newExpiresAt *time.Time
	if req.ExpiresAt != nil && *req.ExpiresAt != "" {
		parsed, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			SendError(ctx, 400, "expires_at must be an RFC3339 timestamp")
			return
		}
		if !parsed.After(time.Now().UTC()) {
			SendError(ctx, 400, "expires_at must be a future timestamp")
			return
		}
		newExpiresAt = &parsed
	}
	vk, err := h.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve virtual key")
		return
	}
	h.hydrateVKGovernance(ctx, vk)
	before := auditVirtualKey(vk)
	providerSet := map[schemas.ModelProvider]struct{}{}
	if len(req.ProviderConfigs) > 0 {
		providerSet, err = h.getConfiguredProviderSet(ctx)
		if err != nil {
			SendError(ctx, 500, fmt.Sprintf("Failed to load providers: %v", err))
			return
		}
	}
	var sharedRateLimitIDs []string // shared rate limits the key's tiers moved off; see restoreSharedRateLimit
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var rateLimitIDToDelete string
		var providerBudgetIDsToDelete []string
		var providerRateLimitIDsToDelete []string
		var lockedVK configstoreTables.TableVirtualKey
		if err := dbForUpdate(tx.WithContext(ctx)).
			Preload("Budgets").
			Preload("RateLimit").
			Preload("ProviderConfigs").
			First(&lockedVK, "id = ?", vkID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return configstore.ErrNotFound
			}
			return err
		}
		vk = &lockedVK
		sort.Slice(vk.Budgets, func(i, j int) bool {
			if vk.Budgets[i].ResetDuration == vk.Budgets[j].ResetDuration {
				return vk.Budgets[i].ID < vk.Budgets[j].ID
			}
			return vk.Budgets[i].ResetDuration < vk.Budgets[j].ResetDuration
		})

		// Update fields if provided
		if req.Name != nil {
			vk.Name = *req.Name
		}
		if req.Description != nil {
			vk.Description = *req.Description
		}
		if req.Metadata != nil {
			vk.Metadata = *req.Metadata
		}
		if err := applyVirtualKeyOwnershipUpdate(vk, &req); err != nil {
			if errors.Is(err, errVirtualKeyDualAssociation) {
				return &badRequestError{err: err}
			}
			return err
		}
		if req.IsActive != nil {
			vk.IsActive = req.IsActive
		}
		if req.ExpiresAt != nil {
			vk.ExpiresAt = newExpiresAt
		}
		if err := applyVirtualKeyDeleteAfterExpireUpdate(vk, &req); err != nil {
			return &badRequestError{err: err}
		}
		if req.CalendarAligned != nil {
			alignmentSwitchedOn = !vk.CalendarAligned && *req.CalendarAligned
			vk.CalendarAligned = *req.CalendarAligned
		}
		if req.AllowAllProviders != nil {
			vk.AllowAllProviders = *req.AllowAllProviders
		}
		applyVirtualKeyContentLoggingUpdate(vk, &req)
		// VK top-level and per-provider budgets/rate-limits are stored in VK-scoped model
		// configs (the single source of truth), written by syncVKGovernanceToModelConfigs
		// below. Per-provider desired state is accumulated while reconciling provider config rows.
		var vkGovProviders []vkModelConfigDesired

		if err := h.configStore.UpdateVirtualKey(ctx, vk, tx); err != nil {
			return err
		}
		if req.ProviderConfigs != nil {
			// Get existing provider configs for comparison. Keys must be
			// preloaded: a PUT that omits key_ids leaves existing.Keys as the
			// source of truth, and the store update replaces the association
			// with whatever this row carries.
			var existingConfigs []configstoreTables.TableVirtualKeyProviderConfig
			if err := tx.Where("virtual_key_id = ?", vk.ID).
				Preload("Budgets").
				Preload("Keys").
				Find(&existingConfigs).Error; err != nil {
				return err
			}
			sort.Slice(existingConfigs, func(i, j int) bool { return existingConfigs[i].ID < existingConfigs[j].ID })
			sort.Slice(req.ProviderConfigs, func(i, j int) bool {
				if req.ProviderConfigs[i].ID == nil && req.ProviderConfigs[j].ID != nil {
					return false
				}
				if req.ProviderConfigs[i].ID != nil && req.ProviderConfigs[j].ID == nil {
					return true
				}
				if req.ProviderConfigs[i].ID != nil && req.ProviderConfigs[j].ID != nil && *req.ProviderConfigs[i].ID != *req.ProviderConfigs[j].ID {
					return *req.ProviderConfigs[i].ID < *req.ProviderConfigs[j].ID
				}
				return req.ProviderConfigs[i].Provider < req.ProviderConfigs[j].Provider
			})
			// Create maps for easier lookup
			existingConfigsMap := make(map[uint]configstoreTables.TableVirtualKeyProviderConfig)
			for _, config := range existingConfigs {
				existingConfigsMap[config.ID] = config
			}
			requestConfigsMap := make(map[uint]bool)
			// Process new configs: create new ones and update existing ones
			for _, pc := range req.ProviderConfigs {
				providerName := schemas.ModelProvider(strings.TrimSpace(pc.Provider))
				if providerName == "" {
					return &badRequestError{err: fmt.Errorf("provider name is required")}
				}
				if _, ok := providerSet[providerName]; !ok {
					return &badRequestError{err: fmt.Errorf("invalid provider name: %s", pc.Provider)}
				}
				if pc.ID == nil {
					if err := pc.AllowedModels.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid allowed_models for provider %s: %w", pc.Provider, err)}
					}
					if err := pc.BlacklistedModels.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid blacklisted_models for provider %s: %w", pc.Provider, err)}
					}
					if err := pc.KeyIDs.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid key_ids for provider %s: %w", pc.Provider, err)}
					}
					if pc.Weight != nil {
						if err := validateWeight(*pc.Weight); err != nil {
							return &badRequestError{err: fmt.Errorf("invalid weight for provider %s: %w", pc.Provider, err)}
						}
					}

					// Get keys for this provider config if specified
					var keys []configstoreTables.TableKey
					allowAllKeys := false
					if pc.KeyIDs.IsUnrestricted() {
						allowAllKeys = true
					} else if !pc.KeyIDs.IsEmpty() {
						var err error
						keys, err = h.configStore.GetKeysByIDs(ctx, pc.KeyIDs)
						if err != nil {
							return fmt.Errorf("failed to get keys by IDs for provider %s: %w", pc.Provider, err)
						}
						if len(keys) != len(pc.KeyIDs) {
							return fmt.Errorf("some keys not found for provider %s: expected %d, found %d", pc.Provider, len(pc.KeyIDs), len(keys))
						}
					}

					// Create new provider config
					providerConfig := &configstoreTables.TableVirtualKeyProviderConfig{
						VirtualKeyID:      vk.ID,
						Provider:          string(providerName),
						Weight:            pc.Weight,
						AllowedModels:     pc.AllowedModels,
						BlacklistedModels: pc.BlacklistedModels,
						AllowAllKeys:      allowAllKeys,
						Keys:              keys,
					}
					if err := h.configStore.CreateVirtualKeyProviderConfig(ctx, providerConfig, tx); err != nil {
						return err
					}
					// Provider-config governance is stored in the VK-scoped model config for this provider.
					pName := string(providerName)
					pcTokenLimit, pcRequestLimits, err := splitLegacyRateLimitRequest(pc.RateLimit, pc.RequestLimits)
					if err != nil {
						return err
					}
					rlRemove := false
					var pcRL *UpdateRateLimitRequest
					if pcTokenLimit != nil {
						if isRateLimitRemovalRequest(pcTokenLimit) {
							rlRemove = true
						} else {
							pcRL = tokenRateLimit(pcTokenLimit.TokenMaxLimit, pcTokenLimit.TokenResetDuration, pcTokenLimit.ExcludeCachedReadTokens)
						}
					}
					vkGovProviders = append(vkGovProviders, vkModelConfigDesired{
						provider:              &pName,
						budgetsProvided:       true,
						budgets:               pc.Budgets,
						rateLimitProvided:     pcTokenLimit != nil,
						rateLimitRemove:       rlRemove,
						rateLimit:             pcRL,
						requestLimitsProvided: pcRequestLimits != nil,
						requestLimits:         pcRequestLimits,
						reconcileModelBudgets: pc.ModelBudgets != nil,
					})
					modelDesired, err := buildVKUpdateModelBudgets(&pName, pName, pc.ModelBudgets)
					if err != nil {
						return err
					}
					vkGovProviders = append(vkGovProviders, modelDesired...)
				} else {
					// Update existing provider config
					existing, ok := existingConfigsMap[*pc.ID]
					if !ok {
						return &badRequestError{err: fmt.Errorf("provider config %d does not belong to this virtual key", *pc.ID)}
					}
					requestConfigsMap[*pc.ID] = true
					if err := pc.AllowedModels.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid allowed_models for provider %s: %w", pc.Provider, err)}
					}
					if err := pc.BlacklistedModels.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid blacklisted_models for provider %s: %w", pc.Provider, err)}
					}
					if err := pc.KeyIDs.Validate(); err != nil {
						return &badRequestError{err: fmt.Errorf("invalid key_ids for provider %s: %w", pc.Provider, err)}
					}
					if pc.Weight != nil {
						if err := validateWeight(*pc.Weight); err != nil {
							return &badRequestError{err: fmt.Errorf("invalid weight for provider %s: %w", pc.Provider, err)}
						}
					}
					existing.Provider = string(providerName)
					existing.Weight = pc.Weight
					existing.AllowedModels = pc.AllowedModels
					existing.BlacklistedModels = pc.BlacklistedModels

					// Only touch the key associations when the request actually carries
					// key_ids. A nil list means the client never sent the field (the GET
					// response exposes allow_all_keys/keys but not key_ids), so treating
					// "absent" as deny-all silently drops every key on a GET -> edit ->
					// PUT round-trip. An explicit [] still clears the associations.
					if pc.KeyIDs != nil {
						// Get keys for this provider config if specified
						var keys []configstoreTables.TableKey
						allowAllKeys := false
						if pc.KeyIDs.IsUnrestricted() {
							allowAllKeys = true
						} else if !pc.KeyIDs.IsEmpty() {
							var err error
							keys, err = h.configStore.GetKeysByIDs(ctx, pc.KeyIDs)
							if err != nil {
								return fmt.Errorf("failed to get keys by IDs for provider %s: %w", pc.Provider, err)
							}
							if len(keys) != len(pc.KeyIDs) {
								return fmt.Errorf("some keys not found for provider %s: expected %d, found %d", pc.Provider, len(pc.KeyIDs), len(keys))
							}
						}
						existing.AllowAllKeys = allowAllKeys
						existing.Keys = keys
					}

					// Provider-config governance is stored in the VK-scoped model config for this
					// provider (written by syncVKGovernanceToModelConfigs). pc.Budgets == nil
					// leaves existing budgets unchanged; an explicit set reconciles them.
					pName := string(providerName)
					pcTokenLimit, pcRequestLimits, err := splitLegacyRateLimitRequest(pc.RateLimit, pc.RequestLimits)
					if err != nil {
						return err
					}
					rlRemove := false
					var pcRL *UpdateRateLimitRequest
					if pcTokenLimit != nil {
						if isRateLimitRemovalRequest(pcTokenLimit) {
							rlRemove = true
						} else {
							pcRL = tokenRateLimit(pcTokenLimit.TokenMaxLimit, pcTokenLimit.TokenResetDuration, pcTokenLimit.ExcludeCachedReadTokens)
						}
					}
					vkGovProviders = append(vkGovProviders, vkModelConfigDesired{
						provider:              &pName,
						budgetsProvided:       pc.Budgets != nil,
						budgets:               pc.Budgets,
						rateLimitProvided:     pcTokenLimit != nil,
						rateLimitRemove:       rlRemove,
						rateLimit:             pcRL,
						requestLimitsProvided: pcRequestLimits != nil,
						requestLimits:         pcRequestLimits,
						reconcileModelBudgets: pc.ModelBudgets != nil,
					})
					modelDesired, err := buildVKUpdateModelBudgets(&pName, pName, pc.ModelBudgets)
					if err != nil {
						return err
					}
					vkGovProviders = append(vkGovProviders, modelDesired...)
					if err := h.configStore.UpdateVirtualKeyProviderConfig(ctx, &existing, tx); err != nil {
						return err
					}
				}
			}
			// Delete provider configs that are not in the request
			configIDs := make([]uint, 0, len(existingConfigsMap))
			for id := range existingConfigsMap {
				configIDs = append(configIDs, id)
			}
			sort.Slice(configIDs, func(i, j int) bool { return configIDs[i] < configIDs[j] })
			for _, id := range configIDs {
				if !requestConfigsMap[id] {
					providerBudgetIDsToDelete, providerRateLimitIDsToDelete = collectProviderConfigDeleteIDs(
						existingConfigsMap[id],
						providerBudgetIDsToDelete,
						providerRateLimitIDsToDelete,
					)
					if err := h.configStore.DeleteVirtualKeyProviderConfig(ctx, id, tx); err != nil {
						return err
					}
				}
			}
		}
		// Fold VK governance into VK-scoped model configs. The top-level is always reconciled
		// (provided-aware); per-provider configs are reconciled only when the request supplied
		// provider_configs (else they're left untouched).
		top := vkModelConfigDesired{
			budgetsProvided:       req.Budgets != nil,
			budgets:               req.Budgets,
			rateLimitProvided:     req.RateLimit != nil,
			requestLimitsProvided: req.RequestLimits != nil,
			requestLimits:         req.RequestLimits,
		}
		if req.RateLimit != nil {
			if isRateLimitRemovalRequest(req.RateLimit) {
				top.rateLimitRemove = true
			} else {
				top.rateLimit = tokenRateLimit(req.RateLimit.TokenMaxLimit, req.RateLimit.TokenResetDuration, req.RateLimit.ExcludeCachedReadTokens)
			}
		}
		if err := h.syncVKGovernanceToModelConfigs(ctx, tx, vk, top, vkGovProviders, req.ProviderConfigs != nil, usageReset, &sharedRateLimitIDs); err != nil {
			return err
		}
		// A calendar switch reaches every tier of the key, those this request leaves alone included,
		// in both directions. It is written on each key-scoped model config as one column, touching no
		// budget row, so the write itself resets no usage; after a switch off, a window already past its
		// rolling reset resets at the next sweep, as the key's own limits do. Written by table name: a
		// blank model would have the row's save hook validate zero values.
		if req.CalendarAligned != nil {
			if err := tx.Table(configstoreTables.TableModelConfig{}.TableName()).
				Where("scope = ? AND scope_id = ?", configstoreTables.ModelConfigScopeVirtualKey, vk.ID).
				Update("calendar_aligned", vk.CalendarAligned).Error; err != nil {
				return fmt.Errorf("failed to write calendar alignment to the virtual key's tiers: %w", err)
			}
		}
		if req.MCPConfigs != nil {
			// Check for duplicate MCPClientName values among all configs before processing
			seenMCPClientNames := make(map[string]bool)
			for _, mc := range req.MCPConfigs {
				if seenMCPClientNames[mc.MCPClientName] {
					return &badRequestError{err: fmt.Errorf("duplicate mcp_client_name: %s", mc.MCPClientName)}
				}
				seenMCPClientNames[mc.MCPClientName] = true
			}
			// Get existing MCP configs for comparison
			var existingMCPConfigs []configstoreTables.TableVirtualKeyMCPConfig
			if err := tx.Where("virtual_key_id = ?", vk.ID).Find(&existingMCPConfigs).Error; err != nil {
				return err
			}
			sort.Slice(existingMCPConfigs, func(i, j int) bool { return existingMCPConfigs[i].ID < existingMCPConfigs[j].ID })
			sort.Slice(req.MCPConfigs, func(i, j int) bool {
				if req.MCPConfigs[i].ID == nil && req.MCPConfigs[j].ID != nil {
					return false
				}
				if req.MCPConfigs[i].ID != nil && req.MCPConfigs[j].ID == nil {
					return true
				}
				if req.MCPConfigs[i].ID != nil && req.MCPConfigs[j].ID != nil && *req.MCPConfigs[i].ID != *req.MCPConfigs[j].ID {
					return *req.MCPConfigs[i].ID < *req.MCPConfigs[j].ID
				}
				return req.MCPConfigs[i].MCPClientName < req.MCPConfigs[j].MCPClientName
			})
			// Create maps for easier lookup
			existingMCPConfigsMap := make(map[uint]configstoreTables.TableVirtualKeyMCPConfig)
			for _, config := range existingMCPConfigs {
				existingMCPConfigsMap[config.ID] = config
			}
			requestMCPConfigsMap := make(map[uint]bool)
			// Process new configs: create new ones and update existing ones
			for _, mc := range req.MCPConfigs {
				if err := mc.ToolsToExecute.Validate(); err != nil {
					return &badRequestError{err: fmt.Errorf("invalid tools_to_execute for mcp client %s: %w", mc.MCPClientName, err)}
				}
				if mc.ID == nil {
					mcpClient, err := h.configStore.GetMCPClientByName(ctx, mc.MCPClientName)
					if errors.Is(err, configstore.ErrNotFound) {
						return &badRequestError{err: fmt.Errorf("unknown mcp_client_name: %s", mc.MCPClientName)}
					}
					if err != nil {
						return fmt.Errorf("failed to get MCP client: %w", err)
					}
					// Create new MCP config
					if err := h.configStore.CreateVirtualKeyMCPConfig(ctx, &configstoreTables.TableVirtualKeyMCPConfig{
						VirtualKeyID:   vk.ID,
						MCPClientID:    mcpClient.ID,
						ToolsToExecute: mc.ToolsToExecute,
					}, tx); err != nil {
						return err
					}
				} else {
					// Update existing MCP config
					existing, ok := existingMCPConfigsMap[*mc.ID]
					if !ok {
						return &badRequestError{err: fmt.Errorf("MCP config %d does not belong to this virtual key", *mc.ID)}
					}
					requestMCPConfigsMap[*mc.ID] = true
					existing.ToolsToExecute = mc.ToolsToExecute
					if err := h.configStore.UpdateVirtualKeyMCPConfig(ctx, &existing, tx); err != nil {
						return err
					}
				}
			}
			// Delete MCP configs that are not in the request
			mcpConfigIDs := make([]uint, 0, len(existingMCPConfigsMap))
			for id := range existingMCPConfigsMap {
				mcpConfigIDs = append(mcpConfigIDs, id)
			}
			sort.Slice(mcpConfigIDs, func(i, j int) bool { return mcpConfigIDs[i] < mcpConfigIDs[j] })
			for _, id := range mcpConfigIDs {
				if !requestMCPConfigsMap[id] {
					if err := h.configStore.DeleteVirtualKeyMCPConfig(ctx, id, tx); err != nil {
						return err
					}
				}
			}
		}

		// A nil AgentGrants slice means the caller omitted the field, which preserves
		// existing grants; an explicit empty list reaches the store and clears them.
		if req.AgentGrants != nil {
			// Check for duplicate AgentName values among all grants before processing
			seenAgentNames := make(map[string]bool)
			agentNames := make([]string, 0, len(req.AgentGrants))
			for _, ag := range req.AgentGrants {
				if seenAgentNames[ag.AgentName] {
					return &badRequestError{err: fmt.Errorf("duplicate agent_name: %s", ag.AgentName)}
				}
				seenAgentNames[ag.AgentName] = true
				agentNames = append(agentNames, ag.AgentName)
			}
			// Only this VK's grants are replaced, inside the same transaction as the
			// rest of the update, with validation performed before any deletion.
			if err := h.configStore.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, agentNames, tx); err != nil {
				return classifyAgentGrantReplacementError(err)
			}
		}
		if req.RelayConfigs != nil || req.RelayGrants != nil {
			grants, err := relayGrantRows(req.RelayConfigs, req.RelayGrants)
			if err != nil {
				return err
			}
			if err := h.configStore.ReplaceVirtualKeyRelayGrants(ctx, vk.ID, grants, tx); err != nil {
				return classifyRelayGrantError(err)
			}
		}

		if rateLimitIDToDelete != "" {
			if err := h.configStore.DeleteRateLimit(ctx, rateLimitIDToDelete, tx); err != nil {
				return err
			}
		}
		sort.Strings(providerBudgetIDsToDelete)
		for _, id := range providerBudgetIDsToDelete {
			if err := h.configStore.DeleteBudget(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return err
			}
		}
		sort.Strings(providerRateLimitIDsToDelete)
		for _, id := range providerRateLimitIDsToDelete {
			if err := h.configStore.DeleteRateLimit(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return err
			}
		}

		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, fmt.Sprintf("Failed to update virtual key: %v", err))
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, 409, "A virtual key with this name already exists")
			return
		}
		SendError(ctx, 500, fmt.Sprintf("Failed to update virtual key: %v", err))
		return
	}
	// Load relationships for response
	preloadedVk, err := h.configStore.GetVirtualKey(ctx, vk.ID)
	if err != nil {
		logger.Error("failed to load relationships for updated VK: %v", err)
		preloadedVk = vk
	}
	// Reverse-map governance from VK-scoped model configs for display.
	h.hydrateVKGovernance(ctx, preloadedVk)
	rec := lib.RecordAuditChange(ctx, "virtual_key.updated", "virtual_key", vk.ID, vk.Name, before, auditVirtualKey(preloadedVk))

	// Per-user credential reconciliation when the VK's MCP allowlist
	// changed. Mirrors the AP-propagation path: the store orphans /
	// reactivates credentials keyed to this VK (vk-keyed creds) and to the
	// VK's owner (user-keyed creds) against the new effective allowlist
	// (explicit rows ∪ MCPs with AllowByDefault=true). A store without
	// per-user credentials does nothing.
	// Must run before ReloadVirtualKey: the reload also evicts this VK's
	// cached OAuth tokens and header credentials, and an eviction that lands
	// before these writes could be refilled from the pre-reconcile rows and
	// then never dropped.
	if req.MCPConfigs != nil && h.configStore != nil {
		if err := h.configStore.ReconcileOauthAfterVKChange(ctx, vk.ID); err != nil {
			logger.Error("reconcile OAuth credentials after VK %s update failed: %v", vk.ID, err)
		}
		if err := h.configStore.ReconcileMCPHeadersAfterVKChange(ctx, vk.ID); err != nil {
			logger.Error("reconcile per-user-headers credentials after VK %s update failed: %v", vk.ID, err)
		}
	}

	if _, err := h.manager.ReloadVirtualKey(ctx, vk.ID); err != nil {
		logger.Error("failed to reload virtual key after update: %v", err)
		SendReloadFailure(ctx, "Virtual key updated")
		return
	}
	// Every row is restored even when one fails, so one failed read leaves no other row out of memory.
	restored := true
	for _, id := range sharedRateLimitIDs {
		if err := h.restoreSharedRateLimit(ctx, id); err != nil {
			logger.Error("failed to reload rate limit %s the virtual key shared: %v", id, err)
			restored = false
		}
	}
	// Clear usage in the store that actually enforces spend. This must run after
	// the reload, not before: ReloadVirtualKey rebuilds the virtual key in memory
	// and deliberately carries the cached CurrentUsage forward, which would undo
	// the reset. Enterprise additionally propagates this to cluster peers.
	if len(usageReset.budgetIDs) > 0 {
		if err := h.manager.ResetBudgetUsageInMemory(ctx, BudgetUsageResetOwner{Kind: BudgetOwnerVirtualKey, ID: vk.ID}, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage after update: %v", err)
			SendReloadFailure(ctx, "Virtual key updated")
			return
		}
	}
	if alignmentSwitchedOn {
		// The VK's own windows, plus every tier: each key-scoped model config took the
		// key's flag in the transaction above. The row read after the commit holds the
		// limits; fall back to the row the transaction held when that read failed.
		adoptBudgets, adoptRateLimitID := vk.Budgets, vk.RateLimitID
		if preloadedVk != nil {
			adoptBudgets, adoptRateLimitID = preloadedVk.Budgets, preloadedVk.RateLimitID
		}
		if err := h.adoptCalendarAlignment(ctx, true,
			BudgetUsageResetOwner{Kind: BudgetOwnerVirtualKey, ID: vk.ID}, adoptBudgets, adoptRateLimitID, nil); err != nil {
			logger.Error("failed to adopt calendar alignment for virtual key: %v", err)
			SendReloadFailure(ctx, "Virtual key updated")
			return
		}
		modelConfigs, err := h.configStore.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vk.ID})
		if err != nil {
			logger.Error("failed to load model configs for calendar alignment adoption: %v", err)
			SendReloadFailure(ctx, "Virtual key updated")
			return
		}
		for i := range modelConfigs {
			if err := h.adoptCalendarAlignment(ctx, true,
				BudgetUsageResetOwner{Kind: BudgetOwnerModelConfig, ID: modelConfigs[i].ID}, modelConfigs[i].Budgets, modelConfigs[i].RateLimitID, modelConfigs[i].RequestLimits); err != nil {
				logger.Error("failed to adopt calendar alignment for model config %s: %v", modelConfigs[i].ID, err)
				SendReloadFailure(ctx, "Virtual key updated")
				return
			}
		}
	}

	// Answered after the follow-ups, which do not depend on the shared rows.
	if !restored {
		SendReloadFailure(ctx, "Virtual key updated")
		return
	}
	rec.SetAfter(auditVirtualKey(preloadedVk))
	// After the reload and its follow-ups, so the response shows the usage they left.
	h.overlayVirtualKeyUsage(ctx, preloadedVk)
	SendJSON(ctx, map[string]interface{}{
		"message":     "Virtual key updated successfully",
		"virtual_key": preloadedVk,
	})
}

// rotateVirtualKeyByID rotates one virtual key through the shared
// VirtualKeyRotator so the endpoints and background producers stay identical.
func (h *GovernanceHandler) rotateVirtualKeyByID(ctx context.Context, vkID string) (*configstoreTables.TableVirtualKey, error) {
	rotator, err := NewVirtualKeyRotator(h.configStore, h.manager, h.live)
	if err != nil {
		return nil, err
	}
	return rotator.RotateVirtualKey(ctx, vkID)
}

// recordVirtualKeyRotated records a rotation without either key value.
func recordVirtualKeyRotated(ctx *fasthttp.RequestCtx, vk *configstoreTables.TableVirtualKey) {
	if vk == nil {
		return
	}
	lib.RecordAuditChange(ctx, "virtual_key.rotated", "virtual_key", vk.ID, vk.Name, nil, map[string]any{"virtual_key_id": vk.ID, "rotated": true})
}

// rotateVirtualKey handles POST /api/governance/virtual-keys/{vk_id}/rotate - Rotate only the virtual key value
func (h *GovernanceHandler) rotateVirtualKey(ctx *fasthttp.RequestCtx) {
	vkID := ctx.UserValue("vk_id").(string)
	preloadedVk, err := h.rotateVirtualKeyByID(ctx, vkID)
	if lib.IsSavedNotApplied(err) && preloadedVk != nil {
		// The new value is saved; returning it is the only way the caller ever sees it.
		logger.Error("failed to reload rotated virtual key %s: %v", vkID, err)
		recordVirtualKeyRotated(ctx, preloadedVk)
		SendJSON(ctx, map[string]interface{}{
			"message":     "Virtual key rotated, but the in-memory reload failed; the old value may still work until the key is saved again or Bifrost restarts",
			"virtual_key": preloadedVk,
			"loaded":      false,
		})
		return
	}
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		logger.Error("failed to rotate virtual key: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to rotate virtual key: %v", err))
		return
	}
	recordVirtualKeyRotated(ctx, preloadedVk)
	h.overlayVirtualKeyUsage(ctx, preloadedVk)
	SendJSON(ctx, map[string]interface{}{
		"message":     "Virtual key rotated successfully",
		"virtual_key": preloadedVk,
		"loaded":      true,
	})
}

// rotateVirtualKeys handles POST /api/governance/virtual-keys/rotate - Rotate multiple virtual key values
func (h *GovernanceHandler) rotateVirtualKeys(ctx *fasthttp.RequestCtx) {
	var req BulkRotateVirtualKeysRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	if len(req.IDs) == 0 {
		SendError(ctx, 400, "At least one virtual key ID is required")
		return
	}

	seen := make(map[string]struct{}, len(req.IDs))
	ids := make([]string, 0, len(req.IDs))
	for _, id := range req.IDs {
		id = strings.TrimSpace(id)
		if id == "" {
			SendError(ctx, 400, "Virtual key ID cannot be empty")
			return
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	rotated := make([]*configstoreTables.TableVirtualKey, 0, len(ids))
	failures := make(map[string]string)
	// loaded says, per rotated key, whether memory reloaded it; a key that did not keeps
	// accepting its old value until it is reloaded.
	loaded := make(map[string]bool)
	for _, id := range ids {
		vk, err := h.rotateVirtualKeyByID(ctx, id)
		loaded[id] = true
		if lib.IsSavedNotApplied(err) && vk != nil {
			logger.Error("failed to reload rotated virtual key %s: %v", id, err)
			loaded[id] = false
			err = nil
		}
		if err != nil {
			delete(loaded, id)
			if errors.Is(err, configstore.ErrNotFound) {
				failures[id] = "virtual key not found"
			} else {
				failures[id] = err.Error()
			}
			logger.Error("failed to rotate virtual key %s: %v", id, err)
			continue
		}
		recordVirtualKeyRotated(ctx, vk)
		// A rotation leaves the key's limits as they were, so memory's usage for them stands
		// whether or not the reload took the new value.
		h.overlayVirtualKeyUsage(ctx, vk)
		rotated = append(rotated, vk)
	}

	response := map[string]interface{}{
		"message":      "Virtual keys rotated successfully",
		"virtual_keys": rotated,
	}
	if len(failures) > 0 {
		response["errors"] = failures
	}
	if len(loaded) > 0 {
		response["loaded"] = loaded
	}
	if len(rotated) == 0 {
		response["message"] = "Failed to rotate virtual keys"
		SendJSONWithStatus(ctx, response, 500)
		return
	}
	SendJSON(ctx, response)
}

// deleteVirtualKey handles DELETE /api/governance/virtual-keys/{vk_id} - Delete a virtual key
func (h *GovernanceHandler) deleteVirtualKey(ctx *fasthttp.RequestCtx) {
	vkID := ctx.UserValue("vk_id").(string)
	// Fetch the virtual key from the database to get the budget and rate limit
	vk, err := h.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve virtual key")
		return
	}
	// Budgets and rate limits live in model configs the delete cascades over, so load them for the audit snapshot first.
	h.hydrateVKGovernance(ctx, vk)
	// Deleting key from database
	if err := h.configStore.DeleteVirtualKey(ctx, vkID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Virtual key not found")
			return
		}
		logger.Error("failed to delete virtual key: %v", err)
		SendError(ctx, 500, "Failed to delete virtual key")
		return
	}
	lib.RecordAuditChange(ctx, "virtual_key.deleted", "virtual_key", vk.ID, vk.Name, auditVirtualKey(vk), nil)
	// RemoveVirtualKey also evicts the key's cached OAuth access tokens and header credentials,
	// covering the rows the database delete above cascaded over.
	if err := h.manager.RemoveVirtualKey(ctx, vk.ID); err != nil {
		logger.Error("failed to remove virtual key %s from memory after its delete: %v", vk.ID, err)
		SendReloadFailure(ctx, "Virtual key deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Virtual key deleted successfully",
	})
}

// Team CRUD Operations

// getTeams handles GET /api/governance/teams - Get all teams
func (h *GovernanceHandler) getTeams(ctx *fasthttp.RequestCtx) {
	customerID := string(ctx.QueryArgs().Peek("customer_id"))

	// Check for pagination parameters
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))
	sortBy, desc, ok := ListSortParams(ctx, "order", teamSortValues...)
	if !ok {
		return
	}

	if limitStr != "" || offsetStr != "" || search != "" || sortBy != "" {
		limit, _ := strconv.Atoi(limitStr)
		offset, _ := strconv.Atoi(offsetStr)
		limit, offset = ClampPaginationParams(limit, offset)
		fetch := func(offset, limit int) ([]configstoreTables.TableTeam, int64, error) {
			return h.configStore.GetTeamsPaginated(ctx, configstore.TeamsQueryParams{
				Limit:      limit,
				Offset:     offset,
				Search:     search,
				CustomerID: customerID,
			})
		}
		var teams []configstoreTables.TableTeam
		var totalCount int64
		var err error
		if sortBy == "" {
			teams, totalCount, err = fetch(offset, limit)
		} else if teams, totalCount, err = LoadAllPages(fetch); err == nil {
			h.sortTeams(ctx, teams, sortBy, desc)
			teams = PageOf(teams, offset, limit)
		}
		if err != nil {
			logger.Error("failed to retrieve teams: %v", err)
			SendError(ctx, 500, fmt.Sprintf("Failed to retrieve teams: %v", err))
			return
		}
		SendJSON(ctx, map[string]interface{}{
			"teams":       teams,
			"count":       len(teams),
			"total_count": totalCount,
			"limit":       limit,
			"offset":      offset,
		})
		return
	}

	// Non-paginated path: return all teams
	teams, err := h.configStore.GetTeams(ctx, customerID)
	if err != nil {
		logger.Error("failed to retrieve teams: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to retrieve teams: %v", err))
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"teams":       teams,
		"count":       len(teams),
		"total_count": len(teams),
		"limit":       len(teams),
		"offset":      0,
	})
}

// createTeam handles POST /api/governance/teams - Create a new team
func (h *GovernanceHandler) createTeam(ctx *fasthttp.RequestCtx) {
	var req CreateTeamRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	var err error
	if req.RateLimit, req.RequestLimits, err = splitLegacyCreateRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// Validate required fields
	if req.Name == "" {
		SendError(ctx, 400, "Team name is required")
		return
	}
	// Validate rate limit if provided
	if req.RateLimit != nil {
		rateLimit := configstoreTables.TableRateLimit{
			TokenMaxLimit:        req.RateLimit.TokenMaxLimit,
			TokenResetDuration:   req.RateLimit.TokenResetDuration,
			RequestMaxLimit:      req.RateLimit.RequestMaxLimit,
			RequestResetDuration: req.RateLimit.RequestResetDuration,
		}
		if err := validateRateLimit(&rateLimit); err != nil {
			SendError(ctx, 400, fmt.Sprintf("Invalid rate limit: %s", err.Error()))
			return
		}
	}
	// Creating team in database
	var team configstoreTables.TableTeam
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		team = configstoreTables.TableTeam{
			ID:              uuid.NewString(),
			Name:            req.Name,
			CustomerID:      req.CustomerID,
			CalendarAligned: req.CalendarAligned,
			// Stored as given: nil is inherit, so no defaulting here.
			DisableContentLogging: req.DisableContentLogging,
		}
		if req.RateLimit != nil {
			rateLimit := configstoreTables.TableRateLimit{
				ID:                      uuid.NewString(),
				TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
				TokenResetDuration:      req.RateLimit.TokenResetDuration,
				RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
				RequestResetDuration:    req.RateLimit.RequestResetDuration,
				ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
				TokenLastReset:          time.Now(),
				RequestLastReset:        time.Now(),
			}
			if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
				return err
			}
			team.RateLimitID = &rateLimit.ID
		}
		// Team row must exist before child budgets (FK on governance_budgets.team_id)
		if err := h.configStore.CreateTeam(ctx, &team, tx); err != nil {
			return err
		}
		// Create owned multi-budgets; enforce unique reset_duration per team
		seenDurations := make(map[string]bool)
		for _, b := range req.Budgets {
			if b.MaxLimit < 0 {
				return &badRequestError{err: fmt.Errorf("budget max_limit cannot be negative: %.2f", b.MaxLimit)}
			}
			if d, err := configstoreTables.ParseDuration(b.ResetDuration); err != nil || d <= 0 {
				return &badRequestError{err: fmt.Errorf("invalid reset duration (must be a positive duration): %s", b.ResetDuration)}
			}
			if err := validateBudgetRequestScope(b, true); err != nil {
				return err
			}
			key := configstoreTables.LimitPeriodKey(b.ResetDuration, b.Scope)
			if seenDurations[key] {
				return duplicateBudgetPeriodError(b)
			}
			seenDurations[key] = true
			budget := newBudgetFromRequest(b, team.CalendarAligned)
			budget.TeamID = &team.ID
			if err := validateBudget(&budget); err != nil {
				return err
			}
			if err := h.configStore.CreateBudget(ctx, &budget, tx); err != nil {
				return err
			}
			team.Budgets = append(team.Budgets, budget)
		}
		if len(req.RequestLimits) > 0 {
			requestLimits, err := h.reconcileRequestLimits(ctx, tx, nil, req.RequestLimits, true,
				func(rl *configstoreTables.TableRateLimit) { rl.TeamID = &team.ID }, nil)
			if err != nil {
				return err
			}
			team.RequestLimits = requestLimits
		}
		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, 409, "A team with this name already exists")
			return
		}
		logger.Error("failed to create team: %v", err)
		SendError(ctx, 500, "failed to create team")
		return
	}
	// Reloading team from in-memory store
	rec := lib.RecordAuditChange(ctx, "team.created", "team", team.ID, team.Name, nil, auditTeam(&team))
	preloadedTeam, err := h.manager.ReloadTeam(ctx, team.ID)
	if err != nil {
		// The committed row lacks the rate limit and budgets saved beside it; record them when the database answers.
		if saved, readErr := h.configStore.GetTeam(ctx, team.ID); readErr == nil && saved != nil {
			rec.SetAfter(auditTeam(saved))
		}
		logger.Error("failed to reload team after create: %v", err)
		SendReloadFailure(ctx, "Team created")
		return
	}
	if preloadedTeam != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{preloadedTeam.Budgets}, withRequestLimits(preloadedTeam.RateLimit, preloadedTeam.RequestLimits))
	}
	rec.SetAfter(auditTeam(preloadedTeam))
	SendJSON(ctx, map[string]interface{}{
		"message": "Team created successfully",
		"team":    preloadedTeam,
	})
}

// getTeam handles GET /api/governance/teams/{team_id} - Get a specific team
func (h *GovernanceHandler) getTeam(ctx *fasthttp.RequestCtx) {
	// The router matches on the raw (percent-encoded) path, so SCIM/IdP-synced team
	// IDs containing spaces or other URL-sensitive characters arrive still encoded.
	teamID, err := url.PathUnescape(ctx.UserValue("team_id").(string))
	if err != nil {
		SendError(ctx, 400, "Invalid team ID encoding")
		return
	}
	team, err := h.configStore.GetTeam(ctx, teamID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Team not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve team")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"team": team,
	})
}

// updateTeam handles PUT /api/governance/teams/{team_id} - Update a team
func (h *GovernanceHandler) updateTeam(ctx *fasthttp.RequestCtx) {
	// The router matches on the raw (percent-encoded) path, so SCIM/IdP-synced team
	// IDs containing spaces or other URL-sensitive characters arrive still encoded.
	teamID, err := url.PathUnescape(ctx.UserValue("team_id").(string))
	if err != nil {
		SendError(ctx, 400, "Invalid team ID encoding")
		return
	}

	var req UpdateTeamRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	if req.RateLimit, req.RequestLimits, err = splitLegacyRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// The operator's explicit "reset usage" choice. Carried into budget
	// reconciliation and collected there, so the in-memory store can be cleared
	// once the transaction commits.
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	// A team governed another way - by an access profile attached to it, in the enterprise build -
	// cannot also carry budgets and a rate limit of its own: they would be a second cap on the same
	// keys, and one that is invisible in the profile's editor. Every other field here, and every edit
	// to a team that holds no profile, is untouched.
	if teamUpdateSetsOwnLimits(&req) {
		governedBy, err := governance.LegacyLimitsGovernedBy(ctx, governance.LegacyLimitHolderTeam, teamID)
		if err != nil {
			// Fail closed: without knowing whether something else governs this team, accepting a budget
			// could put a second cap on its keys.
			logger.Error("failed to check whether team %s is governed: %v", teamID, err)
			SendError(ctx, 503, "unable to verify whether an access profile governs this team, please retry")
			return
		}
		if governedBy != "" {
			SendError(ctx, 409, "this team is governed by access profile \""+governedBy+"\", so it cannot have budgets or a rate limit of its own - edit the access profile instead")
			return
		}
	}
	// Whether this request switches alignment on. Captured before the update so the
	// open windows can be adopted onto the calendar grid afterwards instead of
	// being reset out from under the operator; see adoptCalendarAlignment.
	alignmentSwitchedOn := false
	// Fetching team from database
	team, err := h.configStore.GetTeam(ctx, teamID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Team not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve team")
		return
	}
	before := auditTeam(team)
	var sharedRateLimitID string
	// Updating team in database
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Track rate-limit ID to delete after updating the team (to avoid FK constraint)
		var rateLimitIDToDelete string
		var requestLimitCarry *configstoreTables.TableRateLimit

		// Update fields if provided
		if req.Name != nil {
			team.Name = *req.Name
		}
		if req.CustomerID != nil {
			if *req.CustomerID == "" {
				team.CustomerID = nil
			} else {
				team.CustomerID = req.CustomerID
			}
		}
		// Resolve team-level calendar alignment for this update:
		//   - explicit team-level field wins (req.CalendarAligned != nil)
		//   - else leave existing team.CalendarAligned untouched
		if req.CalendarAligned != nil {
			alignmentSwitchedOn = !team.CalendarAligned && *req.CalendarAligned
			team.CalendarAligned = *req.CalendarAligned
		}
		applyTeamContentLoggingUpdate(team, &req)
		// Snap-to-calendar-period happens after budget/rate-limit reconciliation
		// below, so combined `calendar_aligned + budgets/rate_limit` updates see
		// the final persisted state.

		// Multi-budget reconciliation: prefer stable IDs and fall back to
		// reset_duration for clients that do not send them. Preserve usage on
		// update, create new budgets, and delete unmatched existing budgets.
		if req.Budgets != nil {
			// The shared reconciler a customer's budgets go through: matching by id then window, usage
			// kept on a matched row (or zeroed when the operator asked for a reset), and removed rows
			// deleted. A new window starts at zero, as a team's always has, rather than inheriting the
			// shorter window's spend the way a customer's does.
			teamID := team.ID
			reconciled, err := ReconcileOwnedBudgets(ctx, h.configStore, tx, team.Budgets, req.Budgets, team.CalendarAligned, func(b *configstoreTables.TableBudget) {
				b.TeamID = &teamID
			}, usageReset, NewBudgetStartsAtZero)
			if err != nil {
				return err
			}
			team.Budgets = reconciled
		}
		// Handle rate limit updates
		if req.RateLimit != nil || req.RequestLimits != nil {
			if team.RateLimitID != nil {
				// The token limit lands on the existing row; see updateHolderRateLimit.
				update, err := h.updateHolderRateLimit(ctx, tx, *team.RateLimitID, req.RateLimit, false)
				if err != nil {
					return err
				}
				team.RateLimitID, team.RateLimit = update.rateLimitID, update.rateLimit
				rateLimitIDToDelete, requestLimitCarry, sharedRateLimitID = update.deleteID, update.carry, update.sharedID
			} else if req.RateLimit != nil && req.RateLimit.TokenMaxLimit != nil {
				// Create new rate limit
				rateLimit := configstoreTables.TableRateLimit{
					ID:                      uuid.NewString(),
					TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
					TokenResetDuration:      req.RateLimit.TokenResetDuration,
					RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
					RequestResetDuration:    req.RateLimit.RequestResetDuration,
					ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
					TokenLastReset:          time.Now(),
					RequestLastReset:        time.Now(),
				}
				if err := validateRateLimit(&rateLimit); err != nil {
					return err
				}
				if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
					return err
				}
				team.RateLimitID = &rateLimit.ID
				team.RateLimit = &rateLimit
			}
		}
		if req.RequestLimits != nil {
			requestLimits, err := h.reconcileRequestLimits(ctx, tx, team.RequestLimits, req.RequestLimits, true,
				func(rl *configstoreTables.TableRateLimit) { rl.TeamID = &team.ID }, requestLimitCarry)
			if err != nil {
				return err
			}
			team.RequestLimits = requestLimits
		}

		if err := h.configStore.UpdateTeam(ctx, team, tx); err != nil {
			return err
		}

		// Now that FK references are removed, delete the orphaned rate limit.
		// Budgets are reconciled above (deletion of unmatched rows happens inside
		// the reconciliation loop), so nothing to clean up here.
		if rateLimitIDToDelete != "" {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		logger.Error("failed to update team: %v", err)
		SendError(ctx, 500, "Failed to update team")
		return
	}
	// Reloading team from in-memory store.
	//
	// A failure here cannot be swallowed on this path: the usage reset below is
	// ordered after the reload and depends on it having happened, so continuing
	// would clear usage against stale in-memory config while the database already
	// holds the new one, and still answer 200 with the pre-update team.
	rec := lib.RecordAuditChange(ctx, "team.updated", "team", team.ID, team.Name, before, auditTeam(team))
	preloadedTeam, err := h.manager.ReloadTeam(ctx, team.ID)
	if err != nil {
		logger.Error("failed to reload team: %v", err)
		SendReloadFailure(ctx, "Team updated")
		return
	}
	// A failed restore is answered after the follow-ups, which do not depend on the shared row.
	restoreErr := h.restoreSharedRateLimit(ctx, sharedRateLimitID)
	if restoreErr != nil {
		logger.Error("failed to reload rate limit %s the team shared: %v", sharedRateLimitID, restoreErr)
	}
	// Clear usage in the store that enforces spend. This runs after the reload,
	// which deliberately carries each budget's cached usage forward and would
	// otherwise undo the reset. Enterprise propagates it to cluster peers.
	if len(usageReset.budgetIDs) > 0 {
		if err := h.manager.ResetBudgetUsageInMemory(ctx, BudgetUsageResetOwner{Kind: BudgetOwnerTeam, ID: team.ID}, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage for Team: %v", err)
			SendReloadFailure(ctx, "Team updated")
			return
		}
	}
	// Reload is allowed to return no entity; fall back to the row already held.
	adoptBudgets, adoptRateLimitID, adoptRequestLimits := team.Budgets, team.RateLimitID, team.RequestLimits
	if preloadedTeam != nil {
		adoptBudgets, adoptRateLimitID, adoptRequestLimits = preloadedTeam.Budgets, preloadedTeam.RateLimitID, preloadedTeam.RequestLimits
	}
	if err := h.adoptCalendarAlignment(ctx, alignmentSwitchedOn,
		BudgetUsageResetOwner{Kind: BudgetOwnerTeam, ID: team.ID}, adoptBudgets, adoptRateLimitID, adoptRequestLimits); err != nil {
		logger.Error("failed to adopt calendar alignment for Team: %v", err)
		SendReloadFailure(ctx, "Team updated")
		return
	}
	if restoreErr != nil {
		SendReloadFailure(ctx, "Team updated")
		return
	}
	// After the reload and its follow-ups, so the response shows the usage they left.
	if preloadedTeam != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{preloadedTeam.Budgets}, withRequestLimits(preloadedTeam.RateLimit, preloadedTeam.RequestLimits))
	}
	after := auditTeam(preloadedTeam)
	if after == nil {
		after = auditTeam(team)
	}
	rec.SetAfter(after)
	SendJSON(ctx, map[string]interface{}{
		"message": "Team updated successfully",
		"team":    preloadedTeam,
	})
}

// deleteTeam handles DELETE /api/governance/teams/{team_id} - Delete a team
func (h *GovernanceHandler) deleteTeam(ctx *fasthttp.RequestCtx) {
	// The router matches on the raw (percent-encoded) path, so SCIM/IdP-synced team
	// IDs containing spaces or other URL-sensitive characters arrive still encoded.
	teamID, err := url.PathUnescape(ctx.UserValue("team_id").(string))
	if err != nil {
		SendError(ctx, 400, "Invalid team ID encoding")
		return
	}
	team, err := h.configStore.GetTeam(ctx, teamID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Team not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve team")
		return
	}
	if err := h.configStore.DeleteTeam(ctx, teamID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Team not found")
			return
		}
		SendError(ctx, 500, "Failed to delete team")
		return
	}
	lib.RecordAuditChange(ctx, "team.deleted", "team", team.ID, team.Name, auditTeam(team), nil)
	// The row goes first: the keys the delete cleared the team from are re-read, and no longer name it.
	if err := h.manager.RemoveTeam(ctx, team.ID); err != nil {
		logger.Error("failed to remove team %s from memory after its delete: %v", team.ID, err)
		SendReloadFailure(ctx, "Team deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Team deleted successfully",
	})
}

// Customer CRUD Operations

// getCustomers handles GET /api/governance/customers - Get all customers
func (h *GovernanceHandler) getCustomers(ctx *fasthttp.RequestCtx) {
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))
	sortBy, desc, ok := ListSortParams(ctx, "order", customerSortValues...)
	if !ok {
		return
	}

	if limitStr != "" || offsetStr != "" || search != "" || sortBy != "" {
		limit, _ := strconv.Atoi(limitStr)
		offset, _ := strconv.Atoi(offsetStr)
		limit, offset = ClampPaginationParams(limit, offset)
		fetch := func(offset, limit int) ([]configstoreTables.TableCustomer, int64, error) {
			return h.configStore.GetCustomersPaginated(ctx, configstore.CustomersQueryParams{
				Limit:  limit,
				Offset: offset,
				Search: search,
			})
		}
		var customers []configstoreTables.TableCustomer
		var totalCount int64
		var err error
		if sortBy == "" {
			customers, totalCount, err = fetch(offset, limit)
		} else if customers, totalCount, err = LoadAllPages(fetch); err == nil {
			h.sortCustomers(ctx, customers, sortBy, desc)
			customers = PageOf(customers, offset, limit)
		}
		if err != nil {
			logger.Error("failed to retrieve customers: %v", err)
			SendError(ctx, 500, "failed to retrieve customers")
			return
		}
		SendJSON(ctx, map[string]interface{}{
			"customers":   customers,
			"count":       len(customers),
			"total_count": totalCount,
			"limit":       limit,
			"offset":      offset,
		})
		return
	}

	customers, err := h.configStore.GetCustomers(ctx)
	if err != nil {
		logger.Error("failed to retrieve customers: %v", err)
		SendError(ctx, 500, "failed to retrieve customers")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"customers":   customers,
		"count":       len(customers),
		"total_count": len(customers),
		"limit":       len(customers),
		"offset":      0,
	})
}

// createCustomer handles POST /api/governance/customers - Create a new customer
func (h *GovernanceHandler) createCustomer(ctx *fasthttp.RequestCtx) {
	var req CreateCustomerRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	var err error
	if req.RateLimit, req.RequestLimits, err = splitLegacyCreateRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	if len(req.Budgets) > 0 && req.Budget != nil {
		SendError(ctx, 400, "only one of 'budget' or 'budgets' may be set")
		return
	}
	// Validate required fields
	if req.Name == "" {
		SendError(ctx, 400, "Customer name is required")
		return
	}
	// Validate rate limit if provided
	if req.RateLimit != nil {
		rateLimit := configstoreTables.TableRateLimit{
			TokenMaxLimit:        req.RateLimit.TokenMaxLimit,
			TokenResetDuration:   req.RateLimit.TokenResetDuration,
			RequestMaxLimit:      req.RateLimit.RequestMaxLimit,
			RequestResetDuration: req.RateLimit.RequestResetDuration,
		}
		if err := validateRateLimit(&rateLimit); err != nil {
			SendError(ctx, 400, fmt.Sprintf("Invalid rate limit: %s", err.Error()))
			return
		}
	}
	// Coerce legacy singular budget into the multi-budget slice.
	budgetRequests := req.Budgets
	if len(budgetRequests) == 0 && req.Budget != nil {
		budgetRequests = []CreateBudgetRequest{{
			MaxLimit:      req.Budget.MaxLimit,
			ResetDuration: req.Budget.ResetDuration,
			Scope:         req.Budget.Scope,
		}}
	}
	var customer configstoreTables.TableCustomer
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		customer = configstoreTables.TableCustomer{
			ID:              uuid.NewString(),
			Name:            req.Name,
			CalendarAligned: req.CalendarAligned,
		}
		if err := h.configStore.CreateCustomer(ctx, &customer, tx); err != nil {
			return err
		}
		if len(budgetRequests) > 0 {
			if err := h.reconcileCustomerBudgets(ctx, tx, &customer, budgetRequests, nil); err != nil {
				return err
			}
		}
		if len(req.RequestLimits) > 0 {
			requestLimits, err := h.reconcileRequestLimits(ctx, tx, nil, req.RequestLimits, true,
				func(rl *configstoreTables.TableRateLimit) { rl.CustomerID = &customer.ID }, nil)
			if err != nil {
				return err
			}
			customer.RequestLimits = requestLimits
		}
		if req.RateLimit != nil {
			rateLimit := configstoreTables.TableRateLimit{
				ID:                      uuid.NewString(),
				TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
				TokenResetDuration:      req.RateLimit.TokenResetDuration,
				RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
				RequestResetDuration:    req.RateLimit.RequestResetDuration,
				ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
				TokenLastReset:          time.Now(),
				RequestLastReset:        time.Now(),
			}
			if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
				return err
			}
			customer.RateLimitID = &rateLimit.ID
			if err := h.configStore.UpdateCustomer(ctx, &customer, tx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, 409, "A customer with this name already exists")
			return
		}
		SendError(ctx, 500, "failed to create customer")
		return
	}
	rec := lib.RecordAuditChange(ctx, "customer.created", "customer", customer.ID, customer.Name, nil, auditCustomer(&customer))
	preloadedCustomer, err := h.manager.ReloadCustomer(ctx, customer.ID)
	if err != nil {
		// The committed row lacks the rate limit and budgets saved beside it; record them when the database answers.
		if saved, readErr := h.configStore.GetCustomer(ctx, customer.ID); readErr == nil && saved != nil {
			rec.SetAfter(auditCustomer(saved))
		}
		logger.Error("failed to reload customer after create: %v", err)
		SendReloadFailure(ctx, "Customer created")
		return
	}
	if preloadedCustomer != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{preloadedCustomer.Budgets}, withRequestLimits(preloadedCustomer.RateLimit, preloadedCustomer.RequestLimits))
	}
	rec.SetAfter(auditCustomer(preloadedCustomer))
	SendJSON(ctx, map[string]interface{}{
		"message":  "Customer created successfully",
		"customer": preloadedCustomer,
	})
}

// getCustomer handles GET /api/governance/customers/{customer_id} - Get a specific customer
func (h *GovernanceHandler) getCustomer(ctx *fasthttp.RequestCtx) {
	customerID := ctx.UserValue("customer_id").(string)
	customer, err := h.configStore.GetCustomer(ctx, customerID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Customer not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve customer")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"customer": customer,
	})
}

// updateCustomer handles PUT /api/governance/customers/{customer_id} - Update a customer
func (h *GovernanceHandler) updateCustomer(ctx *fasthttp.RequestCtx) {
	customerID := ctx.UserValue("customer_id").(string)
	var req UpdateCustomerRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	var err error
	if req.RateLimit, req.RequestLimits, err = splitLegacyRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// The operator's explicit "reset usage" choice. Carried into budget
	// reconciliation and collected there, so the in-memory store can be cleared
	// once the transaction commits.
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	// See adoptCalendarAlignment: captured before the update so open windows are
	// re-anchored rather than reset when alignment is switched on.
	alignmentSwitchedOn := false
	if req.Budgets != nil && req.Budget != nil {
		SendError(ctx, 400, "only one of 'budget' or 'budgets' may be set")
		return
	}
	// A customer governed another way - by an access profile, in the enterprise build - cannot also
	// carry budgets and a rate limit of its own: they would be a second cap on the same keys, and one
	// that is invisible in the profile's editor. Editing a customer that holds no profile is
	// untouched, and so is every field here but these two.
	if customerUpdateSetsOwnLimits(&req) {
		governedBy, err := governance.LegacyLimitsGovernedBy(ctx, governance.LegacyLimitHolderCustomer, customerID)
		if err != nil {
			// Fail closed: without knowing whether something else governs this customer, accepting a
			// budget could put a second cap on its keys.
			logger.Error("failed to check whether customer %s is governed: %v", customerID, err)
			SendError(ctx, 503, "unable to verify whether an access profile governs this customer, please retry")
			return
		}
		if governedBy != "" {
			SendError(ctx, 409, "this customer is governed by access profile \""+governedBy+"\", so it cannot have budgets or a rate limit of its own - edit the access profile instead")
			return
		}
	}
	// Fetching customer from database
	customer, err := h.configStore.GetCustomer(ctx, customerID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Customer not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve customer")
		return
	}
	before := auditCustomer(customer)
	var sharedRateLimitID string
	// Updating customer in database
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var rateLimitIDToDelete string
		var requestLimitCarry *configstoreTables.TableRateLimit

		// Update fields if provided
		if req.Name != nil {
			customer.Name = *req.Name
		}
		if req.CalendarAligned != nil {
			alignmentSwitchedOn = !customer.CalendarAligned && *req.CalendarAligned
			customer.CalendarAligned = *req.CalendarAligned
		}
		// Handle budget updates: prefer Budgets slice; coerce legacy Budget if needed.
		effectiveBudgets := req.Budgets
		if effectiveBudgets == nil && req.Budget != nil {
			if len(customer.Budgets) > 1 {
				return &badRequestError{err: fmt.Errorf("deprecated 'budget' field cannot be used when multiple budgets already exist; use 'budgets'")}
			}
			var existingBudget *configstoreTables.TableBudget
			if len(customer.Budgets) == 1 {
				existingBudget = &customer.Budgets[0]
			}
			effectiveBudgets = BudgetsFromSingleBudgetUpdate(req.Budget, existingBudget)
			if effectiveBudgets == nil && !isBudgetRemovalRequest(req.Budget) {
				return &badRequestError{err: fmt.Errorf("both max_limit and reset_duration are required when creating a new budget")}
			}
		}
		if effectiveBudgets != nil {
			if err := h.reconcileCustomerBudgets(ctx, tx, customer, *effectiveBudgets, usageReset); err != nil {
				return err
			}
		}
		// Handle rate limit updates
		if req.RateLimit != nil || req.RequestLimits != nil {
			if customer.RateLimitID != nil {
				// The token limit lands on the existing row; see updateHolderRateLimit.
				update, err := h.updateHolderRateLimit(ctx, tx, *customer.RateLimitID, req.RateLimit, false)
				if err != nil {
					return err
				}
				customer.RateLimitID, customer.RateLimit = update.rateLimitID, update.rateLimit
				rateLimitIDToDelete, requestLimitCarry, sharedRateLimitID = update.deleteID, update.carry, update.sharedID
			} else if req.RateLimit != nil && req.RateLimit.TokenMaxLimit != nil {
				// Create new rate limit
				rateLimit := configstoreTables.TableRateLimit{
					ID:                      uuid.NewString(),
					TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
					TokenResetDuration:      req.RateLimit.TokenResetDuration,
					RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
					RequestResetDuration:    req.RateLimit.RequestResetDuration,
					ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
					TokenLastReset:          time.Now(),
					RequestLastReset:        time.Now(),
				}
				if err := validateRateLimit(&rateLimit); err != nil {
					return err
				}
				if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
					return err
				}
				customer.RateLimitID = &rateLimit.ID
				customer.RateLimit = &rateLimit
			}
		}
		if req.RequestLimits != nil {
			requestLimits, err := h.reconcileRequestLimits(ctx, tx, customer.RequestLimits, req.RequestLimits, true,
				func(rl *configstoreTables.TableRateLimit) { rl.CustomerID = &customer.ID }, requestLimitCarry)
			if err != nil {
				return err
			}
			customer.RequestLimits = requestLimits
		}

		if err := h.configStore.UpdateCustomer(ctx, customer, tx); err != nil {
			return err
		}

		if rateLimitIDToDelete != "" {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		SendError(ctx, 500, "Failed to update customer")
		return
	}

	// Not swallowed on this path: the usage reset below is ordered after the reload
	// and depends on it, so continuing would clear usage against stale in-memory
	// config and still answer 200 with the pre-update customer.
	rec := lib.RecordAuditChange(ctx, "customer.updated", "customer", customer.ID, customer.Name, before, auditCustomer(customer))
	preloadedCustomer, err := h.manager.ReloadCustomer(ctx, customer.ID)
	if err != nil {
		logger.Error("failed to reload customer: %v", err)
		SendReloadFailure(ctx, "Customer updated")
		return
	}
	// A failed restore is answered after the follow-ups, which do not depend on the shared row.
	restoreErr := h.restoreSharedRateLimit(ctx, sharedRateLimitID)
	if restoreErr != nil {
		logger.Error("failed to reload rate limit %s the customer shared: %v", sharedRateLimitID, restoreErr)
	}
	// Clear usage in the store that enforces spend. This runs after the reload,
	// which deliberately carries each budget's cached usage forward and would
	// otherwise undo the reset. Enterprise propagates it to cluster peers.
	if len(usageReset.budgetIDs) > 0 {
		if err := h.manager.ResetBudgetUsageInMemory(ctx, BudgetUsageResetOwner{Kind: BudgetOwnerCustomer, ID: customer.ID}, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage for Customer: %v", err)
			SendReloadFailure(ctx, "Customer updated")
			return
		}
	}
	// Read the windows off the reload when it produced one, else off the row this
	// handler already holds: ReloadCustomer is allowed to return no entity.
	adoptBudgets, adoptRateLimitID, adoptRequestLimits := customer.Budgets, customer.RateLimitID, customer.RequestLimits
	if preloadedCustomer != nil {
		adoptBudgets, adoptRateLimitID, adoptRequestLimits = preloadedCustomer.Budgets, preloadedCustomer.RateLimitID, preloadedCustomer.RequestLimits
	}
	if err := h.adoptCalendarAlignment(ctx, alignmentSwitchedOn,
		BudgetUsageResetOwner{Kind: BudgetOwnerCustomer, ID: customer.ID}, adoptBudgets, adoptRateLimitID, adoptRequestLimits); err != nil {
		logger.Error("failed to adopt calendar alignment for Customer: %v", err)
		SendReloadFailure(ctx, "Customer updated")
		return
	}
	if restoreErr != nil {
		SendReloadFailure(ctx, "Customer updated")
		return
	}
	// After the reload and its follow-ups, so the response shows the usage they left.
	if preloadedCustomer != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{preloadedCustomer.Budgets}, withRequestLimits(preloadedCustomer.RateLimit, preloadedCustomer.RequestLimits))
	}
	after := auditCustomer(preloadedCustomer)
	if after == nil {
		after = auditCustomer(customer)
	}
	rec.SetAfter(after)
	SendJSON(ctx, map[string]interface{}{
		"message":  "Customer updated successfully",
		"customer": preloadedCustomer,
	})
}

// deleteCustomer handles DELETE /api/governance/customers/{customer_id} - Delete a customer
func (h *GovernanceHandler) deleteCustomer(ctx *fasthttp.RequestCtx) {
	customerID := ctx.UserValue("customer_id").(string)

	customer, err := h.configStore.GetCustomer(ctx, customerID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Customer not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve customer")
		return
	}
	if err := h.configStore.DeleteCustomer(ctx, customerID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Customer not found")
			return
		}
		SendError(ctx, 500, "Failed to delete customer")
		return
	}
	lib.RecordAuditChange(ctx, "customer.deleted", "customer", customer.ID, customer.Name, auditCustomer(customer), nil)
	// The row goes first: the keys and teams the delete cleared the customer from are re-read, and no
	// longer name it.
	if err := h.manager.RemoveCustomer(ctx, customer.ID); err != nil {
		logger.Error("failed to remove customer %s from memory after its delete: %v", customer.ID, err)
		SendReloadFailure(ctx, "Customer deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Customer deleted successfully",
	})
}

// Budget and Rate Limit GET operations

// getBudgets handles GET /api/governance/budgets - Get all budgets
func (h *GovernanceHandler) getBudgets(ctx *fasthttp.RequestCtx) {
	budgets, err := h.configStore.GetBudgets(ctx)
	if err != nil {
		logger.Error("failed to retrieve budgets: %v", err)
		SendError(ctx, 500, "failed to retrieve budgets")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"budgets": budgets,
		"count":   len(budgets),
	})
}

// getRateLimits handles GET /api/governance/rate-limits - Get all rate limits
func (h *GovernanceHandler) getRateLimits(ctx *fasthttp.RequestCtx) {
	rateLimits, err := h.configStore.GetRateLimits(ctx)
	if err != nil {
		logger.Error("failed to retrieve rate limits: %v", err)
		SendError(ctx, 500, "failed to retrieve rate limits")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"rate_limits": rateLimits,
		"count":       len(rateLimits),
	})
}

// validateRateLimit validates the rate limit
func validateRateLimit(rateLimit *configstoreTables.TableRateLimit) error {
	if rateLimit.TokenMaxLimit != nil && (*rateLimit.TokenMaxLimit < 0 || *rateLimit.TokenMaxLimit == 0) {
		return fmt.Errorf("rate limit token max limit cannot be negative or zero: %d", *rateLimit.TokenMaxLimit)
	}
	// Only require token reset duration if token limit is set
	if rateLimit.TokenMaxLimit != nil {
		if rateLimit.TokenResetDuration == nil {
			return fmt.Errorf("rate limit token reset duration is required")
		}
		if d, err := configstoreTables.ParseDuration(*rateLimit.TokenResetDuration); err != nil || d <= 0 {
			return fmt.Errorf("invalid rate limit token reset duration (must be a positive duration): %s", *rateLimit.TokenResetDuration)
		}
	}
	if rateLimit.RequestMaxLimit != nil && (*rateLimit.RequestMaxLimit < 0 || *rateLimit.RequestMaxLimit == 0) {
		return fmt.Errorf("rate limit request max limit cannot be negative or zero: %d", *rateLimit.RequestMaxLimit)
	}
	// Only require request reset duration if request limit is set
	if rateLimit.RequestMaxLimit != nil {
		if rateLimit.RequestResetDuration == nil {
			return fmt.Errorf("rate limit request reset duration is required")
		}
		if d, err := configstoreTables.ParseDuration(*rateLimit.RequestResetDuration); err != nil || d <= 0 {
			return fmt.Errorf("invalid rate limit request reset duration (must be a positive duration): %s", *rateLimit.RequestResetDuration)
		}
	}
	return nil
}

func (h *GovernanceHandler) getConfiguredProviderSet(ctx context.Context) (map[schemas.ModelProvider]struct{}, error) {
	providers, err := h.configStore.GetProviders(ctx)
	if err != nil {
		return nil, err
	}
	providerSet := make(map[schemas.ModelProvider]struct{}, len(providers))
	for _, provider := range providers {
		providerName := schemas.ModelProvider(strings.TrimSpace(provider.Name))
		if providerName == "" {
			continue
		}
		providerSet[providerName] = struct{}{}
	}
	return providerSet, nil
}

// validateBudget validates the budget
func validateBudget(budget *configstoreTables.TableBudget) error {
	if budget.MaxLimit < 0 || budget.MaxLimit == 0 {
		return fmt.Errorf("budget max limit cannot be negative or zero: %.2f", budget.MaxLimit)
	}
	if budget.ResetDuration == "" {
		return fmt.Errorf("budget reset duration is required")
	}
	if d, err := configstoreTables.ParseDuration(budget.ResetDuration); err != nil || d <= 0 {
		return fmt.Errorf("invalid budget reset duration (must be a positive duration): %s", budget.ResetDuration)
	}
	if budget.ResetConfig != nil {
		if !configstoreTables.IsQuarterlyDuration(budget.ResetDuration) {
			return fmt.Errorf("reset_config is only valid on a quarterly reset duration, got: %s", budget.ResetDuration)
		}
		if month := budget.ResetConfig.QuarterStartMonth; month != 0 && (month < 1 || month > 12) {
			return fmt.Errorf("quarter_start_month must be between 1 and 12, got: %d", month)
		}
	}
	return nil
}

// Model Config CRUD Operations

// modelConfigAppliesTo reports whether traffic of the given scope is charged by a model config: one of
// its budgets or request limits is charged by it (a legacy combined rate limit's request limit included),
// and the row is holder-level when the traffic names no model (NeedsAllModelsOwner). The in-memory
// counterpart of ModelConfigsQueryParams.AppliesTo.
func modelConfigAppliesTo(mc *configstoreTables.TableModelConfig, traffic configstoreTables.LimitScope) bool {
	if traffic.NeedsAllModelsOwner() && !mc.IsHolderLevel() {
		return false
	}
	for i := range mc.Budgets {
		if mc.Budgets[i].Scope.AppliesTo(traffic) {
			return true
		}
	}
	for i := range mc.RequestLimits {
		if mc.RequestLimits[i].Scope.AppliesTo(traffic) {
			return true
		}
	}
	// A Max Tokens-only rate limit counts model traffic alone and is left out here.
	return mc.RateLimit != nil && mc.RateLimit.RequestMaxLimit != nil && mc.RateLimit.Scope.AppliesTo(traffic)
}

// getModelConfigs handles GET /api/governance/model-configs - Get all model configs
func (h *GovernanceHandler) getModelConfigs(ctx *fasthttp.RequestCtx) {
	fromMemory := string(ctx.QueryArgs().Peek("from_memory")) == "true"
	// applies_to=mcp lists the rows MCP tool executions are charged by (the MCP Budgets & Limits
	// page): holder-level rows (model "*", no provider) with a shared or mcp budget or request limit.
	appliesTo := configstoreTables.LimitScope(ctx.QueryArgs().Peek("applies_to"))
	if appliesTo != "" && appliesTo != configstoreTables.LimitScopeMCP {
		SendError(ctx, 400, "Invalid applies_to parameter: must be mcp")
		return
	}
	// holder_level=true lists only holder-level rows, whatever their budgets: the exact lookup of a
	// holder's own row, which a model-name search cannot give since provider-wide rows share its name.
	holderLevel := string(ctx.QueryArgs().Peek("holder_level")) == "true"
	if fromMemory {
		data := h.manager.GetGovernanceData(ctx)
		if data == nil {
			SendError(ctx, 500, "Governance data is not available")
			return
		}
		search := string(ctx.QueryArgs().Peek("search"))
		// scope takes a comma-separated list, as it does on the database path.
		var scopeFilter []string
		for _, scope := range strings.Split(string(ctx.QueryArgs().Peek("scope")), ",") {
			if scope = strings.TrimSpace(scope); scope != "" {
				scopeFilter = append(scopeFilter, scope)
			}
		}
		scopeIDFilter := string(ctx.QueryArgs().Peek("scope_id"))
		providerFilter := string(ctx.QueryArgs().Peek("provider"))
		// Deep-copy into a value slice: top-level struct copy + nested pointer/slice fields
		// so we never alias or mutate live governance state during serialization.
		all := make([]configstoreTables.TableModelConfig, 0, len(data.ModelConfigs))
		for _, mc := range data.ModelConfigs {
			if mc == nil {
				continue
			}
			if search != "" && !strings.Contains(strings.ToLower(mc.ModelName), strings.ToLower(search)) {
				continue
			}
			if len(scopeFilter) > 0 && !slices.Contains(scopeFilter, mc.Scope) {
				continue
			}
			if scopeIDFilter != "" {
				if mc.ScopeID == nil || *mc.ScopeID != scopeIDFilter {
					continue
				}
			}
			if providerFilter != "" {
				if mc.Provider == nil || *mc.Provider != providerFilter {
					continue
				}
			}
			if holderLevel && !mc.IsHolderLevel() {
				continue
			}
			if appliesTo != "" && !modelConfigAppliesTo(mc, appliesTo) {
				continue
			}
			clone := *mc
			if len(mc.Budgets) > 0 {
				bs := make([]configstoreTables.TableBudget, len(mc.Budgets))
				copy(bs, mc.Budgets)
				clone.Budgets = bs
			}
			if mc.Budget != nil {
				b := *mc.Budget
				clone.Budget = &b
			}
			if mc.RateLimit != nil {
				rl := *mc.RateLimit
				clone.RateLimit = &rl
			}
			if len(mc.RequestLimits) > 0 {
				clone.RequestLimits = append([]configstoreTables.TableRateLimit(nil), mc.RequestLimits...)
			}
			all = append(all, clone)
		}
		totalCount := len(all)
		// Apply pagination if requested, otherwise return all (consistent with DB path).
		limitStr := string(ctx.QueryArgs().Peek("limit"))
		offsetStr := string(ctx.QueryArgs().Peek("offset"))
		offset := 0
		limit := totalCount
		if offsetStr != "" {
			if n, err := strconv.Atoi(offsetStr); err == nil && n >= 0 {
				offset = n
			}
		}
		if limitStr != "" {
			if n, err := strconv.Atoi(limitStr); err == nil && n > 0 {
				limit = n
			}
		}
		if offset > totalCount {
			offset = totalCount
		}
		end := offset + limit
		if end > totalCount {
			end = totalCount
		}
		page := all[offset:end]
		h.enrichModelConfigScopeNames(ctx, page)
		h.enrichModelConfigManagedBy(ctx, page)
		SendJSON(ctx, map[string]any{
			"model_configs": page,
			"count":         len(page),
			"total_count":   totalCount,
			"limit":         limit,
			"offset":        offset,
		})
		return
	}

	// Check for pagination parameters
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))
	scope := string(ctx.QueryArgs().Peek("scope"))
	scopeID := string(ctx.QueryArgs().Peek("scope_id"))
	provider := string(ctx.QueryArgs().Peek("provider"))

	if limitStr != "" || offsetStr != "" || search != "" || scope != "" || scopeID != "" || provider != "" || appliesTo != "" || holderLevel {
		// Paginated path. `scope` accepts a comma-separated list so one UI filter
		// option can cover several scope values; scope values are identifiers and
		// never contain commas, so splitting is unambiguous.
		var scopes []string
		for _, s := range strings.Split(scope, ",") {
			if s = strings.TrimSpace(s); s != "" {
				scopes = append(scopes, s)
			}
		}
		params := configstore.ModelConfigsQueryParams{
			Search:      search,
			Scopes:      scopes,
			ScopeID:     scopeID,
			Provider:    provider,
			AppliesTo:   appliesTo,
			HolderLevel: holderLevel,
		}
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil {
				SendError(ctx, 400, "Invalid limit parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid limit parameter: must be non-negative")
				return
			}
			params.Limit = n
		}
		if offsetStr != "" {
			n, err := strconv.Atoi(offsetStr)
			if err != nil {
				SendError(ctx, 400, "Invalid offset parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid offset parameter: must be non-negative")
				return
			}
			params.Offset = n
		}

		params.Limit, params.Offset = ClampPaginationParams(params.Limit, params.Offset)
		modelConfigs, totalCount, err := h.configStore.GetModelConfigsPaginated(ctx, params)
		if err != nil {
			logger.Error("failed to retrieve model configs: %v", err)
			SendError(ctx, 500, "Failed to retrieve model configs")
			return
		}
		h.enrichModelConfigScopeNames(ctx, modelConfigs)
		h.enrichModelConfigManagedBy(ctx, modelConfigs)
		SendJSON(ctx, map[string]any{
			"model_configs": modelConfigs,
			"count":         len(modelConfigs),
			"total_count":   totalCount,
			"limit":         params.Limit,
			"offset":        params.Offset,
		})
		return
	}

	// Non-paginated path: return every model config the caller may see. It pages through the
	// paginated read, which applies the caller's row-visibility scope; GetModelConfigs does not.
	modelConfigs := []configstoreTables.TableModelConfig{}
	for offset := 0; ; {
		page, total, err := h.configStore.GetModelConfigsPaginated(ctx, configstore.ModelConfigsQueryParams{Limit: 100, Offset: offset})
		if err != nil {
			logger.Error("failed to retrieve model configs: %v", err)
			SendError(ctx, 500, "Failed to retrieve model configs")
			return
		}
		modelConfigs = append(modelConfigs, page...)
		offset += len(page)
		if len(page) == 0 || int64(offset) >= total {
			break
		}
	}
	// Pages come newest first; this route has always answered in id order.
	sort.Slice(modelConfigs, func(i, j int) bool { return modelConfigs[i].ID < modelConfigs[j].ID })
	h.enrichModelConfigScopeNames(ctx, modelConfigs)
	h.enrichModelConfigManagedBy(ctx, modelConfigs)
	SendJSON(ctx, map[string]any{
		"model_configs": modelConfigs,
		"count":         len(modelConfigs),
		"total_count":   len(modelConfigs),
		"limit":         len(modelConfigs),
		"offset":        0,
	})
}

// getModelConfig handles GET /api/governance/model-configs/{mc_id} - Get a specific model config
func (h *GovernanceHandler) getModelConfig(ctx *fasthttp.RequestCtx) {
	mcID := ctx.UserValue("mc_id").(string)
	mc, err := h.configStore.GetModelConfigByID(ctx, mcID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Model config not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve model config")
		return
	}
	h.resolveModelConfigScopeName(ctx, mc, map[string]string{})
	h.resolveModelConfigManagedBy(ctx, mc, map[string]configstoreTables.SourceRef{})
	SendJSON(ctx, map[string]interface{}{
		"model_config": mc,
	})
}

// resolveModelConfigScopeName populates the transient ScopeName for a single non-global
// model config by dispatching to the resolver registered for mc.Scope. Unknown scopes
// (no resolver registered) and resolution failures are non-fatal — ScopeName stays empty
// and the UI falls back to rendering the scope_id. The cache lets callers dedupe lookups
// across many configs; it is keyed by (scope, scope_id) so distinct scopes never collide.
func (h *GovernanceHandler) resolveModelConfigScopeName(ctx context.Context, mc *configstoreTables.TableModelConfig, cache map[string]string) {
	if mc == nil || mc.Scope == "" || mc.ScopeID == nil {
		return
	}
	resolver, ok := lookupScopeNameResolver(mc.Scope)
	if !ok {
		return
	}
	id := *mc.ScopeID
	key := mc.Scope + "|" + id
	name, cached := cache[key]
	if !cached {
		if resolved, found := resolver(ctx, id); found {
			name = resolved
		}
		cache[key] = name
	}
	mc.ScopeName = name
}

// resolveModelConfigManagedBy populates the transient ManagedBy for a single non-global
// model config by dispatching to the resolver registered for mc.Scope. Unknown scopes
// (no resolver registered) and resolution failures are non-fatal — ManagedBy stays empty
// and the UI renders nothing extra. The cache lets callers dedupe lookups across many
// configs; it is keyed by (scope, scope_id) so distinct scopes never collide. Kept
// separate from resolveModelConfigScopeName (different registry, different meaning —
// "who this applies to" vs. "what manages it") so neither can affect the other.
func (h *GovernanceHandler) resolveModelConfigManagedBy(ctx context.Context, mc *configstoreTables.TableModelConfig, cache map[string]configstoreTables.SourceRef) {
	if mc == nil || mc.Scope == "" || mc.ScopeID == nil {
		return
	}
	resolver, ok := lookupManagedByResolver(mc.Scope)
	if !ok {
		return
	}
	id := *mc.ScopeID
	key := mc.Scope + "|" + id
	ref, cached := cache[key]
	if !cached {
		if resolved, found := resolver(ctx, id); found {
			ref = resolved
		}
		cache[key] = ref
	}
	mc.SourceRef = ref
}

// enrichModelConfigManagedBy populates ManagedBy for each non-global config in the slice.
func (h *GovernanceHandler) enrichModelConfigManagedBy(ctx context.Context, configs []configstoreTables.TableModelConfig) {
	cache := map[string]configstoreTables.SourceRef{}
	for i := range configs {
		h.resolveModelConfigManagedBy(ctx, &configs[i], cache)
	}
}

// enrichModelConfigScopeNames populates ScopeName for each non-global config in the slice.
// Scopes with a batch resolver are prefetched with one lookup per scope, so a page
// costs one query per scope rather than one per distinct scope target.
func (h *GovernanceHandler) enrichModelConfigScopeNames(ctx context.Context, configs []configstoreTables.TableModelConfig) {
	cache := map[string]string{}
	h.prefetchModelConfigScopeNames(ctx, configs, cache)
	for i := range configs {
		h.resolveModelConfigScopeName(ctx, &configs[i], cache)
	}
}

// prefetchModelConfigScopeNames fills cache (keyed like resolveModelConfigScopeName)
// for every scope that has a batch resolver. Ids the batch did not resolve are
// cached as "" so the per-id resolver is not retried for them, which matches the
// per-id path's own caching of a miss. A failed batch leaves the cache untouched
// and resolution falls back to the per-id resolver.
func (h *GovernanceHandler) prefetchModelConfigScopeNames(ctx context.Context, configs []configstoreTables.TableModelConfig, cache map[string]string) {
	idsByScope := map[string][]string{}
	seen := map[string]struct{}{}
	for i := range configs {
		mc := &configs[i]
		if mc.Scope == "" || mc.ScopeID == nil {
			continue
		}
		key := mc.Scope + "|" + *mc.ScopeID
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		idsByScope[mc.Scope] = append(idsByScope[mc.Scope], *mc.ScopeID)
	}
	for scope, ids := range idsByScope {
		batch, ok := lookupScopeNameBatchResolver(scope)
		if !ok {
			continue
		}
		names, ok := batch(ctx, ids)
		if !ok {
			continue
		}
		for _, id := range ids {
			cache[scope+"|"+id] = names[id]
		}
	}
}

// createModelConfig handles POST /api/governance/model-configs - Create a new model config
// rejectModelConfigSpellingCollision refuses a create or rename whose model name canonicalises
// (governance.CanonicalModelConfigName: trim, lower-case, own-provider prefix stripped) to the
// same key as another config in the same scope, scope_id and provider. The governance store
// indexes configs by that key, so two such configs would shadow each other and one set of
// limits would silently stop being enforced. excludeID is the config being renamed, so a
// re-spelling of its own name is not a collision. On rejection the 409 has been sent and true
// is returned; the caller must return immediately.
func (h *GovernanceHandler) rejectModelConfigSpellingCollision(ctx *fasthttp.RequestCtx, scope string, scopeID, provider *string, modelName, excludeID string) bool {
	all, err := h.configStore.GetModelConfigs(ctx)
	if err != nil {
		logger.Error("failed to list model configs for spelling check: %v", err)
		SendError(ctx, 500, "Failed to check existing model configs")
		return true
	}
	sameRef := func(a, b *string) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return strings.EqualFold(strings.TrimSpace(*a), strings.TrimSpace(*b))
	}
	// Compare on the key the governance store indexes by, which is catalog-aware: a
	// provider-less dated alias collapses onto its base model.
	indexKey := h.manager.ModelConfigIndexKey
	want := indexKey(modelName, provider)
	for i := range all {
		existing := &all[i]
		if existing.ID == excludeID || existing.Scope != scope || !sameRef(existing.ScopeID, scopeID) || !sameRef(existing.Provider, provider) {
			continue
		}
		if indexKey(existing.ModelName, existing.Provider) != want {
			continue
		}
		SendError(ctx, 409, fmt.Sprintf("Model config '%s' would be keyed the same as existing model config '%s' (id %s): names are compared case-insensitively with the provider prefix stripped, and a provider-less config is keyed by its base model", modelName, existing.ModelName, existing.ID))
		return true
	}
	return false
}

func (h *GovernanceHandler) createModelConfig(ctx *fasthttp.RequestCtx) {
	var req CreateModelConfigRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	var err error
	if req.RateLimit, req.RequestLimits, err = splitLegacyCreateRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// Validate required fields
	if req.ModelName == "" {
		SendError(ctx, 400, "Model name is required")
		return
	}
	// Default and validate scope. Global is the implicit default (preserves
	// pre-scope behavior). Non-global scopes require a scope_id naming the target.
	// scopeCalendarAligned is inherited from the owning VK for virtual_key scope.
	scopeCalendarAligned := false
	if req.Scope == "" {
		req.Scope = configstoreTables.ModelConfigScopeGlobal
	}
	if !configstoreTables.IsValidModelConfigScope(req.Scope) {
		SendError(ctx, 400, fmt.Sprintf("Invalid scope %q", req.Scope))
		return
	}
	if req.Scope == configstoreTables.ModelConfigScopeGlobal {
		req.ScopeID = nil // normalize: global configs must not carry a scope_id
	} else {
		if req.ScopeID == nil || *req.ScopeID == "" {
			SendError(ctx, 400, "scope_id is required when scope is not global")
			return
		}
		// For the virtual_key scope, the scope_id must reference an existing VK.
		if req.Scope == configstoreTables.ModelConfigScopeVirtualKey {
			vk, vkErr := h.configStore.GetVirtualKey(ctx, *req.ScopeID)
			if vkErr != nil {
				if errors.Is(vkErr, configstore.ErrNotFound) {
					SendError(ctx, 400, fmt.Sprintf("Virtual key '%s' not found", *req.ScopeID))
				} else {
					logger.Error("failed to verify virtual key for model config scope: %v", vkErr)
					SendError(ctx, 500, "Failed to verify virtual key")
				}
				return
			}
			// Inherit calendar alignment from the owning VK so budgets reset consistently.
			scopeCalendarAligned = vk.CalendarAligned
		}
	}
	// Check if a model config with the same identity (scope, scope_id, model_name, provider) already exists
	existing, err := h.configStore.GetModelConfig(ctx, req.Scope, req.ScopeID, req.ModelName, req.Provider)
	if err != nil && err != configstore.ErrNotFound {
		logger.Error("failed to check existing model config: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to check existing model config: %v", err))
		return
	}
	if existing != nil {
		scopeDesc := "global"
		if req.Scope != configstoreTables.ModelConfigScopeGlobal {
			scopeDesc = fmt.Sprintf("%s '%s'", req.Scope, *req.ScopeID)
		}
		if req.Provider != nil {
			SendError(ctx, 409, fmt.Sprintf("Model config for model '%s' with provider '%s' (%s) already exists", req.ModelName, *req.Provider, scopeDesc))
		} else {
			SendError(ctx, 409, fmt.Sprintf("Model config for model '%s' (%s) already exists", req.ModelName, scopeDesc))
		}
		return
	}
	if h.rejectModelConfigSpellingCollision(ctx, req.Scope, req.ScopeID, req.Provider, req.ModelName, "") {
		return
	}
	// Validate budgets if provided
	holderLevel := (&configstoreTables.TableModelConfig{ModelName: req.ModelName, Provider: req.Provider}).IsHolderLevel()
	seenDurations := make(map[string]bool, len(req.Budgets))
	for i := range req.Budgets {
		if req.Budgets[i].MaxLimit < 0 {
			SendError(ctx, 400, fmt.Sprintf("Budget max_limit cannot be negative: %.2f", req.Budgets[i].MaxLimit))
			return
		}
		if d, err := configstoreTables.ParseDuration(req.Budgets[i].ResetDuration); err != nil || d <= 0 {
			SendError(ctx, 400, fmt.Sprintf("Invalid reset duration (must be a positive duration): %s", req.Budgets[i].ResetDuration))
			return
		}
		if err := validateBudgetRequestScope(req.Budgets[i], holderLevel); err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
		key := configstoreTables.LimitPeriodKey(req.Budgets[i].ResetDuration, req.Budgets[i].Scope)
		if seenDurations[key] {
			SendError(ctx, 400, duplicateBudgetPeriodError(req.Budgets[i]).Error())
			return
		}
		seenDurations[key] = true
	}
	var mc configstoreTables.TableModelConfig
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		mc = configstoreTables.TableModelConfig{
			ID:              uuid.NewString(),
			ModelName:       req.ModelName,
			Provider:        req.Provider,
			Scope:           req.Scope,
			ScopeID:         req.ScopeID,
			CalendarAligned: scopeCalendarAligned,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}
		// Create rate limit if provided (mc references it via RateLimitID, so create first).
		if req.RateLimit != nil {
			rateLimit := configstoreTables.TableRateLimit{
				ID:                      uuid.NewString(),
				TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
				TokenResetDuration:      req.RateLimit.TokenResetDuration,
				RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
				RequestResetDuration:    req.RateLimit.RequestResetDuration,
				ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
				TokenLastReset:          time.Now(),
				RequestLastReset:        time.Now(),
			}
			if err := validateRateLimit(&rateLimit); err != nil {
				return err
			}
			if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
				return err
			}
			mc.RateLimitID = &rateLimit.ID
			mc.RateLimit = &rateLimit
		}
		// Create the model config row first so its budgets can reference it via ModelConfigID.
		if err := h.configStore.CreateModelConfig(ctx, &mc, tx); err != nil {
			return err
		}
		// Create owned budgets (a model config may carry multiple).
		for _, b := range req.Budgets {
			budget := newBudgetFromRequest(b, mc.CalendarAligned)
			budget.ModelConfigID = &mc.ID
			if err := validateBudget(&budget); err != nil {
				return err
			}
			if err := h.configStore.CreateBudget(ctx, &budget, tx); err != nil {
				return err
			}
			mc.Budgets = append(mc.Budgets, budget)
		}
		if len(req.RequestLimits) > 0 {
			if err := h.reconcileModelConfigRequestLimits(ctx, tx, &mc, req.RequestLimits, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		logger.Error("failed to create model config: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to create model config: %v", err))
		return
	}
	// Reload model config in memory
	rec := lib.RecordAuditChange(ctx, "model_config.created", "model_config", mc.ID, mc.ModelName, nil, &mc)
	preloadedMC, err := h.manager.ReloadModelConfig(ctx, mc.ID)
	if err != nil {
		logger.Error("failed to reload model config after create: %v", err)
		SendReloadFailure(ctx, "Model config created")
		return
	}
	if preloadedMC != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{preloadedMC.Budgets}, withRequestLimits(preloadedMC.RateLimit, preloadedMC.RequestLimits))
	}
	h.resolveModelConfigScopeName(ctx, preloadedMC, map[string]string{})
	h.resolveModelConfigManagedBy(ctx, preloadedMC, map[string]configstoreTables.SourceRef{})
	rec.SetAfter(preloadedMC)
	SendJSON(ctx, map[string]interface{}{
		"message":      "Model config created successfully",
		"model_config": preloadedMC,
	})
}

// updateModelConfig handles PUT /api/governance/model-configs/{mc_id} - Update a model config
func (h *GovernanceHandler) updateModelConfig(ctx *fasthttp.RequestCtx) {
	mcID := ctx.UserValue("mc_id").(string)
	var req UpdateModelConfigRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	// The operator's explicit "reset usage" choice. Carried into budget
	// reconciliation and collected there, so the in-memory store can be cleared
	// once the transaction commits.
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	mc, err := h.configStore.GetModelConfigByID(ctx, mcID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Model config not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve model config")
		return
	}
	before := lib.AuditSnapshot(mc)
	if req.RateLimit, req.RequestLimits, err = splitLegacyRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	if req.ModelName != nil || req.Provider != nil {
		nextName, nextProvider := mc.ModelName, mc.Provider
		if req.ModelName != nil {
			nextName = *req.ModelName
		}
		if req.Provider != nil {
			nextProvider = req.Provider
		}
		if h.rejectModelConfigSpellingCollision(ctx, mc.Scope, mc.ScopeID, nextProvider, nextName, mc.ID) {
			return
		}
	}
	var sharedRateLimitID string // a shared rate limit the model config moved off; see restoreSharedRateLimit
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Track rate-limit ID to delete after updating the model config (to avoid FK constraint).
		var rateLimitIDToDelete string
		var requestLimitCarry *configstoreTables.TableRateLimit

		// Update fields if provided
		if req.ModelName != nil {
			mc.ModelName = *req.ModelName
		}
		// Update provider if provided in request
		if req.Provider != nil {
			mc.Provider = req.Provider
		}
		// Handle budget updates: req.Budgets is the full desired set. A non-nil empty
		// slice removes all budgets; omitting the field leaves them unchanged. Budgets
		// are owned via ModelConfigID, so no model-config FK juggling is needed.
		if req.Budgets != nil {
			if err := h.reconcileModelConfigBudgets(ctx, tx, mc, req.Budgets, usageReset); err != nil {
				return err
			}
		} else if !mc.IsHolderLevel() {
			// Kept budgets must still suit the tier: narrowing an all-models limit to one model or
			// provider would otherwise strand an MCP budget where MCP tool executions never reach it.
			for _, b := range mc.Budgets {
				if err := validateBudgetRequestScope(CreateBudgetRequest{ResetDuration: b.ResetDuration, Scope: b.Scope}, false); err != nil {
					return err
				}
			}
		}
		// Handle rate limit updates
		if req.RateLimit != nil || req.RequestLimits != nil {
			if mc.RateLimitID != nil {
				// The token limit lands on the existing row; see updateHolderRateLimit.
				update, err := h.updateHolderRateLimit(ctx, tx, *mc.RateLimitID, req.RateLimit, false)
				if err != nil {
					return err
				}
				mc.RateLimitID, mc.RateLimit = update.rateLimitID, update.rateLimit
				rateLimitIDToDelete, requestLimitCarry, sharedRateLimitID = update.deleteID, update.carry, update.sharedID
			} else if req.RateLimit != nil && req.RateLimit.TokenMaxLimit != nil {
				// Create new rate limit
				rateLimit := configstoreTables.TableRateLimit{
					ID:                      uuid.NewString(),
					TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
					TokenResetDuration:      req.RateLimit.TokenResetDuration,
					RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
					RequestResetDuration:    req.RateLimit.RequestResetDuration,
					ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
					TokenLastReset:          time.Now(),
					RequestLastReset:        time.Now(),
				}
				if err := validateRateLimit(&rateLimit); err != nil {
					return err
				}
				if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
					return err
				}
				mc.RateLimitID = &rateLimit.ID
				mc.RateLimit = &rateLimit
			}
		}
		if req.RequestLimits != nil {
			if err := h.reconcileModelConfigRequestLimits(ctx, tx, mc, req.RequestLimits, requestLimitCarry); err != nil {
				return err
			}
		} else if !mc.IsHolderLevel() {
			// As with budgets: kept request limits must still suit a narrowed tier.
			for _, rl := range mc.RequestLimits {
				if err := validateRequestLimitScope(RequestLimitRequest{Scope: rl.Scope}, false); err != nil {
					return err
				}
			}
		}
		mc.UpdatedAt = time.Now()
		if err := h.configStore.UpdateModelConfig(ctx, mc, tx); err != nil {
			return err
		}

		// Now that the FK reference is removed, delete the orphaned rate limit.
		if rateLimitIDToDelete != "" {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, fmt.Sprintf("Failed to update model config: %v", err))
			return
		}
		logger.Error("failed to update model config: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to update model config: %v", err))
		return
	}
	// Reload model config in memory (also reloads from DB to get full relationships).
	//
	// Not swallowed on this path: the usage reset below is ordered after the reload
	// and depends on it, so continuing would clear usage against stale in-memory
	// config and still answer 200 with the pre-update model config.
	rec := lib.RecordAuditChange(ctx, "model_config.updated", "model_config", mc.ID, mc.ModelName, before, mc)
	updatedMC, err := h.manager.ReloadModelConfig(ctx, mc.ID)
	if err != nil {
		logger.Error("failed to reload model config in memory: %v", err)
		SendReloadFailure(ctx, "Model config updated")
		return
	}
	// A failed restore is answered after the follow-ups, which do not depend on the shared row.
	restoreErr := h.restoreSharedRateLimit(ctx, sharedRateLimitID)
	if restoreErr != nil {
		logger.Error("failed to reload rate limit %s the model config shared: %v", sharedRateLimitID, restoreErr)
	}
	// Clear usage in the store that enforces spend. This runs after the reload,
	// which deliberately carries each budget's cached usage forward and would
	// otherwise undo the reset. Enterprise propagates it to cluster peers.
	if len(usageReset.budgetIDs) > 0 {
		if err := h.manager.ResetBudgetUsageInMemory(ctx, BudgetUsageResetOwner{Kind: BudgetOwnerModelConfig, ID: mc.ID}, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage for Model config: %v", err)
			SendReloadFailure(ctx, "Model config updated")
			return
		}
	}
	if restoreErr != nil {
		SendReloadFailure(ctx, "Model config updated")
		return
	}
	// After the reload and its follow-ups, so the response shows the usage they left.
	if updatedMC != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{updatedMC.Budgets}, withRequestLimits(updatedMC.RateLimit, updatedMC.RequestLimits))
	}
	h.resolveModelConfigScopeName(ctx, updatedMC, map[string]string{})
	h.resolveModelConfigManagedBy(ctx, updatedMC, map[string]configstoreTables.SourceRef{})
	rec.SetAfter(updatedMC)
	SendJSON(ctx, map[string]interface{}{
		"message":      "Model config updated successfully",
		"model_config": updatedMC,
	})
}

// deleteModelConfig handles DELETE /api/governance/model-configs/{mc_id} - Delete a model config
func (h *GovernanceHandler) deleteModelConfig(ctx *fasthttp.RequestCtx) {
	mcID := ctx.UserValue("mc_id").(string)
	// Check if model config exists
	mc, err := h.configStore.GetModelConfigByID(ctx, mcID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Model config not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve model config")
		return
	}
	// Delete the model config
	if err := h.configStore.DeleteModelConfig(ctx, mcID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Model config not found")
			return
		}
		logger.Error("failed to delete model config: %v", err)
		SendError(ctx, 500, "Failed to delete model config")
		return
	}
	lib.RecordAuditChange(ctx, "model_config.deleted", "model_config", mc.ID, mc.ModelName, mc, nil)
	if err := h.manager.RemoveModelConfig(ctx, mcID); err != nil {
		logger.Error("failed to remove model config %s from memory after its delete: %v", mcID, err)
		SendReloadFailure(ctx, "Model config deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Model config deleted successfully",
	})
}

// Provider Governance Operations

// ProviderGovernanceResponse represents a provider with its governance settings
type ProviderGovernanceResponse struct {
	Provider        string                             `json:"provider"`
	Budget          *configstoreTables.TableBudget     `json:"budget,omitempty"` // deprecated: use budgets
	Budgets         []configstoreTables.TableBudget    `json:"budgets,omitempty"`
	RateLimit       *configstoreTables.TableRateLimit  `json:"rate_limit,omitempty"`
	RequestLimits   []configstoreTables.TableRateLimit `json:"request_limits,omitempty"`
	CalendarAligned bool                               `json:"calendar_aligned"`
}

// modelConfigToProviderGovernance converts a model config to a ProviderGovernanceResponse.
// Returns false if the config does not represent provider-level governance
// (i.e. not scope=global, model_name="*", with a provider set).
func modelConfigToProviderGovernance(mc *configstoreTables.TableModelConfig) (ProviderGovernanceResponse, bool) {
	if mc == nil || mc.Scope != configstoreTables.ModelConfigScopeGlobal ||
		mc.ModelName != configstoreTables.ModelConfigAllModels || mc.Provider == nil {
		return ProviderGovernanceResponse{}, false
	}
	var budget *configstoreTables.TableBudget
	if len(mc.Budgets) > 0 {
		budget = &mc.Budgets[0]
	}
	budgets := make([]configstoreTables.TableBudget, len(mc.Budgets))
	copy(budgets, mc.Budgets)
	return ProviderGovernanceResponse{
		Provider:        *mc.Provider,
		Budget:          budget,
		Budgets:         budgets,
		RateLimit:       mc.RateLimit,
		RequestLimits:   append([]configstoreTables.TableRateLimit(nil), mc.RequestLimits...),
		CalendarAligned: mc.CalendarAligned,
	}, true
}

// getProviderGovernance handles GET /api/governance/providers - returns provider-level governance,
// now backed by all-models model configs scoped per provider.
func (h *GovernanceHandler) getProviderGovernance(ctx *fasthttp.RequestCtx) {
	fromMemory := string(ctx.QueryArgs().Peek("from_memory")) == "true"
	var result []ProviderGovernanceResponse
	if fromMemory {
		data := h.manager.GetGovernanceData(ctx)
		if data == nil {
			SendError(ctx, 500, "Governance data is not available")
			return
		}
		for _, mc := range data.ModelConfigs {
			if r, ok := modelConfigToProviderGovernance(mc); ok {
				result = append(result, r)
			}
		}
	} else {
		configs, err := h.configStore.GetProviderGovernanceModelConfigs(ctx)
		if err != nil {
			logger.Error("failed to retrieve model configs: %v", err)
			SendError(ctx, 500, "Failed to retrieve providers")
			return
		}
		for i := range configs {
			if r, ok := modelConfigToProviderGovernance(&configs[i]); ok {
				result = append(result, r)
			}
		}
	}
	SendJSON(ctx, map[string]interface{}{
		"providers": result,
		"count":     len(result),
	})
}

// updateProviderGovernance handles PUT /api/governance/providers/{provider_name} - Update provider governance
func (h *GovernanceHandler) updateProviderGovernance(ctx *fasthttp.RequestCtx) {
	providerName, err := url.PathUnescape(ctx.UserValue("provider_name").(string))
	if err != nil {
		SendError(ctx, 400, "Invalid provider name encoding")
		return
	}
	var req UpdateProviderGovernanceRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}
	if req.RateLimit, req.RequestLimits, err = splitLegacyRateLimitRequest(req.RateLimit, req.RequestLimits); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// The operator's explicit "reset usage" choice. Carried into budget
	// reconciliation and collected there, so the in-memory store can be cleared
	// once the transaction commits.
	usageReset := &budgetUsageReset{requested: req.ResetBudgetUsage != nil && *req.ResetBudgetUsage}
	// See adoptCalendarAlignment: captured before the update so open windows are
	// re-anchored rather than reset when alignment is switched on.
	alignmentSwitchedOn := false
	if req.Budget != nil && req.Budgets != nil {
		SendError(ctx, 400, "only one of 'budget' or 'budgets' may be set")
		return
	}
	// Validate the provider exists.
	providers, err := h.configStore.GetProviders(ctx)
	if err != nil {
		SendError(ctx, 500, "Failed to retrieve providers")
		return
	}
	providerExists := false
	for i := range providers {
		if providers[i].Name == providerName {
			providerExists = true
			break
		}
	}
	if !providerExists {
		SendError(ctx, 404, "Provider not found")
		return
	}

	existing, err := h.configStore.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &providerName)
	if err != nil && err != configstore.ErrNotFound {
		logger.Error("failed to load provider governance: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to load provider governance: %v", err))
		return
	}
	isNew := existing == nil
	var before json.RawMessage
	if r, ok := modelConfigToProviderGovernance(existing); ok {
		before = lib.AuditSnapshot(r)
	}
	mc := configstoreTables.TableModelConfig{
		ID:        uuid.NewString(),
		ModelName: configstoreTables.ModelConfigAllModels,
		Provider:  &providerName,
		Scope:     configstoreTables.ModelConfigScopeGlobal,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if existing != nil {
		mc = *existing
	}

	// Existing single owned budget, if any (provider governance is single-budget by API).
	var existingBudget *configstoreTables.TableBudget
	if len(mc.Budgets) > 0 {
		existingBudget = &mc.Budgets[0]
	}

	deleted := false
	var sharedRateLimitID string // a shared rate limit the provider moved off; see restoreSharedRateLimit
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var rateLimitIDToDelete string
		var requestLimitCarry *configstoreTables.TableRateLimit

		// Apply CalendarAligned if provided.
		if req.CalendarAligned != nil {
			alignmentSwitchedOn = !mc.CalendarAligned && *req.CalendarAligned
			mc.CalendarAligned = *req.CalendarAligned
		}

		// Rate limit lifecycle (mc references it via RateLimitID, so resolve it before
		// persisting the model config below).
		if req.RateLimit != nil || req.RequestLimits != nil {
			if mc.RateLimitID != nil {
				// The token limit lands on the existing row; see updateHolderRateLimit.
				update, err := h.updateHolderRateLimit(ctx, tx, *mc.RateLimitID, req.RateLimit, true)
				if err != nil {
					return err
				}
				mc.RateLimitID, mc.RateLimit = update.rateLimitID, update.rateLimit
				rateLimitIDToDelete, requestLimitCarry, sharedRateLimitID = update.deleteID, update.carry, update.sharedID
			} else if req.RateLimit != nil && req.RateLimit.TokenMaxLimit != nil {
				rateLimit := configstoreTables.TableRateLimit{
					ID:                      uuid.NewString(),
					TokenMaxLimit:           req.RateLimit.TokenMaxLimit,
					TokenResetDuration:      req.RateLimit.TokenResetDuration,
					RequestMaxLimit:         req.RateLimit.RequestMaxLimit,
					RequestResetDuration:    req.RateLimit.RequestResetDuration,
					ExcludeCachedReadTokens: excludeCachedReadTokensOrDefault(req.RateLimit.ExcludeCachedReadTokens),
					TokenLastReset:          time.Now(),
					RequestLastReset:        time.Now(),
				}
				if err := validateRateLimit(&rateLimit); err != nil {
					return err
				}
				if err := h.configStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
					return err
				}
				mc.RateLimitID = &rateLimit.ID
				mc.RateLimit = &rateLimit
			}
		}

		// Determine effective budgets: budgets field takes priority; budget field is coerced
		// into a single-element slice for backward compatibility.
		effectiveBudgets := req.Budgets
		if effectiveBudgets == nil && req.Budget != nil {
			if len(mc.Budgets) > 1 {
				return &badRequestError{err: fmt.Errorf("deprecated 'budget' field cannot be used when multiple budgets already exist; use 'budgets'")}
			}
			effectiveBudgets = BudgetsFromSingleBudgetUpdate(req.Budget, existingBudget)
			if effectiveBudgets == nil && !isBudgetRemovalRequest(req.Budget) {
				return &badRequestError{err: fmt.Errorf("both max_limit and reset_duration are required when creating a new budget")}
			}
		}

		willHaveBudget := len(mc.Budgets) > 0
		if effectiveBudgets != nil {
			willHaveBudget = len(*effectiveBudgets) > 0
		}

		willHaveRequestLimits := len(mc.RequestLimits) > 0
		if req.RequestLimits != nil {
			willHaveRequestLimits = len(req.RequestLimits) > 0
		}

		hasGovernance := mc.RateLimitID != nil || willHaveBudget || willHaveRequestLimits
		switch {
		case !hasGovernance && isNew:
			// Nothing to persist (removal request on a provider with no governance).
			return nil
		case !hasGovernance && !isNew:
			// All governance removed → delete the model config and its owned budgets.
			for _, b := range mc.Budgets {
				if err := tx.Delete(&configstoreTables.TableBudget{}, "id = ?", b.ID).Error; err != nil {
					return err
				}
			}
			for _, rl := range mc.RequestLimits {
				if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rl.ID).Error; err != nil {
					return err
				}
			}
			if err := tx.Delete(&configstoreTables.TableModelConfig{}, "id = ?", mc.ID).Error; err != nil {
				return err
			}
			deleted = true
		case isNew:
			// Create the model config first so its budgets can reference it.
			if err := h.configStore.CreateModelConfig(ctx, &mc, tx); err != nil {
				return err
			}
		default:
			if err := h.configStore.UpdateModelConfig(ctx, &mc, tx); err != nil {
				return err
			}
		}

		// Budget reconciliation (mc row exists at this point for create cases).
		if !deleted && effectiveBudgets != nil {
			if err := h.reconcileModelConfigBudgets(ctx, tx, &mc, *effectiveBudgets, usageReset); err != nil {
				return err
			}
		}
		if !deleted && req.RequestLimits != nil {
			if err := h.reconcileModelConfigRequestLimits(ctx, tx, &mc, req.RequestLimits, requestLimitCarry); err != nil {
				return err
			}
		}

		// Delete orphaned rate-limit row if it was unlinked.
		if rateLimitIDToDelete != "" {
			if err := tx.Delete(&configstoreTables.TableRateLimit{}, "id = ?", rateLimitIDToDelete).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		var badReqErr *badRequestError
		if errors.As(err, &badReqErr) {
			SendError(ctx, 400, err.Error())
			return
		}
		logger.Error("failed to update provider governance: %v", err)
		SendError(ctx, 500, fmt.Sprintf("Failed to update provider governance: %v", err))
		return
	}

	// Record the change as written, then sync the in-memory governance store with it. A provider
	// left with no budget, rate limit or request limit has no stored governance, so it answers with
	// the provider alone.
	resp := ProviderGovernanceResponse{Provider: providerName}
	reloads := !deleted && (len(mc.Budgets) > 0 || mc.RateLimitID != nil || len(mc.RequestLimits) > 0)
	if reloads {
		if r, ok := modelConfigToProviderGovernance(&mc); ok {
			resp = r
		}
	}
	rec := lib.RecordAuditChange(ctx, "provider_governance.updated", "provider_governance", providerName, providerName, before, resp)
	var reloaded *configstoreTables.TableModelConfig
	if deleted {
		if err := h.manager.RemoveModelConfig(ctx, mc.ID); err != nil {
			logger.Error("failed to remove provider governance from memory: %v", err)
			SendReloadFailure(ctx, "Provider governance updated")
			return
		}
	} else if reloads {
		var err error
		reloaded, err = h.manager.ReloadModelConfig(ctx, mc.ID)
		if err != nil {
			logger.Error("failed to reload provider governance in memory: %v", err)
			SendReloadFailure(ctx, "Provider governance updated")
			return
		}
	}
	// A failed restore is answered after the follow-ups, which do not depend on the shared row.
	restoreErr := h.restoreSharedRateLimit(ctx, sharedRateLimitID)
	if restoreErr != nil {
		logger.Error("failed to reload rate limit %s the provider shared: %v", sharedRateLimitID, restoreErr)
	}
	// Clear usage in the store that enforces spend. This runs after the reload,
	// which deliberately carries each budget's cached usage forward and would
	// otherwise undo the reset. Skipped when the governance was deleted outright,
	// since there is nothing left to reset.
	if !deleted && len(usageReset.budgetIDs) > 0 {
		// Provider governance stores its budgets on a VK-agnostic model config, which
		// is also what the reload above refreshes, so the reset is addressed to that
		// model config rather than to the provider itself.
		if err := h.manager.ResetBudgetUsageInMemory(ctx, BudgetUsageResetOwner{Kind: BudgetOwnerModelConfig, ID: mc.ID}, usageReset.budgetIDs); err != nil {
			logger.Error("failed to reset in-memory budget usage for provider governance: %v", err)
			SendReloadFailure(ctx, "Provider governance updated")
			return
		}
	}
	if !deleted {
		if err := h.adoptCalendarAlignment(ctx, alignmentSwitchedOn,
			BudgetUsageResetOwner{Kind: BudgetOwnerModelConfig, ID: mc.ID}, mc.Budgets, mc.RateLimitID, mc.RequestLimits); err != nil {
			logger.Error("failed to adopt calendar alignment for provider governance: %v", err)
			SendReloadFailure(ctx, "Provider governance updated")
			return
		}
	}
	if restoreErr != nil {
		SendReloadFailure(ctx, "Provider governance updated")
		return
	}
	// After the reload and its follow-ups, so the response shows the usage they left.
	if reloaded != nil {
		h.manager.OverlayLiveUsage(ctx, [][]configstoreTables.TableBudget{reloaded.Budgets}, withRequestLimits(reloaded.RateLimit, reloaded.RequestLimits))
		if r, ok := modelConfigToProviderGovernance(reloaded); ok {
			resp = r
			rec.SetAfter(resp)
		}
	}
	SendJSON(ctx, map[string]interface{}{
		"message":  "Provider governance updated successfully",
		"provider": resp,
	})
}

// deleteProviderGovernance handles DELETE /api/governance/providers/{provider_name} - removes
// provider-level governance by deleting the all-models model config for that provider.
func (h *GovernanceHandler) deleteProviderGovernance(ctx *fasthttp.RequestCtx) {
	providerName, err := url.PathUnescape(ctx.UserValue("provider_name").(string))
	if err != nil {
		SendError(ctx, 400, "Invalid provider name encoding")
		return
	}
	mc, err := h.configStore.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &providerName)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Provider governance not found")
			return
		}
		logger.Error("failed to load provider governance: %v", err)
		SendError(ctx, 500, "Failed to delete provider governance")
		return
	}
	// DeleteModelConfig cascades to the owned budget/rate-limit rows.
	if err := h.configStore.DeleteModelConfig(ctx, mc.ID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Provider governance not found")
			return
		}
		logger.Error("failed to delete provider governance: %v", err)
		SendError(ctx, 500, "Failed to delete provider governance")
		return
	}
	var before any
	if r, ok := modelConfigToProviderGovernance(mc); ok {
		before = r
	}
	lib.RecordAuditChange(ctx, "provider_governance.deleted", "provider_governance", providerName, providerName, before, nil)
	if err := h.manager.RemoveModelConfig(ctx, mc.ID); err != nil {
		logger.Error("failed to remove provider governance from memory: %v", err)
		SendReloadFailure(ctx, "Provider governance deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Provider governance deleted successfully",
	})
}

// ---------------------------------------------------------------------------
// Pricing Override Operations
// ---------------------------------------------------------------------------

// CreatePricingOverrideRequest is the request payload for creating a governance
// pricing override.
type CreatePricingOverrideRequest struct {
	Name          string                      `json:"name"`
	ScopeKind     modelcatalog.ScopeKind      `json:"scope_kind"`
	UserID        *string                     `json:"user_id,omitempty"`
	VirtualKeyID  *string                     `json:"virtual_key_id,omitempty"`
	ProviderID    *string                     `json:"provider_id,omitempty"`
	ProviderKeyID *string                     `json:"provider_key_id,omitempty"`
	MatchType     modelcatalog.MatchType      `json:"match_type"`
	Pattern       string                      `json:"pattern"`
	RequestTypes  []schemas.RequestType       `json:"request_types,omitempty"`
	Patch         modelcatalog.PricingOptions `json:"patch,omitempty"`
}

// nullableString tracks whether a JSON string field was explicitly present in
// the request body (even as null), so the merge logic can distinguish "omitted"
// (leave existing value) from "set to null" (clear the value).
type nullableString struct {
	Value *string
	Set   bool
}

func (n *nullableString) UnmarshalJSON(b []byte) error {
	n.Set = true
	if string(b) == "null" {
		n.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	n.Value = &s
	return nil
}

// UpdatePricingOverrideRequest is the request payload for updating a governance
// pricing override. All fields except Patch are optional — omitted fields are
// merged from the existing record. Patch is always replaced in full.
type UpdatePricingOverrideRequest struct {
	Name          *string                      `json:"name,omitempty"`
	ScopeKind     *modelcatalog.ScopeKind      `json:"scope_kind,omitempty"`
	UserID        nullableString               `json:"user_id"`
	VirtualKeyID  nullableString               `json:"virtual_key_id"`
	ProviderID    nullableString               `json:"provider_id"`
	ProviderKeyID nullableString               `json:"provider_key_id"`
	MatchType     *modelcatalog.MatchType      `json:"match_type,omitempty"`
	Pattern       *string                      `json:"pattern,omitempty"`
	RequestTypes  []schemas.RequestType        `json:"request_types,omitempty"`
	Patch         *modelcatalog.PricingOptions `json:"patch,omitempty"`
}

func (h *GovernanceHandler) getPricingOverrides(ctx *fasthttp.RequestCtx) {
	// Parse filter parameters
	var scopeKind, userID, virtualKeyID, providerID, providerKeyID *string
	if v := strings.TrimSpace(string(ctx.QueryArgs().Peek("scope_kind"))); v != "" {
		scopeKind = &v
	}
	if v := strings.TrimSpace(string(ctx.QueryArgs().Peek("user_id"))); v != "" {
		userID = &v
	}
	if v := strings.TrimSpace(string(ctx.QueryArgs().Peek("virtual_key_id"))); v != "" {
		virtualKeyID = &v
	}
	if v := strings.TrimSpace(string(ctx.QueryArgs().Peek("provider_id"))); v != "" {
		providerID = &v
	}
	if v := strings.TrimSpace(string(ctx.QueryArgs().Peek("provider_key_id"))); v != "" {
		providerKeyID = &v
	}

	// Check for pagination parameters
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))

	if limitStr != "" || offsetStr != "" || search != "" {
		params := configstore.PricingOverridesQueryParams{
			Search:        search,
			ScopeKind:     scopeKind,
			UserID:        userID,
			VirtualKeyID:  virtualKeyID,
			ProviderID:    providerID,
			ProviderKeyID: providerKeyID,
		}
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil {
				SendError(ctx, 400, "Invalid limit parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid limit parameter: must be non-negative")
				return
			}
			params.Limit = n
		}
		if offsetStr != "" {
			n, err := strconv.Atoi(offsetStr)
			if err != nil {
				SendError(ctx, 400, "Invalid offset parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid offset parameter: must be non-negative")
				return
			}
			params.Offset = n
		}

		params.Limit, params.Offset = ClampPaginationParams(params.Limit, params.Offset)
		overrides, totalCount, err := h.configStore.GetPricingOverridesPaginated(ctx, params)
		if err != nil {
			logger.Error("failed to retrieve pricing overrides: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to retrieve pricing overrides")
			return
		}
		SendJSON(ctx, map[string]interface{}{
			"pricing_overrides": overrides,
			"count":             len(overrides),
			"total_count":       totalCount,
			"limit":             params.Limit,
			"offset":            params.Offset,
		})
		return
	}

	// Non-paginated path: return all matching overrides (backward compatible)
	filters := configstore.PricingOverrideFilters{
		ScopeKind:     scopeKind,
		UserID:        userID,
		VirtualKeyID:  virtualKeyID,
		ProviderID:    providerID,
		ProviderKeyID: providerKeyID,
	}
	overrides, err := h.configStore.GetPricingOverrides(ctx, filters)
	if err != nil {
		logger.Error("failed to retrieve pricing overrides: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to retrieve pricing overrides")
		return
	}

	SendJSON(ctx, map[string]interface{}{
		"pricing_overrides": overrides,
		"count":             len(overrides),
		"total_count":       len(overrides),
		"limit":             len(overrides),
		"offset":            0,
	})
}

func (h *GovernanceHandler) createPricingOverride(ctx *fasthttp.RequestCtx) {
	var req CreatePricingOverrideRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}

	name, err := normalizeAndValidatePricingOverrideName(req.Name)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	shape := modelcatalog.PricingOverride{
		ScopeKind:     req.ScopeKind,
		UserID:        req.UserID,
		VirtualKeyID:  req.VirtualKeyID,
		ProviderID:    req.ProviderID,
		ProviderKeyID: req.ProviderKeyID,
		MatchType:     req.MatchType,
		Pattern:       req.Pattern,
		RequestTypes:  req.RequestTypes,
	}
	if err := shape.IsValid(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	patchJSON, err := sonic.Marshal(req.Patch)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid patch")
		return
	}

	now := time.Now()
	override := configstoreTables.TablePricingOverride{
		ID:               uuid.NewString(),
		Name:             name,
		ScopeKind:        string(req.ScopeKind),
		UserID:           normalizeOptionalString(req.UserID),
		VirtualKeyID:     normalizeOptionalString(req.VirtualKeyID),
		ProviderID:       normalizeOptionalString(req.ProviderID),
		ProviderKeyID:    normalizeOptionalString(req.ProviderKeyID),
		MatchType:        string(req.MatchType),
		Pattern:          strings.TrimSpace(req.Pattern),
		RequestTypes:     req.RequestTypes,
		PricingPatchJSON: string(patchJSON),
		ConfigHash:       "",
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	if err := h.configStore.CreatePricingOverride(ctx, &override); err != nil {
		logger.Error("failed to create pricing override: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to create pricing override")
		return
	}
	lib.RecordAuditChange(ctx, "pricing_override.created", "pricing_override", override.ID, override.Name, nil, override)

	if err := h.manager.UpsertPricingOverride(ctx, &override); err != nil {
		logger.Error("failed to reload pricing override %s: %v", override.ID, err)
		SendReloadFailure(ctx, "Pricing override saved")
		return
	}
	SendJSONWithStatus(ctx, map[string]interface{}{
		"message":          "Pricing override created successfully",
		"pricing_override": override,
	}, fasthttp.StatusCreated)
}

func (h *GovernanceHandler) updatePricingOverride(ctx *fasthttp.RequestCtx) {
	id := ctx.UserValue("id").(string)

	var req UpdatePricingOverrideRequest
	if err := json.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}

	existing, err := h.configStore.GetPricingOverrideByID(ctx, id)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Pricing override not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to retrieve pricing override: %v", err))
		return
	}

	// Merge request fields onto the existing record; omitted fields keep their current values.
	merged := modelcatalog.PricingOverride{
		ScopeKind:     modelcatalog.ScopeKind(existing.ScopeKind),
		UserID:        existing.UserID,
		VirtualKeyID:  existing.VirtualKeyID,
		ProviderID:    existing.ProviderID,
		ProviderKeyID: existing.ProviderKeyID,
		MatchType:     modelcatalog.MatchType(existing.MatchType),
		Pattern:       existing.Pattern,
		RequestTypes:  existing.RequestTypes,
	}
	if req.ScopeKind != nil {
		merged.ScopeKind = *req.ScopeKind
		// Changing scope_kind resets all scope IDs; only what the request
		// explicitly provides will be kept.
		merged.UserID = nil
		merged.VirtualKeyID = nil
		merged.ProviderID = nil
		merged.ProviderKeyID = nil
	}
	if req.UserID.Set {
		merged.UserID = req.UserID.Value
	}
	if req.VirtualKeyID.Set {
		merged.VirtualKeyID = req.VirtualKeyID.Value
	}
	if req.ProviderID.Set {
		merged.ProviderID = req.ProviderID.Value
	}
	if req.ProviderKeyID.Set {
		merged.ProviderKeyID = req.ProviderKeyID.Value
	}
	if req.MatchType != nil {
		merged.MatchType = *req.MatchType
	}
	if req.Pattern != nil {
		merged.Pattern = *req.Pattern
	}
	if req.RequestTypes != nil {
		merged.RequestTypes = req.RequestTypes
	}

	if err := merged.IsValid(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Resolve name: use provided value or fall back to existing.
	nameStr := existing.Name
	if req.Name != nil {
		nameStr, err = normalizeAndValidatePricingOverrideName(*req.Name)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}

	// Patch JSON: always replace in full with whatever is provided (or keep existing if omitted).
	pricingPatchJSON := existing.PricingPatchJSON
	if req.Patch != nil {
		b, err := sonic.Marshal(req.Patch)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid patch")
			return
		}
		pricingPatchJSON = string(b)
	}

	override := configstoreTables.TablePricingOverride{
		ID:               id,
		Name:             nameStr,
		ScopeKind:        string(merged.ScopeKind),
		UserID:           normalizeOptionalString(merged.UserID),
		VirtualKeyID:     normalizeOptionalString(merged.VirtualKeyID),
		ProviderID:       normalizeOptionalString(merged.ProviderID),
		ProviderKeyID:    normalizeOptionalString(merged.ProviderKeyID),
		MatchType:        string(merged.MatchType),
		Pattern:          strings.TrimSpace(merged.Pattern),
		RequestTypes:     merged.RequestTypes,
		PricingPatchJSON: pricingPatchJSON,
		ConfigHash:       existing.ConfigHash,
		CreatedAt:        existing.CreatedAt,
		UpdatedAt:        time.Now(),
	}

	if err := h.configStore.UpdatePricingOverride(ctx, &override); err != nil {
		logger.Error("failed to update pricing override: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to update pricing override")
		return
	}
	lib.RecordAuditChange(ctx, "pricing_override.updated", "pricing_override", override.ID, override.Name, existing, override)

	if err := h.manager.UpsertPricingOverride(ctx, &override); err != nil {
		logger.Error("failed to reload pricing override %s: %v", override.ID, err)
		SendReloadFailure(ctx, "Pricing override saved")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message":          "Pricing override updated successfully",
		"pricing_override": override,
	})
}

// deletePricingOverride handles DELETE /api/governance/pricing-overrides/{id}: it deletes the
// override, then drops it from memory.
func (h *GovernanceHandler) deletePricingOverride(ctx *fasthttp.RequestCtx) {
	id := ctx.UserValue("id").(string)
	existing, _ := h.configStore.GetPricingOverrideByID(ctx, id)
	if err := h.configStore.DeletePricingOverride(ctx, id); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Pricing override not found")
			return
		}
		logger.Error("failed to delete pricing override: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete pricing override")
		return
	}
	targetName := id
	var before any
	if existing != nil {
		targetName = existing.Name
		before = existing
	}
	lib.RecordAuditChange(ctx, "pricing_override.deleted", "pricing_override", id, targetName, before, nil)
	if err := h.manager.DeletePricingOverride(ctx, id); err != nil {
		logger.Error("failed to delete pricing override %s from memory after its delete: %v", id, err)
		SendReloadFailure(ctx, "Pricing override deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Pricing override deleted successfully",
	})
}

func normalizeAndValidatePricingOverrideName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("name is required")
	}
	return trimmed, nil
}

func normalizeOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// quotaModelUsage is one entry in the quota endpoint's per-model breakdown: the budgets,
// token rate limit and request limits (with their current usage) for a specific model
// governed under this VK. Mirrors how provider_configs surface per-provider governance.
type quotaModelUsage struct {
	ModelName     string                             `json:"model_name"`
	Provider      *string                            `json:"provider,omitempty"` // nil means all providers
	Budgets       []configstoreTables.TableBudget    `json:"budgets,omitempty"`
	RateLimit     *configstoreTables.TableRateLimit  `json:"rate_limit,omitempty"`
	RequestLimits []configstoreTables.TableRateLimit `json:"request_limits,omitempty"`
}

// collectVKModelUsage loads the VK-scoped model configs for vk in a single query, then
// (1) reverse-maps the wildcard ("*") configs onto the VK and its provider configs — the
// same hydration hydrateVKGovernance performs — and (2) returns a per-model usage list
// built from the specific-model configs. Surfacing only VK-scoped governance keeps this
// self-service endpoint reporting the key's own usage (global/shared per-model limits are
// intentionally not exposed here). Returns an error on load failure so the endpoint fails
// closed (500) rather than silently returning empty governance — an empty result here is
// indistinguishable from a key that legitimately has no model configs.
func (h *GovernanceHandler) collectVKModelUsage(ctx context.Context, vk *configstoreTables.TableVirtualKey) ([]quotaModelUsage, error) {
	mcs, err := h.configStore.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vk.ID})
	if err != nil {
		logger.Error("failed to load model configs for VK quota: %v", err)
		return nil, err
	}

	ptrs := make([]*configstoreTables.TableModelConfig, len(mcs))
	for i := range mcs {
		ptrs[i] = &mcs[i]
	}
	applyVKGovernanceFromModelConfigs(vk, buildVKModelConfigIndex(ptrs), buildVKModelBudgetsIndex(ptrs))

	models := make([]quotaModelUsage, 0)
	for i := range mcs {
		mc := &mcs[i]
		if mc.ModelName == configstoreTables.ModelConfigAllModels {
			continue // wildcard configs are the VK-/provider-level governance handled above
		}
		models = append(models, quotaModelUsage{
			ModelName:     mc.ModelName,
			Provider:      mc.Provider,
			Budgets:       mc.Budgets,
			RateLimit:     mc.RateLimit,
			RequestLimits: mc.RequestLimits,
		})
	}
	return models, nil
}

// quotaModelSpend is one model's actual usage drawn from request logs (independent of
// whether any governance config exists for that model) within a budget's current cycle.
type quotaModelSpend struct {
	Model         string  `json:"model"`
	Provider      string  `json:"provider,omitempty"`
	TotalRequests int64   `json:"total_requests"`
	TotalTokens   int64   `json:"total_tokens"`
	TotalCost     float64 `json:"total_cost"`
	// Per-category cost split; sums to TotalCost. AdditionalCost holds internal
	// sidecar costs with no input/output token category (guardrail, MCP).
	InputCost      float64 `json:"input_cost"`
	OutputCost     float64 `json:"output_cost"`
	AdditionalCost float64 `json:"additional_cost"`
}

// quotaBudget is a VK budget plus the actual per-model spend (from request logs) accumulated
// in its current cycle [last_reset, now]. The TableBudget is embedded so the budget's own
// fields (id, max_limit, reset_duration, last_reset, current_usage, …) render flat alongside
// the breakdown — no field is duplicated. The per-model totals reconcile with current_usage
// (both measured since last_reset). models is empty when logging is disabled.
type quotaBudget struct {
	configstoreTables.TableBudget
	// Identifies what governs this budget (e.g. an access profile), when the caller
	// supplied one. Empty for a VK's own budget rows.
	configstoreTables.SourceRef
	Models []quotaModelSpend `json:"per_model_usage"`
}

// buildBudgetsWithUsage wraps each budget with its per-model actual usage, queried from
// request logs over that budget's current cycle
func (h *GovernanceHandler) buildBudgetsWithUsage(ctx context.Context, vkID, usageUserID string, budgets []SourcedBudget, now time.Time) ([]quotaBudget, error) {
	out := make([]quotaBudget, 0, len(budgets))
	for i := range budgets {
		b := &budgets[i].TableBudget
		entry := quotaBudget{TableBudget: *b, SourceRef: budgets[i].SourceRef, Models: []quotaModelSpend{}}
		if h.logManager != nil {
			start := b.LastReset
			if b.CreatedAt.After(start) {
				start = b.CreatedAt
			}
			filters := &logstore.SearchFilters{
				StartTime: &start,
				EndTime:   &now,
			}
			if usageUserID != "" {
				filters.UserIDs = []string{usageUserID}
			} else {
				filters.VirtualKeyIDs = []string{vkID}
			}
			ranking, err := h.logManager.GetModelRankings(ctx, filters)
			if err != nil {
				logger.Error("failed to load per-model usage for VK quota (budget %s): %v", b.ID, err)
				return nil, err
			}
			if ranking != nil {
				for _, r := range ranking.Rankings {
					entry.Models = append(entry.Models, quotaModelSpend{
						Model:          r.Model,
						Provider:       r.Provider,
						TotalRequests:  r.TotalRequests,
						TotalTokens:    r.TotalTokens,
						TotalCost:      r.TotalCost,
						InputCost:      r.InputCost,
						OutputCost:     r.OutputCost,
						AdditionalCost: r.AdditionalCost,
					})
				}
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// getVirtualKeyQuota handles GET /api/governance/virtual-keys/quota
// This is a self-service endpoint — no admin auth required. The VK value in the header is the credential.
func (h *GovernanceHandler) getVirtualKeyQuota(ctx *fasthttp.RequestCtx) {
	// Extract virtual key using the same logic as the inference path (lib/ctx.go):
	// x-bf-vk accepts any value; other headers require the sk-bf- prefix.
	var vkValue string
	if v := string(ctx.Request.Header.Peek("x-bf-vk")); v != "" {
		vkValue = v
	} else if v := governance.ParseVirtualKeyFromFastHTTPRequest(ctx); v != nil {
		vkValue = *v
	}
	if vkValue == "" {
		SendError(ctx, 401, "Missing virtual key. Provide it via x-bf-vk header, Authorization Bearer, x-api-key, x-goog-api-key, or api-key header.")
		return
	}

	vk, err := h.configStore.GetVirtualKeyQuotaByValue(ctx, vkValue)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 401, "Virtual key not found")
			return
		}
		SendError(ctx, 500, "Failed to retrieve virtual key")
		return
	}

	// An expired key is spent: it cannot make requests, so it has no business
	// reading its own governance data either. Matches the inference path's
	// expiry rejection (resolver.go). Inactive keys are deliberately still
	// served - the response carries is_active so a dashboard can explain that
	// state, and reactivation is a live option.
	if vk.IsExpiredAt(time.Now().UTC()) {
		SendError(ctx, 403, "Virtual key has expired")
		return
	}

	// collectVKModelUsage hydrates the wildcard VK/provider governance (in place) and
	// returns the configured per-model limits — both from a single VK-scoped model-config load.
	// Fail closed: a load error must not degrade to empty governance (it would leave vk.Budgets
	// un-hydrated and report "budgets": [], silently hiding configured limits).
	models, err := h.collectVKModelUsage(ctx, vk)
	if err != nil {
		SendError(ctx, 500, "Failed to load model configurations")
		return
	}

	budgetRows := make([]SourcedBudget, len(vk.Budgets))
	for i := range vk.Budgets {
		budgetRows[i] = SourcedBudget{TableBudget: vk.Budgets[i]}
	}
	// rate_limit carries the key's token limit only; its request limits are separate rules, so
	// rate_limits lists both and request_limits lists the rules on their own.
	rateLimit := vk.RateLimit
	rateLimits := make([]SourcedRateLimit, 0, 1+len(vk.RequestLimits))
	if vk.RateLimit != nil {
		rateLimits = append(rateLimits, SourcedRateLimit{TableRateLimit: *vk.RateLimit})
	}
	for _, rule := range vk.RequestLimits {
		rateLimits = append(rateLimits, SourcedRateLimit{TableRateLimit: rule})
	}
	requestLimits := vk.RequestLimits
	if requestLimits == nil {
		requestLimits = []configstoreTables.TableRateLimit{}
	}
	usageUserID := ""
	if resolve := h.externalQuotaBudgetResolver; resolve != nil {
		ext, err := resolve(ctx, vk)
		if err != nil {
			SendError(ctx, 500, "Failed to load access-profile usage")
			return
		}
		if ext != nil {
			// AP-managed VK: surface the AP's governance verbatim in place of the VK's own
			// untracked mirror rows, request limits included. Empty budgets / nil rate limit
			// mean the AP has none.
			budgetRows = ext.Budgets
			rateLimit = ext.RateLimit
			rateLimits = ext.RateLimits
			if rateLimits == nil {
				rateLimits = []SourcedRateLimit{}
			}
			requestLimits = ext.RequestLimits
			if requestLimits == nil {
				requestLimits = []configstoreTables.TableRateLimit{}
			}
			usageUserID = ext.UsageUserID
		}
	}

	// Each budget carries its actual per-model spend (from request logs) for the current
	// cycle. Must run after collectVKModelUsage, which hydrates vk.Budgets.
	budgets, err := h.buildBudgetsWithUsage(ctx, vk.ID, usageUserID, budgetRows, time.Now())
	if err != nil {
		SendError(ctx, 500, "Failed to load per-model usage")
		return
	}

	SendJSON(ctx, map[string]interface{}{
		"virtual_key_name": vk.Name,
		"is_active":        vk.IsActiveValue(),
		"budgets":          budgets,
		"rate_limit":       rateLimit,
		"rate_limits":      rateLimits,
		"request_limits":   requestLimits,
		"provider_configs": vk.ProviderConfigs,
		"model_configs":    models,
	})
}
