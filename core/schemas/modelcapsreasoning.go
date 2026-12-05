package schemas

import (
	"slices"
)

// Reasoning effort labels, ascending. "none" disables reasoning entirely.
const (
	ReasoningEffortNone    = "none"
	ReasoningEffortMinimal = "minimal"
	ReasoningEffortLow     = "low"
	ReasoningEffortMedium  = "medium"
	ReasoningEffortHigh    = "high"
	ReasoningEffortXHigh   = "xhigh"
	ReasoningEffortMax     = "max"
)

// Reasoning context modes: which earlier-turn reasoning items are rendered back
// to the model. "auto" and "current_turn" are accepted by every OpenAI reasoning
// model; "all_turns" only by the families that persist reasoning across turns.
const (
	ReasoningContextAuto        = "auto"
	ReasoningContextCurrentTurn = "current_turn"
	ReasoningContextAllTurns    = "all_turns"
)

// DefaultReasoningBudgetMin is the floor used for models that take a token
// budget but publish no explicit minimum.
const DefaultReasoningBudgetMin = 1024

// baseEffortLevels are accepted by every reasoning model, and answer when
// neither the row nor the caller publishes a ladder.
var baseEffortLevels = []string{ReasoningEffortLow, ReasoningEffortMedium, ReasoningEffortHigh}

// effortLadder orders the effort labels for downgrade resolution. "none" is
// absent on purpose: it turns reasoning off rather than lowering it, so it must
// never be reached by walking down from a real effort.
var effortLadder = []string{
	ReasoningEffortMinimal, ReasoningEffortLow, ReasoningEffortMedium,
	ReasoningEffortHigh, ReasoningEffortXHigh, ReasoningEffortMax,
}

// SupportsReasoning reports whether the model reasons at all.
func (c ModelCaps) SupportsReasoning(fallback bool) bool {
	if c.record != nil && c.record.SupportsReasoning != nil {
		return *c.record.SupportsReasoning
	}
	return fallback
}

// ReasoningEffortLevels returns the effort labels the model accepts, ascending.
// Prefers the row's ladder, then the caller's name-based fallback, then the
// base set.
func (c ModelCaps) ReasoningEffortLevels(fallback *EffortControl) []string {
	if c.record != nil && len(c.record.ReasoningEffortLevels) > 0 {
		return c.record.ReasoningEffortLevels
	}
	if fallback != nil && len(fallback.Levels) > 0 {
		return fallback.Levels
	}
	return slices.Clone(baseEffortLevels)
}

// SupportsAdaptiveThinking returns true if the model supports thinking.type: "adaptive".
// Currently supported on Claude Opus 4.6, Claude Sonnet 4.6, Claude Sonnet 5+, Claude
// Opus 4.7+, and the Claude Fable/Mythos family. On Opus 4.7+, Sonnet 5+, and
// Fable/Mythos adaptive is the only thinking-on mode; on Opus 4.6 and Sonnet 4.6 it
// coexists with the deprecated budget_tokens-based extended thinking. On Fable/Mythos
// adaptive is always on and thinking:{type:"disabled"} is rejected (see IsFableFamily).
//
// Prefers the datasheet's supports_adaptive_thinking boolean, falling back to
// substring detection on the bare model name.
func (c ModelCaps) SupportsAdaptiveThinking(fallback bool) bool {
	if c.record != nil && c.record.SupportsAdaptiveThinking != nil {
		return *c.record.SupportsAdaptiveThinking
	}
	return fallback
}

// AdaptiveOnlyThinking returns true for models where budget_tokens extended
// thinking is removed (adaptive is the only thinking-on mode) and
// temperature/top_p/top_k are rejected with a 400. Covers Opus 4.7+, Sonnet 5+,
// and the Fable/Mythos family.
//
// The datasheet flags these models with supports_sampling_params == false (the
// sampling knobs and budget_tokens are removed together on the same models), so
// this reads !supports_sampling_params; falls back to substring detection.
func (c ModelCaps) AdaptiveOnlyThinking(fallback bool) bool {
	if c.record != nil && c.record.SupportsSamplingParams != nil {
		return !*c.record.SupportsSamplingParams
	}
	return fallback
}

// SupportsReasoningContentBlocks reports whether the model carries replayed
// reasoning text as content blocks rather than summary[] entries. gpt-oss reads
// content blocks; the o-series and GPT-5 read summaries. Drives both the shape
// sent on replay and which reasoning-only messages are worth sending at all.
//
// Prefers the datasheet's supports_reasoning_content_blocks boolean, falling
// back to name detection.
func (c ModelCaps) SupportsReasoningContentBlocks(fallback bool) bool {
	if c.record != nil && c.record.SupportsReasoningContentBlocks != nil {
		return *c.record.SupportsReasoningContentBlocks
	}
	return fallback
}

// baseReasoningContexts are accepted by every OpenAI reasoning model, and
// answer when neither the row nor the caller publishes a list.
var baseReasoningContexts = []string{ReasoningContextAuto, ReasoningContextCurrentTurn}

// SupportedReasoningContexts returns the reasoning.context values the model
// accepts. Prefers the row's list, then the caller's name-based fallback, then
// the base set. OpenAI documents "all_turns" as the GPT-5.6 default with
// earlier models defaulting to "current_turn"
// (https://developers.openai.com/api/docs/guides/reasoning); a model that
// rejects a value answers 400 "Supported values are: 'auto' and
// 'current_turn'", so a request value outside the list has to be dropped
// before dispatch.
func (c ModelCaps) SupportedReasoningContexts(fallback []string) []string {
	if c.record != nil && len(c.record.SupportedReasoningContexts) > 0 {
		return c.record.SupportedReasoningContexts
	}
	if len(fallback) > 0 {
		return fallback
	}
	return slices.Clone(baseReasoningContexts)
}

// SupportsReasoningEffort reports whether the model takes a categorical effort
// label on the wire (Gemini's thinkingLevel, OpenAI's reasoning.effort). Models
// exposing only a numeric budget need the effort converted before sending.
//
// Prefers the row's explicit flag, then treats a published effort ladder as
// asserting the surface exists; fallback answers when the row is silent.
func (c ModelCaps) SupportsReasoningEffort(fallback bool) bool {
	if c.record == nil {
		return fallback
	}
	if c.record.SupportsReasoningEffort != nil {
		return *c.record.SupportsReasoningEffort
	}
	if len(c.record.ReasoningEffortLevels) > 0 {
		return true
	}
	return fallback
}

// NormalizeReasoningEffort maps a requested effort onto one the model accepts,
// downgrading to the nearest supported level when the exact label is rejected.
func (c ModelCaps) NormalizeReasoningEffort(effort string, fallback *EffortControl) string {
	var renames map[string]string
	switch {
	case c.record != nil && c.record.ReasoningEffortRenames != nil:
		renames = c.record.ReasoningEffortRenames
	case fallback != nil:
		renames = fallback.Renames
	}
	if renamed, ok := renames[effort]; ok {
		return renamed
	}
	return c.ClampReasoningEffort(effort, fallback)
}

// ClampReasoningEffort snaps effort onto the model's published levels without
// applying the rename table, for values an earlier pass already renamed.
func (c ModelCaps) ClampReasoningEffort(effort string, fallback *EffortControl) string {
	levels := c.ReasoningEffortLevels(fallback)
	if slices.Contains(levels, effort) {
		return effort
	}
	// A rename target is the row's own spelling of a valid value; a ladder
	// without it is the wrong oracle, not the value.
	if c.renamesToEffort(effort) {
		return effort
	}
	// Snap onto the nearest rung the model actually publishes. Hard-coding
	// "high"/"low" as targets breaks on a ladder that omits them — ["medium",
	// "high"] would take a requested "minimal" down to a rejected "low".
	//
	// Ties break upward, so a clamp never silently spends less reasoning than
	// the caller asked for: on ["low","high"], a requested "medium" resolves to
	// "high" rather than "low".
	rank := slices.Index(effortLadder, effort)
	if rank < 0 {
		return effort
	}
	// A row publishing a single level accepts only that label; it cannot be ranked.
	if len(levels) == 1 && c.activeEffortLabel(levels[0]) {
		return levels[0]
	}
	best, bestDistance := "", 0
	for _, candidate := range levels {
		if !c.activeEffortLabel(candidate) {
			continue
		}
		idx := slices.Index(effortLadder, candidate)
		if idx < 0 {
			continue
		}
		distance := idx - rank
		if distance < 0 {
			distance = -distance
		}
		if best == "" || distance < bestDistance || (distance == bestDistance && idx > rank) {
			best, bestDistance = candidate, distance
		}
	}
	if best == "" {
		// No published rung is rankable: fall back to the row's first active
		// label, so the value sent belongs to the row's published levels.
		for _, candidate := range levels {
			if c.activeEffortLabel(candidate) {
				return candidate
			}
		}
		return effort
	}
	return best
}

// renamesToEffort reports whether effort is a target of the row's rename map —
// the wire label the row itself publishes for some canonical value.
func (c ModelCaps) renamesToEffort(effort string) bool {
	if c.record == nil {
		return false
	}
	for _, label := range c.record.ReasoningEffortRenames {
		if label == effort {
			return true
		}
	}
	return false
}

// activeEffortLabel reports whether a published label is an active rung: the
// disabled spelling only counts when the row cannot disable reasoning.
func (c ModelCaps) activeEffortLabel(label string) bool {
	// The canonical "none" is the disabled value itself, never an active level: no row
	// can turn it into one, so no clamp may select it.
	if label == ReasoningEffortNone {
		return false
	}
	if !c.disabledEffortLabel(label) {
		return true
	}
	return c.record != nil && c.record.SupportsReasoningDisable != nil && !*c.record.SupportsReasoningDisable
}

// IsDisabledEffortLabel reports whether label is the row's spelling of the
// disabled state: "none", or the row's rename target for it. A row can spell
// "none" in its own dialect (none -> off), so a guard that must catch an explicit
// disable cannot test the literal value alone.
func (c ModelCaps) IsDisabledEffortLabel(label string) bool {
	if label == ReasoningEffortNone {
		return true
	}
	target, ok := c.EffortLabelFor(ReasoningEffortNone)
	return ok && target == label
}

// disabledEffortLabel is IsDisabledEffortLabel for the checks in this package.
func (c ModelCaps) disabledEffortLabel(label string) bool {
	return c.IsDisabledEffortLabel(label)
}

// EffortLabelFor returns the row's wire label for a canonical effort value
// when reasoning_effort_renames translates it.
func (c ModelCaps) EffortLabelFor(canonical string) (string, bool) {
	if c.record == nil {
		return "", false
	}
	label, ok := c.record.ReasoningEffortRenames[canonical]
	return label, ok
}

// ReasoningBudgetRange returns the model's allowed thinking-budget range. ok is
// false when no range is known, in which case callers should skip validation
// rather than enforce the returned defaults.
func (c ModelCaps) ReasoningBudgetRange(defaultMax int, fallback *BudgetControl) (min, max int, ok bool) {
	var b *BudgetControl
	if c.record != nil {
		b = c.record.ReasoningBudget
	}
	if b == nil || (b.Min == nil && b.Max == nil) {
		b = fallback
	}
	if b != nil && (b.Min != nil || b.Max != nil) {
		min, max = DefaultReasoningBudgetMin, defaultMax
		if b.Min != nil {
			min = *b.Min
		}
		if b.Max != nil {
			max = *b.Max
		}
		return min, max, true
	}
	return DefaultReasoningBudgetMin, defaultMax, false
}

// SupportsReasoningBudget reports whether the model accepts a token thinking
// budget. Models that answer false take only an effort level, so a budget has to
// be translated to the nearest level before it reaches the wire.
func (c ModelCaps) SupportsReasoningBudget(fallback bool) bool {
	if c.record != nil && c.record.SupportsReasoningBudget != nil {
		return *c.record.SupportsReasoningBudget
	}
	return fallback
}

// NamesReasoningEffort reports whether label is a level a caller can reason at: one
// the row publishes, one on the canonical ladder, or the row's own wire spelling of
// an ACTIVE level (a rename target whose source is not the disabled state). A label
// naming none of those is a dialect spelling of something else rather than an effort
// the model reasons at.
func (c ModelCaps) NamesReasoningEffort(label string, fallback *EffortControl) bool {
	if slices.Contains(c.ReasoningEffortLevels(fallback), label) {
		return true
	}
	if slices.Contains(effortLadder, label) {
		return true
	}
	// A row can rename an active level onto its own word (high -> deep); that word
	// names the level, so a default written with it is still an effort. A rename whose
	// source is the disabled state names the absence of reasoning instead.
	var renames map[string]string
	switch {
	case c.record != nil && c.record.ReasoningEffortRenames != nil:
		renames = c.record.ReasoningEffortRenames
	case fallback != nil:
		renames = fallback.Renames
	}
	for from, to := range renames {
		if to != label {
			continue
		}
		if from != ReasoningEffortNone && slices.Contains(effortLadder, from) {
			return true
		}
	}
	return false
}

// CanDisableReasoning reports whether the model accepts an explicit "off".
// Models that reject it need the thinking config omitted entirely.
func (c ModelCaps) CanDisableReasoning(fallback bool) bool {
	if c.record != nil && c.record.SupportsReasoningDisable != nil {
		return *c.record.SupportsReasoningDisable
	}
	return fallback
}

// DefaultReasoningEffort returns the effort the model applies when a request omits
// it. "none" means the model does not reason by default; "" means it never reasons.
func (c ModelCaps) DefaultReasoningEffort(fallback string) string {
	if c.record != nil && c.record.DefaultReasoningEffort != nil {
		return *c.record.DefaultReasoningEffort
	}
	return fallback
}

// SupportsBetweenToolsThinking reports whether the model accepts
// thinking:{type:"between_tools"}, which turns off up-front thinking.
func (c ModelCaps) SupportsBetweenToolsThinking(fallback bool) bool {
	if c.record != nil && c.record.SupportsBetweenToolsThinking != nil {
		return *c.record.SupportsBetweenToolsThinking
	}
	return fallback
}

// SupportsThinkingDisplayUpdates reports whether the model accepts
// thinking.display:"updates", which needs the thinking-display-updates beta.
func (c ModelCaps) SupportsThinkingDisplayUpdates(fallback bool) bool {
	if c.record != nil && c.record.SupportsThinkingDisplayUpdates != nil {
		return *c.record.SupportsThinkingDisplayUpdates
	}
	return fallback
}

// SupportsDynamicReasoningBudget reports whether the model accepts a
// self-managed thinking budget (Gemini's thinkingBudget: -1) rather than an
// explicit token count.
func (c ModelCaps) SupportsDynamicReasoningBudget(fallback bool) bool {
	if c.record != nil && c.record.SupportsDynamicReasoningBudget != nil {
		return *c.record.SupportsDynamicReasoningBudget
	}
	return fallback
}

// ---- Name-based fallbacks, relocated verbatim from the provider packages ----

// LowestActiveReasoningEffort returns the level an always-reasoning model receives
// in place of a request that asked to disable reasoning: the first level the row
// publishes that is not merely a spelling of the disabled state. It scans the
// published ladder in order rather than clamping "minimal" onto it, because a clamp
// can only rank the canonical labels and would skip a row's own lowest rung
// ("shallow") for a higher one it can rank; when the ladder is empty, the fallback
// ladder answers instead.
//
// "Active" is decided by the effective disable decision, CanDisableReasoning with
// this caller's fallback, not the row's flag alone: a row that leaves
// supports_reasoning_disable unset inherits the answer from the fallback, and a row
// that cannot disable reasoning publishes its none-rename target as a real rung —
// exactly where the correction belongs. ClampReasoningEffort keeps answering from
// activeEffortLabel, which reads the row's flag because an EffortControl carries no
// disable decision; that is why this helper asks the caller instead of delegating.
func (c ModelCaps) LowestActiveReasoningEffort(fallback *EffortControl, canDisable bool) string {
	for _, candidate := range c.ReasoningEffortLevels(fallback) {
		// The canonical "none" is the disabled value itself, never an active level,
		// even on a row where every other spelling is eligible.
		if candidate == ReasoningEffortNone {
			continue
		}
		// A disabled spelling is only a usable rung on a row that cannot disable
		// reasoning, where it is what the row calls its lowest active level.
		if !c.IsDisabledEffortLabel(candidate) || !canDisable {
			return candidate
		}
	}
	// Every published level spells the disabled state on a row that can disable, so
	// no rung qualifies: clamp instead, which skips those spellings itself.
	return c.ClampReasoningEffort(ReasoningEffortMinimal, fallback)
}
