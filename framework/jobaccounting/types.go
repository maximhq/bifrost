package jobaccounting

import (
	"context"
	"errors"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

const defaultClaimTTL = 5 * time.Minute

// ProviderCallError carries the provider's HTTP status alongside the message, so a
// settler can tell a job the provider has forgotten from one it merely could not
// reach this time.
//
// Without it every provider failure looks alike: the poll returns a bare error, the
// sweeper reschedules, and a job whose id the provider will never recognise again
// still burns its whole attempt budget before parking under the wrong reason.
type ProviderCallError struct {
	// StatusCode is the provider's HTTP status, or 0 when the failure happened
	// before a response was received (a timeout, a transport error).
	StatusCode int
	Message    string
}

func (e *ProviderCallError) Error() string { return e.Message }

// NewProviderCallError converts a BifrostError into an error that keeps its status
// code. Returns nil for a nil input so call sites can pass a provider error through
// unconditionally.
func NewProviderCallError(err *schemas.BifrostError) error {
	if err == nil {
		return nil
	}
	call := &ProviderCallError{Message: err.GetErrorString()}
	if err.StatusCode != nil {
		call.StatusCode = *err.StatusCode
	}
	return call
}

// ProviderCallStatus reports the provider HTTP status behind err, or 0 when err did
// not come from a provider response. It unwraps, so a settler that annotates a poll
// failure does not lose the code.
func ProviderCallStatus(err error) int {
	var call *ProviderCallError
	if errors.As(err, &call) {
		return call.StatusCode
	}
	return 0
}

// ProviderCallOutcome is how a settler should treat a failed provider call.
type ProviderCallOutcome int

const (
	// ProviderCallRetry is a failure that may not recur: a 5xx, a rate limit, or no
	// response at all. Poll again later.
	ProviderCallRetry ProviderCallOutcome = iota
	// ProviderCallGone is a job the provider no longer recognises. Expected — jobs
	// and their assets age out.
	ProviderCallGone
	// ProviderCallAccessDenied is the pinned key being refused: revoked, rotated,
	// or unpaid. Sound only because the sweeper polls key-pinned (see
	// internalJobContext); an unpinned poll could get this merely by picking a key
	// that did not create the job, where a different key would have worked.
	ProviderCallAccessDenied
	// ProviderCallRejected is the provider refusing the request itself. Nothing
	// aged out — Bifrost built something the provider will not accept, and asking
	// again with the same bytes cannot change that.
	ProviderCallRejected
)

// retryableClientStatusCodes are the 4xx codes worth polling again. Every other 4xx
// is the provider's final answer.
var retryableClientStatusCodes = map[int]bool{
	408: true, // Request Timeout — the server gave up waiting, not a refusal
	429: true, // Too Many Requests — capacity, and the same key works later
}

// ClassifyProviderCall decides whether a failed provider call is worth retrying,
// and if not, why it failed. A status of 0 (no response reached us) retries.
func ClassifyProviderCall(err error) ProviderCallOutcome {
	status := ProviderCallStatus(err)
	if status < 400 || status > 499 || retryableClientStatusCodes[status] {
		return ProviderCallRetry
	}
	switch status {
	case 404, 410:
		return ProviderCallGone
	case 401, 402, 403:
		return ProviderCallAccessDenied
	default:
		return ProviderCallRejected
	}
}

// ProviderJobKind discriminates the job families sharing this engine. It is
// deliberately not named "async job": logstore.AsyncJobExecutor and the /v1/async/*
// routes already own that term for Bifrost's own fire-and-forget request queue,
// which is a different thing entirely — these are jobs the *provider* runs.
type ProviderJobKind string

const ProviderJobKindBatch ProviderJobKind = cstables.ProviderJobKindBatch

// JobStore is the mutable coordination-state store for delayed settlement. It is
// satisfied by configstore.ConfigStore.
type JobStore interface {
	UpsertProviderJob(ctx context.Context, job *cstables.TableProviderJob) error
	GetProviderJob(ctx context.Context, jobID string) (*cstables.TableProviderJob, error)
	ClaimProviderJob(ctx context.Context, jobID, runnerID string, staleBefore time.Time, allowUnpriceable bool) (bool, error)
	MarkProviderJobAggregateLogWritten(ctx context.Context, jobID, runnerID string) error
	MarkProviderJobGovernanceReported(ctx context.Context, jobID, runnerID string) error
	CompleteProviderJob(ctx context.Context, jobID, runnerID string) error
	MarkProviderJobUnpriceable(ctx context.Context, jobID, runnerID, reason string, err error) error
	FailProviderJob(ctx context.Context, jobID, runnerID string, err error) error
}

// SweepStore adds the due-job scan the sweeper needs. The scan is per kind: a
// sweeper must never be handed a kind its settler cannot talk to.
type SweepStore interface {
	JobStore
	ListDueProviderJobs(ctx context.Context, kind, provider string, now time.Time, limit int) ([]*cstables.TableProviderJob, error)
}

// AggregateLogStore writes the append-only aggregate cost record. It is satisfied
// by logstore.LogStore — the cost record lives in the log store next to every other
// request cost row.
type AggregateLogStore interface {
	CreateIfNotExists(ctx context.Context, entry *logstore.Log) error
	// FindByID reads the aggregate cost row back, keyed by the same deterministic
	// id CreateIfNotExists wrote it under. Used only to mirror an already-settled
	// job's price onto a caller that did not win this call's settlement claim —
	// never to drive a write.
	FindByID(ctx context.Context, id string) (*logstore.Log, error)
}

type AggregateLogEmitter interface {
	EmitAggregateLog(ctx context.Context, entry *logstore.Log)
}

// UsageReporter receives the settled usage/cost for a job so it can be billed.
//
// Implementations MUST be idempotent on UsageReport.RequestID: settlement is
// at-least-once, so the same report can be delivered more than once when the
// durable "reported" marker fails to persist after a successful report. See the
// package doc for the exact window and its limits.
type UsageReporter interface {
	ReportUsage(ctx context.Context, usage UsageReport) error
}

// UsageReport is one settled job's usage and cost, attributed to the budgets and
// rate limits its request carried.
type UsageReport struct {
	RequestID  string
	Provider   schemas.ModelProvider
	Model      string
	Cost       float64
	TokensUsed int64
	// CachedReadTokens is the part of TokensUsed served from the provider's prompt
	// cache. It is already inside TokensUsed; zero when the usage has no read detail.
	CachedReadTokens int64
	BudgetIDs        []string
	RateLimitIDs     []string
	LimitRefs        schemas.LimitRefs // counters of limits with windows
	UserID           string
	VirtualKeyID     string
	ModelUsage       []ModelUsage
	// SkipRequestCount reports tokens and cost without a request: the job's create already
	// counted as one (an interaction run), so its settlement must not count a second.
	SkipRequestCount bool
}

// ModelUsage is one model's share of a settled job.
type ModelUsage struct {
	Model      string
	Cost       float64
	TokensUsed int64
	// CachedReadTokens is the part of this model's TokensUsed served from the
	// provider's prompt cache; zero when its usage has no read detail.
	CachedReadTokens int64
}

type PricingManager interface {
	CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *modelcatalog.PricingLookupScopes) modelcatalog.BatchCostDetails
	CalculateVideoCostDetails(dims modelcatalog.VideoPricingDimensions, provider schemas.ModelProvider, scopes *modelcatalog.PricingLookupScopes) modelcatalog.VideoCostDetails
	CalculateCostBreakdown(result *schemas.BifrostResponse, scopes *modelcatalog.PricingLookupScopes) *schemas.BifrostCost
}

// Settler supplies everything about a job kind that the engine does not know: how
// to poll the provider, how to turn a terminal job into a price, and how that
// kind's detail rides on the aggregate log row.
type Settler interface {
	Kind() ProviderJobKind

	// SupportsProvider reports whether this kind can settle jobs for a provider.
	// The sweeper skips jobs it cannot price rather than burning poll attempts.
	SupportsProvider(provider schemas.ModelProvider) bool

	// Poll fetches current provider state. Returning an error asks the engine to
	// reschedule; see PollResult for the non-error outcomes.
	Poll(ctx context.Context, job *cstables.TableProviderJob) (*PollResult, error)

	// Settle prices a job the poll (or an inline caller) says is ready.
	Settle(ctx context.Context, pricing PricingManager, req JobRequest) (*Settlement, error)

	// Backoff returns the delay before the next poll attempt, before jitter. Kinds
	// differ by orders of magnitude here: a provider batch runs for hours, a video
	// job finishes in minutes.
	Backoff(attempts int, interval time.Duration) time.Duration

	// HydrateFromLog reads this kind's detail back off an already-written aggregate
	// row, for a caller that lost the settlement claim and only wants to display a
	// price. The inverse of Settlement.ApplyDebug.
	HydrateFromLog(entry *logstore.Log, out *Outcome)

	// RepriceFromLog recomputes an already-written aggregate row's cost from the
	// detail the row carries, returning nil when the row is not one this kind owns.
	//
	// An aggregate row is synthesized at settlement, not logged from a provider
	// response: it has no payload and no usage to reconstruct from, and its Object
	// is the read that produced it rather than the request that was priced. The
	// generic recalculation path can therefore never price one — it would reprice
	// every settled job to nothing. Each kind reprices from its own debug blob
	// instead, using the same rules it settled with.
	RepriceFromLog(entry *logstore.Log, pricing PricingManager) (*RepricedCost, error)
}

// PollScheduler is an optional Settler hook for a kind that sets its own poll schedule. Its jobs get
// no jitter and no MaxPollAttempts cap, so the kind must end them itself, and it counts the polls it
// sends itself, so a reschedule does not add one.
type PollScheduler interface {
	NextPollAt(job *cstables.TableProviderJob, now time.Time) time.Time
}

// LogsRecorder is where a kind's settled job is logged and billed.
type LogsRecorder interface {
	// Ready reports whether the recorder has what it needs to settle jobs.
	Ready() bool
	// SourceLog loads the row of the request that created the job, or nil.
	SourceLog(ctx context.Context, job *cstables.TableProviderJob, baseLog *logstore.Log) *logstore.Log
	// MirrorSettled copies an already-written price onto a caller that lost the claim.
	MirrorSettled(ctx context.Context, settler Settler, out *Outcome)
	// Entry builds the log row for one settlement.
	Entry(req JobRequest, settlement *Settlement, out *Outcome, now time.Time, userAgent string) LogsRecord
}

// LogsRecord is one settled job's log row: it writes the row, emits it and charges its cost.
type LogsRecord interface {
	// ClearCost records the cost as unknown rather than zero.
	ClearCost()
	// Write stores the record idempotently.
	Write(ctx context.Context) error
	Emit(ctx context.Context)
	// CanReport is false when nothing bills this record, which leaves the job's reported marker unset.
	CanReport() bool
	Report(ctx context.Context) error
	// BeginUsage holds the record's counters out of a usage sync's batch from before the row is written until
	// the charge is done. Without it the sync could read the row, set the counters from it, and then see the
	// charge land on top. It returns a context to pass on and the function that ends the hold, and does
	// nothing when the reporter has no UsageGate.
	BeginUsage(ctx context.Context) (context.Context, func())
}

// UsageGate is implemented by a reporter whose counters a usage sync can freeze. BeginUsage waits while any
// of the counters is frozen, then holds them until the returned function runs. The returned context carries the
// hold, so the report can add the counters it only learns about while it charges.
type UsageGate interface {
	BeginUsage(ctx context.Context, budgetIDs, rateLimitIDs []string, limits schemas.LimitRefs) (context.Context, func())
}

// ErrPricingInputsUnavailable marks a row that could not be priced because no rate
// exists for it yet, as opposed to a row that failed. The recalculation pass counts
// these separately so an operator can tell "waiting on the datasheet" from "broken",
// and so the missing-cost backfill knows to revisit them.
var ErrPricingInputsUnavailable = errors.New("pricing inputs unavailable")

// RepricedCost is what one kind's repricing pass produced for one aggregate row.
type RepricedCost struct {
	Cost float64
	// DebugJSON is the kind's re-serialized debug blob, to persist alongside the
	// cost so the row's detail never disagrees with what it was billed. Empty when
	// repricing changed nothing that needs writing.
	DebugJSON string
	// DebugColumn names the column DebugJSON belongs in.
	DebugColumn string
	// DisplayOnly marks a row that reprices for display but must not carry a cost
	// of its own — a batch /results echo row would otherwise bill the batch once
	// per fetch.
	DisplayOnly bool
}

// RepriceLog asks whichever job kind owns this aggregate row to recompute its
// cost. Returns nil when no kind claims it, which is the signal to fall back to
// the generic per-request pricing path.
//
// The settlers are constructed without a fetcher or retriever on purpose:
// repricing reads the row, never the provider.
func RepriceLog(entry *logstore.Log, pricing PricingManager) (*RepricedCost, error) {
	for _, settler := range []Settler{NewBatchSettler(nil), NewVideoSettler(nil)} {
		repriced, err := settler.RepriceFromLog(entry, pricing)
		if err != nil || repriced != nil {
			return repriced, err
		}
	}
	return nil, nil
}

// PollResult is one poll's outcome. Terminal, Settleable and Retry are separate
// because "the provider is done" and "we can price it" are different facts, and a
// poll can succeed while its settlement inputs are still unavailable.
type PollResult struct {
	// Job is the updated coordination row to persist. Nil leaves the row untouched.
	// It is persisted before any Retry/Terminal decision, so a poll that advanced
	// the provider status records that even when settlement cannot proceed.
	Job *cstables.TableProviderJob
	// Terminal reports that the provider will not advance this job further.
	Terminal bool
	// Settleable reports that the payload below is sufficient to price the job.
	Settleable bool
	// Retry asks for another attempt later even though the poll itself succeeded —
	// e.g. a live job whose results could not be downloaded this time.
	Retry bool
	// UnpriceableReason names why a terminal job cannot be settled.
	UnpriceableReason string
	// Payload is the kind's settlement input, handed back to Settle.
	Payload any
}

// Settlement is a kind's verdict on one job.
type Settlement struct {
	// Priced reports that this settlement carries a final number. A terminal job
	// that owes nothing sets Priced with Cost 0 — that is a real price, not the
	// absence of one, and it must not be confused with the unpriceable path (which
	// stays re-drivable so a later repricing can recover it).
	Priced bool
	// Complete reports that every unit of work priced. When false, Cost is only the
	// known part: the engine writes the row with an unknown cost and parks the job
	// rather than reporting a total it knows is short.
	Complete bool

	Cost            float64
	Usage           schemas.BifrostLLMUsage
	ModelBreakdowns map[string]schemas.BatchModelBreakdown

	// Model labels the aggregate row. Object is the request type recorded on it.
	Model  string
	Object schemas.RequestType

	// BilledAt is the instant the settlement was priced at, when that is not the moment it was
	// written. The aggregate row is stamped with it, so a reprice, which reads the time of day
	// off the row, charges what the settlement charged. Zero means priced at settlement.
	BilledAt time.Time

	// ApplyDebug attaches this kind's typed detail to the aggregate row. Keeping it
	// a closure lets logstore.Log stay fully typed while the engine stays generic.
	ApplyDebug func(entry *logstore.Log)

	// RecordUnpriced asks the engine to still write an unpriced row (cost NULL) when
	// Priced is false, so the usage stays visible and backfillable instead of being
	// dropped. Ignored when Priced is true.
	RecordUnpriced    bool
	UnpriceableReason string
	ReasonErr         error

	PricedCount   int
	UnpricedCount int
	FailedCount   int
	UnpricedModel string

	// SkipRequestCount carries onto the usage report: the job's create already counted against
	// the request limits, so the settlement charges only tokens and cost.
	SkipRequestCount bool
}

// JobRequest is one settlement attempt.
type JobRequest struct {
	Provider schemas.ModelProvider
	// ProviderJobID is the provider-side identifier (a batch id, a video id).
	ProviderJobID string
	FallbackModel string

	Job       *cstables.TableProviderJob
	BaseLog   *logstore.Log
	SourceLog *logstore.Log

	Emitter       AggregateLogEmitter
	UsageReporter UsageReporter
	ClaimedBy     string
	Scopes        *modelcatalog.PricingLookupScopes
	Now           time.Time

	// Payload is the kind's settlement input, from PollResult or an inline caller.
	Payload any
	// ForceClaim relaxes the terminal-state guard to admit "unpriceable" jobs. That
	// state means "stop polling", not "refuse money", so a caller that actually
	// holds settlement inputs may re-drive one. "accounted" is terminal regardless.
	ForceClaim bool
}

// Outcome is the engine's report on one settlement attempt.
type Outcome struct {
	JobID           string
	LogID           string
	Provider        schemas.ModelProvider
	ProviderJobID   string
	Cost            float64
	Usage           schemas.BifrostLLMUsage
	ModelBreakdowns map[string]schemas.BatchModelBreakdown
	PricedCount     int
	UnpricedCount   int
	FailedCount     int
	// UnpricedModel names the model behind wholly-unpriced usage when it is
	// unambiguous, so the logged row is attributable (and therefore backfillable).
	UnpricedModel string
	// Status is the provider's lifecycle status as of this settlement attempt.
	Status string
	// Complete reports that every unit of work priced, so Cost is the real total.
	Complete          bool
	Accounted         bool
	Claimed           bool
	UnpriceableReason string
}

// PricingScopesForLog builds the pricing-override lookup scopes a log row resolves
// under, so a repricing pass resolves the same rates the request was billed at.
// Lives here because both the settlers and the logging plugin's generic pricing
// path need it, and logging already depends on this package.
func PricingScopesForLog(entry *logstore.Log) modelcatalog.PricingLookupScopes {
	if entry == nil {
		return modelcatalog.PricingLookupScopes{}
	}
	virtualKeyID := ""
	if entry.VirtualKeyID != nil {
		virtualKeyID = *entry.VirtualKeyID
	}
	userID := ""
	if entry.UserID != nil {
		userID = *entry.UserID
	}
	return modelcatalog.PricingLookupScopes{
		Provider:      entry.Provider,
		SelectedKeyID: entry.SelectedKeyID,
		VirtualKeyID:  virtualKeyID,
		UserID:        userID,
		// Pin time-of-day pricing to the row's own Timestamp so a reprice charges
		// the same rate the row was settled at. For an aggregate batch or video
		// row that instant is settlement time, since buildAggregateLog stamps
		// Timestamp from JobRequest.Now, which is also what the initial
		// settlement priced against. Leaving this unset made every reprice
		// resolve peak vs off-peak against whenever the sweeper happened to run,
		// so the same row yielded a different cost on each pass.
		BilledAt: entry.Timestamp,
	}
}
