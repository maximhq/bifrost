package suggestrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var signalKinds = []string{"refund", "invoice", "billing"}

// signalSpace embeds each test signal on an axis of its own, so signals are
// told apart, and everything else as fakeSpace does.
type signalSpace struct{ *fakeSpace }

func (s signalSpace) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out, err := s.fakeSpace.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	for i, t := range texts {
		for j, name := range []string{"trait alpha", "trait beta", "trait gamma", "trait delta"} {
			if strings.Contains(strings.ToLower(t), name) {
				out[i] = axis([]int{3, 4, 6, 2}[j])
			}
		}
	}
	return out, nil
}

// signalLLM writes one example per group, and answers signal calls from a
// script, recording the signal prompts it was sent.
type signalLLM struct {
	mu       sync.Mutex
	signals  string // the signal step's answer; empty fails the call
	failKind string // a group whose example call fails
	prompts  []string
}

func (l *signalLLM) CompleteJSON(_ context.Context, messages []suggest.Message) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Contains(messages[0].Content, `{"signals"`) {
		l.prompts = append(l.prompts, messages[1].Content)
		if l.signals == "" {
			return "", errors.New("provider unavailable")
		}
		return l.signals, nil
	}
	for _, kind := range signalKinds {
		if strings.Contains(messages[1].Content, kind) {
			if kind == l.failKind {
				return "", errors.New("provider unavailable")
			}
			return fmt.Sprintf(`{"coherent":true,"examples":["Handle a %s request end to end"]}`, kind), nil
		}
	}
	return "", errors.New("unexpected prompt")
}

func signalAnswer(signals ...string) string {
	return `{"signals": [` + strings.Join(signals, ",") + `]}`
}

func signalRows(t *testing.T, store logstore.LogStore) map[string]logstore.ComplexitySuggestion {
	t.Helper()
	rows, err := store.ListComplexitySuggestions(context.Background(), logstore.ComplexitySuggestionFilter{})
	require.NoError(t, err)
	out := map[string]logstore.ComplexitySuggestion{}
	for _, r := range rows {
		if r.Category == logstore.ComplexitySuggestionCategorySignal {
			out[r.Phrases()[0]] = r
		}
	}
	return out
}

func signalRunSettings(id string, now time.Time) Settings {
	s := settings(id, now)
	s.Mode, s.MaxPerTier, s.MaxSignalsPerTier = suggest.ModeExamples, 60, 30
	s.Signals = map[string][]string{"SIMPLE": {"An existing simple trait"}}
	s.Definitions = map[string]string{"SIMPLE": "One short answer."}
	return s
}

// Three groups the decision model sends to COMPLEX belong in SIMPLE: the run
// writes their examples, then asks once for SIMPLE's signals (the other
// tiers got no groups, so they are not asked) and keeps each signal as a row
// of its own, carrying the requests of the groups it describes. Across runs
// a signal written again refreshes its row, a dismissed one is not written
// again and is shown to the model as declined, and an open one not written
// again is superseded.
func TestRunWritesSignalsForADecisionRouter(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	base := &fakeSpace{live: []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Answer a direct everyday question", Vector: axis(5)}}}
	for i, kind := range signalKinds {
		base.addRouted(kind, i, 12+i, now.Add(-time.Hour), "COMPLEX")
	}
	space := signalSpace{base}
	alpha := `{"text": "Trait alpha of the work", "groups": [1, 2]}`
	beta := `{"text": "Trait beta of the work", "groups": [1, 3]}`
	gamma := `{"text": "Trait gamma of the work", "groups": [2, 3]}`

	llm := &signalLLM{signals: signalAnswer(alpha, beta)}
	first, err := Run(ctx, space, store, texts, llm, signalRunSettings("first", now))
	require.NoError(t, err)
	require.Len(t, llm.prompts, 1, "only SIMPLE got groups")
	assert.Contains(t, llm.prompts[0], "Tier: SIMPLE")
	assert.Contains(t, llm.prompts[0], "- An existing simple trait")
	assert.Contains(t, llm.prompts[0], "Group 3 (12 requests).", "groups come heaviest first")
	assert.EqualValues(t, 5, first.Run.Created, "three groups and two signals")
	assert.Empty(t, first.Run.Error)

	rows := signalRows(t, store)
	require.Len(t, rows, 2)
	a := rows["Trait alpha of the work"]
	assert.Equal(t, "SIMPLE", a.Tier)
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, a.Status)
	assert.Empty(t, a.Centroid)
	assert.EqualValues(t, 14+13, a.RequestCount, "the two heaviest groups")
	assert.Equal(t, map[string]int64{"COMPLEX": 27}, a.CurrentRouting())
	ids := a.ExampleLogIDs()
	require.NotEmpty(t, ids)
	assert.True(t, strings.HasPrefix(ids[0], "billing-") && strings.HasPrefix(ids[1], "invoice-"), "each group's most typical request first: %v", ids)

	// Dismiss beta; the next run writes alpha, beta and gamma.
	_, err = store.UpdateComplexitySuggestionStatus(ctx, rows["Trait beta of the work"].ID, logstore.ComplexitySuggestionStatusOpen, logstore.ComplexitySuggestionStatusDismissed, &now)
	require.NoError(t, err)
	llm = &signalLLM{signals: signalAnswer(alpha, beta, gamma)}
	second, err := Run(ctx, space, store, texts, llm, signalRunSettings("second", now.Add(time.Hour)))
	require.NoError(t, err)
	assert.Contains(t, llm.prompts[0], "Declined signals, not to be written again:\n- Trait beta of the work")
	rows = signalRows(t, store)
	assert.Equal(t, a.ID, rows["Trait alpha of the work"].ID, "refreshed in place")
	assert.Equal(t, logstore.ComplexitySuggestionStatusDismissed, rows["Trait beta of the work"].Status)
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, rows["Trait gamma of the work"].Status)
	assert.EqualValues(t, 1, second.Run.Created, "gamma; beta is declined and dropped as a repeat")

	// A failed signal call keeps the open signals and is noted on the run.
	llm = &signalLLM{}
	third, err := Run(ctx, space, store, texts, llm, signalRunSettings("third", now.Add(2*time.Hour)))
	require.NoError(t, err)
	assert.Contains(t, third.Run.Error, "signals for 1 of 3 tiers failed")
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, signalRows(t, store)["Trait gamma of the work"].Status)

	// A run that writes gamma alone supersedes alpha.
	llm = &signalLLM{signals: signalAnswer(gamma)}
	_, err = Run(ctx, space, store, texts, llm, signalRunSettings("fourth", now.Add(3*time.Hour)))
	require.NoError(t, err)
	rows = signalRows(t, store)
	assert.Equal(t, logstore.ComplexitySuggestionStatusSuperseded, rows["Trait alpha of the work"].Status)
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, rows["Trait gamma of the work"].Status)

	// A run that writes no signals (the router is semantic now) leaves none
	// open.
	off := signalRunSettings("fifth", now.Add(4*time.Hour))
	off.Mode, off.MaxSignalsPerTier = suggest.ModePhrases, 0
	_, err = Run(ctx, space, store, texts, &signalLLM{}, off)
	require.NoError(t, err)
	assert.Equal(t, logstore.ComplexitySuggestionStatusSuperseded, signalRows(t, store)["Trait gamma of the work"].Status)
}

// A group whose call failed this run is not known to the signal step, so a
// signal it backed may not be written again: while any group failed, the
// run's signals are written and refreshed, but no open one is superseded.
func TestRunKeepsOpenSignalsWhileAGroupFailed(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	base := &fakeSpace{live: []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Answer a direct everyday question", Vector: axis(5)}}}
	for i, kind := range signalKinds {
		base.addRouted(kind, i, 12+i, now.Add(-time.Hour), "COMPLEX")
	}
	space := signalSpace{base}
	alpha := `{"text": "Trait alpha of the work", "groups": [1, 2]}`
	beta := `{"text": "Trait beta of the work", "groups": [1, 3]}`
	_, err := Run(ctx, space, store, texts, &signalLLM{signals: signalAnswer(alpha, beta)}, signalRunSettings("first", now))
	require.NoError(t, err)
	require.Len(t, signalRows(t, store), 2)

	// The refund group fails; the two left back alpha only.
	llm := &signalLLM{signals: signalAnswer(alpha), failKind: "refund"}
	second, err := Run(ctx, space, store, texts, llm, signalRunSettings("second", now.Add(time.Hour)))
	require.NoError(t, err)
	assert.Contains(t, second.Run.Error, "1 of 3 clusters failed")
	require.Len(t, llm.prompts, 1)
	rows := signalRows(t, store)
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, rows["Trait alpha of the work"].Status)
	assert.Equal(t, logstore.ComplexitySuggestionStatusOpen, rows["Trait beta of the work"].Status, "kept for the next run")
	assert.EqualValues(t, 0, second.Run.Superseded)

	// With every group answering again, beta not written again is superseded.
	_, err = Run(ctx, space, store, texts, &signalLLM{signals: signalAnswer(alpha)}, signalRunSettings("third", now.Add(2*time.Hour)))
	require.NoError(t, err)
	assert.Equal(t, logstore.ComplexitySuggestionStatusSuperseded, signalRows(t, store)["Trait beta of the work"].Status)
}

// Accepting a signal adds it to one tier's criteria, which refuses an item
// another tier lists and one longer than a criteria item may be. So a run
// keeps none of those: a signal written for two tiers describes groups in
// both and tells neither apart, so it is dropped from both.
func TestPlaceableSignals(t *testing.T) {
	signal := func(text string) suggest.Signal { return suggest.Signal{Text: text, Groups: []int{0, 1}} }
	long := strings.Repeat("w", configstore.MaxComplexityDecisionCriteriaItemCharacters+1)
	results := []suggest.SignalResult{
		{Signals: []suggest.Signal{signal("Weigh a few dependent steps"), signal("Recall one stored fact"), signal(long)}},
		{Signals: []suggest.Signal{signal("weigh a  few dependent STEPS"), signal("Compare several options")}},
		{Signals: []suggest.Signal{signal("Plan a multi-stage change")}},
	}
	existing := map[string][]string{"COMPLEX": {"compare  SEVERAL options"}}
	dropped := placeableSignals(results, []string{"SIMPLE", "MEDIUM", "COMPLEX"}, existing)
	texts := func(r suggest.SignalResult) []string {
		var out []string
		for _, s := range r.Signals {
			out = append(out, s.Text)
		}
		return out
	}
	assert.Equal(t, []string{"Recall one stored fact"}, texts(results[0]))
	assert.Empty(t, texts(results[1]))
	assert.Equal(t, []string{"Plan a multi-stage change"}, texts(results[2]))
	assert.Equal(t, 4, dropped)

	// What the run keeps, accepted on the same guidance, is accepted whole:
	// the accept path refuses a signal another tier lists, so the run must
	// already have dropped every such signal, whatever its case or spacing.
	decision := &complexity.DecisionConfig{Criteria: map[string]configstore.ComplexityDecisionTierCriteria{
		"COMPLEX": {Signals: []string{"compare  SEVERAL options"}},
	}}
	accepted := map[string][]string{}
	for i, tier := range []string{"SIMPLE", "MEDIUM", "COMPLEX"} {
		if kept := texts(results[i]); len(kept) > 0 {
			accepted[tier] = kept
		}
	}
	_, _, signals, err := complexity.AppendDecisionCriteria(decision, nil, accepted)
	require.NoError(t, err)
	assert.Equal(t, accepted, signals.Added)
	assert.Empty(t, signals.Skipped)
}

// The run's bound on a tier's signals counts only the signals it can store:
// ones too long, or listed by another tier, are dropped first, so they do not
// take the room of a valid signal the model wrote after them.
func TestRunBoundsSignalsAfterDroppingThoseItCannotStore(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	base := &fakeSpace{live: []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Answer a direct everyday question", Vector: axis(5)}}}
	for i, kind := range signalKinds {
		base.addRouted(kind, i, 12+i, now.Add(-time.Hour), "COMPLEX")
	}
	// Too long to store, in few enough words not to read as pasted text.
	long := func(text string) string {
		text += strings.Repeat(" counterintuitively", 15)
		require.Greater(t, len(text), configstore.MaxComplexityDecisionCriteriaItemCharacters)
		return fmt.Sprintf(`{"text": %q, "groups": [1, 2]}`, text)
	}
	llm := &signalLLM{signals: signalAnswer(
		long("Trait alpha of the work"),
		`{"text": "Trait beta of the work", "groups": [1, 3]}`,
		long("Trait gamma of the work"),
		`{"text": "Trait delta of the work", "groups": [2, 3]}`,
	)}
	s := signalRunSettings("bound", now)
	s.Signals = map[string][]string{"SIMPLE": {"An existing simple trait"}, "MEDIUM": {"Trait beta of the work"}}
	_, err := Run(ctx, signalSpace{base}, store, texts, llm, s)
	require.NoError(t, err)
	require.Len(t, llm.prompts, 1)
	rows := signalRows(t, store)
	var written []string
	for text := range rows {
		written = append(written, text)
	}
	assert.Equal(t, []string{"Trait delta of the work"}, written)
}

// A signal the user accepted and later removed from the router is not written
// again, and does not take the room of one the model wrote after it.
func TestRunBoundsSignalsAfterDroppingAcceptedOnes(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	base := &fakeSpace{live: []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Answer a direct everyday question", Vector: axis(5)}}}
	for i, kind := range signalKinds {
		base.addRouted(kind, i, 12+i, now.Add(-time.Hour), "COMPLEX")
	}
	space := signalSpace{base}
	alpha := `{"text": "Trait alpha of the work", "groups": [1, 2]}`
	_, err := Run(ctx, space, store, texts, &signalLLM{signals: signalAnswer(alpha)}, signalRunSettings("first", now))
	require.NoError(t, err)
	accepted := signalRows(t, store)["Trait alpha of the work"]
	_, err = store.UpdateComplexitySuggestionStatus(ctx, accepted.ID, logstore.ComplexitySuggestionStatusOpen, logstore.ComplexitySuggestionStatusAccepted, &now)
	require.NoError(t, err)

	// The router no longer lists alpha; the model writes it first, then three new ones.
	llm := &signalLLM{signals: signalAnswer(alpha,
		`{"text": "Trait beta of the work", "groups": [1, 3]}`,
		`{"text": "Trait gamma of the work", "groups": [2, 3]}`,
		`{"text": "Trait delta of the work", "groups": [2, 3]}`,
	)}
	require.Equal(t, 3, suggest.SignalLimit(30-1))
	_, err = Run(ctx, space, store, texts, llm, signalRunSettings("second", now.Add(time.Hour)))
	require.NoError(t, err)
	rows := signalRows(t, store)
	assert.Equal(t, logstore.ComplexitySuggestionStatusAccepted, rows["Trait alpha of the work"].Status)
	var open []string
	for text, row := range rows {
		if row.Status == logstore.ComplexitySuggestionStatusOpen {
			open = append(open, text)
		}
	}
	assert.ElementsMatch(t, []string{"Trait beta of the work", "Trait gamma of the work", "Trait delta of the work"}, open)
}

// A tier full of signals is not asked, and a run without a signal bound, or a
// semantic router's, asks for none.
func TestRunAsksForSignalsOnlyWithRoom(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	base := &fakeSpace{live: []complexity.SuggestionPhrase{{Tier: "SIMPLE", Text: "Answer a direct everyday question", Vector: axis(5)}}}
	for i, kind := range signalKinds {
		base.addRouted(kind, i, 12, now.Add(-time.Hour), "COMPLEX")
	}
	answer := signalAnswer(`{"text": "Trait alpha of the work", "groups": [1, 2]}`)

	full := signalRunSettings("full", now)
	full.MaxSignalsPerTier = 1 // SIMPLE already holds one
	off := signalRunSettings("off", now)
	off.MaxSignalsPerTier = 0
	for name, s := range map[string]Settings{"full": full, "off": off} {
		llm := &signalLLM{signals: answer}
		_, err := Run(ctx, signalSpace{base}, newStore(t), texts, llm, s)
		require.NoError(t, err)
		assert.Empty(t, llm.prompts, name)
	}

	estimate := EstimateRun(36, signalRunSettings("estimate", now))
	withoutSignals := EstimateRun(36, off)
	assert.Equal(t, withoutSignals.MaxModelCalls+3, estimate.MaxModelCalls, "one signal call per tier")
}

// The signal step shows only the newest declined signals, so a tier's are
// passed to it newest first, whatever order the store lists them in; one with
// no decision time goes last.
func TestDeclinedSignalsNewestFirst(t *testing.T) {
	at := func(h int) *time.Time {
		v := time.Date(2026, 11, 4, h, 0, 0, 0, time.UTC)
		return &v
	}
	row := func(text string, resolved *time.Time) logstore.ComplexitySuggestion {
		r := logstore.ComplexitySuggestion{ResolvedAt: resolved}
		_ = r.SetPhrases([]string{text})
		return r
	}
	got := declinedNewestFirst([]logstore.ComplexitySuggestion{
		row("older", at(1)), row("undated", nil), row("newest", at(3)), row("middle", at(2)),
	})
	assert.Equal(t, []string{"newest", "middle", "older", "undated"}, got)
}

func TestInterleaveTakesEveryGroupFirst(t *testing.T) {
	assert.Equal(t, []string{"a1", "b1", "a2", "b2", "a3"}, interleave([][]string{{"a1", "a2", "a3", "a4"}, {"b1", "b2"}}, 5))
	assert.Equal(t, []string{"a1", "b1", "a2"}, interleave([][]string{{"a1", "a2"}, {"b1"}}, 10))
	assert.Empty(t, interleave(nil, 4))
}
