// Package complexity provides request-complexity scoring for governance routing.
package complexity

import (
	"errors"

	"github.com/maximhq/bifrost/framework/configstore"
)

// ErrBatchEmbeddingsUnsupported lets an embedding adapter report that a
// provider/model accepted a multi-input request but did not return one vector
// per input. Warmup then safely falls back to one request per exemplar.
var ErrBatchEmbeddingsUnsupported = errors.New("batch embeddings are unsupported")

// ComplexityInput is normalized classifier input extracted from a request.
type ComplexityInput struct {
	LastUserText   string                // latest human-authored user message
	PriorUserTexts []string              // earlier human-authored user messages
	SystemText     string                // concatenated system/developer prompt text
	Conversation   []ConversationMessage // role-preserving user/assistant text for the decision model
}

// ConversationMessage is one text-only conversational message passed to the decision model.
type ConversationMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ComplexityResult holds the computed complexity scores and tier classification.
type ComplexityResult struct {
	Score     float64
	Tier      string
	WordCount int
}

const (
	// ClassifierSemantic selects embedding-based semantic classification.
	ClassifierSemantic = configstore.ComplexityClassifierSemantic
	// ClassifierDecision selects the decision-model classifier.
	ClassifierDecision = configstore.ComplexityClassifierDecision
	// ClassifierLLM selects the llm classifier: a chat model the operator configures.
	ClassifierLLM = configstore.ComplexityClassifierLLM
	// SemanticFallbackDecision uses the decision model when semantic matching has no tier.
	SemanticFallbackDecision = configstore.ComplexitySemanticFallbackDecision
	TierSimple               = "SIMPLE"
	TierMedium               = "MEDIUM"
	TierComplex              = "COMPLEX"
)

// Routing mechanism values recorded when a model router classifies a request
// into a complexity tier. They surface in request logs (complexity_mechanism column) so admins can
// see how each routing decision was classified. "skipped" means classification
// was demanded but produced no tier (unsupported input, no signal, or the
// analyzer is disabled).
const (
	MechanismSemantic = "semantic"
	// MechanismDecision means the decision API published the tier.
	MechanismDecision = "decision"
	// MechanismLLM means the chat-completion classifier published the tier.
	MechanismLLM = "llm"
	// MechanismSession means a previously established session tier determined
	// the effective tier for this turn. The current classifier either produced
	// no tier, proposed a lower tier, or was intentionally skipped at COMPLEX.
	MechanismSession = "session"
	// MechanismSkipped means classification was demanded by a model router but
	// produced no tier.
	MechanismSkipped = "skipped"
)

// TierBoundaries contains deprecated score thresholds, accepted and returned in a
// router's config; no classifier reads them.
type TierBoundaries = configstore.ComplexityTierBoundaries

// EditableKeywordConfig is the user-facing subset of analyzer keyword lists.
type EditableKeywordConfig = configstore.ComplexityEditableKeywordConfig

// SemanticConfig is the embedding-based classifier configuration. Its
// exemplars are the shared per-tier keyword lists in EditableKeywordConfig.
type SemanticConfig = configstore.ComplexitySemanticConfig

// LLMConfig is the chat-completion classifier configuration.
type LLMConfig = configstore.ComplexityLLMConfig

// DecisionConfig controls the decision-model classifier request.
type DecisionConfig = configstore.ComplexityDecisionConfig

// SessionConfig controls monotonic complexity-tier retention across requests.
type SessionConfig = configstore.ComplexitySessionConfig

// SuggestionsConfig is the phrase-suggestions block: request capture's sample
// rate and the lookback captured vectors are kept for.
type SuggestionsConfig = configstore.ComplexitySuggestionsConfig

// DefaultSuggestionsLookbackDays is how long captured vectors are kept when
// no lookback is configured.
const DefaultSuggestionsLookbackDays = configstore.DefaultComplexitySuggestionsLookbackDays

// AnalyzerConfig is the runtime configuration for the complexity analyzer.
type AnalyzerConfig = configstore.ComplexityAnalyzerConfig

// DefaultTierBoundaries returns the deprecated thresholds a config without its
// own reads as.
func DefaultTierBoundaries() TierBoundaries {
	return configstore.DefaultComplexityTierBoundaries()
}

// DefaultEditableKeywordConfig returns the default per-tier reference phrases
// the semantic classifier embeds.
func DefaultEditableKeywordConfig() EditableKeywordConfig {
	exemplars := DefaultComplexityExemplars()
	return EditableKeywordConfig{
		SimpleKeywords:  cloneStringSlice(exemplars.SimpleKeywords),
		MediumKeywords:  cloneStringSlice(exemplars.MediumKeywords),
		ComplexKeywords: cloneStringSlice(exemplars.ComplexKeywords),
	}
}

// DefaultAnalyzerConfig returns the built-in analyzer config.
func DefaultAnalyzerConfig() AnalyzerConfig {
	return AnalyzerConfig{
		TierBoundaries: DefaultTierBoundaries(),
		Keywords:       DefaultEditableKeywordConfig(),
	}
}

// ValidateAndNormalize normalizes and validates analyzer config.
func ValidateAndNormalize(cfg *AnalyzerConfig) (*AnalyzerConfig, error) {
	if cfg == nil {
		defaults := DefaultAnalyzerConfig()
		return &defaults, nil
	}
	normalized := cfg.Normalized()
	if err := normalized.Validate(); err != nil {
		return nil, err
	}
	return &normalized, nil
}

// cloneStringSlice returns an independent copy of a string slice.
func cloneStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return append([]string(nil), values...)
}

// DefaultRouterID names the one router a gateway has until it can define
// several: every suggestion and run belongs to a router, and today they all
// belong to this one.
const DefaultRouterID = "default"
