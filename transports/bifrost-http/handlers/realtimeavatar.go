package handlers

import (
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
)

// Azure Voice Live avatar events.
const (
	rtEventSessionAvatarConnecting schemas.RealtimeEventType = "session.avatar.connecting" // a WebRTC avatar is connecting
	rtEventSessionAvatarIdle       schemas.RealtimeEventType = "session.avatar.switch_to_idle"
	rtEventSessionAvatarSpeaking   schemas.RealtimeEventType = "session.avatar.switch_to_speaking"
)

// azureAvatarIdleLimit is how long Azure keeps billing an idle avatar: the avatar disconnects after five
// minutes of idle, and its time stops there even while the session stays open.
const azureAvatarIdleLimit = 5 * time.Minute

// realtimeAvatarConfig is the part of Azure Voice Live's session.avatar that decides how its time is billed.
type realtimeAvatarConfig struct {
	Customized     bool   `json:"customized"`
	OutputProtocol string `json:"output_protocol"`
}

// observeRealtimeAvatar times an Azure Voice Live avatar from the provider's events. Azure bills an avatar
// per second while it runs, speaking or idle, until it has been idle for five minutes. Its video starts with
// session.updated when it comes over this WebSocket and with session.avatar.connecting when it comes over
// WebRTC; switch_to_idle and switch_to_speaking track idleness. Each start without a billing unit admits
// one through the plugin pre-hooks, and a rejected admission is returned so the session ends. An avatar is
// billed on its own unit when a session.updated removes it, when it changes between a standard and a custom
// avatar, or when the session ends, so every unit bills one avatar at one tier. clock is read only for
// avatar events.
func observeRealtimeAvatar(runner liveUnitRunner, baseCtx *schemas.BifrostContext, session *bfws.Session, provider schemas.ModelProvider, model string, key *schemas.Key, event *schemas.BifrostRealtimeEvent, clock func() time.Time) *schemas.BifrostError {
	if event == nil {
		return nil
	}
	switch event.Type {
	case schemas.RTEventSessionCreated, schemas.RTEventSessionUpdated, rtEventSessionAvatarConnecting, rtEventSessionAvatarIdle, rtEventSessionAvatarSpeaking:
	default:
		return nil
	}
	if runner == nil || baseCtx == nil || session == nil {
		return nil
	}
	if surface, _ := baseCtx.Value(schemas.BifrostContextKeyRealtimePricingSurface).(schemas.PricingSurface); surface != schemas.PricingSurfaceVoiceLive {
		return nil
	}
	now := clock()
	switch event.Type {
	case rtEventSessionAvatarIdle:
		session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) { a.Idle(now) })
		return nil
	case rtEventSessionAvatarSpeaking:
		session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) { a.Speaking(now) })
		return nil
	case rtEventSessionAvatarConnecting:
		return startRealtimeAvatar(runner, baseCtx, session, provider, model, key, event.Type, now)
	}

	if event.Session == nil {
		return nil
	}
	raw, ok := event.Session.ExtraParams["avatar"]
	if !ok {
		return nil
	}
	var config *realtimeAvatarConfig
	if err := sonic.Unmarshal(raw, &config); err != nil {
		return nil
	}
	if config == nil {
		endRealtimeAvatar(baseCtx, session, provider, model, key, clock)
		return nil
	}
	var ended bfws.RealtimeAvatar
	var split, running bool
	session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) {
		ended, split = a.Configure(config.Customized, azureAvatarIdleLimit, now)
		running = a.Running()
	})
	if split {
		settleRealtimeAvatar(baseCtx, session, provider, model, key, ended)
	}
	if config.OutputProtocol != "websocket" && !running {
		return nil
	}
	return startRealtimeAvatar(runner, baseCtx, session, provider, model, key, event.Type, now)
}

// startRealtimeAvatar starts timing the avatar and admits a billing unit for it when it has none.
func startRealtimeAvatar(runner liveUnitRunner, baseCtx *schemas.BifrostContext, session *bfws.Session, provider schemas.ModelProvider, model string, key *schemas.Key, eventType schemas.RealtimeEventType, now time.Time) *schemas.BifrostError {
	needsUnit := false
	session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) {
		a.Start(now)
		needsUnit = a.Unit == nil
	})
	if !needsUnit {
		return nil
	}
	return admitRealtimeAvatar(runner, baseCtx, session, provider, model, key, eventType)
}

// admitRealtimeAvatar runs the plugin pre-hooks for the avatar's billing unit: governance checks the
// caller's access, budgets and rate limits once, when the avatar starts.
func admitRealtimeAvatar(runner liveUnitRunner, baseCtx *schemas.BifrostContext, session *bfws.Session, provider schemas.ModelProvider, model string, key *schemas.Key, eventType schemas.RealtimeEventType) *schemas.BifrostError {
	startedAt := time.Now()
	storeRaw := shouldStoreRealtimeRawPayloads(baseCtx)
	preCtx := newRealtimeTurnContext(baseCtx, "", session.ID(), session.ProviderSessionID(), realtimeTurnSourceEI, eventType, key)
	applyRealtimeRawStorageContext(preCtx, storeRaw)
	setRealtimeTurnStreamContext(preCtx, startedAt, false)
	hooks, bifrostErr := runner.RunRealtimeTurnPreHooks(preCtx, buildRealtimeTurnPreRequest(provider, model, nil, nil, nil))
	if bifrostErr != nil {
		return bifrostErr
	}
	requestID, _ := preCtx.Value(schemas.BifrostContextKeyRequestID).(string)
	traceID, _ := preCtx.Value(schemas.BifrostContextKeyTraceID).(string)
	unit := &bfws.RealtimeTurnPluginState{
		PostHookRunner: hooks.PostHookRunner,
		Cleanup:        hooks.Cleanup,
		RequestID:      requestID,
		StartedAt:      startedAt,
		PreHookValues:  preCtx.GetUserValues(),
		TraceID:        traceID,
		RawStore:       storeRaw,
	}
	session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) { a.Unit = unit })
	return nil
}

// endRealtimeAvatar stops the session's avatar at clock's time and bills its remaining time.
func endRealtimeAvatar(baseCtx *schemas.BifrostContext, session *bfws.Session, provider schemas.ModelProvider, model string, key *schemas.Key, clock func() time.Time) {
	if session == nil {
		return
	}
	var avatar bfws.RealtimeAvatar
	session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) {
		a.Stop(clock())
		avatar = *a
		*a = bfws.RealtimeAvatar{}
	})
	settleRealtimeAvatar(baseCtx, session, provider, model, key, avatar)
}

// settleRealtimeAvatar bills an avatar's time on the unit admitted for it, rounded up to the second.
func settleRealtimeAvatar(baseCtx *schemas.BifrostContext, session *bfws.Session, provider schemas.ModelProvider, model string, key *schemas.Key, avatar bfws.RealtimeAvatar) {
	unit := avatar.Unit
	if unit == nil {
		return
	}
	defer func() {
		if unit.Cleanup != nil {
			unit.Cleanup()
		}
	}()
	tier := schemas.AvatarTierStandard
	if avatar.Custom {
		tier = schemas.AvatarTierCustom
	}
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Object: "response",
		Model:  model,
		Output: []schemas.ResponsesMessage{},
		Usage: &schemas.ResponsesResponseUsage{
			Avatar: &schemas.AvatarUsage{Seconds: float64(ceilSeconds(avatar.Active)), Tier: tier},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType:            schemas.RealtimeRequest,
			Provider:               provider,
			OriginalModelRequested: model,
			Latency:                time.Since(unit.StartedAt).Milliseconds(),
			PricingSurface:         schemas.PricingSurfaceVoiceLive,
		},
	}}
	postCtx := newRealtimeTurnContext(baseCtx, unit.RequestID, session.ID(), session.ProviderSessionID(), realtimeTurnSourceLM, "", key)
	applyRealtimeTurnContextValues(postCtx, unit.PreHookValues)
	restoreRealtimeTurnTraceContext(postCtx, unit.TraceID, unit.PreHookValues)
	applyRealtimeRawStorageContext(postCtx, unit.RawStore)
	setRealtimeTurnStreamContext(postCtx, unit.StartedAt, true)
	if _, hookErr := unit.PostHookRunner(postCtx, resp, nil); hookErr != nil && hookErr.Error != nil {
		logger.Warn("realtime session %s avatar post-hook returned an error: %s", session.ID(), hookErr.Error.Message)
	}
	completeRealtimeTurnTrace(postCtx)
}

// realtimeRelaysEnd records when the first of a session's two relays ended, which is when its avatar
// stopped: the other relay can take up to the close handshake's grace period longer to finish.
type realtimeRelaysEnd struct {
	now func() time.Time
	at  time.Time
}

// mark records the end once.
func (e *realtimeRelaysEnd) mark() {
	if e.at.IsZero() {
		e.at = e.now()
	}
}

// time returns when the relays ended, or the current time when mark has not run.
func (e *realtimeRelaysEnd) time() time.Time {
	if e.at.IsZero() {
		return e.now()
	}
	return e.at
}

// ceilSeconds rounds d up to whole seconds.
func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}
