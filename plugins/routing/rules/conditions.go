package rules

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/routing"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
)

// DefaultChainMaxDepth is the default maximum depth for chained model router evaluation.
const DefaultChainMaxDepth = 10

// ScopeLevel represents a level in the scope precedence hierarchy
type ScopeLevel struct {
	ScopeName string // "virtual_key", "user", an entity type such as "team" or "customer", or "global"
	ScopeID   string // empty string for global scope
}

// GovernanceScope is who a request is governed as: the identifiers the access it carries was resolved
// under, stamped on the context at that moment. Rules match on them as scopes and read them as variables.
//
// Identifiers rather than the credential row they came from. A rule asks which key, team or customer a
// request belongs to, never anything else about them, and a request granted access by something other
// than a key has those answers too, which a credential row could not have supplied.
//
// An empty field means the request has no such scope, which is what a rule scoped to one must not match.
type GovernanceScope struct {
	VirtualKeyID   string
	VirtualKeyName string
	UserID         string
	TeamID         string
	TeamName       string
	TeamIDs        []string // every team the request is attributed to; TeamID is the primary one
	CustomerID     string
	CustomerName   string
	CustomerIDs    []string // every customer the request is attributed to; CustomerID is the primary one
	// Entities is every organization record the request belongs to, of any type, as
	// "<entity_type>:<id>"; EntityNames is the same records as "<entity_type>:<name>".
	Entities    []string
	EntityNames []string
	// EntityTypeDepth reports how far an entity type sits from people (1 holds people directly), so
	// routers scoped to records are tried most specific first. Nil, or false for a type, puts team at
	// 1, customer at 2 and any other type after every typed level, in the order they were stamped.
	EntityTypeDepth func(entityType string) (int, bool)
}

// EvaluationContext holds all data a model router condition is evaluated on.
type EvaluationContext struct {
	Scope                    GovernanceScope                      // who the request is governed as
	Provider                 schemas.ModelProvider                // Current provider
	Model                    string                               // Current model
	RequestType              string                               // Request type (e.g., "chat_completion", "embedding"); streaming requests carry a distinct "_stream" suffix (e.g., "chat_completion_stream")
	Fallbacks                []configstoreTables.RoutingFallback  // Fallback chain, each optionally pinning a provider key
	Headers                  map[string]string                    // Request headers for dynamic routing
	QueryParams              map[string]string                    // Query parameters for dynamic routing
	BudgetAndRateLimitStatus *governance.BudgetAndRateLimitStatus // Budget and rate limit status by provider/model
	ComputeComplexity        func() *complexity.ComplexityResult  // Lazy complexity computation; called at most once when a rule references "complexity_tier"
}

// GovernanceStore is the slice of governance state router conditions read: the virtual key
// behind the request (for the scope chain and the vk/team/customer CEL variables) and the
// live budget/rate-limit usage that budget_used, tokens_used and request expose.
//
// It is required. Rules can address budgets, rate limits and the virtual key hierarchy, so
// evaluating them against a missing governance store would silently answer those variables
// with zero values instead of real usage.
type GovernanceStore interface {
	GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *governance.BudgetAndRateLimitStatus
}

// buildScopeChain orders the scopes a request matches routers at, most specific first:
// VirtualKey > User > organization records > Global. First match within an iteration wins.
//
// Every organization record the request belongs to is its own level, team and customer records
// included, so a member of two teams matches the first team's routers and then the second's. Records
// are ordered by how far their type sits from people (team 1, customer 2 by default), then by the
// order their type first arrives, then by the order the records arrive. The scalar team and customer
// (the key owner's, or the user's first) lead their type, so a single-team request reads as before.
//
// A request attributed to several teams matches at each of them: the primary team (TeamID) first, then
// the rest of TeamIDs in order, so a router for any of the request's teams is eligible and the winner
// is deterministic. Customers are walked the same way: CustomerID first, then the rest of CustomerIDs.
//
// A scope is present when the request has an identifier for it, and every identifier arrives the same
// way: the user level is independent of the others, so a session-authenticated request carrying no
// credential still matches user-scoped routers.
func buildScopeChain(scope GovernanceScope) []ScopeLevel {
	var chain []ScopeLevel
	appendScope := func(name, id string) {
		if id == "" {
			return
		}
		chain = append(chain, ScopeLevel{ScopeName: name, ScopeID: id})
	}

	appendScope("virtual_key", scope.VirtualKeyID)
	appendScope("user", scope.UserID)

	chain = append(chain, recordLevels(scope)...)

	// Global level (lowest precedence), and the only one every request matches at.
	return append(chain, ScopeLevel{ScopeName: "global", ScopeID: ""})
}

// recordLevels lists one level per organization record the request belongs to, each once, ordered
// by type depth, then by the type's first arrival, then by arrival. A type with no known depth sorts
// after every typed one; without depths, team and customer default to 1 and 2.
func recordLevels(scope GovernanceScope) []ScopeLevel {
	type recordLevel struct {
		level     ScopeLevel
		depth     int
		typeOrder int
	}
	const unknownDepth = math.MaxInt
	depthOf := func(entityType string) int {
		if scope.EntityTypeDepth != nil {
			if depth, ok := scope.EntityTypeDepth(entityType); ok {
				return depth
			}
		}
		switch entityType {
		case "team":
			return 1
		case "customer":
			return 2
		}
		return unknownDepth
	}
	var records []recordLevel
	var typeOrder []string
	add := func(entityType, id string) {
		if entityType == "" || id == "" {
			return
		}
		level := ScopeLevel{ScopeName: entityType, ScopeID: id}
		if slices.ContainsFunc(records, func(r recordLevel) bool { return r.level == level }) {
			return
		}
		order := slices.Index(typeOrder, entityType)
		if order < 0 {
			order = len(typeOrder)
			typeOrder = append(typeOrder, entityType)
		}
		records = append(records, recordLevel{level, depthOf(entityType), order})
	}
	add("team", scope.TeamID)
	add("customer", scope.CustomerID)
	// The rest of the request's teams and customers follow their primary one; the entity list below
	// names them too, and add keeps each record once.
	for _, id := range scope.TeamIDs {
		add("team", id)
	}
	for _, id := range scope.CustomerIDs {
		add("customer", id)
	}
	for _, key := range scope.Entities {
		entityType, id, ok := strings.Cut(key, ":")
		if !ok {
			continue
		}
		add(entityType, id)
	}
	slices.SortStableFunc(records, func(a, b recordLevel) int {
		return cmp.Or(cmp.Compare(a.depth, b.depth), cmp.Compare(a.typeOrder, b.typeOrder))
	})
	levels := make([]ScopeLevel, len(records))
	for i, r := range records {
		levels[i] = r.level
	}
	return levels
}

// evaluateCELExpression evaluates a compiled CEL program with given variables. A
// header or parameter the request does not have makes the condition false.
func evaluateCELExpression(program cel.Program, variables map[string]any) (bool, error) {
	if program == nil {
		return false, fmt.Errorf("CEL program is nil")
	}

	out, _, err := program.Eval(variables)
	if err != nil {
		// Gracefully handle "no such key" errors - when a header/param is missing, treat as non-match
		if strings.Contains(err.Error(), "no such key") {
			return false, nil
		}
		return false, fmt.Errorf("CEL evaluation error: %w", err)
	}

	// Convert result to boolean
	matched, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("CEL expression did not return boolean, got: %T", out.Value())
	}

	return matched, nil
}

// extractRoutingVariables builds a map of CEL variables from routing context
// This map is used to evaluate model router conditions.
func extractRoutingVariables(ctx *EvaluationContext) (map[string]interface{}, error) {
	if ctx == nil {
		return nil, fmt.Errorf("routing context cannot be nil")
	}

	variables := make(map[string]interface{})

	// Basic request context
	variables["model"] = ctx.Model
	variables["provider"] = string(ctx.Provider)
	variables["request_type"] = ctx.RequestType // Request type as-is; streaming variants keep their "_stream" suffix (e.g., "chat_completion_stream")

	// Headers and params - normalize headers to lowercase keys for case-insensitive CEL matching
	// This allows CEL expressions like headers["content-type"] to work regardless of how the header was sent
	normalizedHeaders := make(map[string]string)
	if ctx.Headers != nil {
		for k, v := range ctx.Headers {
			// Store with lowercase key for case-insensitive matching in CEL
			normalizedHeaders[strings.ToLower(k)] = v
		}
	}
	variables["headers"] = normalizedHeaders

	// Normalize query params to lowercase keys for case-insensitive CEL matching
	normalizedParams := make(map[string]string)
	if ctx.QueryParams != nil {
		for k, v := range ctx.QueryParams {
			normalizedParams[strings.ToLower(k)] = v
		}
	}
	variables["params"] = normalizedParams

	// Who the request is governed as. Absent scopes are the empty string, which is what a rule comparing
	// against one has always seen: the branching this replaced existed only to reach through a
	// credential row for the same six values.
	variables["virtual_key_id"] = ctx.Scope.VirtualKeyID
	variables["virtual_key_name"] = ctx.Scope.VirtualKeyName
	variables["user_id"] = ctx.Scope.UserID
	variables["team_id"] = ctx.Scope.TeamID
	variables["team_name"] = ctx.Scope.TeamName
	variables["customer_id"] = ctx.Scope.CustomerID
	variables["customer_name"] = ctx.Scope.CustomerName
	// Never nil: a rule testing membership on a request with no records must see an empty list.
	variables["entities"] = nonNilStrings(ctx.Scope.Entities)
	variables["entity_names"] = nonNilStrings(ctx.Scope.EntityNames)

	// Populate budget and rate limit variables for current provider/model combination
	if ctx.BudgetAndRateLimitStatus != nil {
		variables["budget_used"] = ctx.BudgetAndRateLimitStatus.BudgetPercentUsed
		variables["tokens_used"] = ctx.BudgetAndRateLimitStatus.RateLimitTokenPercentUsed
		variables["request"] = ctx.BudgetAndRateLimitStatus.RateLimitRequestPercentUsed
	} else {
		// No budget/rate limit configured, provide 0 values
		variables["budget_used"] = 0.0
		variables["tokens_used"] = 0.0
		variables["request"] = 0.0
	}

	// Declared in the CEL environment but never read: ValidateModelRouterCEL refuses a
	// condition that uses complexity_tier, since a classifier router decides the tier only
	// once it has taken the request. Set so every declared variable has a value.
	variables["complexity_tier"] = ""

	return variables, nil
}

// nonNilStrings returns values, or an empty list when it is nil.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// scopeChainToStrings converts a scope chain to a string representation for logging
func scopeChainToStrings(chain []ScopeLevel) []string {
	scopes := make([]string, 0, len(chain))
	for _, scope := range chain {
		if scope.ScopeID == "" {
			scopes = append(scopes, scope.ScopeName)
		} else {
			scopes = append(scopes, fmt.Sprintf("%s(%s)", scope.ScopeName, scope.ScopeID))
		}
	}
	return scopes
}

// celMapKeyRegexCache caches one *regexp.Regexp per mapName to avoid
// recompiling on every call. Lazy and concurrent-safe via sync.Map's
// LoadOrStore atomicity; benign duplicate compiles on first concurrent miss.
var celMapKeyRegexCache sync.Map // map[string]*regexp.Regexp

// extractMapKeysFromCEL extracts unique map access keys for mapName from a CEL expression.
// Handles mapName["key"], mapName['key'], and mapName.key patterns.
func extractMapKeysFromCEL(expr, mapName string) []string {
	v, ok := celMapKeyRegexCache.Load(mapName)
	if !ok {
		quoted := regexp.QuoteMeta(mapName)
		compiled := regexp.MustCompile(quoted + `\["([^"]+)"\]|` + quoted + `\['([^']+)'\]|` + quoted + `\.([a-zA-Z_][a-zA-Z0-9_]*)`)
		v, _ = celMapKeyRegexCache.LoadOrStore(mapName, compiled)
	}
	re := v.(*regexp.Regexp)
	seen := map[string]struct{}{}
	var keys []string
	for _, m := range re.FindAllStringSubmatch(expr, -1) {
		for _, cap := range m[1:] {
			if cap != "" {
				if _, dup := seen[cap]; !dup {
					seen[cap] = struct{}{}
					keys = append(keys, cap)
				}
				break
			}
		}
	}
	return keys
}

var (
	routingValidationEnv     *cel.Env
	routingValidationEnvErr  error
	routingValidationEnvOnce sync.Once
)

// ValidateCELExpression compiles a routing CEL expression against the routing
// environment and returns an error describing any syntax or type problem. An empty (or
// whitespace-only) expression is treated as match-all ("true") and is considered valid.
//
// This mirrors the compilation performed lazily in GetRoutingProgram so that HTTP handlers
// can reject a malformed expression at write time instead of it silently failing at first
// evaluation. The environment is built once and reused across calls.
func ValidateCELExpression(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}

	routingValidationEnvOnce.Do(func() {
		routingValidationEnv, routingValidationEnvErr = createCELEnvironment()
	})
	if routingValidationEnvErr != nil {
		return fmt.Errorf("failed to initialize CEL environment: %w", routingValidationEnvErr)
	}

	// Match the normalization and format check applied at evaluation time.
	normalized := routing.NormalizeMapKeysInCEL(expr)
	if err := routing.ValidateCELExpression(normalized); err != nil {
		return err
	}

	if _, issues := routingValidationEnv.Compile(normalized); issues != nil && issues.Err() != nil {
		return fmt.Errorf("CEL compile error: %s", issues.Err().Error())
	}
	return nil
}

// createCELEnvironment creates a new CEL environment for model router conditions.
func createCELEnvironment() (*cel.Env, error) {
	return cel.NewEnv(
		// Basic request context
		cel.Variable("model", cel.StringType),
		cel.Variable("provider", cel.StringType),
		cel.Variable("request_type", cel.StringType), // Request type (e.g., "chat_completion", "embedding"); streaming variants are distinct values with a "_stream" suffix

		// Headers and params (dynamic from request)
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("params", cel.MapType(cel.StringType, cel.StringType)),

		// VirtualKey/Team/Customer context
		cel.Variable("virtual_key_id", cel.StringType),
		cel.Variable("virtual_key_name", cel.StringType),
		cel.Variable("user_id", cel.StringType),
		cel.Variable("team_id", cel.StringType),
		cel.Variable("team_name", cel.StringType),
		cel.Variable("customer_id", cel.StringType),
		cel.Variable("customer_name", cel.StringType),
		// Every record the request belongs to, of any type: "region:emea" in entities.
		cel.Variable("entities", cel.ListType(cel.StringType)),
		cel.Variable("entity_names", cel.ListType(cel.StringType)),

		// Rate limit & budget status (real-time capacity metrics as percentages)
		cel.Variable("tokens_used", cel.DoubleType),
		cel.Variable("request", cel.DoubleType),
		cel.Variable("budget_used", cel.DoubleType),

		// Complexity tier. When analysis is unavailable, evaluation marks this
		// variable as CEL unknown so complexity-dependent predicates do not match.
		cel.Variable("complexity_tier", cel.StringType),
	)
}
