package handlers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// liveBillingWindowSeconds is how much voice time accrues before it is billed and the
// session's budget is checked again.
const liveBillingWindowSeconds = 30.0

// Unit kinds, as BifrostContextKeyLiveUnit names them for plugins.
const (
	liveUnitVoice   = "voice"
	liveUnitBackend = "backend"
)

// liveUnitRunner is the slice of *bifrost.Bifrost the meter needs; tests substitute it.
type liveUnitRunner interface {
	RunRealtimeTurnPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*bifrost.RealtimeTurnHooks, *schemas.BifrostError)
}

// liveBillingUnit is one admitted pass through the plugin pipeline: pre-hooks already ran and
// admitted it, and the post-hooks that close it bill whatever usage accrued under it.
type liveBillingUnit struct {
	hooks     *bifrost.RealtimeTurnHooks
	requestID string
	traceID   string
	startedAt time.Time
	preValues map[any]any
}

// liveLane is one model's rolling billing unit. The next unit is admitted before the current one
// closes, so usage always lands on a unit governance already admitted.
type liveLane struct {
	model         string // the caller-facing model admitted by governance
	resolvedModel string // the provider identifier on the session
	backend       bool   // backend Responses tokens rather than voice seconds
	current       *liveBillingUnit

	seconds     float64                         // voice: accrued, unbilled seconds
	liveUsage   *schemas.LiveSessionUsage       // voice: accrued, unbilled duration breakdown
	usage       *schemas.ResponsesResponseUsage // backend: accrued, unbilled tokens
	serviceTier *schemas.BifrostServiceTier
	status      *string
	responseErr *schemas.ResponsesResponseError
	outputs     []schemas.ResponsesMessage // backend: what the responses billed on the current unit produced
	responseID  string                     // backend: the last response billed on the current unit
	delegation  string                     // backend: the delegation the last response ran
	delegatedMs int64                      // backend: when that delegation began, on the session timeline
}

// liveEnding is what the unit closing the session carries: what was said.
type liveEnding struct {
	transcript []schemas.LiveTranscriptLine
}

// liveMeter bills one GPT Live session: voice seconds in windows, each backend response once.
// It holds only counters, never stream data.
type liveMeter struct {
	runner   liveUnitRunner
	baseCtx  *schemas.BifrostContext
	provider schemas.ModelProvider
	key      schemas.Key
	window   float64

	sessionID     string // Bifrost's id: every unit groups under it, from admission on
	startedAt     time.Time
	recordHistory func(id, voiceModel, backendModel string) error
	bind          func(id string) error // called once with OpenAI's id, before any client learns it

	mu                sync.Mutex
	providerSessionID string // OpenAI's id, known from session.started
	voice             *liveLane
	backends          map[string]*liveLane
	activeBackend     string
	reportedSeconds   float64                  // latest cumulative seconds OpenAI reported
	reportedUsage     schemas.LiveSessionUsage // last cumulative optional duration counters
	lastUsageAt       time.Time
	billedResponses   map[string]struct{}
	allowedKeys       []string              // keys every admitted unit may use, as governance narrowed them
	keysRestricted    bool                  // allowedKeys applies; an empty list then allows no key
	refusal           *schemas.BifrostError // set once the session may not continue
	minimumSeconds    float64               // least voice time the session bills
	finished          bool
	transport         string      // websocket or webrtc, for the session's log row
	ending            *liveEnding // nil until the session ends
}

func newLiveMeter(runner liveUnitRunner, baseCtx *schemas.BifrostContext, provider schemas.ModelProvider, key schemas.Key, sessionID string) *liveMeter {
	return &liveMeter{
		runner:          runner,
		baseCtx:         baseCtx,
		provider:        provider,
		key:             key,
		window:          liveBillingWindowSeconds,
		sessionID:       sessionID,
		backends:        make(map[string]*liveLane),
		billedResponses: make(map[string]struct{}),
		lastUsageAt:     time.Now(),
	}
}

// admit opens the session's first units. The voice unit is the session's one request; the
// backend unit is admitted as a continuation, which also checks the backend model is allowed.
func (m *liveMeter) admit(voiceModel, backendModel string) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	unit, bifrostErr := m.openUnit(liveUnitVoice, voiceModel, false)
	if bifrostErr != nil {
		return bifrostErr
	}
	m.voice = &liveLane{model: voiceModel, resolvedModel: m.key.Aliases.Resolve(voiceModel), current: unit}
	if backendModel == "" {
		return nil
	}
	if bifrostErr := m.openBackendLane(backendModel); bifrostErr != nil {
		m.finished = true
		m.closeUnitWithError(liveUnitVoice, m.voice.current, voiceModel, bifrostErr)
		m.voice = nil
		return bifrostErr
	}
	m.activeBackend = backendModel
	return nil
}

// keySelectionContext is the session's context narrowed to the keys governance allows its units.
func (m *liveMeter) keySelectionContext() *schemas.BifrostContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx := schemas.NewBifrostContext(m.baseCtx, schemas.NoDeadline)
	if m.keysRestricted {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys, m.allowedKeys)
	}
	return ctx
}

// setKey records the key the session was admitted on.
func (m *liveMeter) setKey(key schemas.Key) {
	m.mu.Lock()
	m.key = key
	if m.voice != nil {
		m.voice.resolvedModel = key.Aliases.Resolve(m.voice.model)
	}
	for _, lane := range m.backends {
		lane.resolvedModel = key.Aliases.Resolve(lane.model)
	}
	m.mu.Unlock()
}

// setTransport records how the client is connected, for the session's log row.
func (m *liveMeter) setTransport(transport string) {
	m.mu.Lock()
	m.transport = transport
	m.mu.Unlock()
}

// setEnding records what the unit closing the session carries: the transcript. Call it before finish.
func (m *liveMeter) setEnding(transcript []schemas.LiveTranscriptLine) {
	m.mu.Lock()
	m.ending = &liveEnding{transcript: transcript}
	m.mu.Unlock()
}

// abort ends an admitted session with its setup error. A successful upstream WebRTC create
// has already incurred the minimum charge, even if the relay never connected.
func (m *liveMeter) abort(bifrostErr *schemas.BifrostError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finished {
		return
	}
	m.finished = true
	m.accrueSecondsLocked(m.minimumSeconds)
	for _, lane := range m.backends {
		m.closeUnitWithError(liveUnitBackend, lane.current, lane.model, bifrostErr)
		lane.current = nil
	}
	if m.voice != nil {
		m.closeUnitWithError(liveUnitVoice, m.voice.current, m.voice.model, bifrostErr)
		m.voice.current = nil
	}
}

// setProviderSessionID records OpenAI's session id once session.started (or the WebRTC create
// response) names it, and binds the session to its opener through bind. Both callers run before
// the id is handed to the client, so the binding exists by the time anyone can address the
// session by it. A binding that cannot be written is returned, and the caller must not hand the
// id out: a session nobody is recorded for is reachable to every key on the provider.
func (m *liveMeter) setProviderSessionID(id string) error {
	if id = strings.TrimSpace(id); id == "" {
		return nil
	}
	m.mu.Lock()
	first := m.providerSessionID == ""
	m.providerSessionID = id
	bind := m.bind
	m.mu.Unlock()
	if first && bind != nil {
		return bind(id)
	}
	return nil
}

// failStart ends a session the provider refused to create: its units close with the provider's
// error. It reports false once the provider has created the session, whose errors are not fatal.
func (m *liveMeter) failStart(bifrostErr *schemas.BifrostError) bool {
	m.mu.Lock()
	created := m.providerSessionID != ""
	m.mu.Unlock()
	if created {
		return false
	}
	m.abort(bifrostErr)
	return true
}

// onUsage records a cumulative session.usage.updated snapshot and bills a full window.
// It returns the refusal that ends the session, if the next window was not admitted.
func (m *liveMeter) onUsage(cumulativeSeconds float64) *schemas.BifrostError {
	return m.onUsageSnapshot(schemas.LiveSessionUsage{Seconds: cumulativeSeconds})
}

func (m *liveMeter) onUsageSnapshot(snapshot schemas.LiveSessionUsage) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastUsageAt = time.Now()
	m.accrueUsageLocked(snapshot)
	if m.voice == nil || m.voice.seconds < m.window {
		return m.refusal
	}
	m.rotateLocked(m.voice)
	return m.refusal
}

// checkStale re-admits the voice lane when OpenAI has sent no usage for two windows, so an idle
// session still meets the budget check. Nothing is billed that OpenAI did not report.
func (m *liveMeter) checkStale(now time.Time) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.voice == nil || m.finished || m.refusal != nil || now.Sub(m.lastUsageAt) < 2*time.Duration(m.window*float64(time.Second)) {
		return m.refusal
	}
	m.lastUsageAt = now
	m.rotateLocked(m.voice)
	return m.refusal
}

// onBackendResponse settles one terminal backend Responses event per response id, keeping
// its outcome even when it reports no usage.
func (m *liveMeter) onBackendResponse(response *schemas.BifrostResponsesResponse, delegationID string, delegatedMs int64) *schemas.BifrostError {
	if response == nil {
		return nil
	}
	failed := response.Error != nil || (response.Status != nil && *response.Status == schemas.ResponsesResponseStatusFailed)
	if response.Usage == nil && !failed {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if response.ID != nil && *response.ID != "" {
		if _, billed := m.billedResponses[*response.ID]; billed {
			return m.refusal
		}
		m.billedResponses[*response.ID] = struct{}{}
	}
	lane := m.backendLaneForLocked(response.Model)
	if lane == nil {
		return m.refusal
	}
	if response.Usage != nil {
		lane.usage = addResponsesUsage(lane.usage, response.Usage)
	}
	lane.status, lane.responseErr = response.Status, response.Error
	lane.outputs = append(lane.outputs, response.Output...)
	if response.ID != nil {
		lane.responseID = *response.ID
	}
	if response.ServiceTier != nil {
		lane.serviceTier = response.ServiceTier
	}
	lane.delegation, lane.delegatedMs = delegationID, delegatedMs
	m.rotateLocked(lane)
	return m.refusal
}

// failBackend records a delegation the provider refused to run: the open backend unit closes
// with the error, as the delegation that ran nothing, and the next one is admitted. A refused
// next unit still leaves the failed delegation on record; the refusal then ends the session.
func (m *liveMeter) failBackend(bifrostErr *schemas.BifrostError) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	lane := m.backends[m.activeBackend]
	if lane == nil || lane.current == nil || m.finished || m.refusal != nil {
		return m.refusal
	}
	next, openErr := m.openUnit(liveUnitBackend, lane.model, true)
	postErr := *bifrostErr
	postErr.ExtraFields.RequestType = schemas.LiveRequest
	postErr.ExtraFields.Provider = m.provider
	postErr.ExtraFields.OriginalModelRequested = lane.model
	postCtx := m.unitContext(lane.current.requestID, true, liveUnitBackend)
	postCtx.SetValue(schemas.BifrostContextKeyLiveDelegationFailed, true)
	m.runPostHooks(lane.current, postCtx, nil, &postErr)
	lane.current = next
	if openErr != nil {
		m.refusal = openErr
	}
	return m.refusal
}

// switchBackend admits a backend model changed by session.update. A refusal leaves the current
// backend in place.
func (m *liveMeter) switchBackend(model string) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.switchBackendLocked(model)
}

// confirmBackend maps a provider snapshot to an admitted identity. An unknown model, including
// a sideband change, must be admitted as named; an alias is never guessed from the key's map.
func (m *liveMeter) confirmBackend(model string) *schemas.BifrostError {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lane := m.backendLaneForModelLocked(model, false); lane != nil {
		model = lane.model
	}
	return m.switchBackendLocked(model)
}

func (m *liveMeter) switchBackendLocked(model string) *schemas.BifrostError {
	// finish ran the open units' post-hooks and never runs again, so a unit opened now would leak.
	if m.finished {
		return newRealtimeWireBifrostError(409, "invalid_request_error", "the live session has ended")
	}
	if m.refusal != nil {
		return m.refusal
	}
	if _, open := m.backends[model]; !open {
		if bifrostErr := m.openBackendLane(model); bifrostErr != nil {
			return bifrostErr
		}
	}
	m.activeBackend = model
	return nil
}

// setMinimumSeconds sets the least voice time the session bills. OpenAI bills a WebRTC session
// 15 seconds when it is created, credited against its running time.
func (m *liveMeter) setMinimumSeconds(seconds float64) {
	m.mu.Lock()
	m.minimumSeconds = seconds
	m.mu.Unlock()
}

// finish bills everything still accrued. finalSeconds is session.closed's usage, or the last
// reported snapshot when the session ended without one.
func (m *liveMeter) finish(finalSeconds float64) {
	m.finishUsage(schemas.LiveSessionUsage{Seconds: finalSeconds})
}

func (m *liveMeter) finishUsage(snapshot schemas.LiveSessionUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finished {
		return
	}
	m.finished = true
	m.accrueUsageLocked(snapshot)
	m.accrueSecondsLocked(m.minimumSeconds)
	// The voice lane closes last: its unit carries the session's end for plugins. Every lane is
	// closed even if a post hook panics on one: finish runs once, so a lane skipped here would never
	// be billed or cleaned, and the voice unit's session end would be lost. The first panic is
	// raised again once every lane is closed, for the session's recovery to log.
	var firstPanic any
	closeLane := func(lane *liveLane) {
		defer func() {
			if rec := recover(); rec != nil && firstPanic == nil {
				firstPanic = rec
			}
		}()
		m.closeLaneLocked(lane)
	}
	for _, lane := range m.backends {
		closeLane(lane)
	}
	if m.voice != nil {
		closeLane(m.voice)
	}
	if firstPanic != nil {
		panic(firstPanic)
	}
}

// lastReportedSeconds is the latest cumulative voice time OpenAI reported.
func (m *liveMeter) lastReportedSeconds() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reportedSeconds
}

func (m *liveMeter) accrueSecondsLocked(cumulativeSeconds float64) {
	// Snapshots are cumulative: only the growth since the last one is new usage.
	if m.voice == nil || cumulativeSeconds <= m.reportedSeconds {
		return
	}
	m.voice.seconds += cumulativeSeconds - m.reportedSeconds
	m.reportedSeconds = cumulativeSeconds
}

// accrueUsageLocked tracks independent optional counters without counting duplicate snapshots,
// resetting missing fields, or attributing a negative duration. The total remains the provider's
// cumulative billable seconds; unclassified seconds are charged at the normal active rate.
// 中文：旧版本可能没有细分字段，重复快照或遗漏字段不能重复计费或清零。总秒数仍以上游
// 报告为准，尚未分类的时长按普通语音处理。
func (m *liveMeter) accrueUsageLocked(snapshot schemas.LiveSessionUsage) {
	if m.voice == nil || m.finished && m.voice.current == nil || snapshot.Seconds < m.reportedSeconds {
		return
	}
	m.accrueSecondsLocked(snapshot.Seconds)
	// A counter may appear only on eligible sessions. Preserve the presence of an explicit zero.
	delta := func(current *float64, last **float64) *float64 {
		if current == nil || *current < 0 || *current > snapshot.Seconds {
			return nil
		}
		previous := 0.0
		if *last != nil {
			previous = **last
		}
		if *current < previous {
			return nil
		}
		*last = new(*current)
		return new(*current - previous)
	}
	breakdown := &schemas.LiveSessionUsage{
		ActiveSeconds: delta(snapshot.ActiveSeconds, &m.reportedUsage.ActiveSeconds),
		PausedSeconds: delta(snapshot.PausedSeconds, &m.reportedUsage.PausedSeconds),
		VideoSeconds:  delta(snapshot.VideoSeconds, &m.reportedUsage.VideoSeconds),
	}
	if breakdown.ActiveSeconds != nil || breakdown.PausedSeconds != nil || breakdown.VideoSeconds != nil {
		m.voice.liveUsage = schemas.AddLiveUsage(m.voice.liveUsage, breakdown)
	}
}

// laneUsage supplies the existing duration field for old plugins, with the additional breakdown
// for pricing and logs. A window owns its own counters, so the next window starts empty.
// 中文：保留原有 audio_seconds，同时附带细分用量；每个计费窗口只交付自身增量。
func (lane *liveLane) laneUsage() *schemas.LiveSessionUsage {
	if lane.liveUsage == nil {
		return nil
	}
	usage := *lane.liveUsage
	usage.Seconds = lane.seconds
	return &usage
}

// rotateLocked admits the lane's next unit, then bills the accrued usage on the current one.
// A refusal keeps the current unit open and marks the session as ending.
func (m *liveMeter) rotateLocked(lane *liveLane) {
	if m.finished || m.refusal != nil {
		return
	}
	kind := liveUnitVoice
	if lane.backend {
		kind = liveUnitBackend
	}
	next, bifrostErr := m.openUnit(kind, lane.model, true)
	if bifrostErr != nil {
		m.refusal = bifrostErr
		return
	}
	// The admitted unit becomes the lane's even if closing the old one panics in a post hook: the
	// session's recovery then ends the session through finish, which bills and cleans the lane's
	// current unit, and an unassigned one would never be billed, cleaned or marked as the end.
	defer func() { lane.current = next }()
	m.closeLaneLocked(lane)
}

// closeLaneLocked bills the lane's accrued usage on its current unit and clears it.
func (m *liveMeter) closeLaneLocked(lane *liveLane) {
	if lane.current == nil {
		return
	}
	unit := lane.current
	lane.current = nil
	resp := &schemas.BifrostResponsesResponse{
		Object: "response",
		Model:  lane.resolvedModel,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType:            schemas.LiveRequest,
			Provider:               m.provider,
			OriginalModelRequested: lane.model,
			ResolvedModelUsed:      lane.resolvedModel,
			Latency:                time.Since(unit.startedAt).Milliseconds(),
		},
	}
	kind := liveUnitVoice
	if lane.backend {
		kind = liveUnitBackend
		resp.ExtraFields.PricingRequestType = schemas.ResponsesRequest
		resp.ServiceTier = lane.serviceTier
		resp.Status, resp.Error = lane.status, lane.responseErr
		resp.Usage = lane.usage
		if resp.Usage == nil {
			resp.Usage = &schemas.ResponsesResponseUsage{}
		}
		resp.Output = lane.outputs
		if lane.responseID != "" {
			resp.ID = new(lane.responseID)
		}
	}
	result := &schemas.BifrostResponse{ResponsesResponse: resp}
	postCtx := m.unitContext(unit.requestID, false, kind)
	if lane.backend {
		if lane.delegation != "" {
			postCtx.SetValue(schemas.BifrostContextKeyLiveDelegationID, lane.delegation)
			postCtx.SetValue(schemas.BifrostContextKeyLiveDelegationStartMs, lane.delegatedMs)
		}
		lane.usage, lane.outputs, lane.responseID, lane.delegation, lane.delegatedMs = nil, nil, "", "", 0
		lane.status, lane.responseErr = nil, nil
	} else {
		seconds := lane.seconds
		resp.Usage = &schemas.ResponsesResponseUsage{AudioSeconds: &seconds, LiveUsage: lane.laneUsage()}
		lane.seconds, lane.liveUsage = 0, nil
	}
	if !lane.backend && m.finished {
		m.markEndLocked(postCtx)
		result.LiveSession = m.sessionLogLocked()
	}
	m.runPostHooks(unit, postCtx, result, nil)
}

func (m *liveMeter) closeUnitWithError(kind string, unit *liveBillingUnit, model string, bifrostErr *schemas.BifrostError) {
	if unit == nil {
		return
	}
	postErr := *bifrostErr
	postErr.ExtraFields.RequestType = schemas.LiveRequest
	postErr.ExtraFields.Provider = m.provider
	postErr.ExtraFields.OriginalModelRequested = model
	postCtx := m.unitContext(unit.requestID, false, kind)
	if kind == liveUnitVoice && m.finished {
		m.markEndLocked(postCtx)
		if m.voice.seconds > 0 {
			postErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{AudioSeconds: new(m.voice.seconds), LiveUsage: m.voice.laneUsage()}
			m.voice.seconds, m.voice.liveUsage = 0, nil
		}
	}
	m.runPostHooks(unit, postCtx, nil, &postErr)
}

// sessionLogLocked is what the closing unit reports about the session for its log row.
func (m *liveMeter) sessionLogLocked() *schemas.LiveSessionLog {
	log := &schemas.LiveSessionLog{Transport: m.transport, ProviderSessionID: m.providerSessionID}
	if m.ending != nil {
		log.Transcript = m.ending.transcript
	}
	return log
}

// markEndLocked flags the unit that closes the session.
func (m *liveMeter) markEndLocked(postCtx *schemas.BifrostContext) {
	postCtx.SetValue(schemas.BifrostContextKeyLiveSessionEnd, true)
}

func (m *liveMeter) runPostHooks(unit *liveBillingUnit, postCtx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	defer func() {
		if unit.hooks.Cleanup != nil {
			unit.hooks.Cleanup()
		}
	}()
	applyRealtimeTurnContextValues(postCtx, unit.preValues)
	// The units admitted before the key was chosen bill on it too.
	if strings.TrimSpace(m.key.ID) != "" {
		postCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, m.key.ID)
	}
	if strings.TrimSpace(m.key.Name) != "" {
		postCtx.SetValue(schemas.BifrostContextKeySelectedKeyName, m.key.Name)
	}
	restoreRealtimeTurnTraceContext(postCtx, unit.traceID, unit.preValues)
	_, _, model, _ := bifrost.GetResponseFields(resp, bifrostErr)
	if config := m.key.Aliases.ResolveConfig(model); config != nil {
		postCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: model, Config: config})
	} else {
		postCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
	}
	routingInfo := schemas.BuildRoutingInfo(postCtx, m.provider, model, m.key)
	resp.PopulateRoutingInfo(routingInfo)
	bifrostErr.PopulateRoutingInfo(routingInfo)
	setRealtimeTurnStreamContext(postCtx, unit.startedAt, true)
	if _, hookErr := unit.hooks.PostHookRunner(postCtx, resp, bifrostErr); hookErr != nil && hookErr.Error != nil {
		logger.Warn("live session %s (%s) billing post-hook returned an error: %s", m.sessionID, m.providerSessionID, hookErr.Error.Message)
	}
	completeRealtimeTurnTrace(postCtx)
}

// openBackendLane admits a backend model's lane as a continuation of the session.
func (m *liveMeter) openBackendLane(model string) *schemas.BifrostError {
	unit, bifrostErr := m.openUnit(liveUnitBackend, model, true)
	if bifrostErr != nil {
		return bifrostErr
	}
	m.backends[model] = &liveLane{model: model, resolvedModel: m.key.Aliases.Resolve(model), backend: true, current: unit}
	return nil
}

// backendLaneForModelLocked finds the admitted lane a provider model name belongs to.
func (m *liveMeter) backendLaneForModelLocked(model string, snapshots bool) *liveLane {
	matches := func(lane *liveLane) bool {
		return model == lane.resolvedModel || (snapshots && strings.HasPrefix(model, lane.resolvedModel+"-"))
	}
	// A dated name belongs to the longest provider model it extends.
	longest := ""
	for _, lane := range m.backends {
		if matches(lane) && len(lane.resolvedModel) > len(longest) {
			longest = lane.resolvedModel
		}
	}
	if longest == "" {
		return nil
	}
	// Aliases sharing that provider model all bill the same: the active one, else the first by name.
	if active := m.backends[m.activeBackend]; active != nil && active.resolvedModel == longest {
		return active
	}
	var matched *liveLane
	for _, lane := range m.backends {
		if lane.resolvedModel == longest && (matched == nil || lane.model < matched.model) {
			matched = lane
		}
	}
	return matched
}

// backendLaneForLocked picks the admitted lane a response names, allowing dated snapshots,
// and falls back to the active backend when the provider names no known model.
func (m *liveMeter) backendLaneForLocked(responseModel string) *liveLane {
	if lane := m.backendLaneForModelLocked(responseModel, false); lane != nil {
		return lane
	}
	if lane, ok := m.backends[responseModel]; ok {
		return lane
	}
	if lane := m.backendLaneForModelLocked(responseModel, true); lane != nil {
		return lane
	}
	return m.backends[m.activeBackend]
}

// openUnit runs the plugin pre-hooks for one billing unit.
func (m *liveMeter) openUnit(kind, model string, continuation bool) (*liveBillingUnit, *schemas.BifrostError) {
	requestID := uuid.NewString()
	preCtx := m.unitContext(requestID, continuation, kind)
	if kind == liveUnitVoice && !continuation {
		preCtx.SetValue(schemas.BifrostContextKeyLiveSessionStart, true)
	}
	startedAt := time.Now()
	if m.startedAt.IsZero() {
		m.startedAt = startedAt
	}
	preCtx.SetValue(schemas.BifrostContextKeyRequestStartTime, m.startedAt)
	setRealtimeTurnStreamContext(preCtx, startedAt, false)
	req := &schemas.BifrostRequest{
		RequestType: schemas.LiveRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: m.provider,
			Model:    model,
		},
	}
	hooks, bifrostErr := m.runner.RunRealtimeTurnPreHooks(preCtx, req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	traceID, _ := preCtx.Value(schemas.BifrostContextKeyTraceID).(string)
	unit := &liveBillingUnit{
		hooks:     hooks,
		requestID: requestID,
		traceID:   traceID,
		startedAt: startedAt,
		preValues: preCtx.GetUserValues(),
	}
	if ids, restricted := preCtx.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys).([]string); restricted {
		// Initial admission narrows the keys before selection. Later units must permit the
		// pinned key: the upstream connection cannot change credentials during the session.
		if m.key.ID != "" && !slices.Contains(ids, m.key.ID) {
			bifrostErr := newRealtimeWireBifrostError(403, "invalid_request_error", fmt.Sprintf("the key serving this session is not allowed for model %s", model))
			m.closeUnitWithError(kind, unit, model, bifrostErr)
			return nil, bifrostErr
		}
		m.narrowKeysLocked(ids)
	}
	return unit, nil
}

// narrowKeysLocked keeps only the keys every admitted unit may use.
func (m *liveMeter) narrowKeysLocked(ids []string) {
	if !m.keysRestricted {
		m.allowedKeys, m.keysRestricted = slices.Clone(ids), true
		return
	}
	m.allowedKeys = slices.DeleteFunc(m.allowedKeys, func(id string) bool { return !slices.Contains(ids, id) })
}

// unitContext builds a billing unit's context from the session's: same identity and grant, its
// own request id and trace, grouped under the session id. Callers hold m.mu.
func (m *liveMeter) unitContext(requestID string, continuation bool, kind string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if m.baseCtx != nil {
		for ctxKey, value := range m.baseCtx.GetUserValues() {
			// Each unit mints its own trace; a session-level trace would strand its log entry.
			if value == nil || ctxKey == schemas.BifrostContextKeyTraceID || ctxKey == schemas.BifrostContextKeyExportTraceID {
				continue
			}
			ctx.SetValue(ctxKey, value)
		}
		if g := m.baseCtx.Grant(); g != nil {
			ctx.SetGrant(g)
		}
	}
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.LiveRequest)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	parentID := m.sessionID
	if m.baseCtx != nil {
		if external, ok := m.baseCtx.Value(schemas.BifrostContextKeyParentRequestID).(string); ok && strings.TrimSpace(external) != "" {
			parentID = strings.TrimSpace(external)
		}
	}
	if parentID != "" {
		ctx.SetValue(schemas.BifrostContextKeyParentRequestID, parentID)
	}
	if continuation {
		ctx.SetValue(schemas.BifrostContextKeySessionContinuation, true)
	}
	ctx.SetValue(schemas.BifrostContextKeyLiveSessionID, m.sessionID)
	ctx.SetValue(schemas.BifrostContextKeyLiveUnit, kind)
	if m.providerSessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimeProviderSessionID, m.providerSessionID)
	}
	if m.transport != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimeTransport, m.transport)
	}
	if strings.TrimSpace(m.key.ID) != "" {
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, m.key.ID)
	}
	if strings.TrimSpace(m.key.Name) != "" {
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, m.key.Name)
	}
	return ctx
}

// addResponsesUsage sums two Responses usage records.
func addResponsesUsage(total, usage *schemas.ResponsesResponseUsage) *schemas.ResponsesResponseUsage {
	if total == nil {
		copied := *usage
		if usage.InputTokensDetails != nil {
			details := *usage.InputTokensDetails
			copied.InputTokensDetails = &details
		}
		if usage.OutputTokensDetails != nil {
			details := *usage.OutputTokensDetails
			copied.OutputTokensDetails = &details
		}
		return &copied
	}
	total.InputTokens += usage.InputTokens
	total.OutputTokens += usage.OutputTokens
	total.TotalTokens += usage.TotalTokens
	if usage.InputTokensDetails != nil {
		if total.InputTokensDetails == nil {
			total.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
		}
		total.InputTokensDetails.TextTokens += usage.InputTokensDetails.TextTokens
		total.InputTokensDetails.AudioTokens += usage.InputTokensDetails.AudioTokens
		total.InputTokensDetails.ImageTokens += usage.InputTokensDetails.ImageTokens
		total.InputTokensDetails.CachedReadTokens += usage.InputTokensDetails.CachedReadTokens
		total.InputTokensDetails.CachedWriteTokens += usage.InputTokensDetails.CachedWriteTokens
	}
	if usage.OutputTokensDetails != nil {
		if total.OutputTokensDetails == nil {
			total.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
		}
		total.OutputTokensDetails.TextTokens += usage.OutputTokensDetails.TextTokens
		total.OutputTokensDetails.AudioTokens += usage.OutputTokensDetails.AudioTokens
		total.OutputTokensDetails.ReasoningTokens += usage.OutputTokensDetails.ReasoningTokens
	}
	return total
}

// saveHistory records only confirmed source routing, before session.closed reaches the client.
// 中文：在结束事件发给客户端前保存路由，防止客户端立即续接时还找不到原会话。
func (m *liveMeter) saveHistory(message []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordHistory == nil || m.voice == nil || m.providerSessionID == "" {
		return
	}
	backend := m.activeBackend
	if kind := providerUtils.GetJSONField(message, "session.delegation.type").Str; kind != "" && kind != string(schemas.LiveDelegationResponses) {
		backend = ""
	}
	if model := providerUtils.GetJSONField(message, "session.delegation.responses.model").Str; model != "" && m.key.Aliases.Resolve(backend) != model {
		backend = model
	}
	if err := m.recordHistory(m.providerSessionID, m.voice.model, backend); err != nil {
		logger.Error("live session %s: failed to save stored-session routing: %v", m.providerSessionID, err)
	}
}
