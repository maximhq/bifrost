// Package suggest turns routed traffic into phrase-bank suggestions for the
// semantic complexity router, and into tier examples for a decision-model
// router (ModeExamples, below).
//
// It clusters requests in the router's own embedding space, asks an LLM per
// cluster for one or two reference phrases written as minimal edits of the
// cluster's most central request, removes request-specific material from
// those phrases, and checks each phrase against the cluster it came from
// before suggesting it: a phrase that would not take over routing for most of
// its cluster is sent back once with the requests it missed. A separate tier
// step (TierDecider: an LLM or a decision model) then picks the cluster's
// tier.
//
// A decision-model router routes by asking its decision model, which reads
// each tier's definition, signals and examples, so there is no nearest phrase
// to beat. In ModeExamples each request carries the tier the router routed it
// to (RoutedTier), which stands where its nearest phrase's tier does, and the
// steps run the other way round: the tier is decided first, a cluster the
// router already routes there is covered without asking for anything, and
// otherwise the model writes abstract task examples for that tier. Those pass
// the same leak filters and are dropped when they repeat an example the
// router has; nothing measures coverage, since no example is matched by
// similarity.
//
// The package does no I/O of its own. Request vectors come from the caller
// (the router already computed them), and embedding new phrases and calling
// the models go through the Embedder, LLM and TierDecider interfaces.
package suggest

import (
	"context"
	"fmt"
	"strings"
)

// Request is one distinct request text as the router embedded it.
type Request struct {
	ID         string    // identifies the request to the caller, e.g. a log ID
	Text       string    // the text the router embedded
	Count      int       // how many requests carried this exact text; <1 counts as 1
	Vector     []float32 // unit length, in the router's embedding space
	RoutedTier string    // the tier the router routed it to, when it logged one; empty routes it against the live phrases
}

// Mode is what a run writes for each cluster.
type Mode string

const (
	// ModePhrases writes reference phrases for a semantic router's phrase bank.
	ModePhrases Mode = ""
	// ModeExamples writes tier examples for a decision-model router's guidance.
	ModeExamples Mode = "examples"
)

// Phrase is one phrase-bank entry with its vector.
type Phrase struct {
	Tier   string
	Text   string
	Vector []float32
}

// Message is one chat message sent to the LLM.
type Message struct {
	Role    string
	Content string
}

// Embedder embeds phrase texts in the router's embedding space and returns
// unit-length vectors in order.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// LLM completes a conversation and returns a JSON object as text.
type LLM interface {
	CompleteJSON(ctx context.Context, messages []Message) (string, error)
}

// Category says why a cluster is worth (or not worth) a suggestion.
type Category string

const (
	// CategoryUncovered: most of the cluster matches no live phrase above
	// the floor.
	CategoryUncovered Category = "uncovered"
	// CategoryWeak: it routes to the suggested tier, but on weak matches.
	CategoryWeak Category = "weak"
	// CategoryMisrouted: it routes confidently to a different tier.
	CategoryMisrouted Category = "misrouted"
	// CategoryMixed: today's routing splits the cluster across tiers.
	CategoryMixed Category = "mixed"
	// CategoryCovered: it already routes well to the suggested tier.
	CategoryCovered Category = "covered"
	// CategoryIncoherent: the LLM found several request types, or gave no
	// usable tier or phrase.
	CategoryIncoherent Category = "incoherent"
	// CategoryTemplate: the requests are one prompt template sent with
	// different fills; its phrases are written from the template's wording.
	CategoryTemplate Category = "template"
	// CategoryUnreadable: none of the cluster's examples could be read back
	// (their logs were deleted or hide their content), so it was not sent.
	CategoryUnreadable Category = "unreadable"
)

// Actionable reports whether a category is worth showing as a suggestion.
func (c Category) Actionable() bool {
	switch c {
	case CategoryUncovered, CategoryWeak, CategoryMisrouted, CategoryMixed, CategoryTemplate:
		return true
	}
	return false
}

// Options tunes a run. Zero fields take the defaults in withDefaults.
type Options struct {
	// MatchFloor is the similarity a phrase needs to count as a match when
	// deciding coverage and categories. The router's min_similarity may be
	// 0; this is the stricter "this phrase really describes it" bar.
	MatchFloor float32
	// MinCoverage is the share of its cluster a phrase set must take over
	// before it is accepted without a retry.
	MinCoverage float64
	// Representatives is how many requests per cluster the LLM sees.
	Representatives int
	// MaxPhrases is how many phrases one cluster may suggest.
	MaxPhrases int
	// DuplicateSimilarity drops a suggested phrase this similar to a live one.
	DuplicateSimilarity float32
	// Mode is what the run writes: phrases (the default) or examples.
	Mode Mode
	// Instructions replace the default phrase-step instructions
	// (DefaultInstructions, or DefaultExampleInstructions in ModeExamples);
	// empty means the default. The fixed JSON and injection reinforcement is
	// added after them.
	Instructions string
	// Tier picks each coherent cluster's tier; required.
	Tier TierDecider
	// Workers is how many clusters are sent to the LLM at once.
	Workers int
	// Texts, when set, supplies the text of requests clustered without it,
	// keyed by Request.ID. It is asked only for the members a cluster shows
	// the LLM; a member it returns no text for is left out. Without it every
	// request must carry its Text.
	Texts   func(ctx context.Context, ids []string) (map[string]string, error)
	Cluster ClusterOptions
}

func (o Options) withDefaults() Options {
	if o.MatchFloor <= 0 {
		o.MatchFloor = 0.40
	}
	if o.MinCoverage <= 0 {
		o.MinCoverage = 0.6
	}
	if o.Representatives <= 0 {
		o.Representatives = 8
	}
	if o.MaxPhrases <= 0 {
		o.MaxPhrases = 2
	}
	if o.DuplicateSimilarity <= 0 {
		o.DuplicateSimilarity = 0.97
	}
	if o.Workers <= 0 {
		o.Workers = 4
	}
	o.Cluster = o.Cluster.withDefaults()
	return o
}

// Suggestion is the outcome for one cluster.
type Suggestion struct {
	Cluster    *Cluster
	Category   Category
	Tier       string
	Confidence string
	Reason     string
	// Phrases are the suggested phrase texts (in ModeExamples, the example
	// texts), safe to show and add.
	Phrases []string
	// Coverage is the request-weighted share of the cluster's kept members
	// the phrases would take over routing for; always 0 in ModeExamples.
	Coverage float64
	// Attempts is how many phrase-step calls the cluster took; the tier step
	// is one more for a coherent cluster (for every readable one in
	// ModeExamples).
	Attempts int
	// Leaked are phrases the LLM wrote that carried request-specific
	// material and were rejected; Sanitized reports that Phrases came from
	// the deterministic fallback instead of the LLM's own rewrite.
	Leaked    []string
	Sanitized bool
	// Duplicates are phrases dropped as near-copies of a live phrase.
	Duplicates []string
	// Nearest is the live phrase closest to the cluster centre.
	Nearest    Phrase
	NearestSim float32
	// Examples are the requests the LLM saw, the medoid first.
	Examples []Member
	// Template is the opening the examples share when they are one prompt
	// template with different fills; empty otherwise.
	Template string

	coherent bool
	vectors  [][]float32
}

// Run clusters requests and suggests phrases for each cluster. Live phrases
// without vectors are embedded first. Suggestions come back heaviest cluster
// first, including non-actionable ones so callers can show why a cluster was
// not suggested.
func Run(ctx context.Context, reqs []Request, live []Phrase, emb Embedder, llm LLM, opts Options) ([]Suggestion, error) {
	opts = opts.withDefaults()
	live, err := embedLive(ctx, emb, live)
	if err != nil {
		return nil, err
	}
	c := NewClusterer(opts.Cluster, live, opts.MatchFloor)
	c.Add(reqs)
	return NewSuggester(live, emb, llm, opts).SuggestAll(ctx, c.Clusters())
}

func embedLive(ctx context.Context, emb Embedder, live []Phrase) ([]Phrase, error) {
	var texts []string
	var idx []int
	for i, p := range live {
		if len(p.Vector) == 0 {
			texts = append(texts, normalizePhrase(p.Text))
			idx = append(idx, i)
		}
	}
	if len(texts) == 0 {
		return live, nil
	}
	vecs, err := emb.Embed(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("embed live phrases: %w", err)
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed live phrases: asked for %d, got %d", len(texts), len(vecs))
	}
	out := append([]Phrase(nil), live...)
	for j, i := range idx {
		out[i].Vector = normalize(vecs[j])
	}
	return out, nil
}

// Suggester asks the LLM about clusters and verifies its phrases.
type Suggester struct {
	live []Phrase
	emb  Embedder
	llm  LLM
	opts Options
}

// NewSuggester returns a suggester against the live phrase bank, whose
// phrases must carry vectors.
func NewSuggester(live []Phrase, emb Embedder, llm LLM, opts Options) *Suggester {
	return &Suggester{live: live, emb: emb, llm: llm, opts: opts.withDefaults()}
}

// SuggestAll suggests for every cluster, keeping their order.
func (s *Suggester) SuggestAll(ctx context.Context, clusters []*Cluster) ([]Suggestion, error) {
	out := make([]Suggestion, len(clusters))
	err := ForEach(len(clusters), s.opts.Workers, func(i int) error {
		sg, err := s.Suggest(ctx, clusters[i])
		if err != nil {
			return err
		}
		out[i] = sg
		return nil
	})
	return out, err
}

// Suggest runs both steps on one cluster. A phrase set that covers less than
// MinCoverage, or that only leaked, is sent back once with feedback; the
// better of the two attempts is kept. The tier is decided once, after the
// phrases, and only for a coherent cluster with something to categorize.
func (s *Suggester) Suggest(ctx context.Context, cl *Cluster) (Suggestion, error) {
	if s.opts.Tier == nil {
		return Suggestion{}, fmt.Errorf("no tier decider configured")
	}
	base, err := s.base(ctx, cl)
	if err != nil || base.Category == CategoryUnreadable {
		return base, err
	}
	if s.opts.Mode == ModeExamples {
		return s.suggestExamples(ctx, base)
	}
	reps := base.Examples
	messages := buildPrompt(s.opts.Instructions, reps, cl.Weight)
	if base.Template != "" {
		messages[1].Content += "\n" + templateNote(base.Template)
	}

	sg, err := s.ask(ctx, base, messages)
	if err != nil {
		return Suggestion{}, err
	}
	if err := s.sanitizeLeaked(ctx, &sg); err != nil {
		return Suggestion{}, err
	}
	// Categorizing needs a tier only when there are phrases or duplicates to
	// judge; an incoherent or empty cluster costs no tier call.
	if sg.coherent && (len(sg.Phrases) > 0 || len(sg.Duplicates) > 0) {
		v, err := s.opts.Tier.DecideTier(ctx, TierInput{Requests: texts(reps), Total: cl.Weight, Template: base.Template})
		if err != nil {
			return Suggestion{}, err
		}
		sg.Tier, sg.Confidence, sg.Reason = v.Tier, v.Confidence, v.Reason
	}
	s.finish(&sg)
	return sg, nil
}

// base reads the cluster's representatives and finds its nearest live
// phrase: what both modes start from. A cluster none of whose
// representatives can be read comes back unreadable.
func (s *Suggester) base(ctx context.Context, cl *Cluster) (Suggestion, error) {
	reps, err := s.withTexts(ctx, representatives(cl, s.opts.Representatives))
	if err != nil {
		return Suggestion{}, err
	}
	if len(reps) == 0 {
		return Suggestion{Cluster: cl, Category: CategoryUnreadable}, nil
	}
	base := Suggestion{Cluster: cl, Examples: reps, Template: sharedTemplate(reps)}
	if i, sim := nearest(cl.Centroid, s.live); i >= 0 {
		base.Nearest, base.NearestSim = s.live[i], sim
	}
	return base, nil
}

// sanitizeLeaked falls back, for a coherent cluster whose every phrase leaked
// even after the retry, to those phrases with the specifics removed.
func (s *Suggester) sanitizeLeaked(ctx context.Context, sg *Suggestion) error {
	if !sg.coherent || len(sg.Phrases) > 0 || len(sg.Leaked) == 0 {
		return nil
	}
	var cleaned []string
	for _, p := range sg.Leaked {
		if c := sanitize(p); c != "" && !leaks(c) && !pastedFrom(c, sg.Template, sg.Examples) {
			cleaned = append(cleaned, c)
		}
	}
	if err := s.adopt(ctx, sg, cleaned); err != nil {
		return err
	}
	sg.Sanitized = len(sg.Phrases) > 0
	return nil
}

// finish categorizes a cluster once its tier and phrases are known.
func (s *Suggester) finish(sg *Suggestion) {
	sg.Category = s.categorize(sg)
	// A template cluster is worth suggesting for whatever its routing is
	// today; saying it is a template is what tells the reviewer why its
	// phrase reads like the template's opening.
	if sg.Template != "" && sg.Category.Actionable() {
		sg.Category = CategoryTemplate
	}
}

// suggestExamples is Suggest in ModeExamples. The tier comes first, since it
// decides whether to ask for anything: a cluster the router reliably routes
// to the tier it belongs in is covered, and costs one call. Otherwise the
// model writes examples for that tier, shown the tier's examples so far. An
// answer whose every example leaked is sent back once; there is no coverage
// to retry for.
func (s *Suggester) suggestExamples(ctx context.Context, base Suggestion) (Suggestion, error) {
	cl, reps := base.Cluster, base.Examples
	v, err := s.opts.Tier.DecideTier(ctx, TierInput{Requests: texts(reps), Total: cl.Weight, Template: base.Template})
	if err != nil {
		return Suggestion{}, err
	}
	base.Tier, base.Confidence, base.Reason = v.Tier, v.Confidence, v.Reason
	if base.Tier == "" {
		base.Category = CategoryIncoherent
		return base, nil
	}
	if top, _, reliable := topRoutedTier(cl); reliable && top == base.Tier {
		base.coherent = true
		base.Category = CategoryCovered
		return base, nil
	}
	var existing []string
	for _, p := range s.live {
		if p.Tier == base.Tier {
			existing = append(existing, p.Text)
		}
	}
	messages := buildExamplePrompt(s.opts.Instructions, reps, cl.Weight, base.Tier, existing)
	if base.Template != "" {
		messages[1].Content += "\n" + templateNote(base.Template)
	}
	sg, err := s.ask(ctx, base, messages)
	if err != nil {
		return Suggestion{}, err
	}
	if !sg.coherent {
		sg.Category = CategoryIncoherent
		return sg, nil
	}
	if err := s.sanitizeLeaked(ctx, &sg); err != nil {
		return Suggestion{}, err
	}
	s.finish(&sg)
	return sg, nil
}

// ask runs the phrase or example step, at most twice, and returns the
// attempt kept: one with phrases over one without, then the higher coverage,
// the earlier on a tie. An answer that is not JSON is one failed attempt. An
// attempt is sent back when every phrase leaked, with what leaked; in
// ModePhrases also when its phrases cover too little of the cluster, with
// requests they miss (examples are not matched by similarity, so there is no
// coverage to retry for). One whose phrases all repeat live ones is not: the
// bank already says this, so another attempt would only say it again.
func (s *Suggester) ask(ctx context.Context, base Suggestion, messages []Message) (Suggestion, error) {
	var best *Suggestion
	for attempt := 1; attempt <= 2; attempt++ {
		raw, err := s.llm.CompleteJSON(ctx, messages)
		if err != nil {
			return Suggestion{}, err
		}
		v, err := parseVerdict(raw, s.opts.MaxPhrases)
		if err != nil {
			if best == nil {
				b := base
				b.Attempts = attempt
				best = &b
			}
			continue
		}
		cand := base
		cand.Attempts = attempt
		cand.coherent = v.Coherent
		kept, leaked := filterLeaks(v.Phrases)
		kept, leaked = withoutPasted(kept, leaked, base.Template, base.Examples)
		cand.Leaked = leaked
		if !v.Coherent {
			if best == nil || !best.coherent {
				best = &cand
			}
			break
		}
		if err := s.adopt(ctx, &cand, kept); err != nil {
			return Suggestion{}, err
		}
		if best == nil || !best.coherent || (len(cand.Phrases) > 0 && (len(best.Phrases) == 0 || cand.Coverage > best.Coverage)) {
			best = &cand
		}
		var feedback string
		switch {
		case len(cand.Phrases) == 0 && len(leaked) == 0:
		case len(cand.Phrases) == 0:
			feedback = leakFeedback(leaked)
		case s.opts.Mode == ModePhrases && cand.Coverage < s.opts.MinCoverage:
			missed, err := s.withTexts(ctx, s.missed(base.Cluster, cand.vectors, 5))
			if err != nil {
				return Suggestion{}, err
			}
			feedback = coverageFeedback(cand.Coverage, missed)
		}
		if feedback == "" {
			break
		}
		messages = append(messages, Message{Role: "assistant", Content: raw}, Message{Role: "user", Content: feedback})
	}
	return *best, nil
}

// withTexts fills in the text of members clustered without it, through
// Options.Texts, and drops the members it cannot read.
func (s *Suggester) withTexts(ctx context.Context, members []Member) ([]Member, error) {
	if s.opts.Texts == nil {
		return members, nil
	}
	var ids []string
	for _, m := range members {
		if m.Text == "" {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return members, nil
	}
	texts, err := s.opts.Texts(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Member, 0, len(members))
	for _, m := range members {
		if m.Text == "" {
			m.Text = texts[m.ID]
		}
		if strings.TrimSpace(m.Text) != "" {
			out = append(out, m)
		}
	}
	return out, nil
}

// adopt embeds candidate phrases, drops near-copies of live phrases, and
// records what remains with its coverage.
func (s *Suggester) adopt(ctx context.Context, sg *Suggestion, phrases []string) error {
	sg.Phrases, sg.vectors, sg.Coverage = nil, nil, 0
	if len(phrases) == 0 {
		return nil
	}
	// A phrase is kept as the router compares it, lowercased; an example as
	// written, since the decision model reads it as written.
	norm := make([]string, len(phrases))
	for i, p := range phrases {
		norm[i] = normalizePhrase(p)
		if s.opts.Mode == ModeExamples {
			norm[i] = strings.Join(strings.Fields(p), " ")
		}
	}
	vecs, err := s.emb.Embed(ctx, norm)
	if err != nil {
		return fmt.Errorf("embed suggested phrases: %w", err)
	}
	if len(vecs) != len(norm) {
		return fmt.Errorf("embed suggested phrases: asked for %d, got %d", len(norm), len(vecs))
	}
	liveText := make(map[string]bool, len(s.live))
	for _, p := range s.live {
		liveText[normalizePhrase(p.Text)] = true
	}
	seen := map[string]bool{}
	for i, p := range norm {
		v := normalize(vecs[i])
		key := normalizePhrase(p)
		if _, sim := nearest(v, s.live); liveText[key] || (len(s.live) > 0 && sim >= s.opts.DuplicateSimilarity) {
			sg.Duplicates = append(sg.Duplicates, p)
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		sg.Phrases = append(sg.Phrases, p)
		sg.vectors = append(sg.vectors, v)
	}
	sg.Coverage = s.coverage(sg.Cluster, sg.vectors)
	return nil
}

// wins reports whether the candidate phrases would take over routing for a
// member: they clear the floor and beat the phrase that routes it today.
func (s *Suggester) wins(m Member, cands [][]float32) bool {
	best := float32(-2)
	for _, c := range cands {
		best = max(best, dot(m.Vector, c))
	}
	return best >= s.opts.MatchFloor && best > m.CurrentSim
}

func (s *Suggester) coverage(cl *Cluster, cands [][]float32) float64 {
	if len(cands) == 0 {
		return 0
	}
	var won, total int
	for _, m := range cl.Members {
		total += m.Count
		if s.wins(m, cands) {
			won += m.Count
		}
	}
	if total == 0 {
		return 0
	}
	return float64(won) / float64(total)
}

func (s *Suggester) missed(cl *Cluster, cands [][]float32, n int) []Member {
	var out []Member
	for _, m := range cl.Members {
		if !s.wins(m, cands) {
			out = append(out, m)
			if len(out) == n {
				break
			}
		}
	}
	return out
}

// categorize says why the cluster is (or is not) worth a suggestion, from how
// the whole cluster routes today. A cluster whose phrases were all near-copies
// of live phrases is covered, unless it reliably routes to a tier other than
// the suggested one: then the live phrase it copies carries the wrong tier.
func (s *Suggester) categorize(sg *Suggestion) Category {
	if sg.Tier == "" {
		return CategoryIncoherent
	}
	top, covered, reliable := topRoutedTier(sg.Cluster)
	if len(sg.Phrases) == 0 {
		if len(sg.Duplicates) == 0 {
			return CategoryIncoherent
		}
		// The router already has every example the model wrote, so the
		// group has nothing to accept and is not listed.
		if s.opts.Mode == ModeExamples {
			return CategoryCovered
		}
		if reliable && top != sg.Tier {
			return CategoryMisrouted
		}
		return CategoryCovered
	}
	switch {
	case !covered:
		return CategoryUncovered
	case !reliable:
		return CategoryMixed
	case top != sg.Tier:
		return CategoryMisrouted
	}
	var simSum float64
	var n int
	for _, m := range sg.Cluster.Members {
		simSum += float64(m.CurrentSim) * float64(m.Count)
		n += m.Count
	}
	if n > 0 && simSum/float64(n) >= float64(s.opts.MatchFloor)+0.10 {
		return CategoryCovered
	}
	return CategoryWeak
}

// topRoutedTier returns the tier that carries most of the cluster's routed
// requests today. covered reports that at least half the cluster's weight
// matches a live phrase above the floor; reliable additionally requires the
// heaviest tier to hold at least 70% of those matched requests.
func topRoutedTier(cl *Cluster) (tier string, covered, reliable bool) {
	cur := cl.CurrentRouting()
	total := cl.Weight
	matched := total - cur[""]
	if matched <= 0 || float64(matched) < 0.5*float64(total) {
		return "", false, false
	}
	var top int
	for t, n := range cur {
		if t == "" {
			continue
		}
		if n > top || (n == top && t < tier) {
			tier, top = t, n
		}
	}
	return tier, true, float64(top) >= 0.7*float64(matched)
}
