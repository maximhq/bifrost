package suggestrun

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggest"
)

// A decision-model router's run writes signals after its groups: each tier
// the run moved groups into is asked, once, for the traits those groups
// share (suggest.SuggestSignals). Each signal is its own suggestion row
// (logstore.ComplexitySuggestionCategorySignal), so it is accepted or
// dismissed on its own.
//
// Reconciliation is by tier and text, since a signal has no cluster to match
// by centroid: a run that writes a signal an open row holds refreshes that
// row; one a user accepted or dismissed is not written again (a dismissed
// signal is shown to the model as declined, so a rewording is dropped too);
// and an open signal row this run did not write again is superseded, unless
// its tier's call or any group's call failed, in which case it is left for
// the next run.

// signalCallsPerRun bounds a run's signal calls: one per tier.
var signalCallsPerRun = len(complexity.OrderedTiers())

// signalGroup is one group behind a tier's signal step.
type signalGroup struct {
	suggestion suggest.Suggestion
	input      suggest.SignalGroup
}

// signalPlan is what one run's signal step wrote.
type signalPlan struct {
	writes                         []logstore.ComplexitySuggestionWrite
	created, refreshed, superseded int
	failed                         int   // tiers whose call failed
	first                          error // the first of those failures
}

// suggestSignals runs the signal step for each tier and reconciles what it
// wrote with the stored signal rows. suggestions are the run's, after the
// room was fitted; only actionable ones with examples count as groups moved
// into their tier.
//
// groupsFailed reports that a group's call failed this run. Its tier is not
// known, so any tier's signals it backed may go unwritten: the open signal
// rows are then kept for the next run rather than superseded, as a failed
// group's own suggestion is.
func suggestSignals(ctx context.Context, emb suggest.Embedder, llm suggest.LLM, s Settings, suggestions []suggest.Suggestion, groupsFailed bool, stored []logstore.ComplexitySuggestion, scope rowScope, now time.Time) signalPlan {
	tiers := complexity.OrderedTiers()
	groups := map[string][]signalGroup{}
	for _, sg := range suggestions {
		if !sg.Category.Actionable() || len(sg.Phrases) == 0 || sg.Cluster == nil {
			continue
		}
		requests := make([]string, 0, len(sg.Examples))
		for _, m := range sg.Examples {
			requests = append(requests, m.Text)
		}
		groups[sg.Tier] = append(groups[sg.Tier], signalGroup{suggestion: sg, input: suggest.SignalGroup{
			Examples: sg.Phrases, Requests: requests, Weight: sg.Cluster.Weight,
		}})
	}
	for _, gs := range groups {
		sort.SliceStable(gs, func(i, j int) bool { return gs[i].input.Weight > gs[j].input.Weight })
	}

	// The stored signal rows, by tier: open ones to refresh or supersede,
	// decided ones never to write again.
	open := map[string]map[string]logstore.ComplexitySuggestion{}
	decidedText := map[string]map[string]bool{}
	declined := map[string][]logstore.ComplexitySuggestion{}
	for _, row := range stored {
		if row.Category != logstore.ComplexitySuggestionCategorySignal {
			continue
		}
		phrases := row.Phrases()
		if len(phrases) == 0 {
			continue
		}
		key := signalKey(phrases[0])
		switch {
		case row.Status == logstore.ComplexitySuggestionStatusOpen:
			if open[row.Tier] == nil {
				open[row.Tier] = map[string]logstore.ComplexitySuggestion{}
			}
			open[row.Tier][key] = row
		case decided(row.Status):
			if decidedText[row.Tier] == nil {
				decidedText[row.Tier] = map[string]bool{}
			}
			decidedText[row.Tier][key] = true
			if row.Status == logstore.ComplexitySuggestionStatusDismissed {
				declined[row.Tier] = append(declined[row.Tier], row)
			}
		}
	}

	results := make([]suggest.SignalResult, len(tiers))
	errs := make([]error, len(tiers))
	_ = suggest.ForEach(len(tiers), len(tiers), func(i int) error {
		tier := tiers[i]
		inputs := make([]suggest.SignalGroup, len(groups[tier]))
		for j, g := range groups[tier] {
			inputs[j] = g.input
		}
		results[i], errs[i] = suggest.SuggestSignals(ctx, llm, emb, suggest.SignalInput{
			Tier: tier, Definition: s.Definitions[tier], Signals: s.Signals[tier], Declined: declinedNewestFirst(declined[tier]),
			Groups: inputs, Max: s.MaxSignalsPerTier - len(s.Signals[tier]),
		})
		return nil
	})
	// The bound applies to what the run writes, so a signal dropped here (one
	// it cannot store, or one the user already decided) does not take the
	// room of one the model wrote after it.
	placeableSignals(results, tiers, s.Signals)
	for i, tier := range tiers {
		results[i].Signals = slices.DeleteFunc(results[i].Signals, func(signal suggest.Signal) bool {
			return decidedText[tier][signalKey(signal.Text)]
		})
		limit := max(0, suggest.SignalLimit(s.MaxSignalsPerTier-len(s.Signals[tier])))
		results[i].Signals = results[i].Signals[:min(len(results[i].Signals), limit)]
	}

	var plan signalPlan
	for i, tier := range tiers {
		if errs[i] != nil {
			plan.failed++
			if plan.first == nil {
				plan.first = fmt.Errorf("%s: %w", tier, errs[i])
			}
			continue // its open rows are left for the next run
		}
		written := map[string]bool{}
		for _, signal := range results[i].Signals {
			key := signalKey(signal.Text)
			row := logstore.ComplexitySuggestion{ID: uuid.NewString(), CreatedAt: now}
			from := ""
			if match, ok := open[tier][key]; ok {
				row.ID, row.CreatedAt, from = match.ID, match.CreatedAt, match.Status
				plan.refreshed++
			} else {
				plan.created++
			}
			written[key] = true
			fillSignal(&row, tier, signal, groups[tier], scope, now)
			plan.writes = append(plan.writes, logstore.ComplexitySuggestionWrite{Suggestion: row, From: from})
		}
		if groupsFailed {
			continue
		}
		for key, row := range open[tier] {
			if !written[key] {
				plan.supersede(row, now)
			}
		}
	}
	// Open signal rows of a tier this router no longer has are superseded too.
	for tier, rows := range open {
		if !slices.Contains(tiers, tier) {
			for _, row := range rows {
				plan.supersede(row, now)
			}
		}
	}
	return plan
}

// supersedeSignals supersedes every open signal row: a run that writes no
// signals leaves none open.
func supersedeSignals(stored []logstore.ComplexitySuggestion, now time.Time) signalPlan {
	var plan signalPlan
	for _, row := range stored {
		if row.Category == logstore.ComplexitySuggestionCategorySignal && row.Status == logstore.ComplexitySuggestionStatusOpen {
			plan.supersede(row, now)
		}
	}
	return plan
}

func (p *signalPlan) supersede(row logstore.ComplexitySuggestion, now time.Time) {
	from := row.Status
	row.Status = logstore.ComplexitySuggestionStatusSuperseded
	row.ResolvedAt = &now
	p.writes = append(p.writes, logstore.ComplexitySuggestionWrite{Suggestion: row, From: from})
	p.superseded++
}

// fillSignal writes one signal into a row: its tier and text, and, from the
// groups it describes, their requests in all, how they route today, and some
// of their requests, each group's most typical first, as its examples.
func fillSignal(row *logstore.ComplexitySuggestion, tier string, signal suggest.Signal, groups []signalGroup, scope rowScope, now time.Time) {
	row.RouterID, row.RouterVersion = scope.routerID, scope.routerVersion
	row.Status = logstore.ComplexitySuggestionStatusOpen
	row.ResolvedAt = nil
	row.Tier, row.Category, row.Reason, row.Confidence = tier, logstore.ComplexitySuggestionCategorySignal, "", ""
	row.Coverage, row.NearestPhrase, row.NearestTier, row.NearestSimilarity, row.Centroid = 0, "", "", 0, nil
	row.EmbeddingSignature, row.RunID, row.LastSeenAt = scope.namespace, scope.runID, now
	_ = row.SetPhrases([]string{signal.Text})

	var requests int64
	routing := map[string]int64{}
	var examples [][]string
	for _, g := range signal.Groups {
		if g < 0 || g >= len(groups) {
			continue
		}
		sg := groups[g].suggestion
		requests += int64(sg.Cluster.Weight)
		for t, n := range currentRouting(sg.Cluster) {
			routing[t] += n
		}
		ids := make([]string, 0, len(sg.Examples))
		for _, m := range sg.Examples {
			ids = append(ids, m.ID)
		}
		examples = append(examples, ids)
	}
	row.RequestCount = requests
	_ = row.SetCurrentRouting(routing)
	_ = row.SetExampleLogIDs(interleave(examples, maxSignalExampleRequests))
}

// maxSignalExampleRequests bounds the requests a signal keeps as its
// examples, taken from all of its groups.
const maxSignalExampleRequests = 16

// interleave takes the first of each list, then the second of each, and so
// on, up to n in all, so every group is represented however few are kept.
func interleave(lists [][]string, n int) []string {
	var out []string
	for i := 0; len(out) < n; i++ {
		added := false
		for _, list := range lists {
			if i < len(list) && len(out) < n {
				out = append(out, list[i])
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out
}

// signalKey is how signal texts are compared across runs: as the accept path
// compares them (complexity.CanonicalPhrase), so a signal a run keeps is one
// accepting does not refuse as listed already.
func signalKey(text string) string {
	return complexity.CanonicalPhrase(text)
}

// placeableSignals drops, from each tier's result, the signals accepting
// could not add to that tier's criteria, which hold an item in one tier only
// and bound its length: one longer than a criteria item may be, one another
// tier lists already, and one written for more than one tier this run, which
// describes groups in each and so tells none of them apart. It returns how
// many it dropped. results are by tier, in the order of tiers.
func placeableSignals(results []suggest.SignalResult, tiers []string, existing map[string][]string) int {
	listed := map[string]string{} // a signal's key -> the tier listing it
	for tier, signals := range existing {
		for _, text := range signals {
			listed[signalKey(text)] = tier
		}
	}
	writtenBy := map[string]map[string]bool{} // a signal's key -> the tiers writing it
	for i, result := range results {
		for _, signal := range result.Signals {
			key := signalKey(signal.Text)
			if writtenBy[key] == nil {
				writtenBy[key] = map[string]bool{}
			}
			writtenBy[key][tiers[i]] = true
		}
	}
	dropped := 0
	for i := range results {
		tier := tiers[i]
		results[i].Signals = slices.DeleteFunc(results[i].Signals, func(signal suggest.Signal) bool {
			key := signalKey(signal.Text)
			holder, held := listed[key]
			drop := utf8.RuneCountInString(signal.Text) > configstore.MaxComplexityDecisionCriteriaItemCharacters ||
				(held && holder != tier) || len(writtenBy[key]) > 1
			if drop {
				dropped++
			}
			return drop
		})
	}
	return dropped
}

// declinedNewestFirst is the text of a tier's declined signal rows, the most
// recently declined first, since the signal step shows only the newest; a row
// with no decision time goes last.
func declinedNewestFirst(rows []logstore.ComplexitySuggestion) []string {
	sorted := append([]logstore.ComplexitySuggestion(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].ResolvedAt, sorted[j].ResolvedAt
		if a == nil || b == nil {
			return b == nil && a != nil
		}
		return a.After(*b)
	})
	out := make([]string, 0, len(sorted))
	for i := range sorted {
		out = append(out, sorted[i].Phrases()[0])
	}
	return out
}
