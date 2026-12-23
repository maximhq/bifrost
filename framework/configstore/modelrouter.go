package configstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

const (
	maxModelRouterIDLength   = 255        // matches the id column
	maxModelRouterNameLength = 255        // matches the name column
	reservedModelRouterID    = "defaults" // a route of its own beside the by-id routes
)

// ModelRouter is one router: its identity, its mode, and its classifier
// configuration, phrase suggestions included. The config is embedded so a router reads, in config.json and over
// the API, as that config with an id, a name and a description beside it. A
// conditional router classifies nothing: it carries the config's defaults and
// never reads them.
//
// The Complexity Router settings an earlier release kept in governance_config
// are not read by routers; the upgrade from routing rules copies them into the
// classifier routers it makes.
//
// Mode and Meta are set when the router is created and kept by every later
// save. MigratedFromRoutingRules is read-only: it is true for a router the
// upgrade made from routing rules (Meta names them), set on every read and
// never stored, so an entry that sets it changes nothing.
//
// Targets and Routing are read with the router but written on their own, so
// saving a classifier never changes where requests go: update and reset leave
// both alone, and create stores only Routing, or the default routing when it
// is nil (see defaultModelRouterRouting). A config.json entry that omits
// either leaves the stored one as it is.
type ModelRouter struct {
	ID                       string                    `json:"id"`
	Name                     string                    `json:"name"`
	Description              string                    `json:"description,omitempty"`
	Mode                     string                    `json:"mode,omitempty"`                        // "classifier" (the default) or "conditional"
	Migration                *ModelRouterFileMigration `json:"migration,omitempty"`                   // consumed only when loading config.json
	Meta                     *tables.ModelRouterMeta   `json:"-"`                                     // immutable migration metadata, see tables.ModelRouterMeta
	MigratedFromRoutingRules bool                      `json:"migrated_from_routing_rules,omitempty"` // read-only, derived from Meta on every read
	// Classifier settings, flattened into the router's JSON; a conditional router keeps the defaults.
	ComplexityAnalyzerConfig
	Targets    []tables.TableModelRouterTarget `json:"targets,omitempty"` // a classifier router's model per tier, or a conditional router's targets; written by SetModelRouterTargets
	Routing    *ModelRouterRouting             `json:"routing,omitempty"` // which requests it takes; written by SetModelRouterRouting
	ConfigHash string                          `json:"-"`                 // hash of the config.json entry's name, description, targets and routing last applied
}

// ModelRouterFileMigration carries the migration CLI's hints across a file
// reload. Neither field is part of the router's settings or its file hash.
type ModelRouterFileMigration struct {
	PreviousPriority *int   `json:"previous_priority,omitempty"`
	ChainGroup       string `json:"chain_group,omitempty"`
}

// ValidateModelRouterIdentity trims a router's id, name and description in
// place, reads an empty mode as classifier, and checks them; the
// store's create and update run the same check. An id is any text of up to
// 255 characters, so the upgrade keeps a routing rule's id for the router
// it makes: stores that key data by a router's id hash it or bind it
// as a value, and none builds a name from it. The id `defaults` is reserved:
// GET /api/routing/model-routers/defaults serves what a new router starts
// from, so a router with that id could not be read by id.
func ValidateModelRouterIdentity(r *ModelRouter) error {
	r.ID = strings.TrimSpace(r.ID)
	r.Name = strings.TrimSpace(r.Name)
	r.Description = strings.TrimSpace(r.Description)
	r.Mode = tables.NormalizeModelRouterMode(strings.ToLower(strings.TrimSpace(r.Mode)))
	if r.ID == "" {
		return fmt.Errorf("model router id is required")
	}
	if n := utf8.RuneCountInString(r.ID); n > maxModelRouterIDLength {
		return fmt.Errorf("model router id must be at most %d characters, got %d", maxModelRouterIDLength, n)
	}
	if r.ID == reservedModelRouterID {
		return fmt.Errorf("model router id %q is reserved: GET /api/routing/model-routers/%s serves a new router's defaults", r.ID, reservedModelRouterID)
	}
	if r.Mode != tables.ModelRouterModeClassifier && r.Mode != tables.ModelRouterModeConditional {
		return fmt.Errorf("model router %q has invalid mode %q: must be one of: classifier, conditional", r.ID, r.Mode)
	}
	if r.Name == "" {
		return fmt.Errorf("model router %q requires a name", r.ID)
	}
	if n := utf8.RuneCountInString(r.Name); n > maxModelRouterNameLength {
		return fmt.Errorf("model router name must be at most %d characters, got %d", maxModelRouterNameLength, n)
	}
	return nil
}

// GenerateModelRouterHash hashes the fields of a config.json router entry that
// the per-section config hashes do not cover: its name, its description and,
// when the entry declares them, its targets and its routing. A conditional
// mode is written only when the entry has one, so the hash of
// an entry written before they existed is unchanged.
func GenerateModelRouterHash(r ModelRouter) string {
	hash := sha256.New()
	writeHashField(hash, "name", strings.TrimSpace(r.Name))
	writeHashField(hash, "description", strings.TrimSpace(r.Description))
	if mode := strings.ToLower(strings.TrimSpace(r.Mode)); mode == tables.ModelRouterModeConditional {
		writeHashField(hash, "mode", mode)
	}
	if r.Targets != nil {
		writeModelRouterTargetsHash(hash, r.Targets)
	}
	if r.Routing != nil {
		writeModelRouterRoutingHash(hash, *r.Routing)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// valueOrZero dereferences a nullable column, reading NULL as the zero value.
func valueOrZero[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// marshalModelRouterPhrases encodes one tier's phrase list for its column.
func marshalModelRouterPhrases(phrases []string) (string, error) {
	if len(phrases) == 0 {
		return "", nil
	}
	data, err := json.Marshal(phrases)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// unmarshalModelRouterPhrases decodes one tier's phrase column; empty is no phrases.
func unmarshalModelRouterPhrases(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var phrases []string
	if err := json.Unmarshal([]byte(raw), &phrases); err != nil {
		return nil, err
	}
	return phrases, nil
}

// modelRouterToTable lays a router out as its row, one column per setting.
// It does not normalize: what it is given is what the row holds. A router
// without routing gets a global scope and nothing else; targets are not part
// of the row. No setting fills the tier boundary columns, which v3.0.0 removed
// from a router's settings: a classifier router's row keeps the default
// boundaries, which a rolled-back release reads and validates, and a
// conditional router's keeps none.
func modelRouterToTable(r *ModelRouter) (*tables.TableModelRouter, error) {
	cfg := &r.ComplexityAnalyzerConfig
	row := &tables.TableModelRouter{
		ID:          r.ID,
		Name:        r.Name,
		Description: r.Description,
		Mode:        tables.NormalizeModelRouterMode(r.Mode),
		Meta:        r.Meta,
		Classifier:  cfg.Classifier,
		ConfigHash:  r.ConfigHash,
		Scope:       "global",
	}
	if row.Mode == tables.ModelRouterModeClassifier {
		boundaries := DefaultComplexityTierBoundaries()
		row.SimpleMediumBoundary, row.MediumComplexBoundary = boundaries.SimpleMedium, boundaries.MediumComplex
	}
	if r.Routing != nil {
		if err := setModelRouterRoutingColumns(row, *r.Routing); err != nil {
			return nil, err
		}
	}
	var err error
	if row.SimplePhrasesJSON, err = marshalModelRouterPhrases(cfg.Keywords.SimpleKeywords); err != nil {
		return nil, fmt.Errorf("encode simple phrases: %w", err)
	}
	if row.MediumPhrasesJSON, err = marshalModelRouterPhrases(cfg.Keywords.MediumKeywords); err != nil {
		return nil, fmt.Errorf("encode medium phrases: %w", err)
	}
	if row.ComplexPhrasesJSON, err = marshalModelRouterPhrases(cfg.Keywords.ComplexKeywords); err != nil {
		return nil, fmt.Errorf("encode complex phrases: %w", err)
	}
	if !cfg.ConfigHashes.Empty() {
		hashes, err := json.Marshal(cfg.ConfigHashes)
		if err != nil {
			return nil, fmt.Errorf("encode config hashes: %w", err)
		}
		row.ConfigHashesJSON = string(hashes)
	}
	if s := cfg.Semantic; s != nil {
		row.SemanticProvider = bifrost.Ptr(string(s.Provider))
		row.SemanticEmbeddingModel = bifrost.Ptr(s.EmbeddingModel)
		row.SemanticTimeoutNS = bifrost.Ptr(int64(s.Timeout))
		row.SemanticMinSimilarity = bifrost.Ptr(s.MinSimilarity)
		row.SemanticMessageHistoryCount = bifrost.Ptr(s.MessageHistoryCount)
		row.SemanticCountTowardBudgets = bifrost.Ptr(s.CountTowardBudgets)
		row.SemanticVectorStore = bifrost.Ptr(s.VectorStore)
		row.SemanticFallback = bifrost.Ptr(s.Fallback)
	}
	if d := cfg.Decision; d != nil {
		row.DecisionProvider = bifrost.Ptr(string(d.Provider))
		row.DecisionModel = bifrost.Ptr(d.Model)
		if d.PreviousMessageCount != nil {
			row.DecisionPreviousMessageCount = bifrost.Ptr(*d.PreviousMessageCount)
		}
		row.DecisionTimeoutNS = bifrost.Ptr(int64(d.Timeout))
		row.DecisionMinConfidence = bifrost.Ptr(d.MinConfidence)
		if len(d.Criteria) > 0 {
			kept, extra := splitReleasedDecisionCriteria(d.Criteria)
			criteria, err := json.Marshal(kept)
			if err != nil {
				return nil, fmt.Errorf("encode decision criteria: %w", err)
			}
			row.DecisionCriteriaJSON = bifrost.Ptr(string(criteria))
			if len(extra) > 0 {
				encoded, err := json.Marshal(extra)
				if err != nil {
					return nil, fmt.Errorf("encode decision criteria past the released bound: %w", err)
				}
				row.DecisionExtraCriteriaJSON = bifrost.Ptr(string(encoded))
			}
		}
	}
	if l := cfg.LLM; l != nil {
		row.LLMProvider = bifrost.Ptr(string(l.Provider))
		row.LLMModel = bifrost.Ptr(l.Model)
		row.LLMTimeoutNS = bifrost.Ptr(int64(l.Timeout))
		row.LLMPrompt = bifrost.Ptr(l.Prompt)
		row.LLMMessageHistoryCount = bifrost.Ptr(l.MessageHistoryCount)
		row.LLMCountTowardBudgets = bifrost.Ptr(l.CountTowardBudgets)
	}
	if cfg.Session != nil {
		row.SessionEnabled = bifrost.Ptr(cfg.Session.Enabled)
	}
	if g := cfg.Suggestions; g != nil {
		row.SuggestionsEnabled = bifrost.Ptr(g.Enabled)
		// Released gateways refuse suggestions on anything but a semantic
		// router, so a decision-model router's switch is kept in a column they
		// do not read, and the one they do read stays off.
		if cfg.Classifier == ComplexityClassifierDecision {
			row.SuggestionsEnabled = bifrost.Ptr(false)
			row.SuggestionsExamplesEnabled = bifrost.Ptr(g.Enabled)
		}
		row.SuggestionsSampleRate = bifrost.Ptr(g.SampleRate)
		row.SuggestionsLookbackDays = bifrost.Ptr(g.LookbackDays)
		row.SuggestionsMaxClusteredRequests = bifrost.Ptr(g.MaxClusteredRequests)
		row.SuggestionsMinClusterRequests = bifrost.Ptr(g.MinClusterRequests)
		row.SuggestionsProvider = bifrost.Ptr(string(g.Provider))
		row.SuggestionsModel = bifrost.Ptr(g.Model)
		row.SuggestionsInstructions = bifrost.Ptr(g.Instructions)
		if tier := g.Tier; tier != nil {
			row.SuggestionsTierClassifier = bifrost.Ptr(tier.Classifier)
			row.SuggestionsTierProvider = bifrost.Ptr(string(tier.Provider))
			row.SuggestionsTierModel = bifrost.Ptr(tier.Model)
			row.SuggestionsTierInstructions = bifrost.Ptr(tier.Instructions)
			row.SuggestionsTierPrompt = bifrost.Ptr(tier.Prompt)
			if len(tier.Criteria) > 0 {
				criteria, err := json.Marshal(tier.Criteria)
				if err != nil {
					return nil, fmt.Errorf("encode suggestions tier criteria: %w", err)
				}
				row.SuggestionsTierCriteriaJSON = bifrost.Ptr(string(criteria))
			}
		}
		if e := g.Embedding; e != nil {
			row.SuggestionsEmbeddingProvider = bifrost.Ptr(string(e.Provider))
			row.SuggestionsEmbeddingModel = bifrost.Ptr(e.Model)
		}
		if sc := g.Schedule; sc != nil {
			row.SuggestionsScheduleEvery = bifrost.Ptr(sc.Every)
			if sc.StartAt != nil {
				row.SuggestionsScheduleStartAt = bifrost.Ptr(sc.StartAt.UTC())
			}
		}
	}
	return row, nil
}

// migratedFromRoutingRules reports whether a router's meta names the routing
// rules it was made from, which is what MigratedFromRoutingRules reports.
func migratedFromRoutingRules(meta *tables.ModelRouterMeta) bool {
	return meta != nil && len(meta.RoutingRuleIDs) > 0
}

// modelRouterFromTable reads a row back into a router exactly as stored, with
// no normalization or validation, routing included and targets left for the
// caller. A column it cannot decode is reported as ErrConfigUnreadable.
func modelRouterFromTable(row *tables.TableModelRouter) (*ModelRouter, error) {
	r := &ModelRouter{
		ID:          row.ID,
		Name:        row.Name,
		Description: row.Description,
		Mode:        tables.NormalizeModelRouterMode(row.Mode),
		Meta:        row.Meta,
		Routing:     modelRouterRoutingFromRow(row),
		ConfigHash:  row.ConfigHash,
	}
	r.MigratedFromRoutingRules = migratedFromRoutingRules(row.Meta)
	cfg := &r.ComplexityAnalyzerConfig
	cfg.Classifier = row.Classifier
	var err error
	if cfg.Keywords.SimpleKeywords, err = unmarshalModelRouterPhrases(row.SimplePhrasesJSON); err != nil {
		return nil, fmt.Errorf("%w: model router %q simple phrases: %w", ErrConfigUnreadable, row.ID, err)
	}
	if cfg.Keywords.MediumKeywords, err = unmarshalModelRouterPhrases(row.MediumPhrasesJSON); err != nil {
		return nil, fmt.Errorf("%w: model router %q medium phrases: %w", ErrConfigUnreadable, row.ID, err)
	}
	if cfg.Keywords.ComplexKeywords, err = unmarshalModelRouterPhrases(row.ComplexPhrasesJSON); err != nil {
		return nil, fmt.Errorf("%w: model router %q complex phrases: %w", ErrConfigUnreadable, row.ID, err)
	}
	cfg.ConfigHashes = decodeModelRouterHashes(row.ConfigHashesJSON)
	if row.SemanticProvider != nil {
		cfg.Semantic = &ComplexitySemanticConfig{
			Provider:            schemas.ModelProvider(*row.SemanticProvider),
			EmbeddingModel:      valueOrZero(row.SemanticEmbeddingModel),
			Timeout:             time.Duration(valueOrZero(row.SemanticTimeoutNS)),
			MinSimilarity:       valueOrZero(row.SemanticMinSimilarity),
			MessageHistoryCount: valueOrZero(row.SemanticMessageHistoryCount),
			CountTowardBudgets:  valueOrZero(row.SemanticCountTowardBudgets),
			VectorStore:         valueOrZero(row.SemanticVectorStore),
			Fallback:            valueOrZero(row.SemanticFallback),
		}
	}
	if row.DecisionProvider != nil {
		decision := &ComplexityDecisionConfig{
			Provider:      schemas.ModelProvider(*row.DecisionProvider),
			Model:         valueOrZero(row.DecisionModel),
			Timeout:       time.Duration(valueOrZero(row.DecisionTimeoutNS)),
			MinConfidence: valueOrZero(row.DecisionMinConfidence),
		}
		if row.DecisionPreviousMessageCount != nil {
			decision.PreviousMessageCount = bifrost.Ptr(*row.DecisionPreviousMessageCount)
		}
		if raw := valueOrZero(row.DecisionCriteriaJSON); strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &decision.Criteria); err != nil {
				return nil, fmt.Errorf("%w: model router %q decision criteria: %w", ErrConfigUnreadable, row.ID, err)
			}
		}
		if raw := valueOrZero(row.DecisionExtraCriteriaJSON); strings.TrimSpace(raw) != "" {
			var extra map[string]ComplexityDecisionTierCriteria
			if err := json.Unmarshal([]byte(raw), &extra); err != nil {
				return nil, fmt.Errorf("%w: model router %q decision criteria past the released bound: %w", ErrConfigUnreadable, row.ID, err)
			}
			decision.Criteria = mergeReleasedDecisionCriteria(decision.Criteria, extra)
		}
		cfg.Decision = decision
	}
	if row.LLMProvider != nil {
		cfg.LLM = &ComplexityLLMConfig{
			Provider:            schemas.ModelProvider(*row.LLMProvider),
			Model:               valueOrZero(row.LLMModel),
			Timeout:             time.Duration(valueOrZero(row.LLMTimeoutNS)),
			Prompt:              valueOrZero(row.LLMPrompt),
			MessageHistoryCount: valueOrZero(row.LLMMessageHistoryCount),
			CountTowardBudgets:  valueOrZero(row.LLMCountTowardBudgets),
		}
	}
	if row.SessionEnabled != nil {
		cfg.Session = &ComplexitySessionConfig{Enabled: *row.SessionEnabled}
	}
	if row.SuggestionsEnabled != nil {
		// A decision router's switch is kept in a column released gateways do
		// not read, so one of them that moves the router to another classifier
		// leaves it as it was: it is read only while the router is a decision
		// router.
		enabled := *row.SuggestionsEnabled
		if row.Classifier == ComplexityClassifierDecision {
			enabled = enabled || valueOrZero(row.SuggestionsExamplesEnabled)
		}
		suggestions := &ComplexitySuggestionsConfig{
			Enabled:              enabled,
			SampleRate:           valueOrZero(row.SuggestionsSampleRate),
			LookbackDays:         valueOrZero(row.SuggestionsLookbackDays),
			MaxClusteredRequests: valueOrZero(row.SuggestionsMaxClusteredRequests),
			MinClusterRequests:   valueOrZero(row.SuggestionsMinClusterRequests),
			Provider:             schemas.ModelProvider(valueOrZero(row.SuggestionsProvider)),
			Model:                valueOrZero(row.SuggestionsModel),
			Instructions:         valueOrZero(row.SuggestionsInstructions),
		}
		if row.SuggestionsScheduleEvery != nil {
			suggestions.Schedule = &ComplexitySuggestionsSchedule{
				Every: *row.SuggestionsScheduleEvery,
			}
			if row.SuggestionsScheduleStartAt != nil {
				suggestions.Schedule.StartAt = bifrost.Ptr(row.SuggestionsScheduleStartAt.UTC())
			}
		}
		if row.SuggestionsTierClassifier != nil {
			suggestions.Tier = &ComplexitySuggestionsTierConfig{
				Classifier:   *row.SuggestionsTierClassifier,
				Provider:     schemas.ModelProvider(valueOrZero(row.SuggestionsTierProvider)),
				Model:        valueOrZero(row.SuggestionsTierModel),
				Instructions: valueOrZero(row.SuggestionsTierInstructions),
				Prompt:       valueOrZero(row.SuggestionsTierPrompt),
			}
			if raw := valueOrZero(row.SuggestionsTierCriteriaJSON); strings.TrimSpace(raw) != "" {
				if err := json.Unmarshal([]byte(raw), &suggestions.Tier.Criteria); err != nil {
					return nil, fmt.Errorf("%w: model router %q suggestions tier criteria: %w", ErrConfigUnreadable, row.ID, err)
				}
			}
		}
		// Released gateways do not know the embedding columns, so one that
		// moves a decision router to another classifier leaves them as they
		// were; they are read only while the router is a decision router, the
		// only kind an embedding model is valid on.
		if row.SuggestionsEmbeddingProvider != nil && row.Classifier == ComplexityClassifierDecision {
			suggestions.Embedding = &ComplexitySuggestionsEmbedding{
				Provider: schemas.ModelProvider(*row.SuggestionsEmbeddingProvider),
				Model:    valueOrZero(row.SuggestionsEmbeddingModel),
			}
		}
		cfg.Suggestions = suggestions
	}
	return r, nil
}

// A gateway released before decision tiers took 30 signals and 60 examples
// (framework v1.13 and earlier) validates each router as it reads it, and
// stops serving one with more than 12 of either in a tier. So that a rollback
// keeps every router served, a tier's first MaxComplexityDecisionReleasedItems
// signals and examples are stored in the criteria those gateways read and the
// rest in a column they do not know. Rolled back, a router routes with its
// first 12 of each.

// splitReleasedDecisionCriteria returns criteria with each tier's signals and
// examples cut to the released bound, and what was cut, by tier.
func splitReleasedDecisionCriteria(criteria map[string]ComplexityDecisionTierCriteria) (map[string]ComplexityDecisionTierCriteria, map[string]ComplexityDecisionTierCriteria) {
	kept := make(map[string]ComplexityDecisionTierCriteria, len(criteria))
	var extra map[string]ComplexityDecisionTierCriteria
	for tier, c := range criteria {
		var cut ComplexityDecisionTierCriteria
		c.Signals, cut.Signals = splitReleasedList(c.Signals)
		c.Examples, cut.Examples = splitReleasedList(c.Examples)
		if len(cut.Signals) > 0 || len(cut.Examples) > 0 {
			if extra == nil {
				extra = map[string]ComplexityDecisionTierCriteria{}
			}
			extra[tier] = cut
		}
		kept[tier] = c
	}
	return kept, extra
}

// splitReleasedList cuts a list to the released bound, returning the rest.
func splitReleasedList(items []string) ([]string, []string) {
	if len(items) <= MaxComplexityDecisionReleasedItems {
		return items, nil
	}
	return slices.Clone(items[:MaxComplexityDecisionReleasedItems]), slices.Clone(items[MaxComplexityDecisionReleasedItems:])
}

// mergeReleasedDecisionCriteria appends each tier's stored extra signals and
// examples to its own. A rolled-back gateway may have edited the router since:
// a list it reset (none of its own) keeps the shipped one rather than taking
// the extras alone, and an extra it already lists is not repeated.
func mergeReleasedDecisionCriteria(criteria map[string]ComplexityDecisionTierCriteria, extra map[string]ComplexityDecisionTierCriteria) map[string]ComplexityDecisionTierCriteria {
	for tier, more := range extra {
		c, ok := criteria[tier]
		if !ok {
			continue
		}
		c.Signals = mergeReleasedList(c.Signals, more.Signals)
		c.Examples = mergeReleasedList(c.Examples, more.Examples)
		criteria[tier] = c
	}
	return criteria
}

// mergeReleasedList appends the extras a list does not already hold; a list
// with none of its own is left as it is.
func mergeReleasedList(items, extra []string) []string {
	if len(items) == 0 || len(extra) == 0 {
		return items
	}
	listed := make(map[string]struct{}, len(items))
	for _, item := range items {
		listed[item] = struct{}{}
	}
	merged := slices.Clone(items)
	for _, item := range extra {
		if _, dup := listed[item]; !dup {
			listed[item] = struct{}{}
			merged = append(merged, item)
		}
	}
	return merged
}

// decodeModelRouterHashes reads the stored section hashes. They are
// bookkeeping, so a value this version cannot decode reads as none: the next
// config.json sync re-applies the file, which is what an unknown hash means.
func decodeModelRouterHashes(raw string) ComplexityAnalyzerConfigHashes {
	var hashes ComplexityAnalyzerConfigHashes
	if strings.TrimSpace(raw) == "" {
		return hashes
	}
	if err := json.Unmarshal([]byte(raw), &hashes); err != nil {
		return ComplexityAnalyzerConfigHashes{}
	}
	return hashes
}

// decodeModelRouterRow reads a row into a runnable router: decoded, normalized
// and validated. A row that does not validate is ErrConfigUnreadable, so
// callers with defaults degrade instead of failing.
func decodeModelRouterRow(row *tables.TableModelRouter) (*ModelRouter, error) {
	r, err := modelRouterFromTable(row)
	if err != nil {
		return nil, err
	}
	// A conditional router stores no classifier config (see prepareModelRouter),
	// so there is none to normalize or check.
	if r.Mode == tables.ModelRouterModeConditional {
		return r, nil
	}
	normalized := r.ComplexityAnalyzerConfig.Normalized()
	if err := normalized.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid model router %q: %w", ErrConfigUnreadable, row.ID, err)
	}
	r.ComplexityAnalyzerConfig = normalized
	return r, nil
}

// modelRouterListOrder lists routers by priority, lowest first, as routing
// rules were listed. A priority is unique within a scope, so a tie is between
// routers of different scopes: the newer comes first, then the id decides.
const modelRouterListOrder = "priority ASC, created_at DESC, id ASC"

// GetModelRouters returns every stored router in modelRouterListOrder. A row
// this version cannot read is logged and left out rather than failing the
// list. The rows are read on ScopedDB, so a request-driven read honors the
// row-visibility scope the enterprise DAC wrapper puts on ctx; startup and
// background reads carry none and see every router.
func (s *RDBConfigStore) GetModelRouters(ctx context.Context) ([]ModelRouter, error) {
	var rows []tables.TableModelRouter
	if err := s.ScopedDB(ctx).Order(modelRouterListOrder).Find(&rows).Error; err != nil {
		return nil, err
	}
	return s.modelRoutersFromRows(ctx, rows)
}

// GetModelRoutersPaginated returns one page of the routers GetModelRouters lists, in the same
// order, with how many match params.Search: a match on the name, description or id, ignoring
// case. A page holds 25 routers unless params asks for 1 to 100, and only its routers' targets are
// read. The rows are read on ScopedDB, as GetModelRouters reads them.
func (s *RDBConfigStore) GetModelRoutersPaginated(ctx context.Context, params ModelRoutersQueryParams) ([]ModelRouter, int64, error) {
	query := s.ScopedDB(ctx).Model(&tables.TableModelRouter{})
	if params.Search != "" {
		// LIKE metacharacters are escaped, so a % or _ in the search matches itself, as the
		// webhook endpoints list does.
		likeEscaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		search := "%" + likeEscaper.Replace(strings.ToLower(params.Search)) + "%"
		query = query.Where(`(LOWER(name) LIKE ? ESCAPE '\' OR LOWER(description) LIKE ? ESCAPE '\' OR LOWER(id) LIKE ? ESCAPE '\')`, search, search, search)
	}
	if params.Enabled != nil {
		query = query.Where("model_routers.enabled = ?", *params.Enabled)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	var rows []tables.TableModelRouter
	if err := query.Order(modelRouterListOrder).Offset(max(params.Offset, 0)).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	routers, err := s.modelRoutersFromRows(ctx, rows)
	return routers, total, err
}

// modelRoutersFromRows decodes router rows and gives each its targets, read for those rows' routers
// only on the unscoped handle: a row-visibility scope names model_routers columns, so it narrows
// only the router rows, and the targets follow them. A router this version cannot read is logged
// and left out.
func (s *RDBConfigStore) modelRoutersFromRows(ctx context.Context, rows []tables.TableModelRouter) ([]ModelRouter, error) {
	if len(rows) == 0 {
		return []ModelRouter{}, nil
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	targets, unreadableTargets, err := loadModelRouterTargets(ctx, s.DB(), ids...)
	if err != nil {
		return nil, err
	}
	routers := make([]ModelRouter, 0, len(rows))
	for i := range rows {
		router, err := decodeModelRouterRow(&rows[i])
		if err == nil {
			err = unreadableTargets[rows[i].ID]
		}
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("skipping unreadable model router %q: %v", rows[i].ID, err)
			}
			continue
		}
		router.Targets = targets[router.ID]
		routers = append(routers, *router)
	}
	return routers, nil
}

// ReadModelRouters reads the routers where selects from db, each with its targets. A router stored
// in a form this version cannot read is left out of routers and reported in unreadable, under its
// ID, with an error matching ErrConfigUnreadable.
func ReadModelRouters(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) (routers []ModelRouter, unreadable map[string]error, err error) {
	var rows []tables.TableModelRouter
	if err := where(db.WithContext(ctx)).Find(&rows).Error; err != nil {
		return nil, nil, err
	}
	unreadable = make(map[string]error)
	if len(rows) == 0 {
		return nil, unreadable, nil
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	targets, unreadableTargets, err := loadModelRouterTargets(ctx, db, ids...)
	if err != nil {
		return nil, nil, err
	}
	routers = make([]ModelRouter, 0, len(rows))
	for i := range rows {
		router, err := decodeModelRouterRow(&rows[i])
		if err == nil {
			err = unreadableTargets[rows[i].ID]
		}
		if err != nil {
			unreadable[rows[i].ID] = err
			continue
		}
		router.Targets = targets[router.ID]
		routers = append(routers, *router)
	}
	return routers, unreadable, nil
}

// GetModelRouter returns one router. It is ErrNotFound when no row exists, or
// when the row-visibility scope on ctx hides it (see GetModelRouters), and
// ErrConfigUnreadable when the row exists but this version cannot run it.
func (s *RDBConfigStore) GetModelRouter(ctx context.Context, id string) (*ModelRouter, error) {
	router, err := s.getModelRouterWithDB(ctx, s.ScopedDB(ctx), s.DB(), strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if router == nil {
		return nil, ErrNotFound
	}
	return router, nil
}

// getModelRouterWithDB reads one router, returning nil when no row exists. The
// row is read on rowDB and its targets on db: a row-visibility scope names
// model_routers columns, so it can only narrow the router row.
func (s *RDBConfigStore) getModelRouterWithDB(ctx context.Context, rowDB, db *gorm.DB, id string) (*ModelRouter, error) {
	var row tables.TableModelRouter
	if err := rowDB.WithContext(ctx).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	router, err := decodeModelRouterRow(&row)
	if err != nil {
		return nil, err
	}
	targets, unreadableTargets, err := loadModelRouterTargets(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if err := unreadableTargets[id]; err != nil {
		return nil, err
	}
	router.Targets = targets[id]
	return router, nil
}

// prepareModelRouter returns a copy of router ready to store: identity
// trimmed and checked, and config normalized and validated. A conditional
// router classifies nothing, so whatever classifier config it was given is
// dropped and none is stored: a gateway holding many of them keeps no phrase
// lists for them. Only the bookkeeping of its config.json entry is kept.
func prepareModelRouter(router *ModelRouter) (ModelRouter, error) {
	if router == nil {
		return ModelRouter{}, fmt.Errorf("model router is nil")
	}
	r := *router
	if err := ValidateModelRouterIdentity(&r); err != nil {
		return ModelRouter{}, err
	}
	if r.Mode == tables.ModelRouterModeConditional {
		r.ComplexityAnalyzerConfig = ComplexityAnalyzerConfig{ConfigHashes: r.ConfigHashes}
		return r, nil
	}
	normalized := r.ComplexityAnalyzerConfig.Normalized()
	if err := normalized.ValidateForSave(); err != nil {
		return ModelRouter{}, err
	}
	r.ComplexityAnalyzerConfig = normalized
	return r, nil
}

// ModelRouterNameTaken reports whether a router other than routerID already
// has the name in the scope. Names carry no database constraint and the
// store's own writes never compare them, so routers a config file or a
// migration brings in keep the names they have. The management API asks
// before it creates or renames a router, which keeps the names people pick
// distinct within a scope.
func (s *RDBConfigStore) ModelRouterNameTaken(ctx context.Context, routerID, name, scope string, scopeID *string) (bool, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "global"
	}
	query := s.DB().WithContext(ctx).Model(&tables.TableModelRouter{}).
		Where("name = ? AND scope = ? AND id <> ?", strings.TrimSpace(name), scope, strings.TrimSpace(routerID))
	if scope != "global" && scopeID != nil {
		query = query.Where("scope_id = ?", strings.TrimSpace(*scopeID))
	} else {
		query = query.Where("scope_id IS NULL")
	}
	var taken int64
	if err := query.Count(&taken).Error; err != nil {
		return false, err
	}
	return taken > 0, nil
}

// CreateModelRouter stores a new router with its routing, or with the
// default routing when it has none: global, last among the global routers,
// and on for a conditional router only (see defaultModelRouterRouting). A taken id is ErrAlreadyExists, and a priority another router in
// the scope holds is ErrModelRouterPriorityTaken. Names are not compared (see
// ModelRouterNameTaken). Targets are left for SetModelRouterTargets. The
// stored routing is set on router.
func (s *RDBConfigStore) CreateModelRouter(ctx context.Context, router *ModelRouter, tx ...*gorm.DB) error {
	r, err := prepareModelRouter(router)
	if err != nil {
		return err
	}
	if r.Routing != nil {
		routing := *r.Routing
		if err := ValidateModelRouterRouting(&routing); err != nil {
			return err
		}
		r.Routing = &routing
	}
	if err := s.inModelRouterTx(ctx, tx, func(txDB *gorm.DB) error {
		db := txDB.WithContext(ctx)
		var taken int64
		if err := db.Model(&tables.TableModelRouter{}).Where("id = ?", r.ID).Count(&taken).Error; err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("%w: a model router with id %q", ErrAlreadyExists, r.ID)
		}
		switch {
		case r.Routing == nil:
			routing, err := defaultModelRouterRouting(ctx, txDB, r.Mode)
			if err != nil {
				return err
			}
			r.Routing = &routing
		case r.Routing.PriorityUnset:
			// Chosen in the create's transaction, so it is after every router in the scope.
			routing := *r.Routing
			priority, err := nextModelRouterPriority(ctx, txDB, routing.Scope, routing.ScopeID)
			if err != nil {
				return err
			}
			routing.Priority, routing.PriorityUnset = priority, false
			r.Routing = &routing
		default:
			if err := checkModelRouterPriority(ctx, txDB, r.ID, *r.Routing); err != nil {
				return err
			}
		}
		row, err := modelRouterToTable(&r)
		if err != nil {
			return err
		}
		// The count and the insert do not share a lock, so a concurrent create
		// of the same id can still lose at the primary key.
		if err := db.Create(row).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) || isUniqueConstraintError(err) {
				return fmt.Errorf("%w: a model router with id %q", ErrAlreadyExists, r.ID)
			}
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	router.Routing = r.Routing
	return nil
}

// UpdateModelRouter replaces a router's name, description and config, leaving
// its mode, targets and routing as they are. Names are not compared
// (see ModelRouterNameTaken). Section hashes and the config hash the caller
// leaves empty keep their stored values, so a UI save never erases
// config.json bookkeeping. The router must already exist (ErrNotFound).
func (s *RDBConfigStore) UpdateModelRouter(ctx context.Context, router *ModelRouter, tx ...*gorm.DB) error {
	if router == nil {
		return fmt.Errorf("model router is nil")
	}
	return s.inModelRouterTx(ctx, tx, func(txDB *gorm.DB) error {
		existing, err := s.lockModelRouterRow(ctx, txDB, strings.TrimSpace(router.ID))
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrNotFound
		}
		// The router is prepared as the mode it was created in, whatever mode
		// the update names: that decides whether its config is checked or
		// dropped.
		candidate := *router
		candidate.Mode = existing.Mode
		r, err := prepareModelRouter(&candidate)
		if err != nil {
			return err
		}
		_, err = s.saveModelRouterWithTx(ctx, txDB, r, false)
		return err
	})
}

// EditModelRouter applies edit to the stored router while its row is locked,
// and saves the result, so an edit built on what is stored cannot overwrite a
// save that lands in between, as reading, editing and calling
// UpdateModelRouter can. edit reports whether it changed anything; when it did
// not, nothing is written and the stored router is returned. The stored
// routing and targets are kept. ErrNotFound when there is no router, and
// ErrConfigUnreadable when its stored config cannot be read.
func (s *RDBConfigStore) EditModelRouter(ctx context.Context, id string, edit func(*ModelRouter) (bool, error)) (*ModelRouter, error) {
	if edit == nil {
		return nil, fmt.Errorf("model router edit is nil")
	}
	id = strings.TrimSpace(id)
	var result *ModelRouter
	err := s.DB().WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		row, err := s.lockModelRouterRow(ctx, txDB, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		existing, err := decodeModelRouterRow(row)
		if err != nil {
			return err
		}
		changed, err := edit(existing)
		if err != nil {
			return err
		}
		if !changed {
			result = existing
			return nil
		}
		// An edit cannot change the mode; see UpdateModelRouter.
		existing.Mode = row.Mode
		r, err := prepareModelRouter(existing)
		if err != nil {
			return err
		}
		result, err = s.saveModelRouterWithTx(ctx, txDB, r, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteModelRouter removes a router and its targets; ErrNotFound when there
// is none. The router's row is locked first, as a targets save locks it too,
// so a concurrent save cannot leave targets behind.
func (s *RDBConfigStore) DeleteModelRouter(ctx context.Context, id string, tx ...*gorm.DB) error {
	id = strings.TrimSpace(id)
	return s.inModelRouterTx(ctx, tx, func(txDB *gorm.DB) error {
		row, err := s.lockModelRouterRow(ctx, txDB, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		if err := txDB.WithContext(ctx).Where("router_id = ?", id).Delete(&tables.TableModelRouterTarget{}).Error; err != nil {
			return err
		}
		return txDB.WithContext(ctx).Delete(&tables.TableModelRouter{}, "id = ?", id).Error
	})
}

// ResetModelRouter restores a router's tier boundaries and phrase lists from
// defaults and keeps everything else: the classifier settings, the section
// hashes and the router's name. It returns what was persisted.
//
// The read and the save share one transaction under the router's row lock, so
// a concurrent edit to a section the reset preserves cannot be overwritten by
// a stale copy. A stored config this version cannot read resets to the
// defaults, since that is the state reset exists to recover from. A
// conditional router has no phrases to restore: it is returned as stored and
// nothing is written.
func (s *RDBConfigStore) ResetModelRouter(ctx context.Context, id string, defaults *ComplexityAnalyzerConfig) (*ModelRouter, error) {
	if defaults == nil {
		return nil, fmt.Errorf("model router defaults are nil")
	}
	id = strings.TrimSpace(id)
	var persisted *ModelRouter
	err := s.DB().WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		row, err := s.lockModelRouterRow(ctx, txDB, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		if tables.NormalizeModelRouterMode(row.Mode) == tables.ModelRouterModeConditional {
			persisted, err = decodeModelRouterRow(row)
			return err
		}
		restored := ModelRouter{ID: row.ID, ComplexityAnalyzerConfig: *defaults}
		existing, err := decodeModelRouterRow(row)
		if err != nil && !errors.Is(err, ErrConfigUnreadable) {
			return err
		}
		if existing != nil {
			restored = *existing
			restored.Keywords = defaults.Keywords
		}
		restored.ComplexityAnalyzerConfig = restored.ComplexityAnalyzerConfig.Normalized()
		if err := restored.ComplexityAnalyzerConfig.Validate(); err != nil {
			return err
		}
		persisted, err = s.saveModelRouterWithTx(ctx, txDB, restored, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	return persisted, nil
}

// inModelRouterTx runs fn in the caller's transaction, or in its own so the
// lock, the carry-over read and the save cannot interleave with another write.
func (s *RDBConfigStore) inModelRouterTx(ctx context.Context, tx []*gorm.DB, fn func(txDB *gorm.DB) error) error {
	if len(tx) > 0 && tx[0] != nil {
		return fn(tx[0])
	}
	return s.DB().WithContext(ctx).Transaction(fn)
}

// lockModelRouterRow takes the row lock that serializes saves and resets of one
// router, and returns the locked row, or nil when there is none.
//
// txDB must be a transaction, otherwise the lock is released at once.
func (s *RDBConfigStore) lockModelRouterRow(ctx context.Context, txDB *gorm.DB, id string) (*tables.TableModelRouter, error) {
	var row tables.TableModelRouter
	if err := dbForUpdate(txDB.WithContext(ctx)).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// saveModelRouterWithTx writes r under its row lock and returns what was
// written. Section hashes and the config hash that r leaves empty are read
// back from the stored row, which is locked first so a concurrent writer
// cannot slip a stale copy in between. They are read from the raw columns:
// stored bookkeeping this version cannot decode must not stop a valid save.
//
// keepIdentity keeps the stored name and description, for saves that only
// carry a config. The stored mode and meta are always kept, since both are set
// when the router is created, and so is the stored routing: it is written
// only by SetModelRouterRouting. r's config must already be normalized and
// validated, and txDB must be a transaction.
func (s *RDBConfigStore) saveModelRouterWithTx(ctx context.Context, txDB *gorm.DB, r ModelRouter, keepIdentity bool) (*ModelRouter, error) {
	existing, err := s.lockModelRouterRow(ctx, txDB, r.ID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, ErrNotFound
	}
	if r.ConfigHashes.Empty() {
		r.ConfigHashes = decodeModelRouterHashes(existing.ConfigHashesJSON)
	}
	if keepIdentity {
		r.Name, r.Description, r.ConfigHash = existing.Name, existing.Description, existing.ConfigHash
	} else if r.ConfigHash == "" {
		r.ConfigHash = existing.ConfigHash
	}
	r.Mode, r.Meta = tables.NormalizeModelRouterMode(existing.Mode), existing.Meta
	r.MigratedFromRoutingRules = migratedFromRoutingRules(existing.Meta)
	r.Routing = modelRouterRoutingFromRow(existing)
	row, err := modelRouterToTable(&r)
	if err != nil {
		return nil, err
	}
	row.CreatedAt = existing.CreatedAt
	row.UpdatedAt = time.Now()
	// The row is locked, so this is an update of every column, NULLs included.
	if err := txDB.WithContext(ctx).Save(row).Error; err != nil {
		return nil, err
	}
	return &r, nil
}
