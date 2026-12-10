package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/azure"
	"github.com/maximhq/bifrost/core/schemas"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Frames as Azure Voice Live sends them (trimmed to the fields that matter).
const (
	voiceLiveSessionCreated         = `{"type":"session.created","session":{"id":"sess_1","model":"gpt-realtime","avatar":null}}`
	voiceLiveAvatarWebSocket        = `{"type":"session.updated","session":{"id":"sess_1","model":"gpt-realtime","modalities":["avatar","text","audio"],"avatar":{"type":"video-avatar","character":"lisa","style":"casual-sitting","customized":false,"output_protocol":"websocket"}}}`
	voiceLiveCustomAvatarWS         = `{"type":"session.updated","session":{"id":"sess_1","model":"gpt-realtime","avatar":{"type":"video-avatar","character":"my-avatar","customized":true,"output_protocol":"websocket"}}}`
	voiceLiveAvatarWebRTC           = `{"type":"session.updated","session":{"id":"sess_1","model":"gpt-realtime","avatar":{"type":"video-avatar","character":"lisa","customized":false,"output_protocol":"webrtc","ice_servers":[{"urls":["turn:relay.communication.microsoft.com:3478"]}]}}}`
	voiceLiveAvatarConnecting       = `{"type":"session.avatar.connecting","server_sdp":"eyJ0eXBlIjogImFuc3dlciJ9"}`
	voiceLiveAvatarRemoved          = `{"type":"session.updated","session":{"id":"sess_1","model":"gpt-realtime","avatar":null}}`
	voiceLiveAvatarSwitchToIdle     = `{"type":"session.avatar.switch_to_idle","turn_id":""}`
	voiceLiveAvatarSwitchToSpeaking = `{"type":"session.avatar.switch_to_speaking","turn_id":"item_1"}`
)

func voiceLiveAvatarContext(surface schemas.PricingSurface) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if surface != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimePricingSurface, surface)
	}
	return ctx
}

// avatarClock is the time the avatar functions read in tests; at moves it to seconds after its start.
type avatarClock struct{ start, now time.Time }

func newAvatarClock() *avatarClock {
	start := time.Unix(1_800_000_000, 0)
	return &avatarClock{start: start, now: start}
}

func (c *avatarClock) at(seconds float64) *avatarClock {
	c.now = c.start.Add(time.Duration(seconds * float64(time.Second)))
	return c
}

func (c *avatarClock) read() time.Time { return c.now }

// feedVoiceLiveAvatar converts each frame with Azure's own converter and observes it at the clock's time.
func feedVoiceLiveAvatar(t *testing.T, runner *fakeLiveRunner, ctx *schemas.BifrostContext, session *bfws.Session, clock *avatarClock, frames ...string) *schemas.BifrostError {
	t.Helper()
	provider := &azure.AzureProvider{}
	key := &schemas.Key{ID: "key-1", Name: "primary"}
	for _, frame := range frames {
		event, err := provider.ToBifrostRealtimeEvent([]byte(frame))
		require.NoError(t, err)
		if bifrostErr := observeRealtimeAvatar(runner, ctx, session, schemas.Azure, "gpt-realtime", key, event, clock.read); bifrostErr != nil {
			return bifrostErr
		}
	}
	return nil
}

func settleVoiceLiveAvatar(ctx *schemas.BifrostContext, session *bfws.Session, clock *avatarClock) {
	endRealtimeAvatar(ctx, session, schemas.Azure, "gpt-realtime", &schemas.Key{ID: "key-1", Name: "primary"}, clock.read)
}

// postedAvatar returns the avatar usage a post-hook billed.
func postedAvatar(t *testing.T, post fakeLivePost) *schemas.AvatarUsage {
	t.Helper()
	require.NotNil(t, post.resp)
	require.NotNil(t, post.resp.Usage)
	require.NotNil(t, post.resp.Usage.Avatar)
	return post.resp.Usage.Avatar
}

func TestRealtimeAvatarWebSocketOutputBillsFromSessionUpdated(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(2), voiceLiveSessionCreated, voiceLiveAvatarWebSocket))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(2.1), voiceLiveAvatarSwitchToIdle))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(5.9), voiceLiveAvatarSwitchToSpeaking))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(9.7), voiceLiveAvatarSwitchToIdle))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(10), voiceLiveAvatarWebSocket))
	opens, posts, _ := runner.snapshot()
	require.Len(t, opens, 1, "the avatar is admitted once, when it starts")
	assert.Equal(t, "gpt-realtime", opens[0].model)
	assert.Empty(t, posts, "nothing is billed until the session ends")
	var idleLimit time.Duration
	session.UpdateRealtimeAvatar(func(a *bfws.RealtimeAvatar) { idleLimit = a.IdleLimit })
	assert.Equal(t, azureAvatarIdleLimit, idleLimit)

	settleVoiceLiveAvatar(ctx, session, clock.at(11.5))
	_, posts, cleanups := runner.snapshot()
	require.Len(t, posts, 1)
	resp := posts[0].resp
	assert.Equal(t, schemas.AvatarUsage{Seconds: 10, Tier: schemas.AvatarTierStandard}, *postedAvatar(t, posts[0]), "9.5 s from start to close rounds up to 10")
	assert.Equal(t, schemas.PricingSurfaceVoiceLive, resp.ExtraFields.PricingSurface)
	assert.Equal(t, schemas.RealtimeRequest, resp.ExtraFields.RequestType)
	assert.Equal(t, schemas.Azure, resp.ExtraFields.Provider)
	assert.Equal(t, "gpt-realtime", resp.ExtraFields.OriginalModelRequested)
	assert.Equal(t, 1, cleanups)

	settleVoiceLiveAvatar(ctx, session, clock.at(20))
	_, posts, _ = runner.snapshot()
	assert.Len(t, posts, 1, "a settled avatar is not billed twice")
}

func TestRealtimeAvatarWebRTCStartsOnConnecting(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(1), voiceLiveAvatarWebRTC))
	opens, _, _ := runner.snapshot()
	assert.Empty(t, opens, "a WebRTC avatar does not run until the client connects it")
	settleVoiceLiveAvatar(ctx, session, clock.at(7))
	_, posts, _ := runner.snapshot()
	assert.Empty(t, posts, "an avatar that never connected is not billed")

	session = bfws.NewSession(nil)
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(1), voiceLiveAvatarWebRTC))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(2), voiceLiveAvatarConnecting))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(3), voiceLiveAvatarWebRTC))
	opens, _, _ = runner.snapshot()
	require.Len(t, opens, 1)
	settleVoiceLiveAvatar(ctx, session, clock.at(32.4))
	_, posts, _ = runner.snapshot()
	require.Len(t, posts, 1)
	assert.Equal(t, float64(31), postedAvatar(t, posts[0]).Seconds, "30.4 s from connecting to close rounds up to 31")
}

func TestRealtimeAvatarCustomAvatarTime(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveCustomAvatarWS))
	settleVoiceLiveAvatar(ctx, session, clock.at(59.5))
	_, posts, _ := runner.snapshot()
	require.Len(t, posts, 1)
	assert.Equal(t, schemas.AvatarUsage{Seconds: 60, Tier: schemas.AvatarTierCustom}, *postedAvatar(t, posts[0]))
}

func TestRealtimeAvatarKindChangeBillsEachTierOnItsOwnUnit(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveAvatarWebSocket))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(10), voiceLiveCustomAvatarWS))
	opens, posts, _ := runner.snapshot()
	require.Len(t, opens, 2, "the custom avatar is admitted on a unit of its own")
	require.Len(t, posts, 1, "the standard avatar's time settles when the kind changes")
	assert.Equal(t, schemas.AvatarUsage{Seconds: 10, Tier: schemas.AvatarTierStandard}, *postedAvatar(t, posts[0]))

	settleVoiceLiveAvatar(ctx, session, clock.at(15))
	_, posts, cleanups := runner.snapshot()
	require.Len(t, posts, 2)
	assert.Equal(t, schemas.AvatarUsage{Seconds: 5, Tier: schemas.AvatarTierCustom}, *postedAvatar(t, posts[1]))
	assert.NotEqual(t, posts[0].requestID, posts[1].requestID)
	assert.Equal(t, 2, cleanups)
}

func TestRealtimeAvatarRemovalBillsTheAvatarAndReAddingStartsAnother(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(2), voiceLiveAvatarWebSocket))
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(3.2), voiceLiveAvatarRemoved))
	opens, posts, cleanups := runner.snapshot()
	require.Len(t, opens, 1)
	require.Len(t, posts, 1, "removing the avatar bills it right away")
	assert.Equal(t, schemas.AvatarUsage{Seconds: 2, Tier: schemas.AvatarTierStandard}, *postedAvatar(t, posts[0]), "1.2 s rounds up to 2")
	assert.Equal(t, 1, cleanups)

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(10), voiceLiveAvatarWebSocket))
	opens, _, _ = runner.snapshot()
	require.Len(t, opens, 2, "an avatar added again is admitted again")

	settleVoiceLiveAvatar(ctx, session, clock.at(20))
	_, posts, cleanups = runner.snapshot()
	require.Len(t, posts, 2)
	assert.Equal(t, schemas.AvatarUsage{Seconds: 10, Tier: schemas.AvatarTierStandard}, *postedAvatar(t, posts[1]), "only the second avatar's time; the gap is not billed")
	assert.NotEqual(t, posts[0].requestID, posts[1].requestID)
	assert.Equal(t, 2, cleanups)
}

func TestRealtimeAvatarBilledWhenSessionClosesFirst(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveAvatarWebSocket))
	session.Close() // a server shutdown closes every session before its relay ends
	_, _, cleanups := runner.snapshot()
	assert.Zero(t, cleanups, "closing the session leaves the avatar's unit for its owner to settle")

	settleVoiceLiveAvatar(ctx, session, clock.at(30.5))
	_, posts, cleanups := runner.snapshot()
	require.Len(t, posts, 1)
	assert.Equal(t, schemas.AvatarUsage{Seconds: 31, Tier: schemas.AvatarTierStandard}, *postedAvatar(t, posts[0]))
	assert.Equal(t, 1, cleanups)
}

func TestRealtimeAvatarBillsUntilTheFirstRelayEnds(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()
	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveAvatarWebSocket, voiceLiveAvatarSwitchToSpeaking))

	// The provider closes at 30 s; the client relay takes until 31.1 s to finish its close handshake.
	relaysEnd := &realtimeRelaysEnd{now: clock.read}
	closed := make(chan struct{})
	toProvider := func() error {
		<-closed
		clock.at(31.1)
		return nil
	}
	toClient := func() error {
		clock.at(30)
		return nil
	}
	closeBoth := func() {
		relaysEnd.mark()
		close(closed)
	}
	require.NoError(t, runRealtimeRelays(nil, toProvider, toClient, closeBoth))
	endRealtimeAvatar(ctx, session, schemas.Azure, "gpt-realtime", &schemas.Key{ID: "key-1"}, relaysEnd.time)

	_, posts, _ := runner.snapshot()
	require.Len(t, posts, 1)
	assert.Equal(t, float64(30), postedAvatar(t, posts[0]).Seconds, "billed to when the provider closed, not when the client relay finished")
}

func TestRealtimeRelaysEndFallsBackToNow(t *testing.T) {
	t.Parallel()
	clock := newAvatarClock()
	relaysEnd := &realtimeRelaysEnd{now: clock.read}
	assert.Equal(t, clock.at(5).read(), relaysEnd.time(), "before the relays end, the end is now")
	relaysEnd.mark()
	clock.at(9)
	relaysEnd.mark()
	assert.Equal(t, clock.start.Add(5*time.Second), relaysEnd.time(), "the first mark holds")
}

func TestRealtimeAvatarOnlyOnVoiceLive(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext("")
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	require.Nil(t, feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveAvatarWebSocket, voiceLiveAvatarConnecting))
	settleVoiceLiveAvatar(ctx, session, clock.at(60))
	opens, posts, _ := runner.snapshot()
	assert.Empty(t, opens)
	assert.Empty(t, posts)
}

func TestRealtimeAvatarAdmissionRefused(t *testing.T) {
	t.Parallel()
	runner := &fakeLiveRunner{}
	runner.setRefuse(true)
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	session := bfws.NewSession(nil)
	clock := newAvatarClock()

	bifrostErr := feedVoiceLiveAvatar(t, runner, ctx, session, clock.at(0), voiceLiveAvatarWebSocket)
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.StatusCode)
	assert.Equal(t, 402, *bifrostErr.StatusCode)
	require.NotNil(t, bifrostErr.Error)
	assert.Equal(t, "Budget exceeded: virtual key budget spent", bifrostErr.Error.Message)
	settleVoiceLiveAvatar(ctx, session, clock.at(60))
	_, posts, _ := runner.snapshot()
	assert.Empty(t, posts, "a refused avatar has no unit to bill on")
}

func TestCeilSeconds(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 0, ceilSeconds(0))
	assert.Equal(t, 0, ceilSeconds(-time.Second))
	assert.Equal(t, 1, ceilSeconds(time.Nanosecond))
	assert.Equal(t, 1, ceilSeconds(time.Second))
	assert.Equal(t, 404, ceilSeconds(403*time.Second+900*time.Millisecond))
}

// BenchmarkObserveRealtimeAvatar measures what every relayed provider event pays: a delta returns at the
// type switch, and a session.updated on a Voice Live session reads the avatar config once timing runs.
func BenchmarkObserveRealtimeAvatar(b *testing.B) {
	provider := &azure.AzureProvider{}
	key := &schemas.Key{ID: "key-1"}
	runner := &fakeLiveRunner{}
	ctx := voiceLiveAvatarContext(schemas.PricingSurfaceVoiceLive)
	b.Run("delta", func(b *testing.B) {
		event, _ := provider.ToBifrostRealtimeEvent([]byte(`{"type":"response.audio.delta","delta":"AAAA"}`))
		session := bfws.NewSession(nil)
		b.ReportAllocs()
		for b.Loop() {
			_ = observeRealtimeAvatar(runner, ctx, session, schemas.Azure, "gpt-realtime", key, event, time.Now)
		}
	})
	b.Run("session_updated", func(b *testing.B) {
		event, _ := provider.ToBifrostRealtimeEvent([]byte(voiceLiveAvatarWebSocket))
		session := bfws.NewSession(nil)
		_ = observeRealtimeAvatar(runner, ctx, session, schemas.Azure, "gpt-realtime", key, event, time.Now)
		b.ReportAllocs()
		for b.Loop() {
			_ = observeRealtimeAvatar(runner, ctx, session, schemas.Azure, "gpt-realtime", key, event, time.Now)
		}
	})
}
