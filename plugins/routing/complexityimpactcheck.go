package routing

// Impact checks: a decision-model router's counterpart of the impact replay.
// A decision model is asked about every request it routes, so a check asks
// it about the router's recent requests, each twice (with the router's
// guidance as it is and with a draft of examples and signals added), and
// reports how the tier mix moves and which requests change tier. A check of
// the whole window can take thousands of calls, so it runs as a job: it is
// started, reports its progress in its job record, can be cancelled, and
// keeps its outcome there once it ends.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggestrun"
)

// ComplexityImpactCheckJobKind is the sidekiq kind an impact check is queued
// as.
const ComplexityImpactCheckJobKind = "model_routing_impact_check"

// ComplexityImpactCheckRetention is how long an ended check's job record,
// and so its outcome, is kept.
const ComplexityImpactCheckRetention = 24 * time.Hour

// impactCheckWorkers is how many requests a check asks about at once; each
// is two decision calls.
const impactCheckWorkers = 16

// impactCheckProgressEvery is how often a running check writes its progress.
const impactCheckProgressEvery = 2 * time.Second

// maxImpactCheckDraftKey bounds the draft key a check carries back to its
// caller.
const maxImpactCheckDraftKey = 128

// Stages a check reports while it runs.
const (
	ImpactCheckStageReading = "reading" // filling the window from logs and drawing the requests
	ImpactCheckStageAsking  = "asking"  // asking the decision model about them
	ImpactCheckStagePricing = "pricing" // pricing what changes
)

var (
	// ErrImpactCheckNotFound is a check that does not exist, or is not the
	// named router's.
	ErrImpactCheckNotFound = errors.New("impact check not found")
	// ErrImpactCheckRouterRemoved ends a check whose router stopped being
	// served while it ran.
	ErrImpactCheckRouterRemoved = errors.New("the router was removed while the check ran")
	// ErrImpactCheckJobsUnavailable is a deployment without a job runner,
	// where a check has nowhere to run.
	ErrImpactCheckJobsUnavailable = errors.New("impact checks need a job runner, which needs a config store")
	// ErrImpactCheckSize is a check asked to cover a number of requests out
	// of range.
	ErrImpactCheckSize = fmt.Errorf("max_requests must be 0 (the whole window, up to %d requests) or between 1 and %d", suggestrun.MaxImpactRequests, suggestrun.MaxImpactRequests)
)

// ComplexityImpactCheckMeta is an impact check's job metadata: what it was
// asked to check, its progress while it runs, and its outcome once it ends.
// Requests are named by log ID only; their text is read when the outcome is
// read, within the reader's access scope. MaxRequests is the sample of the
// window asked about, up to suggestrun.MaxImpactRequests; FocusLogIDs, the
// staged suggestions' requests, are asked about apart from it. DraftKey is
// handed back so the caller can tell whether its draft changed since.
// PriceModels are read from the router's targets with the guidance the check
// compares, when it runs, so the report prices the configuration that was
// checked.
type ComplexityImpactCheckMeta struct {
	RouterID      string                                `json:"router_id"`
	WindowSeconds int64                                 `json:"window_seconds,omitempty"` // 0 checks the whole lookback
	MaxRequests   int                                   `json:"max_requests"`             // 0 is the whole window
	Examples      []complexity.SuggestionPhrase         `json:"examples,omitempty"`
	Signals       []complexity.SuggestionPhrase         `json:"signals,omitempty"`
	FocusLogIDs   []string                              `json:"focus_log_ids,omitempty"`
	DraftKey      string                                `json:"draft_key,omitempty"` // the caller's name for the draft
	PriceModels   map[string]ComplexityImpactPriceModel `json:"price_models"`        // the model each tier is priced at

	Stage string  `json:"stage,omitempty"`
	Total int     `json:"total"`  // requests the window held
	ToAsk int     `json:"to_ask"` // sampled requests the check asks about; the staged ones it did not draw are asked after them
	Asked int     `json:"asked"`
	Cost  float64 `json:"cost"`
	// Report is the outcome, set by whoever prices it once the check ends.
	Report []byte `json:"report,omitempty"`
	Error  string `json:"error,omitempty"`
}

// impactPriceModels is the model each tier of a router is priced at: its
// first target for the tier that names both a provider and a model. A tier
// with none, or a router whose record is not held, is not priced.
func impactPriceModels(rt *modelRouterRuntime) map[string]ComplexityImpactPriceModel {
	models := map[string]ComplexityImpactPriceModel{}
	if rt.record == nil {
		return models
	}
	record, ok := rt.record()
	if !ok || record == nil {
		return models
	}
	for _, target := range record.Router.Targets {
		if _, seen := models[target.Tier]; seen || target.Provider == nil || target.Model == nil || *target.Provider == "" || *target.Model == "" {
			continue
		}
		models[target.Tier] = ComplexityImpactPriceModel{Provider: *target.Provider, Model: *target.Model}
	}
	return models
}

// ComplexityImpactPriceModel is the model a tier is priced at.
type ComplexityImpactPriceModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ComplexityImpactCheckRecord is a check's job: its state and metadata.
type ComplexityImpactCheckRecord struct {
	ID          string
	Status      string
	CreatedAt   time.Time
	CompletedAt *time.Time
	LastError   string
	Meta        ComplexityImpactCheckMeta
}

// ImpactCheckProgress reports a running check's stage and counts.
type ImpactCheckProgress func(stage string, total, toAsk, asked int, cost float64)

// ComplexitySuggestionExamplesImpact asks a decision-model router's decision
// model about a uniform sample of its window, at most maxRequests requests
// (0 is the whole window, up to suggestrun.MaxImpactRequests): each twice,
// with the router's guidance as it is and with the draft examples and signals
// added (the whole draft at once, checked as accepting it would check it).
// The window is filled from the router's logs first, as a run's is. The
// requests of the suggestions the draft was staged from (focus, at most
// suggestrun.MaxExamplesImpactFocus) are asked about too, and reported apart
// from the sample, so they do not weight the window's mix; one the sample
// also drew is asked about once. A request whose text is gone or hidden is
// not asked about. Nothing is stored. A window of 0 is the router's
// lookback; the window used is returned. progress, when set, hears each
// stage and the running counts.
func (p *RoutingPlugin) ComplexitySuggestionExamplesImpact(ctx context.Context, routerID string, window time.Duration, maxRequests int, examples, signals []complexity.SuggestionPhrase, focus []string, progress ImpactCheckProgress) (suggestrun.ExamplesImpact, time.Duration, error) {
	return p.examplesImpact(ctx, routerID, window, maxRequests, examples, signals, focus, progress, nil)
}

// examplesImpact is ComplexitySuggestionExamplesImpact, which also sets
// prices, when given, to the tier targets of the router it compares, read
// with the guidance it asks with.
func (p *RoutingPlugin) examplesImpact(ctx context.Context, routerID string, window time.Duration, maxRequests int, examples, signals []complexity.SuggestionPhrase, focus []string, progress ImpactCheckProgress, prices *map[string]ComplexityImpactPriceModel) (suggestrun.ExamplesImpact, time.Duration, error) {
	router, drafted, executor, models, err := p.checkImpactRequest(routerID, window, maxRequests, examples, signals)
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	if prices != nil {
		*prices = models
	}
	report := func(stage string, total, toAsk, asked int, cost float64) {
		if progress != nil {
			progress(stage, total, toAsk, asked, cost)
		}
	}
	deps := p.suggestionDeps()
	if deps == nil {
		return suggestrun.ExamplesImpact{}, 0, ErrComplexitySuggestionsOff
	}
	report(ImpactCheckStageReading, 0, 0, 0, 0)
	space, err := p.decisionSuggestionSpace(ctx, router)
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	lookback := runSettings(router, "", "", window).Lookback
	if window <= 0 || window > lookback {
		window = lookback
	}
	now := time.Now()
	from := now.Add(-window)
	if _, err := p.backfillWindow(ctx, router, space, deps, from, now); err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	size := maxRequests
	if size <= 0 || size > suggestrun.MaxImpactRequests {
		size = suggestrun.MaxImpactRequests
	}
	ids, total, err := suggestrun.SampleCaptured(ctx, space, from, now, size, now.UnixNano())
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	if len(focus) > suggestrun.MaxExamplesImpactFocus {
		focus = focus[:suggestrun.MaxExamplesImpactFocus]
	}
	inSample := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		inSample[id] = struct{}{}
	}
	read := append([]string(nil), ids...)
	for _, id := range focus {
		if _, ok := inSample[id]; !ok {
			read = append(read, id)
		}
	}
	texts, err := readLogTexts(ctx, deps.texts, read, complexity.DecisionPreviousMessageCount(router.config.Decision)+1)
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	asked := make([]suggestrun.TestExample, 0, len(read))
	at := make(map[string]int, len(read))
	for _, id := range read {
		if text := texts[id]; text != "" {
			if _, dup := at[id]; !dup {
				at[id] = len(asked)
				asked = append(asked, suggestrun.TestExample{LogID: id, Text: text})
			}
		}
	}
	sampled := 0
	for _, id := range ids {
		if _, ok := at[id]; ok {
			sampled++
		}
	}
	// The sample stands for the window only as far as it was asked about: a
	// request left out for its text is left out of the count it is scaled by.
	windowTotal := total
	total = sampleShareOfWindow(windowTotal, len(ids), sampled)
	// Progress counts the sample, which asked holds first, in the order
	// drawn; the staged requests it did not draw are asked about after it.
	report(ImpactCheckStageAsking, total, sampled, 0, 0)
	var counted struct {
		sync.Mutex
		asked int
		cost  float64
	}
	// A router removed while the check runs stops it: each decision call
	// first checks the router is still served, and the first that finds it
	// gone cancels the calls still in flight.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	guarded := func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if _, served := p.modelRouter(routerID); !served {
			stop(ErrImpactCheckRouterRemoved)
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: ErrImpactCheckRouterRemoved.Error()}}
		}
		return executor(bctx, req)
	}
	tested, answered, cost, err := p.askWithAndWithout(ctx, guarded, router, drafted, asked, sampled, impactCheckWorkers, func(i int, c float64) {
		counted.Lock()
		defer counted.Unlock()
		counted.cost += c
		if i < sampled {
			counted.asked++
		}
		report(ImpactCheckStageAsking, total, sampled, counted.asked, counted.cost)
	})
	if cause := context.Cause(ctx); errors.Is(cause, ErrImpactCheckRouterRemoved) {
		return suggestrun.ExamplesImpact{}, 0, cause
	}
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, err
	}
	// A sampled request the decision model did not answer is left out of the
	// sample, and of the count it is scaled by, as one without text is.
	inMix := make([]suggestrun.TestedRequest, 0, sampled)
	for i := range sampled {
		if answered[i] {
			inMix = append(inMix, tested[i])
		}
	}
	unanswered := sampled - len(inMix)
	out := suggestrun.ExamplesImpact{
		Impact:     suggestrun.ExamplesImpactOf(inMix, sampleShareOfWindow(windowTotal, len(ids), len(inMix))),
		Focus:      []suggestrun.TestedRequest{},
		Cost:       cost,
		Unanswered: unanswered,
		Texts:      texts,
	}
	// A staged request without text is left out of Focus; one the decision
	// model did not answer is left out and counted, so the report says so.
	for _, id := range focus {
		i, ok := at[id]
		switch {
		case !ok:
		case answered[i]:
			out.Focus = append(out.Focus, tested[i])
		default:
			out.FocusUnanswered++
		}
	}
	return out, window, nil
}

// checkImpactRequest refuses a check the router cannot make: one for a
// router that is not a decision-model router with suggestions, or whose
// suggestions have no embedding model, capture store or embedding path to
// read the window with, over a window
// past its lookback, of a size out of range, with an empty draft or one
// accepting would refuse, or with no decision-model path wired. It returns
// the router, its drafted guidance and the decision-model path.
func (p *RoutingPlugin) checkImpactRequest(routerID string, window time.Duration, maxRequests int, examples, signals []complexity.SuggestionPhrase) (suggestionRouter, *complexity.DecisionConfig, DecisionRequestExecutor, map[string]ComplexityImpactPriceModel, error) {
	rt, ok := p.modelRouter(routerID)
	if !ok {
		return suggestionRouter{}, nil, nil, nil, ErrUnknownComplexityRouter
	}
	router := suggestionRouterOf(rt)
	if !decisionSuggestions(router) {
		return suggestionRouter{}, nil, nil, nil, ErrComplexitySuggestionExamplesOnly
	}
	if !suggestionsConfigured(router) {
		return suggestionRouter{}, nil, nil, nil, ErrComplexitySuggestionsOff
	}
	// The draft is checked first, so a draft the check would refuse is refused
	// for itself on any gateway, whatever the gateway lacks to read the window.
	if err := checkSuggestionWindow(router, window); err != nil {
		return suggestionRouter{}, nil, nil, nil, err
	}
	if maxRequests < 0 || maxRequests > suggestrun.MaxImpactRequests {
		return suggestionRouter{}, nil, nil, nil, ErrImpactCheckSize
	}
	if len(examples)+len(signals) == 0 {
		return suggestionRouter{}, nil, nil, nil, fmt.Errorf("%w: the draft adds no examples or signals", suggestrun.ErrInvalidPhraseTest)
	}
	drafted, err := draftDecisionCriteria(router, examples, signals)
	if err != nil {
		return suggestionRouter{}, nil, nil, nil, err
	}
	// The window is read through the suggestions' embedding model and capture
	// store, as a run reads it.
	switch {
	case router.config.Suggestions.Embedding == nil:
		return suggestionRouter{}, nil, nil, nil, complexity.ErrNoDecisionEmbedding
	case p.captureStore() == nil:
		return suggestionRouter{}, nil, nil, nil, complexity.ErrNoCaptureStore
	case p.embeddingExecutor() == nil:
		return suggestionRouter{}, nil, nil, nil, ErrEmbeddingRequestExecutorNotConfigured
	}
	executor := p.decisionExecutor()
	if executor == nil {
		return suggestionRouter{}, nil, nil, nil, ErrDecisionRequestExecutorNotConfigured
	}
	return router, drafted, executor, impactPriceModels(rt), nil
}

// ValidateComplexityImpactCheck refuses an impact check StartComplexityImpactCheck
// would refuse, without queuing anything: a caller checks it before it reads
// what the check needs, so a refusal is answered as itself.
func (p *RoutingPlugin) ValidateComplexityImpactCheck(_ context.Context, meta ComplexityImpactCheckMeta) error {
	window, err := suggestionWindow(meta.WindowSeconds)
	if err != nil {
		return err
	}
	if _, _, _, _, err := p.checkImpactRequest(meta.RouterID, window, meta.MaxRequests, meta.Examples, meta.Signals); err != nil {
		return err
	}
	if utf8.RuneCountInString(meta.DraftKey) > maxImpactCheckDraftKey {
		return fmt.Errorf("%w: the draft key is at most %d characters", suggestrun.ErrInvalidPhraseTest, maxImpactCheckDraftKey)
	}
	if p.suggestions == nil || p.suggestions.deps.Load() == nil {
		return ErrComplexitySuggestionsOff
	}
	if p.suggestions.jobs.Load() == nil {
		return ErrImpactCheckJobsUnavailable
	}
	return nil
}

// StartComplexityImpactCheck queues an impact check of a decision-model
// router's draft and returns its ID. What the check would refuse is refused
// here, before anything is queued. Checks of one router run one at a time,
// in the order started.
func (p *RoutingPlugin) StartComplexityImpactCheck(ctx context.Context, meta ComplexityImpactCheckMeta) (string, error) {
	if err := p.ValidateComplexityImpactCheck(ctx, meta); err != nil {
		return "", err
	}
	jobs := p.suggestions.jobs.Load()
	if jobs == nil {
		return "", ErrImpactCheckJobsUnavailable
	}
	if len(meta.FocusLogIDs) > suggestrun.MaxExamplesImpactFocus {
		meta.FocusLogIDs = meta.FocusLogIDs[:suggestrun.MaxExamplesImpactFocus]
	}
	meta.Stage, meta.Total, meta.ToAsk, meta.Asked, meta.Cost, meta.Report, meta.Error, meta.PriceModels = "", 0, 0, 0, 0, nil, "", nil
	encoded, err := sonic.MarshalString(meta)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	if err := jobs.queue.EnqueuePartitioned(ctx, id, ComplexityImpactCheckJobKind, ComplexityImpactCheckJobKind+":"+meta.RouterID, encoded, ""); err != nil {
		err = fmt.Errorf("queue the impact check: %w", err)
		lookupCtx, cancel := suggestionRecordContext(ctx)
		defer cancel()
		// An enqueue error does not prove no job was written (a commit can
		// land after its acknowledgement is lost), so the check's own job is
		// looked up: one written after all runs, and its ID is answered.
		job, lookupErr := jobs.store.GetSidekiqJob(lookupCtx, id)
		switch {
		case lookupErr != nil:
			return "", errors.Join(err, fmt.Errorf("could not confirm whether the check was queued: %w", lookupErr))
		case job != nil:
			return id, nil
		}
		return "", err
	}
	return id, nil
}

// sampleShareOfWindow is how many of a window's total requests the kept part
// of a sample drawn from it stands for. A sample of the whole window stands
// for itself, so what it left out is taken off the count exactly; a sample of
// part of it stands for the window in the share it kept, each request left
// out standing for as many of the window's as the sample is smaller.
func sampleShareOfWindow(total, drawn, kept int) int {
	if drawn == 0 || drawn >= total {
		return total - (drawn - kept)
	}
	return int(math.Round(float64(total) * float64(kept) / float64(drawn)))
}

// RunComplexityImpactCheckJob runs a queued check, writing its progress to
// its job record, and returns its outcome and the metadata it ended with;
// pricing the outcome and storing it as the report is the caller's. A check
// that fails returns its metadata with the error.
func (p *RoutingPlugin) RunComplexityImpactCheckJob(ctx context.Context, job tables.TableSidekiqJob, progress sidekiq.ProgressFunc) (suggestrun.ExamplesImpact, time.Duration, ComplexityImpactCheckMeta, error) {
	var meta ComplexityImpactCheckMeta
	if err := sonic.UnmarshalString(job.Metadata, &meta); err != nil {
		return suggestrun.ExamplesImpact{}, 0, meta, fmt.Errorf("read the impact check: %w", err)
	}
	var mu sync.Mutex
	var last time.Time
	write := func(force bool) {
		if progress == nil || (!force && time.Since(last) < impactCheckProgressEvery) {
			return
		}
		last = time.Now()
		if encoded, err := sonic.MarshalString(meta); err == nil {
			_ = progress(encoded)
		}
	}
	asked, err := suggestionWindow(meta.WindowSeconds)
	if err != nil {
		return suggestrun.ExamplesImpact{}, 0, meta, err
	}
	var prices map[string]ComplexityImpactPriceModel
	impact, window, err := p.examplesImpact(ctx, meta.RouterID, asked, meta.MaxRequests, meta.Examples, meta.Signals, meta.FocusLogIDs,
		func(stage string, total, toAsk, asked int, cost float64) {
			mu.Lock()
			defer mu.Unlock()
			changed := stage != meta.Stage
			meta.Stage, meta.Total, meta.ToAsk, meta.Asked, meta.Cost = stage, total, toAsk, asked, cost
			write(changed)
		}, &prices)
	mu.Lock()
	defer mu.Unlock()
	if err != nil {
		meta.Error = err.Error()
		return suggestrun.ExamplesImpact{}, 0, meta, err
	}
	meta.PriceModels = prices
	// The record keeps the report's total, scaled by the answered share.
	meta.Stage, meta.Total, meta.Asked, meta.Cost = ImpactCheckStagePricing, impact.Total, meta.ToAsk, impact.Cost
	write(true)
	return impact, window, meta, nil
}

// ComplexityImpactCheck reads one router's check: ErrImpactCheckNotFound
// when there is no such check, or it is another router's.
func (p *RoutingPlugin) ComplexityImpactCheck(ctx context.Context, routerID, checkID string) (ComplexityImpactCheckRecord, error) {
	if p.suggestions == nil {
		return ComplexityImpactCheckRecord{}, ErrImpactCheckJobsUnavailable
	}
	jobs := p.suggestions.jobs.Load()
	if jobs == nil {
		return ComplexityImpactCheckRecord{}, ErrImpactCheckJobsUnavailable
	}
	job, err := jobs.store.GetSidekiqJob(ctx, checkID)
	if err != nil {
		return ComplexityImpactCheckRecord{}, fmt.Errorf("read the impact check: %w", err)
	}
	if job == nil || job.Kind != ComplexityImpactCheckJobKind {
		return ComplexityImpactCheckRecord{}, ErrImpactCheckNotFound
	}
	var meta ComplexityImpactCheckMeta
	if err := sonic.UnmarshalString(job.Metadata, &meta); err != nil || meta.RouterID != routerID {
		return ComplexityImpactCheckRecord{}, ErrImpactCheckNotFound
	}
	return ComplexityImpactCheckRecord{ID: job.ID, Status: job.Status, CreatedAt: job.CreatedAt, CompletedAt: job.CompletedAt, LastError: job.LastError, Meta: meta}, nil
}

// CancelComplexityImpactCheck stops one router's queued or running check,
// on whichever node runs it, and returns the check as it then stands and
// whether this call stopped it: a check that had already ended is left as it
// was and reports false.
func (p *RoutingPlugin) CancelComplexityImpactCheck(ctx context.Context, routerID, checkID string) (ComplexityImpactCheckRecord, bool, error) {
	if _, err := p.ComplexityImpactCheck(ctx, routerID, checkID); err != nil {
		return ComplexityImpactCheckRecord{}, false, err
	}
	jobs := p.suggestions.jobs.Load()
	if jobs == nil {
		return ComplexityImpactCheckRecord{}, false, ErrImpactCheckJobsUnavailable
	}
	stopped, err := jobs.queue.Cancel(ctx, checkID)
	if err != nil {
		return ComplexityImpactCheckRecord{}, false, fmt.Errorf("cancel the impact check: %w", err)
	}
	record, err := p.ComplexityImpactCheck(ctx, routerID, checkID)
	return record, stopped, err
}
