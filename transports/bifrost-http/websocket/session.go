package websocket

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	ws "github.com/fasthttp/websocket"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

// Session tracks the binding between a client WebSocket connection and its upstream state.
// For Responses WS mode, it tracks previous_response_id → upstream connection pinning.
type Session struct {
	mu      sync.RWMutex
	writeMu sync.Mutex // serializes all WriteMessage calls to clientConn

	id        string
	startedAt time.Time // Immutable local creation time, before any turn log can be written.

	// Client connection
	clientConn *ws.Conn

	// Upstream connection currently pinned to this session (for native WS mode).
	// nil when using HTTP bridge.
	upstream *UpstreamConn

	steerTarget     *UpstreamConn // upstream carrying the in-flight Responses turn, nil between turns
	steersForwarded int           // steers written upstream whose continuation has not started
	steersAccepted  int           // of those, the ones the upstream acknowledged
	lastSteer       []byte        // the latest steer event, the input of the response it starts

	responsesModelProvider schemas.ModelProvider // provider of responsesModel
	responsesModel         string                // model of this session's last native Responses turn

	// LastResponseID tracks the most recent response ID for previous_response_id chaining.
	lastResponseID string

	// responsesCompleted is true once at least one Responses WS turn has reached
	// a terminal event. EOF after that point is just client disconnect cleanup.
	responsesCompleted bool

	// providerSessionID tracks the upstream provider's session identifier when exposed.
	providerSessionID string

	responsesKeyProvider schemas.ModelProvider // provider of responsesKeyID
	responsesKeyID       string                // key that served this session's last Responses turn

	// realtimeOutputText accumulates assistant/provider turn text until the terminal event.
	realtimeOutputText string
	// realtimeInterimUsage totals the generations of the current turn that did not end it.
	realtimeInterimUsage *schemas.BifrostLLMUsage

	// realtimeTurnInputs accumulates finalized user/tool inputs in arrival order so the
	// completed assistant turn can persist the full turn history instead of only the
	// latest finalized input event.
	realtimeTurnInputs []RealtimeTurnInput

	// realtimeSessionTools holds the latest session tool definitions from
	// session.created / session.updated / session.update events, so that
	// each turn log can record which tools were available.
	realtimeSessionTools json.RawMessage

	// realtimeVoice holds the voice from the latest session configuration.
	realtimeVoice string
	// realtimeVoiceType holds that voice's type, such as Azure Voice Live's "azure-standard".
	realtimeVoiceType string

	// realtimeTurnHooks tracks the active turn-scoped plugin pipeline between
	// response.create and response.done.
	realtimeTurnHooks *RealtimeTurnPluginState
	realtimeTurnBusy  bool

	realtimeAvatar RealtimeAvatar // realtime avatar time and the unit that bills it

	realtimeTranslator   schemas.RealtimeTranslator // nil when the provider's frames map event by event
	realtimeTranslatorMu sync.Mutex                 // orders translation and the provider writes it produces

	closed bool
}

type RealtimeToolOutput struct {
	Summary string
	Raw     string
}

type RealtimeTurnInput struct {
	ItemID             string
	Role               string
	Summary            string
	Raw                string
	TranscriptComplete bool // Prevent an item.done echo from replacing a completed transcript.
}

type RealtimeTurnPluginState struct {
	PostHookRunner schemas.PostHookRunner
	Cleanup        func()
	RequestID      string
	StartedAt      time.Time
	PreHookValues  map[any]any
	TraceID        string
	RawStore       bool
}

// RealtimeAvatar is the billable time of a realtime avatar on a session and the unit that bills it. Time
// runs from Start until Stop; a provider that stops billing an idle avatar sets IdleLimit, and time past
// that limit after the avatar went idle is not billed.
type RealtimeAvatar struct {
	Unit      *RealtimeTurnPluginState // admitted when the avatar starts, settled when its billing ends
	Custom    bool                     // the configured avatar is a custom avatar
	IdleLimit time.Duration            // billing stops this long after the avatar goes idle; zero for never
	Since     time.Time                // when the running avatar started; zero while none runs
	IdleSince time.Time                // when the running avatar went idle; zero while it speaks
	Active    time.Duration            // billable time of runs that ended
}

// Running reports whether the avatar is being timed.
func (a *RealtimeAvatar) Running() bool {
	return !a.Since.IsZero()
}

// Start starts timing at now unless the avatar already runs. An avatar starts idle.
func (a *RealtimeAvatar) Start(now time.Time) {
	if !a.Running() {
		a.Since, a.IdleSince = now, now
	}
}

// Idle marks the running avatar idle at now, unless it already is.
func (a *RealtimeAvatar) Idle(now time.Time) {
	if a.Running() && a.IdleSince.IsZero() {
		a.IdleSince = now
	}
}

// Speaking marks the running avatar speaking at now. Speech after the idle limit ran out starts a new run.
func (a *RealtimeAvatar) Speaking(now time.Time) {
	if !a.Running() {
		return
	}
	if a.idleExpired(now) {
		a.Stop(now)
		a.Since = now
	}
	a.IdleSince = time.Time{}
}

// Stop ends the running avatar's billable time at now, or where its idle limit ran out if earlier.
func (a *RealtimeAvatar) Stop(now time.Time) {
	if !a.Running() {
		return
	}
	end := now
	if a.idleExpired(now) {
		end = a.IdleSince.Add(a.IdleLimit)
	}
	if d := end.Sub(a.Since); d > 0 {
		a.Active += d
	}
	a.Since, a.IdleSince = time.Time{}, time.Time{}
}

// Configure sets the avatar's kind and idle limit. When the kind changes after time accrued under the
// old one, it returns that time and its unit to settle, and a running avatar goes on under the new kind
// as the same avatar: speaking if it was, or idle since when it went idle.
func (a *RealtimeAvatar) Configure(custom bool, idleLimit time.Duration, now time.Time) (ended RealtimeAvatar, split bool) {
	a.IdleLimit = idleLimit
	if a.Custom == custom {
		return RealtimeAvatar{}, false
	}
	if a.Unit == nil && a.Active == 0 && !a.Running() {
		a.Custom = custom
		return RealtimeAvatar{}, false
	}
	running, idleSince := a.Running(), a.IdleSince
	a.Stop(now)
	ended = RealtimeAvatar{Unit: a.Unit, Custom: a.Custom, Active: a.Active}
	*a = RealtimeAvatar{Custom: custom, IdleLimit: idleLimit}
	if running {
		a.Since, a.IdleSince = now, idleSince
	}
	return ended, true
}

// idleExpired reports whether the avatar has been idle past its idle limit at now.
func (a *RealtimeAvatar) idleExpired(now time.Time) bool {
	return a.IdleLimit > 0 && !a.IdleSince.IsZero() && now.After(a.IdleSince.Add(a.IdleLimit))
}

// NewSession creates a new session for a client WebSocket connection.
func NewSession(clientConn *ws.Conn) *Session {
	return &Session{
		id:         uuid.NewString(),
		startedAt:  time.Now().UTC(),
		clientConn: clientConn,
	}
}

// StartedAt returns the session creation time used to bound persisted turn lookups.
func (s *Session) StartedAt() time.Time {
	return s.startedAt
}

// ID returns the stable Bifrost session identifier for this websocket session.
func (s *Session) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.id
}

// ClientConn returns the client's WebSocket connection.
func (s *Session) ClientConn() *ws.Conn {
	return s.clientConn
}

// WriteMessage sends a message to the client WebSocket connection.
// It serializes concurrent writes via writeMu to prevent panics from
// simultaneous goroutine writes (e.g., heartbeat vs streaming relay).
func (s *Session) WriteMessage(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.clientConn.WriteMessage(messageType, data)
}

// SetUpstream pins an upstream connection to this session.
func (s *Session) SetUpstream(conn *UpstreamConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		if conn != nil {
			conn.Close()
		}
		return
	}
	if s.upstream != nil && s.upstream != conn {
		s.upstream.Close()
	}
	s.upstream = conn
}

// SetSteerTarget records the upstream that carries the in-flight Responses turn, or clears it
// with nil. A response.steer event is forwarded mid-turn only while a target is set.
func (s *Session) SetSteerTarget(conn *UpstreamConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steerTarget = conn
}

// ClaimSteerTarget returns the upstream carrying the in-flight turn and counts message as a
// steer forwarded to it, or returns nil when no turn can take a steer. The check and the count
// share one lock with EndSteerWindow, so a turn that ends concurrently either sees this steer
// as pending or the caller sees no target.
func (s *Session) ClaimSteerTarget(message []byte) *UpstreamConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerTarget == nil || s.steerTarget.IsClosed() {
		return nil
	}
	s.steersForwarded++
	s.lastSteer = append(s.lastSteer[:0], message...)
	return s.steerTarget
}

// AddForwardedSteer counts message as a steer written to the session's upstream between turns.
func (s *Session) AddForwardedSteer(message []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steersForwarded++
	s.lastSteer = append(s.lastSteer[:0], message...)
}

// SteerAccepted records a response.steer.accepted from the upstream.
func (s *Session) SteerAccepted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steersAccepted < s.steersForwarded {
		s.steersAccepted++
	}
}

// SteerResolved drops one forwarded steer that will start no response of its own: the write
// failed, or the upstream answered response.steer.failed or response.steer.pending.
func (s *Session) SteerResolved() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steersForwarded > 0 {
		s.steersForwarded--
	}
	s.steersAccepted = min(s.steersAccepted, s.steersForwarded)
}

// StartSteeredResponse records that the upstream started the response carrying the accepted
// steers and returns a copy of the latest steer, the input of that response. Steers the upstream
// had not acknowledged yet stay pending for a later response. The copy is taken under the same
// lock, so a steer claimed afterwards cannot replace the input of the response that started.
func (s *Session) StartSteeredResponse() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steersForwarded = max(0, s.steersForwarded-max(1, s.steersAccepted))
	s.steersAccepted = 0
	return append([]byte(nil), s.lastSteer...)
}

// EndSteerWindow clears the steer target at the end of a response and returns how many
// forwarded steers still wait for the response they start.
func (s *Session) EndSteerWindow() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steerTarget = nil
	return s.steersForwarded
}

// CloseSteerWindowIfIdle clears the steer target and reports true when no forwarded steer still
// waits for its response. The check and the clear share one lock with ClaimSteerTarget, so a steer
// claimed concurrently either keeps the window open, and the caller reads its answer, or finds no
// target.
func (s *Session) CloseSteerWindowIfIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steersForwarded > 0 {
		return false
	}
	s.steerTarget = nil
	return true
}

// PendingSteers returns how many forwarded steers still wait for the response they start.
func (s *Session) PendingSteers() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.steersForwarded
}

// ClearSteers forgets every pending steer and closes the steer window, for an upstream that can no
// longer answer them: no steer can be claimed for it afterwards.
func (s *Session) ClearSteers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steerTarget = nil
	s.steersForwarded = 0
	s.steersAccepted = 0
}

// SetResponsesModel records the provider and model of the last native Responses turn, which
// a response started by a steer is attributed to. An empty model marks a last turn that was not
// served on the native socket, which leaves no response to steer.
func (s *Session) SetResponsesModel(provider schemas.ModelProvider, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responsesModelProvider = provider
	s.responsesModel = model
}

// ResponsesModel returns what SetResponsesModel recorded, or empty values.
func (s *Session) ResponsesModel() (schemas.ModelProvider, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.responsesModelProvider, s.responsesModel
}

// Upstream returns the currently pinned upstream connection, or nil.
func (s *Session) Upstream() *UpstreamConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.upstream
}

// SetLastResponseID updates the last response ID for chaining.
func (s *Session) SetLastResponseID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastResponseID = id
	s.responsesCompleted = true
}

// LastResponseID returns the last response ID.
func (s *Session) LastResponseID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastResponseID
}

// HasCompletedResponsesTurn reports whether this session already completed a Responses WS turn.
func (s *Session) HasCompletedResponsesTurn() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.responsesCompleted
}

// MarkResponsesTurnCompleted records terminal completion even when no response ID is available.
func (s *Session) MarkResponsesTurnCompleted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responsesCompleted = true
}

// SetResponsesKey records the key that served a Responses WS turn on provider.
func (s *Session) SetResponsesKey(provider schemas.ModelProvider, keyID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responsesKeyProvider = provider
	s.responsesKeyID = keyID
}

// ResponsesKey returns the key that served this session's last Responses WS turn on provider,
// or "" when no turn on provider has been served yet.
func (s *Session) ResponsesKey(provider schemas.ModelProvider) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.responsesKeyProvider != provider {
		return ""
	}
	return s.responsesKeyID
}

// SetProviderSessionID stores the upstream provider session identifier when available.
func (s *Session) SetProviderSessionID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providerSessionID = id
}

// ProviderSessionID returns the upstream provider session identifier when known.
func (s *Session) ProviderSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.providerSessionID
}

// SetRealtimeSessionTools updates the tracked session tool definitions.
// Called when session.created, session.updated, or session.update events
// carry a tools array.
func (s *Session) SetRealtimeSessionTools(tools json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.realtimeSessionTools = tools
}

// RealtimeSessionTools returns the latest session tool definitions, or nil.
func (s *Session) RealtimeSessionTools() json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimeSessionTools
}

// SetRealtimeVoice updates the tracked voice from session configuration.
func (s *Session) SetRealtimeVoice(voice string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.realtimeVoice = voice
}

// RealtimeVoice returns the current session voice, or empty string.
func (s *Session) RealtimeVoice() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimeVoice
}

// SetRealtimeVoiceType updates the tracked voice type from session configuration.
func (s *Session) SetRealtimeVoiceType(voiceType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.realtimeVoiceType = voiceType
}

// RealtimeVoiceType returns the current session voice's type, or empty string.
func (s *Session) RealtimeVoiceType() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimeVoiceType
}

// UpdateRealtimeAvatar applies update to the session's avatar under the session lock. The avatar outlives
// Close: the relay that started it settles it when it ends, so a session closed by a shutdown still bills it.
func (s *Session) UpdateRealtimeAvatar(update func(a *RealtimeAvatar)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	update(&s.realtimeAvatar)
}

// SetRealtimeTranslator pins the provider's translator to this session. Call it before the relays start.
func (s *Session) SetRealtimeTranslator(translator schemas.RealtimeTranslator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realtimeTranslator = translator
}

// RealtimeTranslator returns the session's translator, or nil when the provider's frames map event by event.
func (s *Session) RealtimeTranslator() schemas.RealtimeTranslator {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimeTranslator
}

// LockRealtimeTranslator starts one translation step. Hold it from the translate call until the frames
// it produced for the provider are written, so both relay directions keep the translator's frame order.
func (s *Session) LockRealtimeTranslator() {
	s.realtimeTranslatorMu.Lock()
}

// UnlockRealtimeTranslator ends the step started by LockRealtimeTranslator.
func (s *Session) UnlockRealtimeTranslator() {
	s.realtimeTranslatorMu.Unlock()
}

// AppendRealtimeOutputText appends provider output content for the current realtime turn.
func (s *Session) AppendRealtimeOutputText(text string) {
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.realtimeOutputText += text
}

// AddRealtimeInterimUsage adds the usage of a generation that did not end the turn.
func (s *Session) AddRealtimeInterimUsage(usage *schemas.BifrostLLMUsage) {
	if usage == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.realtimeInterimUsage == nil {
		s.realtimeInterimUsage = usage.DeepCopy()
		return
	}
	s.realtimeInterimUsage.AddTokenCounts(usage)
}

// ConsumeRealtimeInterimUsage returns the usage added since the last turn ended and clears it.
func (s *Session) ConsumeRealtimeInterimUsage() *schemas.BifrostLLMUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	usage := s.realtimeInterimUsage
	s.realtimeInterimUsage = nil
	return usage
}

// ConsumeRealtimeOutputText returns the accumulated provider output and clears it.
func (s *Session) ConsumeRealtimeOutputText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.realtimeOutputText
	s.realtimeOutputText = ""
	return text
}

// AddRealtimeInput stores a finalized user turn event in arrival order.
func (s *Session) AddRealtimeInput(summary, raw string) {
	if summary == "" && raw == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realtimeTurnInputs = append(s.realtimeTurnInputs, RealtimeTurnInput{
		Role:    string(schemas.ChatMessageRoleUser),
		Summary: summary,
		Raw:     raw,
	})
}

// RecordRealtimeInput stores or updates a finalized user turn event keyed by item ID.
// Completion events must use UpdateRealtimeTurnInput so they cannot introduce an old item.
func (s *Session) RecordRealtimeInput(itemID, summary, raw string) {
	s.recordRealtimeTurnInput(RealtimeTurnInput{ItemID: itemID, Role: string(schemas.ChatMessageRoleUser), Summary: summary, Raw: raw}, true, false)
}

// RecordRealtimeEchoedInput stores a user item the provider announced. The announcement of text that a message
// the client sent without an id is still waiting with answers that message, so it takes its place.
func (s *Session) RecordRealtimeEchoedInput(itemID, summary, raw string) {
	s.recordRealtimeTurnInput(RealtimeTurnInput{ItemID: itemID, Role: string(schemas.ChatMessageRoleUser), Summary: summary, Raw: raw}, true, true)
}

// AddRealtimeToolOutput stores a pending tool result for the next assistant turn.
func (s *Session) AddRealtimeToolOutput(summary, raw string) {
	if summary == "" && raw == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realtimeTurnInputs = append(s.realtimeTurnInputs, RealtimeTurnInput{
		Role:    string(schemas.ChatMessageRoleTool),
		Summary: summary,
		Raw:     raw,
	})
}

// RecordRealtimeToolOutput stores or updates a finalized tool result keyed by item ID.
// Provider echoes must use UpdateRealtimeTurnInput after the client introduces the result.
func (s *Session) RecordRealtimeToolOutput(itemID, summary, raw string) {
	s.recordRealtimeTurnInput(RealtimeTurnInput{ItemID: itemID, Role: string(schemas.ChatMessageRoleTool), Summary: summary, Raw: raw}, true, false)
}

// UpdateRealtimeTurnInput updates only an existing pending item under the consume lock.
// It reports whether the item matched and whether the session has already closed.
func (s *Session) UpdateRealtimeTurnInput(input RealtimeTurnInput) (updated, closed bool) {
	return s.recordRealtimeTurnInput(input, false, false)
}

// recordRealtimeTurnInput merges pending state without retaining completed-item history.
func (s *Session) recordRealtimeTurnInput(input RealtimeTurnInput, allowNew, claimsEcho bool) (updated, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, true
	}
	if input.Summary == "" && input.Raw == "" {
		return false, false
	}
	input.ItemID = strings.TrimSpace(input.ItemID)
	if input.ItemID != "" {
		for idx := range s.realtimeTurnInputs {
			pending := &s.realtimeTurnInputs[idx]
			if pending.ItemID != input.ItemID || pending.Role != input.Role {
				continue
			}
			if pending.TranscriptComplete && !input.TranscriptComplete {
				return true, false
			}
			if strings.TrimSpace(input.Summary) != "" {
				pending.Summary = input.Summary
			}
			if strings.TrimSpace(input.Raw) != "" {
				pending.Raw = input.Raw
			}
			pending.TranscriptComplete = input.TranscriptComplete
			return true, false
		}
		if summary := strings.TrimSpace(input.Summary); claimsEcho && summary != "" {
			for idx := range s.realtimeTurnInputs {
				pending := &s.realtimeTurnInputs[idx]
				if pending.ItemID != "" || pending.Role != input.Role || strings.TrimSpace(pending.Summary) != summary {
					continue
				}
				pending.ItemID = input.ItemID
				if strings.TrimSpace(input.Raw) != "" {
					pending.Raw = input.Raw
				}
				return true, false
			}
		}
	}
	if allowNew {
		s.realtimeTurnInputs = append(s.realtimeTurnInputs, input)
		return true, false
	}
	return false, false
}

// ConsumeRealtimeTurnInputs returns pending realtime turn inputs and clears them.
func (s *Session) ConsumeRealtimeTurnInputs() []RealtimeTurnInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	inputs := append([]RealtimeTurnInput(nil), s.realtimeTurnInputs...)
	s.realtimeTurnInputs = nil
	return inputs
}

// PeekRealtimeTurnInputs returns pending realtime turn inputs without clearing them.
func (s *Session) PeekRealtimeTurnInputs() []RealtimeTurnInput {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]RealtimeTurnInput(nil), s.realtimeTurnInputs...)
}

// SetRealtimeTurnHooks stores the active turn-scoped plugin pipeline.
func (s *Session) SetRealtimeTurnHooks(state *RealtimeTurnPluginState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.realtimeTurnHooks != nil && s.realtimeTurnHooks.Cleanup != nil {
		s.realtimeTurnHooks.Cleanup()
	}
	s.realtimeTurnBusy = false
	if s.closed {
		if state != nil && state.Cleanup != nil {
			state.Cleanup()
		}
		s.realtimeTurnHooks = nil
		return
	}
	s.realtimeTurnHooks = state
}

// TryBeginRealtimeTurnHooks reserves the single active turn slot.
func (s *Session) TryBeginRealtimeTurnHooks() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.realtimeTurnBusy || s.realtimeTurnHooks != nil {
		return false
	}
	s.realtimeTurnBusy = true
	return true
}

// AbortRealtimeTurnHooks releases a reserved turn slot without installing hooks.
func (s *Session) AbortRealtimeTurnHooks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realtimeTurnBusy = false
}

// PeekRealtimeTurnHooks returns the active turn-scoped plugin pipeline without clearing it.
func (s *Session) PeekRealtimeTurnHooks() *RealtimeTurnPluginState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimeTurnHooks
}

// ConsumeRealtimeTurnHooks returns the active turn-scoped plugin pipeline and clears it.
func (s *Session) ConsumeRealtimeTurnHooks() *RealtimeTurnPluginState {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.realtimeTurnHooks
	s.realtimeTurnHooks = nil
	s.realtimeTurnBusy = false
	return state
}

// ClearRealtimeTurnHooks cleans up and clears any active turn-scoped plugin pipeline.
func (s *Session) ClearRealtimeTurnHooks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.realtimeTurnHooks != nil && s.realtimeTurnHooks.Cleanup != nil {
		s.realtimeTurnHooks.Cleanup()
	}
	s.realtimeTurnHooks = nil
	s.realtimeTurnBusy = false
}

// Close closes the session and its upstream connection if pinned.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.realtimeTurnHooks != nil {
		if s.realtimeTurnHooks.Cleanup != nil {
			s.realtimeTurnHooks.Cleanup()
		}
		s.realtimeTurnHooks = nil
	}
	s.realtimeTurnBusy = false

	// Release accumulated turn data so GC can reclaim memory even if a
	// goroutine briefly holds a reference to this session after close.
	s.realtimeTurnInputs = nil
	s.realtimeSessionTools = nil
	s.realtimeVoice = ""
	s.realtimeVoiceType = ""
	s.realtimeOutputText = ""
	s.realtimeInterimUsage = nil

	if s.clientConn != nil {
		_ = s.clientConn.Close()
	}
	if s.upstream != nil {
		s.upstream.Close()
		s.upstream = nil
	}
}

// SessionManager tracks active sessions for connection limiting and cleanup.
type SessionManager struct {
	mu       sync.RWMutex
	sessions map[*ws.Conn]*Session
	maxConns int
	closed   bool // set by CloseAll; Create refuses afterwards
}

// NewSessionManager creates a new session manager.
func NewSessionManager(maxConns int) *SessionManager {
	return &SessionManager{
		sessions: make(map[*ws.Conn]*Session),
		maxConns: maxConns,
	}
}

// Create creates and registers a new session for the given client connection.
// Returns an error if the connection limit would be exceeded.
func (m *SessionManager) Create(clientConn *ws.Conn) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, ErrSessionManagerClosed
	}
	if m.maxConns > 0 && len(m.sessions) >= m.maxConns {
		return nil, ErrConnectionLimitReached
	}

	session := NewSession(clientConn)
	m.sessions[clientConn] = session
	return session, nil
}

// Get returns the session for the given client connection.
func (m *SessionManager) Get(clientConn *ws.Conn) *Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[clientConn]
}

// Remove removes and closes a session.
func (m *SessionManager) Remove(clientConn *ws.Conn) {
	m.mu.Lock()
	session, ok := m.sessions[clientConn]
	if ok {
		delete(m.sessions, clientConn)
	}
	m.mu.Unlock()

	if session != nil {
		session.Close()
	}
}

// Count returns the number of active sessions.
func (m *SessionManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// CloseAll closes all active sessions.
func (m *SessionManager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	sessions := m.sessions
	m.sessions = make(map[*ws.Conn]*Session)
	m.mu.Unlock()

	for _, session := range sessions {
		session.Close()
	}
}

// Snapshot returns a copy of the currently tracked sessions.
func (m *SessionManager) Snapshot() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	sessions := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	return sessions
}
