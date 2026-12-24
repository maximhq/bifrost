package configstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash"
	"slices"
	"strconv"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// ModelRouterRouting decides which requests a model router takes, and what
// the walk does once it has.
//
// Routers are walked in scope order (virtual key, user, team, customer,
// global) and by priority within a scope. An
// enabled router whose condition holds takes the request: a conditional
// router applies one of its targets, and a classifier router classifies the
// request and applies its target for that tier. A router that applies a
// target ends the walk, unless Chain is set, which walks the routers again
// from the top on the request as the router left it. A conditional router
// that applies none passes the request to the next router. A classifier
// router that applies none, because it produced no tier or has no target for
// it, ends the walk with the request unchanged, unless EmptyTarget is
// "next_router", which passes the request on instead. A routing that does not
// say keeps the request's model, as every router did before the setting
// existed.
//
// A router's routing is saved on its own, by SetModelRouterRouting, so saving
// its classifier never changes which requests reach it. The store does not
// compile CelExpression: callers check it with the routing plugin's rules
// package first.
type ModelRouterRouting struct {
	Enabled       bool           `json:"enabled"`
	Scope         string         `json:"scope"`                    // "global" | "team" | "customer" | "virtual_key" | "user"
	ScopeID       *string        `json:"scope_id,omitempty"`       // nil for global, otherwise the entity's id
	CelExpression string         `json:"cel_expression,omitempty"` // narrows the requests in scope; empty takes all; may not use complexity_tier
	Query         map[string]any `json:"query,omitempty"`          // the dashboard's condition builder state; never evaluated
	Priority      int            `json:"priority"`                 // lower is tried first within a scope
	Chain         bool           `json:"chain,omitempty"`          // walk the routers again after this one applies a target
	EmptyTarget   string         `json:"empty_target,omitempty"`   // classifier routers: "next_router" passes on a request with no target; empty is "original_model"
	// TargetSelection narrows the targets the router may choose from, in order, before it picks one by weight
	// (see NormalizeModelRouterTargetSelection); empty picks by weight alone.
	TargetSelection []string `json:"target_selection,omitempty"`
	// PriorityUnset marks routing a create names no priority for: the router goes after every
	// router in its scope (see CreateModelRouter). It is never stored or sent.
	PriorityUnset bool `json:"-"`
}

// ErrModelRouterPriorityTaken is returned when another router in the same
// scope and scope ID already has the priority. It wraps ErrAlreadyExists.
var ErrModelRouterPriorityTaken = fmt.Errorf("%w", ErrAlreadyExists)

// validModelRouterScopes are the scopes a router can take.
var validModelRouterScopes = map[string]bool{
	"global":      true,
	"team":        true,
	"customer":    true,
	"virtual_key": true,
	"user":        true,
}

// ValidateModelRouterRouting checks a router's routing on its own and
// normalizes it in place: an empty scope is global, a global scope drops its
// scope ID, the scope ID and condition are trimmed, and EmptyTarget is read as
// normalizeModelRouterEmptyTarget reads it. Whether the scope's entity exists,
// and whether the condition compiles, are the caller's checks.
func ValidateModelRouterRouting(routing *ModelRouterRouting) error {
	if routing == nil {
		return fmt.Errorf("model router routing is nil")
	}
	routing.Scope = strings.TrimSpace(routing.Scope)
	routing.CelExpression = strings.TrimSpace(routing.CelExpression)
	emptyTarget, err := normalizeModelRouterEmptyTarget(routing.EmptyTarget)
	if err != nil {
		return err
	}
	routing.EmptyTarget = emptyTarget
	selection, err := NormalizeModelRouterTargetSelection(routing.TargetSelection)
	if err != nil {
		return err
	}
	routing.TargetSelection = selection
	if routing.Scope == "" {
		routing.Scope = "global"
	}
	if !validModelRouterScopes[routing.Scope] {
		return fmt.Errorf("invalid scope %q: must be one of: global, team, customer, virtual_key, user", routing.Scope)
	}
	if routing.Scope == "global" {
		routing.ScopeID = nil
	} else {
		if routing.ScopeID == nil || strings.TrimSpace(*routing.ScopeID) == "" {
			return fmt.Errorf("scope_id is required when scope is not global")
		}
		routing.ScopeID = bifrost.Ptr(strings.TrimSpace(*routing.ScopeID))
	}
	if routing.Priority < 0 {
		return fmt.Errorf("priority must be 0 or greater, got %d", routing.Priority)
	}
	return nil
}

// normalizeModelRouterEmptyTarget reads an empty_target value in any letter
// case. Keeping the request's model is what a routing that names no value
// means, and what every router did before the setting existed, so
// "original_model" is stored and returned as the empty value: a router that keeps
// its requests reads the same whether or not it was saved with the setting.
func normalizeModelRouterEmptyTarget(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", tables.ModelRouterEmptyTargetOriginalModel:
		return "", nil
	case tables.ModelRouterEmptyTargetNextRouter:
		return tables.ModelRouterEmptyTargetNextRouter, nil
	}
	return "", fmt.Errorf("invalid empty_target %q: must be one of: next_router, original_model", value)
}

// NormalizeModelRouterTargetSelection reads a router's target preferences in
// any letter case and checks them: each must be one this version applies
// (tables.ModelRouterTargetSelectionInboundModel), and none may repeat. The
// order is kept, since the preferences apply in it. An empty list is nil:
// the router picks a target by weight alone, as every router did before the
// setting existed.
func NormalizeModelRouterTargetSelection(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		v := strings.ToLower(strings.TrimSpace(value))
		switch v {
		case tables.ModelRouterTargetSelectionInboundModel:
		default:
			return nil, fmt.Errorf("invalid target_selection value %q: must be one of: %s", value, tables.ModelRouterTargetSelectionInboundModel)
		}
		if slices.Contains(out, v) {
			return nil, fmt.Errorf("target_selection lists %q more than once", v)
		}
		out = append(out, v)
	}
	return out, nil
}

// writeModelRouterRoutingHash writes a router's routing into its config.json
// hash. The condition builder state is left out: it is the dashboard's, and
// never evaluated. Chain and EmptyTarget are written only when they differ
// from what a routing without them means, so the hash of an entry written
// before they existed is unchanged; so is TargetSelection, written only when it
// lists a preference.
func writeModelRouterRoutingHash(h hash.Hash, routing ModelRouterRouting) {
	writeHashField(h, "routing.enabled", strconv.FormatBool(routing.Enabled))
	writeHashField(h, "routing.scope", routing.Scope)
	writeHashField(h, "routing.scope_id", derefStr(routing.ScopeID))
	writeHashField(h, "routing.cel_expression", routing.CelExpression)
	writeHashField(h, "routing.priority", strconv.Itoa(routing.Priority))
	if routing.Chain {
		writeHashField(h, "routing.chain", "true")
	}
	if routing.EmptyTarget == tables.ModelRouterEmptyTargetNextRouter {
		writeHashField(h, "routing.empty_target", routing.EmptyTarget)
	}
	if len(routing.TargetSelection) > 0 {
		writeHashField(h, "routing.target_selection", strings.Join(routing.TargetSelection, ","))
	}
}

// modelRouterRoutingColumns are the columns a routing write selects by name:
// gorm's Updates skips zero values, and false, global and priority 0 are real
// settings.
var modelRouterRoutingColumns = []string{"enabled", "scope", "scope_id", "cel_expression", "query", "priority", "chain_router", "empty_target", "target_selection", "updated_at"}

// setModelRouterRoutingColumns lays routing out on a router's row.
func setModelRouterRoutingColumns(row *tables.TableModelRouter, routing ModelRouterRouting) error {
	row.Enabled = routing.Enabled
	row.Scope = routing.Scope
	row.ScopeID = routing.ScopeID
	row.CelExpression = routing.CelExpression
	row.Query = nil
	if routing.Query != nil {
		data, err := json.Marshal(routing.Query)
		if err != nil {
			return fmt.Errorf("encode routing condition builder state: %w", err)
		}
		row.Query = bifrost.Ptr(string(data))
	}
	row.Priority = routing.Priority
	row.ChainRouter = routing.Chain
	row.EmptyTarget = routing.EmptyTarget
	if row.EmptyTarget == tables.ModelRouterEmptyTargetOriginalModel {
		row.EmptyTarget = ""
	}
	row.TargetSelection = strings.Join(routing.TargetSelection, ",")
	return nil
}

// modelRouterRoutingFromRow reads a router's routing back from its row. The
// condition builder state is the dashboard's, so a value this version cannot
// decode reads as none rather than making the router unreadable.
func modelRouterRoutingFromRow(row *tables.TableModelRouter) *ModelRouterRouting {
	routing := &ModelRouterRouting{
		Enabled:       row.Enabled,
		Scope:         row.Scope,
		ScopeID:       row.ScopeID,
		CelExpression: row.CelExpression,
		Priority:      row.Priority,
		Chain:         row.ChainRouter,
		EmptyTarget:   row.EmptyTarget,
	}
	if strings.TrimSpace(row.TargetSelection) != "" {
		routing.TargetSelection = strings.Split(row.TargetSelection, ",")
	}
	if routing.Scope == "" {
		routing.Scope = "global"
	}
	if row.Query != nil && strings.TrimSpace(*row.Query) != "" {
		var query map[string]any
		if err := json.Unmarshal([]byte(*row.Query), &query); err == nil {
			routing.Query = query
		}
	}
	return routing
}

// checkModelRouterPriority checks, inside the write's transaction, that no
// other router in the routing's scope and scope ID has its priority.
func checkModelRouterPriority(ctx context.Context, txDB *gorm.DB, routerID string, routing ModelRouterRouting) error {
	query := txDB.WithContext(ctx).Model(&tables.TableModelRouter{}).
		Where("scope = ? AND priority = ? AND id <> ?", routing.Scope, routing.Priority, routerID)
	if routing.ScopeID != nil {
		query = query.Where("scope_id = ?", *routing.ScopeID)
	} else {
		query = query.Where("scope_id IS NULL")
	}
	var taken int64
	if err := query.Count(&taken).Error; err != nil {
		return err
	}
	if taken == 0 {
		return nil
	}
	return checkModelRouterPriorityError(routing)
}

// checkModelRouterPriorityError is the error for a priority another router in
// the routing's scope already holds.
func checkModelRouterPriorityError(routing ModelRouterRouting) error {
	if routing.ScopeID != nil {
		return fmt.Errorf("model router with priority %d %w for scope '%s' with scope ID '%s'", routing.Priority, ErrModelRouterPriorityTaken, routing.Scope, *routing.ScopeID)
	}
	return fmt.Errorf("model router with priority %d %w for scope '%s'", routing.Priority, ErrModelRouterPriorityTaken, routing.Scope)
}

// defaultModelRouterRouting is the routing a router gets when it is created
// without any: global, and after every other global router, so it is never
// put ahead of a router already serving. A conditional router is on; a
// classifier router is off until it is turned on, since it would classify
// every request in its scope.
func defaultModelRouterRouting(ctx context.Context, txDB *gorm.DB, mode string) (ModelRouterRouting, error) {
	priority, err := nextModelRouterPriority(ctx, txDB, "global", nil)
	if err != nil {
		return ModelRouterRouting{}, err
	}
	return ModelRouterRouting{Enabled: tables.NormalizeModelRouterMode(mode) == tables.ModelRouterModeConditional, Scope: "global", Priority: priority}, nil
}

// nextModelRouterPriority is the priority after every router in a scope: one past the largest,
// or 0 for a scope with no router.
func nextModelRouterPriority(ctx context.Context, txDB *gorm.DB, scope string, scopeID *string) (int, error) {
	query := txDB.WithContext(ctx).Model(&tables.TableModelRouter{}).Where("scope = ?", scope)
	if scopeID != nil {
		query = query.Where("scope_id = ?", *scopeID)
	} else {
		query = query.Where("scope_id IS NULL")
	}
	var last sql.NullInt64
	if err := query.Select("MAX(priority)").Row().Scan(&last); err != nil {
		return 0, err
	}
	if !last.Valid {
		return 0, nil
	}
	return int(last.Int64) + 1, nil
}

// ModelRouterRoutingChange is one router's new routing in a
// SetModelRouterRoutings batch.
type ModelRouterRoutingChange struct {
	RouterID string
	Routing  ModelRouterRouting
}

// SetModelRouterRoutings replaces the routing of several saved routers in one
// transaction: each routing is validated, the rows are written without the one-at-a-time priority check,
// and the check runs once on the final state of every scope the batch writes
// to, so routers can swap priorities. A duplicate in that final state is
// ErrModelRouterPriorityTaken and a router that does not exist ErrNotFound;
// either way nothing is written.
func (s *RDBConfigStore) SetModelRouterRoutings(ctx context.Context, changes []ModelRouterRoutingChange, tx ...*gorm.DB) error {
	if len(changes) == 0 {
		return nil
	}
	for i := range changes {
		changes[i].RouterID = strings.TrimSpace(changes[i].RouterID)
		if err := ValidateModelRouterRouting(&changes[i].Routing); err != nil {
			return fmt.Errorf("model router %q: %w", changes[i].RouterID, err)
		}
	}
	return s.inModelRouterTx(ctx, tx, func(txDB *gorm.DB) error {
		scopes := make(map[string]ModelRouterRouting, len(changes))
		for _, change := range changes {
			row, err := s.lockModelRouterRow(ctx, txDB, change.RouterID)
			if err != nil {
				return err
			}
			if row == nil {
				return fmt.Errorf("model router %q: %w", change.RouterID, ErrNotFound)
			}
			if err := setModelRouterRoutingColumns(row, change.Routing); err != nil {
				return err
			}
			if err := txDB.WithContext(ctx).Model(row).
				Select(modelRouterRoutingColumns).
				Updates(row).Error; err != nil {
				return err
			}
			scopeID := ""
			if change.Routing.ScopeID != nil {
				scopeID = *change.Routing.ScopeID
			}
			scopes[change.Routing.Scope+"\x00"+scopeID] = change.Routing
		}
		for _, routing := range scopes {
			query := txDB.WithContext(ctx).Model(&tables.TableModelRouter{}).Where("scope = ?", routing.Scope)
			if routing.ScopeID != nil {
				query = query.Where("scope_id = ?", *routing.ScopeID)
			} else {
				query = query.Where("scope_id IS NULL")
			}
			var duplicates []int
			if err := query.Group("priority").Having("COUNT(*) > 1").Pluck("priority", &duplicates).Error; err != nil {
				return err
			}
			if len(duplicates) > 0 {
				taken := routing
				taken.Priority = duplicates[0]
				return checkModelRouterPriorityError(taken)
			}
		}
		return nil
	})
}

// SetModelRouterRouting replaces which requests a saved router takes. It
// validates the routing (see ValidateModelRouterRouting) and refuses a
// priority another router in the same scope holds with
// ErrModelRouterPriorityTaken; ErrNotFound when the router does not exist.
// It leaves the router's classifier and targets as they are.
func (s *RDBConfigStore) SetModelRouterRouting(ctx context.Context, routerID string, routing ModelRouterRouting, tx ...*gorm.DB) error {
	routerID = strings.TrimSpace(routerID)
	if err := ValidateModelRouterRouting(&routing); err != nil {
		return err
	}
	return s.inModelRouterTx(ctx, tx, func(txDB *gorm.DB) error {
		row, err := s.lockModelRouterRow(ctx, txDB, routerID)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		if err := checkModelRouterPriority(ctx, txDB, routerID, routing); err != nil {
			return err
		}
		if err := setModelRouterRoutingColumns(row, routing); err != nil {
			return err
		}
		return txDB.WithContext(ctx).Model(row).
			Select(modelRouterRoutingColumns).
			Updates(row).Error
	})
}
