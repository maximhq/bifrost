package evals

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
)

// Defaults taken from Maxim so ported evaluators keep their behaviour.
const (
	defaultScoreThreshold    = 0.8
	defaultRunPassPercent    = 80.0
	defaultScaleMin          = 1.0
	defaultScaleMax          = 5.0
	defaultAPIConcurrency    = 1
	errPrefixEntryLevel      = "pass_criteria.entry_level"
	errPrefixRunLevel        = "pass_criteria.run_level"
	errPrefixScoreNormalizer = "score_normalizer"
)

// apiMethods are the HTTP methods an API evaluator may use.
var apiMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}

// ParseConfig decodes a stored config for the given evaluator type, fills defaults and
// validates it. Unknown JSON fields are ignored so a config written by a newer build
// still loads.
func ParseConfig(evaluatorType EvaluatorType, raw []byte) (Config, error) {
	var cfg Config
	switch evaluatorType {
	case EvaluatorTypeAI:
		cfg = &AIConfig{}
	case EvaluatorTypeProgrammatic:
		cfg = &ProgrammaticConfig{}
	case EvaluatorTypeAPI:
		cfg = &APIConfig{}
	case EvaluatorTypeStatistical:
		cfg = &StatisticalConfig{}
	case EvaluatorTypeHuman:
		cfg = &HumanConfig{}
	default:
		return nil, fmt.Errorf("unknown evaluator type %q", evaluatorType)
	}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("invalid evaluator config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// MarshalConfig encodes a config with sorted map keys, so equal configs always produce
// equal bytes.
func MarshalConfig(cfg Config) ([]byte, error) {
	if cfg == nil {
		return nil, errors.New("evaluator config is nil")
	}
	return providerUtils.MarshalSorted(cfg)
}

// IsValidEvaluatorType reports whether t is a known evaluator type.
func IsValidEvaluatorType(t EvaluatorType) bool {
	switch t {
	case EvaluatorTypeAI, EvaluatorTypeProgrammatic, EvaluatorTypeStatistical, EvaluatorTypeAPI, EvaluatorTypeHuman:
		return true
	}
	return false
}

// ----------------------------------------------------------------------------
// Defaults
// ----------------------------------------------------------------------------

// applyCriteriaDefaults fills pass criteria the caller left out. A multiselect score has
// no sensible default, so it is left for validation to reject. A scale score is raw, in
// the scale's own units, so its pass mark is 0.8 of the scale's top when that lies inside
// the scale, and the top fifth of the range otherwise (see scaleEntryThreshold). The editor
// uses the same rule; 0.8 itself would pass every score on a 1 to 5 scale. A reversed
// config (lower is better) gets the mirrored mark for a number or scale score: at most 0.2,
// or at most the scale's bottom fifth. The criterion is judged after the score normalizer,
// so a scale mark is passed through it too (see normalizedMark); when the normalizer cannot
// carry the mark, no default is generated and validation asks for an explicit criterion.
func (c *CommonConfig) applyCriteriaDefaults(style GradingStyle, scale *Scale) {
	entry := &c.PassCriteria.EntryLevel
	if entry.Operator == "" && entry.Value == nil {
		switch style {
		case GradingStyleYesNo:
			entry.Operator, entry.Value = OperatorEqual, ScoreLabelYes
		case GradingStyleMultiselect:
		case GradingStyleScale:
			if scale != nil {
				operator, mark := OperatorGreaterOrEqual, scaleEntryThreshold(scale)
				if c.Reversed {
					operator, mark = OperatorLessOrEqual, reversedScaleEntryThreshold(scale)
				}
				if op, value, ok := c.normalizedMark(operator, mark, scale); ok {
					entry.Operator, entry.Value = op, value
				}
				break
			}
			entry.Operator, entry.Value = c.defaultNumberCriterion()
		default:
			entry.Operator, entry.Value = c.defaultNumberCriterion()
		}
	}
	if entry.Name == "" {
		entry.Name = CriterionScore
	}
	run := &c.PassCriteria.RunLevel
	if run.Name == "" && run.Operator == "" && run.Value == nil {
		run.Name, run.Operator, run.Value = RunCriterionQueriesPassed, OperatorGreaterOrEqual, defaultRunPassPercent
	}
}

// defaultNumberCriterion is the default pass mark for a number score, which is already on
// a 0 to 1 footing: at least 0.8, or at most 0.2 when lower is better.
func (c *CommonConfig) defaultNumberCriterion() (string, any) {
	if c.Reversed {
		return OperatorLessOrEqual, roundMark(1 - defaultScoreThreshold)
	}
	return OperatorGreaterOrEqual, defaultScoreThreshold
}

// normalizedMark expresses a raw pass mark in the units the criterion is judged in, which
// are those the score normalizer produces. Multiplying or dividing by a negative operand
// reverses the order of scores, so it flips the operator too. The mark is not rounded
// afterwards, so a score equal to it normalizes to the same value and meets it. ok is false
// when the normalizer cannot carry the mark: a mapping (it translates labels, so a mark
// with no entry stays raw while mapped scores move), a result that is not a finite number,
// or one equal to the normalized bottom of the scale, which means the normalizer collapses
// the scale and no boundary on it is meaningful.
func (c *CommonConfig) normalizedMark(operator string, mark float64, scale *Scale) (string, any, bool) {
	normalizer := c.ScoreNormalizer
	if normalizer == nil {
		return operator, mark, true
	}
	if normalizer.Action == NormalizerMapping {
		return "", nil, false
	}
	normalized := ApplyNormalizer(normalizer, NumberScore(mark))
	if normalized.Number == nil || math.IsNaN(*normalized.Number) || math.IsInf(*normalized.Number, 0) {
		return "", nil, false
	}
	if scale != nil {
		bottom := ApplyNormalizer(normalizer, NumberScore(scale.Min))
		top := ApplyNormalizer(normalizer, NumberScore(scale.Max))
		if bottom.Number == nil || top.Number == nil || *bottom.Number == *top.Number ||
			(mark != scale.Min && *normalized.Number == *bottom.Number) {
			return "", nil, false
		}
	}
	if (normalizer.Action == NormalizerMultiply || normalizer.Action == NormalizerDivide) &&
		normalizer.Value != nil && *normalizer.Value < 0 {
		switch operator {
		case OperatorGreaterOrEqual:
			operator = OperatorLessOrEqual
		case OperatorLessOrEqual:
			operator = OperatorGreaterOrEqual
		}
	}
	return operator, *normalized.Number, true
}

// scaleEntryThreshold is the default pass mark for a scale score: 0.8 of the top when that
// lies within [Min, Max] (1 to 5 gives 4), else Min + 0.8 of the range, so a negative scale
// or one far from zero still gets a mark inside it.
func scaleEntryThreshold(scale *Scale) float64 {
	v := scale.Max * defaultScoreThreshold
	if v < scale.Min || v > scale.Max {
		v = scale.Min + (scale.Max-scale.Min)*defaultScoreThreshold
	}
	return clampToScale(roundMark(v), scale)
}

// reversedScaleEntryThreshold is the default pass mark for a lower-is-better scale score:
// scaleEntryThreshold mirrored about the middle of the scale (1 to 5 gives 2).
func reversedScaleEntryThreshold(scale *Scale) float64 {
	return clampToScale(roundMark(scale.Min+scale.Max-scaleEntryThreshold(scale)), scale)
}

// roundMark rounds a pass mark to four decimals, so float arithmetic such as 1 - 0.8 gives
// the mark a person would write.
func roundMark(v float64) float64 {
	return math.Round(v*1e4) / 1e4
}

// clampToScale keeps a mark inside the scale, since rounding can step past the end of a
// very narrow one.
func clampToScale(v float64, scale *Scale) float64 {
	return math.Min(math.Max(v, scale.Min), scale.Max)
}

// defaultScale returns the scale to use for a style, filling the default range when a
// scale score has none.
func defaultScale(style GradingStyle, scale *Scale) *Scale {
	if style == GradingStyleScale && scale == nil {
		return &Scale{Min: defaultScaleMin, Max: defaultScaleMax}
	}
	return scale
}

func (c *AIConfig) applyDefaults() {
	c.Scale = defaultScale(c.GradingStyle, c.Scale)
	c.applyCriteriaDefaults(c.GradingStyle, c.Scale)
}

func (c *ProgrammaticConfig) applyDefaults() {
	c.applyCriteriaDefaults(c.ResponseType, nil)
}

func (c *APIConfig) applyDefaults() {
	c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
	if c.Concurrency == 0 {
		c.Concurrency = defaultAPIConcurrency
	}
	c.applyCriteriaDefaults(GradingStyleNumber, nil)
}

func (c *StatisticalConfig) applyDefaults() {
	c.applyCriteriaDefaults(GradingStyleNumber, nil)
}

func (c *HumanConfig) applyDefaults() {
	c.Scale = defaultScale(c.EvaluationType, c.Scale)
	c.applyCriteriaDefaults(c.EvaluationType, c.Scale)
}

// ----------------------------------------------------------------------------
// Validation
// ----------------------------------------------------------------------------

// Validate checks an AI judge config.
func (c *AIConfig) Validate() error {
	if strings.TrimSpace(c.Instructions) == "" {
		return errors.New("instructions is required")
	}
	if err := validateGradingStyle("grading_style", c.GradingStyle); err != nil {
		return err
	}
	if strings.TrimSpace(c.Provider) == "" {
		return errors.New("provider is required")
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("model is required")
	}
	if err := validateScale(c.Scale); err != nil {
		return err
	}
	return c.validateCommon(c.GradingStyle)
}

// Validate checks a programmatic config. Compiling the code is the sandbox's job.
func (c *ProgrammaticConfig) Validate() error {
	if strings.TrimSpace(c.Code) == "" {
		return errors.New("code is required")
	}
	if err := validateGradingStyle("response_type", c.ResponseType); err != nil {
		return err
	}
	return c.validateCommon(c.ResponseType)
}

// Validate checks an API evaluator config.
func (c *APIConfig) Validate() error {
	if !apiMethods[c.Method] {
		return fmt.Errorf("method: unsupported HTTP method %q", c.Method)
	}
	if strings.TrimSpace(c.URL) == "" {
		return errors.New("url is required")
	}
	parsed, err := url.Parse(c.URL)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("url: must be http or https")
	}
	if parsed.Host == "" {
		return errors.New("url: host is required")
	}
	if strings.TrimSpace(c.OutputMapping.Score) == "" {
		return errors.New("output_mapping.score is required")
	}
	if c.Concurrency < 0 {
		return errors.New("concurrency: must not be negative")
	}
	if c.TimeoutMs < 0 {
		return errors.New("timeout_ms: must not be negative")
	}
	// Larger values wrap when converted to a time.Duration.
	if int64(c.TimeoutMs) > int64(math.MaxInt64/int64(time.Millisecond)) {
		return errors.New("timeout_ms: too large")
	}
	for i, header := range c.Headers {
		if strings.TrimSpace(header.Key) == "" {
			return fmt.Errorf("headers[%d].key is required", i)
		}
		// Checked here as well as when a config is stored, so no path that builds an
		// evaluator from a config can resolve a reference.
		if header.Value.IsFromEnv() || header.Value.IsFromVault() || header.Value.IsFromSecret() {
			return fmt.Errorf("header %q: %w", header.Key, errSecretReference)
		}
	}
	return c.validateCommon(GradingStyleNumber)
}

// Validate checks a statistical config.
func (c *StatisticalConfig) Validate() error {
	return c.validateCommon(GradingStyleNumber)
}

// Validate checks a human evaluator config.
func (c *HumanConfig) Validate() error {
	if err := validateGradingStyle("evaluation_type", c.EvaluationType); err != nil {
		return err
	}
	if err := validateScale(c.Scale); err != nil {
		return err
	}
	return c.validateCommon(c.EvaluationType)
}

func validateGradingStyle(field string, style GradingStyle) error {
	switch style {
	case GradingStyleYesNo, GradingStyleScale, GradingStyleMultiselect, GradingStyleNumber:
		return nil
	}
	return fmt.Errorf("%s: unknown value %q", field, style)
}

func validateScale(scale *Scale) error {
	if scale != nil && scale.Min >= scale.Max {
		return errors.New("scale: min must be less than max")
	}
	return nil
}

// validateCommon checks the fields every evaluator type shares.
func (c *CommonConfig) validateCommon(style GradingStyle) error {
	entry := c.PassCriteria.EntryLevel
	if style == GradingStyleMultiselect && len(entry.Options) == 0 {
		return fmt.Errorf("%s.options: a multiselect score needs at least one option", errPrefixEntryLevel)
	}
	if entry.Name != CriterionScore {
		return fmt.Errorf("%s.name: must be %q", errPrefixEntryLevel, CriterionScore)
	}
	if entry.Operator == "" && entry.Value == nil {
		return fmt.Errorf("%s: set an explicit criterion, since no default holds the pass boundary under this score normalizer", errPrefixEntryLevel)
	}
	if err := validateCriterion(errPrefixEntryLevel, entry, true); err != nil {
		return err
	}
	run := c.PassCriteria.RunLevel
	switch run.Name {
	case RunCriterionMeanScore, RunCriterionMedianScore, RunCriterionMinimumScore, RunCriterionMaximumScore, RunCriterionQueriesPassed:
	default:
		return fmt.Errorf("%s.name: unknown value %q", errPrefixRunLevel, run.Name)
	}
	if err := validateCriterion(errPrefixRunLevel, run, false); err != nil {
		return err
	}
	return validateNormalizer(c.ScoreNormalizer)
}

// validateCriterion checks that the operator is known and the value fits it. Only an
// entry-level criterion may use "is one of", since run-level aggregates are numbers.
func validateCriterion(prefix string, criterion Criterion, allowIsOneOf bool) error {
	switch criterion.Operator {
	case OperatorGreater, OperatorLess, OperatorGreaterOrEqual, OperatorLessOrEqual:
		if !isNumber(criterion.Value) {
			return fmt.Errorf("%s.value: must be a number for operator %q", prefix, criterion.Operator)
		}
	case OperatorEqual, OperatorNotEqual:
		if !allowIsOneOf {
			if !isNumber(criterion.Value) {
				return fmt.Errorf("%s.value: must be a number for operator %q", prefix, criterion.Operator)
			}
			return nil
		}
		switch criterion.Value.(type) {
		case string, bool:
		default:
			if !isNumber(criterion.Value) {
				return fmt.Errorf("%s.value: must be a string, number or boolean for operator %q", prefix, criterion.Operator)
			}
		}
	case OperatorIsOneOf:
		if !allowIsOneOf {
			return fmt.Errorf("%s.operator: %q is not allowed here", prefix, criterion.Operator)
		}
		if !isNonEmptyStringList(criterion.Value) {
			return fmt.Errorf("%s.value: must be a non-empty list of strings for operator %q", prefix, criterion.Operator)
		}
	default:
		return fmt.Errorf("%s.operator: unknown operator %q", prefix, criterion.Operator)
	}
	return nil
}

func validateNormalizer(normalizer *ScoreNormalizer) error {
	if normalizer == nil {
		return nil
	}
	switch normalizer.Action {
	case NormalizerMultiply, NormalizerAdd, NormalizerSubtract:
		if normalizer.Value == nil {
			return fmt.Errorf("%s: action %q needs a value", errPrefixScoreNormalizer, normalizer.Action)
		}
	case NormalizerDivide:
		if normalizer.Value == nil {
			return fmt.Errorf("%s: action %q needs a value", errPrefixScoreNormalizer, normalizer.Action)
		}
		if *normalizer.Value == 0 {
			return fmt.Errorf("%s: cannot divide by zero", errPrefixScoreNormalizer)
		}
	case NormalizerMapping:
		if len(normalizer.Mapping) == 0 {
			return fmt.Errorf("%s: action %q needs at least one mapping entry", errPrefixScoreNormalizer, normalizer.Action)
		}
	default:
		return fmt.Errorf("%s: unknown action %q", errPrefixScoreNormalizer, normalizer.Action)
	}
	return nil
}

// isNumber reports whether v is a numeric value, in any form a Go caller or the JSON
// decoder can produce.
func isNumber(v any) bool {
	switch v.(type) {
	case float64, float32, int, int32, int64, json.Number:
		return true
	}
	return false
}

// isNonEmptyStringList reports whether v is a list holding only strings.
func isNonEmptyStringList(v any) bool {
	switch list := v.(type) {
	case []string:
		return len(list) > 0
	case []any:
		if len(list) == 0 {
			return false
		}
		for _, item := range list {
			if _, ok := item.(string); !ok {
				return false
			}
		}
		return true
	}
	return false
}
