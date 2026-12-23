package routing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggestrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const impactRouterID = "decision-router"

// impactPlugin serves a decision-model router with suggestions, whose logs
// hold six requests from an hour ago (three about refunds) and one from last
// week, each read back as "request <id>". Its decision model is not wired.
func impactPlugin(t *testing.T) *RoutingPlugin {
	t.Helper()
	p, store, _ := suggestionPlugin(t)
	p.SetComplexitySuggestionStore(store, func(_ context.Context, ids []string, _ int) (map[string]string, error) {
		// One read takes at most ComplexitySuggestionTextsPerRead logs, as the
		// server's does.
		ids = ids[:min(len(ids), ComplexitySuggestionTextsPerRead)]
		out := map[string]string{}
		for _, id := range ids {
			if id != "hidden-0" {
				out[id] = "request " + id
			}
		}
		return out, nil
	})
	p.SetEmbeddingRequestExecutor((&decisionEmbeddings{}).execute)
	settings := suggestionTestSettings()
	settings.Embedding = &configstore.ComplexitySuggestionsEmbedding{Provider: "openai", Model: "test-embedding-model"}
	serveDecisionRouter(t, p, impactRouterID, settings, &complexity.DecisionConfig{Provider: "typesafe", Model: "jev-latest"})
	now := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{"refund-0", "refund-1", "refund-2", "plan-0", "plan-1", "plan-2"} {
		addDecisionLog(t, store, id, impactRouterID, now.Add(-time.Hour), complexity.TierComplex, complexity.MechanismDecision)
	}
	addDecisionLog(t, store, "last-week", impactRouterID, now.Add(-8*24*time.Hour), complexity.TierComplex, complexity.MechanismDecision)
	return p
}

// refundDecisions answers SIMPLE for a request about a refund once the draft
// example describes refunds, and COMPLEX otherwise, counting its calls.
func refundDecisions(calls *atomic.Int64) DecisionRequestExecutor {
	return func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		calls.Add(1)
		simple := req.Questions[0].Choices[0].Description.Structured.(map[string]interface{})
		text := *req.Input.Messages[0].Content.Text
		if strings.Contains(text, "refund") && slices.Contains(simple["examples"].([]string), "Check the status of a refund") {
			return decisionChoiceResponse(complexity.TierSimple), nil
		}
		return decisionChoiceResponse(complexity.TierComplex), nil
	}
}

var refundDraft = []complexity.SuggestionPhrase{{Tier: complexity.TierSimple, Text: "Check the status of a refund"}}

// A check asks the router's decision model about a sample of its window,
// with its guidance as it is and with the whole draft added, and reports the
// window's tier mix on each side and the requests that change. The staged
// suggestions' requests are asked about apart from the sample, so they do
// not weight the mix toward the groups the draft was written from.
func TestComplexityImpactCheckAsksAboutTheWindowWithAndWithoutTheDraft(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	_, _, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.ErrorIs(t, err, ErrDecisionRequestExecutorNotConfigured)

	var calls atomic.Int64
	var mu sync.Mutex
	var sent []*schemas.BifrostDecisionRequest
	refunds := refundDecisions(&calls)
	p.SetDecisionRequestExecutor(func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		mu.Lock()
		sent = append(sent, req)
		mu.Unlock()
		return refunds(ctx, req)
	})
	var stages []string
	var lastAsked, lastToAsk int
	got, window, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"staged-refund"},
		func(stage string, _, toAsk, asked int, _ float64) {
			mu.Lock()
			defer mu.Unlock()
			if len(stages) == 0 || stages[len(stages)-1] != stage {
				stages = append(stages, stage)
			}
			lastAsked, lastToAsk = asked, toAsk
		})
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, window)
	assert.Equal(t, []string{ImpactCheckStageReading, ImpactCheckStageAsking}, stages)
	assert.Equal(t, 6, lastToAsk, "progress counts the sample: the six requests of the window, not the staged one")
	assert.Equal(t, 6, lastAsked)
	assert.Equal(t, 6, got.Requests, "the window's requests, not last week's")
	assert.Equal(t, 6, got.Total)
	assert.Equal(t, map[string]int{complexity.TierComplex: 6}, got.Live)
	assert.Equal(t, map[string]int{complexity.TierSimple: 3, complexity.TierComplex: 3}, got.Draft)
	require.Len(t, got.Changed, 3)
	for _, c := range got.Changed {
		assert.Contains(t, c.LogID, "refund-")
		assert.Equal(t, complexity.TierComplex, c.From)
		assert.Equal(t, complexity.TierSimple, c.To)
	}
	require.Len(t, got.Focus, 1, "the staged suggestion's request is reported apart from the sample")
	assert.Equal(t, suggestrun.TestedRequest{LogID: "staged-refund", Text: "request staged-refund", Current: suggestrun.DecisionRouting{Tier: complexity.TierComplex},
		With: suggestrun.DecisionRouting{Tier: complexity.TierSimple}, Changed: true}, got.Focus[0])
	assert.EqualValues(t, 14, calls.Load(), "two calls for each of the six sampled requests and the staged one")
	for _, req := range sent {
		assert.Equal(t, schemas.ModelProvider("typesafe"), req.Provider, "the router's own decision model")
		assert.Equal(t, "jev-latest", req.Model)
		assert.Equal(t, routerDecisionRequest(req.Provider, req.Model, nil, nil).Questions[0].Instructions, req.Questions[0].Instructions, "asked as routing asks")
		assert.Equal(t, []string{complexity.TierSimple, complexity.TierMedium, complexity.TierComplex}, choiceTiers(req.Questions[0]))
	}

	// A sample smaller than the window asks about that many and scales to
	// the window; a staged request the sample also drew is asked about once,
	// and one whose text is hidden not at all.
	calls.Store(0)
	got, _, err = p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 2, refundDraft, nil, []string{"refund-0", "hidden-0"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Requests)
	assert.Equal(t, 6, got.Total)
	if slices.ContainsFunc(got.Changed, func(c suggestrun.ImpactChange) bool { return c.LogID == "refund-0" }) {
		assert.EqualValues(t, 4, calls.Load(), "the staged request was in the sample")
	} else {
		assert.EqualValues(t, 6, calls.Load())
	}
	require.Len(t, got.Focus, 1, "the hidden request is left out")
	assert.Equal(t, "refund-0", got.Focus[0].LogID)
	assert.True(t, got.Focus[0].Changed)

	// The whole window draws every staged request in it, so each is asked
	// about once: two calls for each of the six.
	calls.Store(0)
	got, _, err = p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"refund-0"}, nil)
	require.NoError(t, err)
	require.Len(t, got.Focus, 1)
	assert.Equal(t, "refund-0", got.Focus[0].LogID)
	assert.EqualValues(t, 12, calls.Load(), "a staged request the sample drew is asked about once")
}

// A check stops once its router is no longer served: a removed router's
// check makes no more decision-model calls and ends with the removal as its
// error, rather than running out its sample.
func TestComplexityImpactCheckStopsWhenItsRouterIsRemoved(t *testing.T) {
	p := impactPlugin(t)
	var calls atomic.Int64
	var removed sync.Once
	var removeErr error
	refunds := refundDecisions(&calls)
	p.SetDecisionRequestExecutor(func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		// The executor runs on the check's workers, where require would end
		// only the worker: the removal's error is asserted after the check.
		removed.Do(func() { removeErr = p.RemoveModelRouter(impactRouterID) })
		return refunds(ctx, req)
	})
	_, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"staged-refund"}, nil)
	require.NoError(t, removeErr)
	require.ErrorIs(t, err, ErrImpactCheckRouterRemoved)
	assert.Less(t, calls.Load(), int64(14), "the calls after the removal are not made")
}

// A check is refused, before anything is asked, for what it cannot check.
func TestComplexityImpactCheckRefusesWhatItCannotCheck(t *testing.T) {
	p := impactPlugin(t)
	var calls atomic.Int64
	p.SetDecisionRequestExecutor(refundDecisions(&calls))
	ctx := context.Background()
	// A router with suggestion settings but no embedding model to read the
	// window with, refused as a suggestion run refuses it.
	noEmbedding := suggestionTestSettings()
	noEmbedding.Enabled = false
	serveDecisionRouter(t, p, "no-embedding", noEmbedding, &complexity.DecisionConfig{Provider: "typesafe", Model: "jev-latest"})
	for name, tc := range map[string]struct {
		router      string
		window      time.Duration
		maxRequests int
		examples    []complexity.SuggestionPhrase
		signals     []complexity.SuggestionPhrase
		want        error
	}{
		"an empty draft":             {impactRouterID, 0, 0, nil, nil, suggestrun.ErrInvalidPhraseTest},
		"another tier's signal":      {impactRouterID, 0, 0, nil, []complexity.SuggestionPhrase{{Tier: complexity.TierSimple, Text: configstore.DefaultComplexityDecisionGuidance().Criteria[complexity.TierComplex].Signals[0]}}, suggestrun.ErrInvalidPhraseTest},
		"another tier's example":     {impactRouterID, 0, 0, []complexity.SuggestionPhrase{{Tier: complexity.TierSimple, Text: configstore.DefaultComplexityDecisionGuidance().Criteria[complexity.TierComplex].Examples[0]}}, nil, suggestrun.ErrInvalidPhraseTest},
		"past the lookback":          {impactRouterID, 30 * 24 * time.Hour, 0, refundDraft, nil, ErrComplexitySuggestionWindow},
		"a sample out of range":      {impactRouterID, 0, suggestrun.MaxImpactRequests + 1, refundDraft, nil, ErrImpactCheckSize},
		"a negative sample":          {impactRouterID, 0, -1, refundDraft, nil, ErrImpactCheckSize},
		"a semantic router":          {captureRouterID, 0, 0, refundDraft, nil, ErrComplexitySuggestionsClassifier},
		"a router it does not serve": {"missing", 0, 0, refundDraft, nil, ErrUnknownComplexityRouter},
		"no embedding model":         {"no-embedding", 0, 0, refundDraft, nil, complexity.ErrNoDecisionEmbedding},
	} {
		_, _, err := p.ComplexitySuggestionExamplesImpact(ctx, tc.router, tc.window, tc.maxRequests, tc.examples, tc.signals, nil, nil)
		require.ErrorIs(t, err, tc.want, name)
		_, err = p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: tc.router, WindowSeconds: int64(tc.window / time.Second), MaxRequests: tc.maxRequests, Examples: tc.examples, Signals: tc.signals})
		require.ErrorIs(t, err, tc.want, name+", when started")
	}
	assert.Zero(t, calls.Load())
}

// A draft the check would refuse is refused for itself, on any gateway: the
// draft is checked before what the gateway lacks to read the window (the
// suggestions embedding model, the capture store), so only a draft that
// passes is answered with what is missing.
func TestComplexityImpactCheckRefusesABadDraftBeforeWhatTheGatewayLacks(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	noEmbedding := suggestionTestSettings()
	noEmbedding.Enabled = false
	serveDecisionRouter(t, p, "no-embedding", noEmbedding, &complexity.DecisionConfig{Provider: "typesafe", Model: "jev-latest"})
	p.complexityVectorStore.Store(nil)
	oneSignal := []complexity.SuggestionPhrase{{Tier: complexity.TierComplex, Text: "weigh several constraints before answering"}}
	tooManySignals := make([]complexity.SuggestionPhrase, 0, 31)
	for i := range 31 {
		tooManySignals = append(tooManySignals, complexity.SuggestionPhrase{Tier: complexity.TierComplex, Text: fmt.Sprintf("a drafted COMPLEX signal %d", i+1)})
	}
	otherTiers := []complexity.SuggestionPhrase{{Tier: complexity.TierSimple, Text: configstore.DefaultComplexityDecisionGuidance().Criteria[complexity.TierComplex].Examples[0]}}
	for name, tc := range map[string]struct {
		router      string
		window      time.Duration
		maxRequests int
		examples    []complexity.SuggestionPhrase
		signals     []complexity.SuggestionPhrase
		want        error
	}{
		"an empty draft, with no capture store":             {impactRouterID, 0, 0, nil, nil, suggestrun.ErrInvalidPhraseTest},
		"another tier's example, with no capture store":     {impactRouterID, 0, 0, otherTiers, nil, suggestrun.ErrInvalidPhraseTest},
		"a window past the lookback, with no capture store": {impactRouterID, 30 * 24 * time.Hour, 0, refundDraft, nil, ErrComplexitySuggestionWindow},
		"a sample out of range, with no capture store":      {impactRouterID, 0, suggestrun.MaxImpactRequests + 1, refundDraft, nil, ErrImpactCheckSize},
		"an empty draft, with no embedding model":           {"no-embedding", 0, 0, nil, nil, suggestrun.ErrInvalidPhraseTest},
		"a draft that passes, with no capture store":        {impactRouterID, 0, 0, refundDraft, nil, complexity.ErrNoCaptureStore},
		"a draft that passes, with no embedding model":      {"no-embedding", 0, 0, refundDraft, nil, complexity.ErrNoDecisionEmbedding},
		"31 signals in a tier, with no capture store":       {impactRouterID, 0, 0, nil, tooManySignals, suggestrun.ErrInvalidPhraseTest},
		"signals alone that pass, with no capture store":    {impactRouterID, 0, 0, nil, oneSignal, complexity.ErrNoCaptureStore},
	} {
		_, _, err := p.ComplexitySuggestionExamplesImpact(ctx, tc.router, tc.window, tc.maxRequests, tc.examples, tc.signals, nil, nil)
		require.ErrorIs(t, err, tc.want, name)
		_, err = p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: tc.router, WindowSeconds: int64(tc.window / time.Second), MaxRequests: tc.maxRequests, Examples: tc.examples, Signals: tc.signals})
		require.ErrorIs(t, err, tc.want, name+", when started")
	}
}

// impactJobs is a job table for checks: it keeps what is queued and answers
// reads of it.
type impactJobs struct {
	mu         sync.Mutex
	jobs       map[string]*tables.TableSidekiqJob
	cancelled  []string
	enqueueErr error // returned by EnqueuePartitioned
	writeOnErr bool  // write the job before returning enqueueErr
	lookupErr  error // returned by GetSidekiqJob
}

func (j *impactJobs) EnqueuePartitioned(_ context.Context, id, kind, partition, metadata, _ string) error {
	if kind != ComplexityImpactCheckJobKind || partition != ComplexityImpactCheckJobKind+":"+impactRouterID {
		return fmt.Errorf("unexpected kind %s / partition %s", kind, partition)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.enqueueErr != nil && !j.writeOnErr {
		return j.enqueueErr
	}
	if j.jobs == nil {
		j.jobs = map[string]*tables.TableSidekiqJob{}
	}
	j.jobs[id] = &tables.TableSidekiqJob{ID: id, Kind: kind, Status: "pending", Metadata: metadata, CreatedAt: time.Now()}
	return j.enqueueErr
}

func (j *impactJobs) Cancel(_ context.Context, id string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cancelled = append(j.cancelled, id)
	job, ok := j.jobs[id]
	if !ok {
		return false, nil
	}
	switch job.Status {
	case tables.SidekiqStatusCompleted, tables.SidekiqStatusFailed, tables.SidekiqStatusCancelled:
		return false, nil // the runner leaves an ended job as it is
	}
	job.Status = tables.SidekiqStatusCancelled
	return true, nil
}

func (j *impactJobs) GetSidekiqJob(_ context.Context, id string) (*tables.TableSidekiqJob, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lookupErr != nil {
		return nil, j.lookupErr
	}
	if job, ok := j.jobs[id]; ok {
		copied := *job
		return &copied, nil
	}
	return nil, nil
}

func (j *impactJobs) GetInFlightSidekiqJobByKind(context.Context, string) (*tables.TableSidekiqJob, error) {
	return nil, nil
}

func (j *impactJobs) GetLatestSidekiqJobByKind(context.Context, string) (*tables.TableSidekiqJob, error) {
	return nil, nil
}

// A check is queued as a job of its router's partition, runs from its job,
// writing its stages and counts to the job's metadata as it goes, and is
// read and cancelled through its router only. Its requests are named by log
// ID; their text never goes into the job.
func TestComplexityImpactCheckRunsAsAJob(t *testing.T) {
	p := impactPlugin(t)
	var calls atomic.Int64
	p.SetDecisionRequestExecutor(refundDecisions(&calls))
	ctx := context.Background()
	meta := ComplexityImpactCheckMeta{RouterID: impactRouterID, WindowSeconds: 86400, MaxRequests: 0, Examples: refundDraft, FocusLogIDs: []string{"staged-refund"}, DraftKey: "draft-1",
		Stage: "stale", Asked: 9, PriceModels: map[string]ComplexityImpactPriceModel{complexity.TierSimple: {Provider: "openai", Model: "sent"}}}

	_, err := p.StartComplexityImpactCheck(ctx, meta)
	require.ErrorIs(t, err, ErrImpactCheckJobsUnavailable, "with no job runner there is nowhere to run it")
	_, err = p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft, DraftKey: strings.Repeat("é", maxImpactCheckDraftKey)})
	require.ErrorIs(t, err, ErrImpactCheckJobsUnavailable, "a key of %d characters is within its bound, however many bytes they take", maxImpactCheckDraftKey)
	jobs := &impactJobs{}
	p.SetComplexitySuggestionJobs(jobs, jobs)
	_, err = p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft, DraftKey: strings.Repeat("k", maxImpactCheckDraftKey+1)})
	require.ErrorIs(t, err, suggestrun.ErrInvalidPhraseTest, "a draft key past its bound")
	// A window in seconds that no duration holds is refused, not read as no
	// window (2^55 seconds wraps to zero nanoseconds), and so is a negative one;
	// a job carrying one fails rather than checking the whole lookback.
	for _, seconds := range []int64{1 << 55, -1} {
		_, err = p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft, WindowSeconds: seconds})
		require.ErrorIs(t, err, ErrComplexitySuggestionWindow, "%d seconds", seconds)
		encoded, err := sonic.MarshalString(ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft, WindowSeconds: seconds})
		require.NoError(t, err)
		_, _, _, err = p.RunComplexityImpactCheckJob(ctx, tables.TableSidekiqJob{ID: "overflow", Metadata: encoded}, nil)
		require.ErrorIs(t, err, ErrComplexitySuggestionWindow, "a job of %d seconds", seconds)
	}

	id, err := p.StartComplexityImpactCheck(ctx, meta)
	require.NoError(t, err)
	queued, err := p.ComplexityImpactCheck(ctx, impactRouterID, id)
	require.NoError(t, err)
	assert.Equal(t, "pending", queued.Status)
	assert.Equal(t, "draft-1", queued.Meta.DraftKey)
	assert.Empty(t, queued.Meta.Stage, "progress a caller sends is not taken")
	assert.Zero(t, queued.Meta.Asked)
	assert.Nil(t, queued.Meta.PriceModels, "the prices are read when the check runs, not taken from the caller")
	_, err = p.ComplexityImpactCheck(ctx, captureRouterID, id)
	require.ErrorIs(t, err, ErrImpactCheckNotFound, "another router's check")
	require.NoError(t, p.ValidateComplexitySuggestionClassifier(captureRouterID, complexity.ClassifierSemantic), "a semantic router takes a phrase test")
	require.ErrorIs(t, p.ValidateComplexitySuggestionClassifier(captureRouterID, complexity.ClassifierDecision), ErrComplexitySuggestionExamplesOnly)
	require.ErrorIs(t, p.ValidateComplexitySuggestionClassifier(captureRouterID, complexity.ClassifierLLM), ErrComplexitySuggestionsClassifier, "no suggestion call is made for another classifier")
	_, err = p.ComplexityImpactCheck(ctx, impactRouterID, "missing")
	require.ErrorIs(t, err, ErrImpactCheckNotFound)

	job, err := jobs.GetSidekiqJob(ctx, id)
	require.NoError(t, err)
	assert.NotContains(t, job.Metadata, "request staged-refund", "request text is not stored with the job")
	var written []ComplexityImpactCheckMeta
	impact, window, final, err := p.RunComplexityImpactCheckJob(ctx, *job, func(metadata string) error {
		// Progress is written from the check's workers, where require would
		// end only the worker; the writer drops this error, so the assertion
		// is what reports it.
		var m ComplexityImpactCheckMeta
		if err := sonic.UnmarshalString(metadata, &m); err != nil {
			assert.NoError(t, err, "progress metadata")
			return err
		}
		written = append(written, m)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, window)
	assert.Equal(t, 3, len(impact.Changed))
	require.NotEmpty(t, written)
	assert.Equal(t, ImpactCheckStageReading, written[0].Stage, "each stage is written as it starts")
	assert.Equal(t, ImpactCheckStagePricing, written[len(written)-1].Stage)
	assert.Equal(t, ImpactCheckStagePricing, final.Stage)
	assert.Equal(t, 6, final.ToAsk, "the sample, not the staged request it did not draw")
	assert.Equal(t, 6, final.Asked)
	assert.Equal(t, 6, final.Total)
	assert.Empty(t, final.Error)

	// A failed check ends with its error in its metadata.
	p.SetDecisionRequestExecutor(func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "decision model down"}}
	})
	_, _, failed, err := p.RunComplexityImpactCheckJob(ctx, *job, nil)
	require.ErrorContains(t, err, "decision model down")
	assert.Contains(t, failed.Error, "decision model down")

	cancelled, stopped, err := p.CancelComplexityImpactCheck(ctx, impactRouterID, id)
	require.NoError(t, err)
	assert.True(t, stopped, "a queued check is stopped")
	assert.Equal(t, "cancelled", cancelled.Status)
	assert.Equal(t, []string{id}, jobs.cancelled)
	again, stopped, err := p.CancelComplexityImpactCheck(ctx, impactRouterID, id)
	require.NoError(t, err)
	assert.False(t, stopped, "a check that already ended is not stopped again")
	assert.Equal(t, "cancelled", again.Status)
	_, _, err = p.CancelComplexityImpactCheck(ctx, captureRouterID, id)
	require.ErrorIs(t, err, ErrImpactCheckNotFound, "another router's check is not cancelled")
	assert.Len(t, jobs.cancelled, 2)
}

// An enqueue error does not prove the check was not queued: the check's own
// job is looked up, and a check written after all is answered as started, so
// its ID is not lost while it runs. Only a job that is not there, or a lookup
// that fails, is reported as an error.
func TestComplexityImpactCheckLooksUpItsJobAfterAnEnqueueError(t *testing.T) {
	ctx := context.Background()
	meta := ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft}
	lost := errors.New("connection reset after commit")

	t.Run("written after all", func(t *testing.T) {
		p := impactPlugin(t)
		p.SetDecisionRequestExecutor(refundDecisions(new(atomic.Int64)))
		jobs := &impactJobs{enqueueErr: lost, writeOnErr: true}
		p.SetComplexitySuggestionJobs(jobs, jobs)
		id, err := p.StartComplexityImpactCheck(ctx, meta)
		require.NoError(t, err)
		require.NotEmpty(t, id)
		job, err := jobs.GetSidekiqJob(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, job, "the ID answered is the queued check's")
	})
	t.Run("not written", func(t *testing.T) {
		p := impactPlugin(t)
		p.SetDecisionRequestExecutor(refundDecisions(new(atomic.Int64)))
		jobs := &impactJobs{enqueueErr: lost}
		p.SetComplexitySuggestionJobs(jobs, jobs)
		id, err := p.StartComplexityImpactCheck(ctx, meta)
		require.ErrorIs(t, err, lost)
		assert.Empty(t, id)
	})
	t.Run("lookup fails", func(t *testing.T) {
		p := impactPlugin(t)
		down := errors.New("job store down")
		p.SetDecisionRequestExecutor(refundDecisions(new(atomic.Int64)))
		jobs := &impactJobs{enqueueErr: lost, writeOnErr: true, lookupErr: down}
		p.SetComplexitySuggestionJobs(jobs, jobs)
		id, err := p.StartComplexityImpactCheck(ctx, meta)
		require.ErrorIs(t, err, lost)
		require.ErrorIs(t, err, down)
		assert.ErrorContains(t, err, "could not confirm whether the check was queued")
		assert.Empty(t, id)
	})
}

// A sample larger than one text read is read in several: every request it
// draws is asked about, and the window's total is not cut to what one read
// returns.
func TestComplexityImpactCheckReadsASampleLargerThanOneTextRead(t *testing.T) {
	p, store, _ := suggestionPlugin(t)
	p.SetComplexitySuggestionStore(store, func(_ context.Context, ids []string, _ int) (map[string]string, error) {
		ids = ids[:min(len(ids), ComplexitySuggestionTextsPerRead)]
		out := make(map[string]string, len(ids))
		for _, id := range ids {
			out[id] = "request " + id
		}
		return out, nil
	})
	p.SetEmbeddingRequestExecutor((&decisionEmbeddings{}).execute)
	settings := suggestionTestSettings()
	settings.Embedding = &configstore.ComplexitySuggestionsEmbedding{Provider: "openai", Model: "test-embedding-model"}
	serveDecisionRouter(t, p, impactRouterID, settings, &complexity.DecisionConfig{Provider: "typesafe", Model: "jev-latest"})
	now := time.Now().UTC().Truncate(time.Second)
	const logs = 3*ComplexitySuggestionTextsPerRead + 5
	for i := range logs {
		addDecisionLog(t, store, fmt.Sprintf("log-%d", i), impactRouterID, now.Add(-time.Hour), complexity.TierComplex, complexity.MechanismDecision)
	}
	var calls atomic.Int64
	p.SetDecisionRequestExecutor(refundDecisions(&calls))

	got, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, logs, got.Requests, "the whole window is asked about")
	assert.Equal(t, logs, got.Total)
	assert.Equal(t, int64(2*logs), calls.Load(), "two calls per request")

	calls.Store(0)
	got, _, err = p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, ComplexitySuggestionTextsPerRead+10, refundDraft, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, ComplexitySuggestionTextsPerRead+10, got.Requests, "a sample past one read is asked about whole")
	assert.Equal(t, logs, got.Total)
}

// A sample of part of the window stands for the window in the share it kept:
// a sampled request left out, for its text or because the decision model did
// not answer it, stands for as many of the window's requests as the sample is
// smaller than the window, so the window's total is scaled by the share of
// the sample kept, not cut by one per request left out. A sample of the whole
// window keeps the exact count.
func TestComplexityImpactCheckScalesAPartialSampleToTheWindow(t *testing.T) {
	logNumber := regexp.MustCompile(`log-(\d+)`)
	// number runs on the check's workers, so it asserts without require,
	// which would end only the worker.
	number := func(text string) int {
		m := logNumber.FindStringSubmatch(text)
		if !assert.NotNil(t, m, text) {
			return -1
		}
		n, err := strconv.Atoi(m[1])
		if !assert.NoError(t, err) {
			return -1
		}
		return n
	}
	p, store, _ := suggestionPlugin(t)
	// Once the window is captured, a quarter of its requests have no text
	// left (their logs were cleaned up since).
	var textGone atomic.Bool
	p.SetComplexitySuggestionStore(store, func(_ context.Context, ids []string, _ int) (map[string]string, error) {
		out := make(map[string]string, len(ids))
		for _, id := range ids {
			if !textGone.Load() || number(id)%4 != 0 {
				out[id] = "request " + id
			}
		}
		return out, nil
	})
	p.SetEmbeddingRequestExecutor((&decisionEmbeddings{}).execute)
	settings := suggestionTestSettings()
	settings.Embedding = &configstore.ComplexitySuggestionsEmbedding{Provider: "openai", Model: "test-embedding-model"}
	serveDecisionRouter(t, p, impactRouterID, settings, &complexity.DecisionConfig{Provider: "typesafe", Model: "jev-latest"})
	now := time.Now().UTC().Truncate(time.Second)
	const logs, size = 400, 100
	for i := range logs {
		addDecisionLog(t, store, fmt.Sprintf("log-%d", i), impactRouterID, now.Add(-time.Hour), complexity.TierComplex, complexity.MechanismDecision)
	}
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	// Another quarter is never answered.
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if number(*req.Input.Messages[0].Content.Text)%4 == 1 {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		}
		return refunds(bctx, req)
	})
	scaled := func(kept int) int { return int(math.Round(float64(logs) * float64(kept) / size)) }
	// A first check captures the whole window, every request with its text.
	_, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, size, refundDraft, nil, nil, nil)
	require.NoError(t, err)
	textGone.Store(true)

	var mu sync.Mutex
	var askingTotal, toAsk int
	got, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, size, refundDraft, nil, nil,
		func(stage string, total, n, _ int, _ float64) {
			mu.Lock()
			defer mu.Unlock()
			if stage == ImpactCheckStageAsking {
				askingTotal, toAsk = total, n
			}
		})
	require.NoError(t, err)
	require.Less(t, toAsk, size, "some sampled requests had no text")
	require.Positive(t, got.Unanswered, "some sampled requests were not answered")
	assert.Equal(t, toAsk-got.Unanswered, got.Requests)
	assert.Equal(t, scaled(toAsk), askingTotal, "while asking, the window is scaled by the share of the sample with text")
	assert.Equal(t, scaled(got.Requests), got.Total, "the window is scaled by the share of the sample answered")

	// The whole window sampled keeps the exact count of what is left.
	got, _, err = p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, logs/2, got.Requests, "half the window has text and is answered")
	assert.Equal(t, logs/2, got.Total)
}

// A decision answer with no usable tier (no complexity answer, or a tier the
// router does not have) is not an answer: it is tried again, and a request
// still without one is left out of the sample and counted as unanswered, as a
// failed call is. A check none of whose requests gets a usable answer fails.
func TestComplexityImpactCheckCountsAnAnswerWithoutATierAsUnanswered(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	var mu sync.Mutex
	tried := map[string]int{}
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		text := *req.Input.Messages[0].Content.Text
		mu.Lock()
		defer mu.Unlock()
		tried[text]++
		switch {
		case strings.Contains(text, "plan-0"):
			return &schemas.BifrostDecisionResponse{Model: "jev-1.13.0"}, nil // no answers at all
		case strings.Contains(text, "plan-1"):
			return decisionChoiceResponse("ENORMOUS"), nil // a tier the router does not have
		case strings.Contains(text, "plan-2") && tried[text] == 1:
			return decisionChoiceResponse("ENORMOUS"), nil // usable when tried again
		}
		return refunds(bctx, req)
	})
	got, _, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Unanswered, "plan-0 and plan-1 never get a usable answer")
	assert.Equal(t, 4, got.Requests, "the four answered requests make the sample")
	assert.Equal(t, 4, got.Total)
	for _, mix := range []map[string]int{got.Live, got.Draft} {
		for tier := range mix {
			assert.Contains(t, []string{complexity.TierSimple, complexity.TierMedium, complexity.TierComplex}, tier, "no request is counted as routed to no tier")
		}
	}
	assert.Equal(t, 2, tried["request plan-0"], "tried twice, then left out")
	assert.Equal(t, 3, tried["request plan-2"], "answered when tried again, then asked with the draft")

	p.SetDecisionRequestExecutor(func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return decisionChoiceResponse("ENORMOUS"), nil
	})
	_, _, err = p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.Error(t, err, "no request got a usable answer")
}

// A staged suggestion's request the decision model does not answer is counted
// apart (FocusUnanswered), not dropped without a word, and stays out of the
// sample and its count. One whose text is gone is left out, as before.
func TestComplexityImpactCheckCountsUnansweredStagedRequests(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if strings.Contains(*req.Input.Messages[0].Content.Text, "last-week") {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		}
		return refunds(bctx, req)
	})
	got, _, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"refund-0", "last-week", "hidden-0"}, nil)
	require.NoError(t, err)
	require.Len(t, got.Focus, 1)
	assert.Equal(t, "refund-0", got.Focus[0].LogID)
	assert.Equal(t, 1, got.FocusUnanswered, "last-week was asked about and not answered; hidden-0 has no text")
	assert.Zero(t, got.Unanswered, "a staged request is not part of the sample")
	assert.Equal(t, 6, got.Total)

	// A staged request the sample also drew, and the decision model did not
	// answer, is left out of both: the sample counts it, and so does focus.
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if strings.Contains(*req.Input.Messages[0].Content.Text, "plan-0") {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		}
		return refunds(bctx, req)
	})
	got, _, err = p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"plan-0"}, nil)
	require.NoError(t, err)
	assert.Empty(t, got.Focus)
	assert.Equal(t, 1, got.Unanswered, "plan-0 is in the sample")
	assert.Equal(t, 1, got.FocusUnanswered, "plan-0 is also staged")
}

// A window none of whose sampled requests has text has no sample to stand
// on, so a staged request the decision model did not answer is counted, as
// any unanswered staged request is, and does not fail the check.
func TestComplexityImpactCheckCountsAnUnansweredStagedRequestWhenNoSampledRequestHasText(t *testing.T) {
	p := impactPlugin(t)
	p.SetComplexitySuggestionStore(p.suggestionDeps().store, func(_ context.Context, ids []string, _ int) (map[string]string, error) {
		out := map[string]string{}
		for _, id := range ids {
			if id == "last-week" {
				out[id] = "request " + id
			}
		}
		return out, nil
	})
	p.SetDecisionRequestExecutor(func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider is down"}}
	})
	got, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"last-week"}, nil)
	require.NoError(t, err)
	assert.Zero(t, got.Requests)
	assert.Empty(t, got.Focus)
	assert.Equal(t, 1, got.FocusUnanswered)
}

// A check none of whose sampled requests is answered fails, even when a
// staged request outside the sample is: the window's mix has no basis then.
func TestComplexityImpactCheckFailsWhenOnlyStagedRequestsAreAnswered(t *testing.T) {
	p := impactPlugin(t)
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if strings.Contains(*req.Input.Messages[0].Content.Text, "last-week") {
			return refunds(bctx, req)
		}
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider is down"}}
	})
	_, _, err := p.ComplexitySuggestionExamplesImpact(context.Background(), impactRouterID, 24*time.Hour, 0, refundDraft, nil, []string{"last-week"}, nil)
	require.Error(t, err, "only the staged request outside the sample was answered")
	assert.Contains(t, err.Error(), "provider is down")
}

// A check's record keeps the total the report scales the window by, once
// its requests are answered: one the decision model never answers is left
// out of both.
func TestComplexityImpactCheckRecordsTheReportTotal(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if strings.Contains(*req.Input.Messages[0].Content.Text, "plan-0") {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		}
		return refunds(bctx, req)
	})
	encoded, err := sonic.MarshalString(ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft})
	require.NoError(t, err)
	got, _, meta, err := p.RunComplexityImpactCheckJob(ctx, tables.TableSidekiqJob{ID: "total", Metadata: encoded}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, got.Unanswered)
	assert.Equal(t, ImpactCheckStagePricing, meta.Stage)
	assert.Equal(t, got.Total, meta.Total, "the record's total is the report's")
}

// A check is priced at the tier targets of the router it compares against,
// read when it runs: a check queued before the router's targets changed
// prices the targets it asked with, not the ones it was started with.
func TestComplexityImpactCheckIsPricedAtTheTargetsItRanWith(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	rt, ok := p.modelRouter(impactRouterID)
	require.True(t, ok)
	// save stores the router with one SIMPLE target, as the live store's
	// record holds it.
	save := func(provider, model string) {
		record := &registry.ModelRouter{Router: configstore.ModelRouter{
			ID: impactRouterID, Name: impactRouterID,
			Targets: []tables.TableModelRouterTarget{{Tier: complexity.TierSimple, Provider: &provider, Model: &model}},
		}}
		rt.record = func() (*registry.ModelRouter, bool) { return record, true }
	}
	save("openai", "gpt-4o-mini")
	var calls atomic.Int64
	p.SetDecisionRequestExecutor(refundDecisions(&calls))
	encoded, err := sonic.MarshalString(ComplexityImpactCheckMeta{RouterID: impactRouterID, Examples: refundDraft})
	require.NoError(t, err)
	// Edited while the check waited in the queue.
	save("openai", "gpt-4.1-mini")
	_, _, meta, err := p.RunComplexityImpactCheckJob(ctx, tables.TableSidekiqJob{ID: "priced", Metadata: encoded}, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]ComplexityImpactPriceModel{complexity.TierSimple: {Provider: "openai", Model: "gpt-4.1-mini"}}, meta.PriceModels)
}

// A decision call that fails is tried again; a request still unanswered is
// left out of the sample, as one whose text is gone is, and counted, so one
// slow call does not fail the check. A check none of whose requests is
// answered fails.
func TestComplexityImpactCheckLeavesOutARequestTheDecisionModelDoesNotAnswer(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	var calls atomic.Int64
	refunds := refundDecisions(&calls)
	var mu sync.Mutex
	failed := map[string]int{}
	p.SetDecisionRequestExecutor(func(bctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		text := *req.Input.Messages[0].Content.Text
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(text, "plan-0"):
			// Never answered.
			failed[text]++
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		case strings.Contains(text, "plan-1") && failed[text] == 0:
			// Answered when tried again.
			failed[text]++
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "request timed out waiting for provider response: context deadline exceeded"}}
		}
		return refunds(bctx, req)
	})
	var lastToAsk, lastAsked int
	got, _, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil,
		func(_ string, _, toAsk, asked int, _ float64) {
			mu.Lock()
			defer mu.Unlock()
			lastToAsk, lastAsked = toAsk, asked
		})
	require.NoError(t, err)
	assert.Equal(t, 1, got.Unanswered, "plan-0 is never answered")
	assert.Equal(t, 5, got.Requests, "the five answered requests make the sample")
	assert.Equal(t, 5, got.Total, "and the window is scaled by what was answered")
	assert.Equal(t, map[string]int{complexity.TierSimple: 3, complexity.TierComplex: 2}, got.Draft)
	assert.Equal(t, 6, lastToAsk)
	assert.Equal(t, 6, lastAsked, "an unanswered request is still counted as asked")
	assert.Equal(t, 2, failed["request plan-0"], "tried twice, then left out")
	assert.Equal(t, 1, failed["request plan-1"], "answered when tried again")

	p.SetDecisionRequestExecutor(func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider is down"}}
	})
	_, _, err = p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, refundDraft, nil, nil, nil)
	require.Error(t, err, "no request answered")
	assert.Contains(t, err.Error(), "provider is down")
}

// A draft of signals alone is checked the way examples are: the decision
// model reads them beside the tier's own signals, and the requests they
// describe move to their tier. A check started with them keeps them.
func TestComplexityImpactCheckChecksSignals(t *testing.T) {
	p := impactPlugin(t)
	ctx := context.Background()
	signal := []complexity.SuggestionPhrase{{Tier: complexity.TierSimple, Text: "Recall one documented procedure"}}
	p.SetDecisionRequestExecutor(func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		simple := req.Questions[0].Choices[0].Description.Structured.(map[string]interface{})
		text := *req.Input.Messages[0].Content.Text
		if signals, _ := simple["signals"].([]string); strings.Contains(text, "plan-") && slices.Contains(signals, signal[0].Text) {
			return decisionChoiceResponse(complexity.TierSimple), nil
		}
		return decisionChoiceResponse(complexity.TierComplex), nil
	})
	got, _, err := p.ComplexitySuggestionExamplesImpact(ctx, impactRouterID, 24*time.Hour, 0, nil, signal, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{complexity.TierSimple: 3, complexity.TierComplex: 3}, got.Draft)
	require.Len(t, got.Changed, 3)
	for _, c := range got.Changed {
		assert.Contains(t, c.LogID, "plan-")
	}

	jobs := &impactJobs{}
	p.SetComplexitySuggestionJobs(jobs, jobs)
	id, err := p.StartComplexityImpactCheck(ctx, ComplexityImpactCheckMeta{RouterID: impactRouterID, Signals: signal})
	require.NoError(t, err)
	queued, err := p.ComplexityImpactCheck(ctx, impactRouterID, id)
	require.NoError(t, err)
	assert.Equal(t, signal, queued.Meta.Signals)
}
