package websocket

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSessionPendingInputsAcrossLongConversation releases each turn without retaining completed IDs.
func TestSessionPendingInputsAcrossLongConversation(t *testing.T) {
	session := NewSession(nil)
	for i := range 10000 {
		id := fmt.Sprintf("item-%d", i)
		session.RecordRealtimeInput(id, "audio", "audio event")
		updated, closed := session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: id, Role: "user", Summary: "words", Raw: "transcript", TranscriptComplete: true})
		if !updated || closed {
			t.Fatalf("turn %d was not updated", i)
		}
		inputs := session.ConsumeRealtimeTurnInputs()
		if len(inputs) != 1 || inputs[0].Summary != "words" || session.realtimeTurnInputs != nil {
			t.Fatalf("turn %d retained inputs or lost its transcript", i)
		}
		updated, closed = session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: id, Role: "user", Summary: "late words", Raw: "late transcript"})
		if updated || closed || len(session.PeekRealtimeTurnInputs()) != 0 {
			t.Fatalf("turn %d reintroduced a consumed input", i)
		}
	}
	session.Close()
	_, closed := session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: "item", Role: "user", Summary: "words"})
	if !closed {
		t.Fatal("closed session must not schedule a persisted lookup")
	}
}

// TestSessionTranscriptRacesConsumption assigns the update to either pending state or persisted lookup.
func TestSessionTranscriptRacesConsumption(t *testing.T) {
	for range 100 {
		session := NewSession(nil)
		session.RecordRealtimeInput("item", "audio", "audio event")
		start := make(chan struct{})
		updated := make(chan bool, 1)
		consumed := make(chan []RealtimeTurnInput, 1)
		go func() {
			<-start
			matched, _ := session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: "item", Role: "user", Summary: "words", Raw: "transcript", TranscriptComplete: true})
			updated <- matched
		}()
		go func() {
			<-start
			consumed <- session.ConsumeRealtimeTurnInputs()
		}()
		close(start)
		matched, inputs := <-updated, <-consumed
		if len(inputs) != 1 || (matched && inputs[0].Summary != "words") || (!matched && inputs[0].Summary != "audio") {
			t.Fatal("transcript was lost between pending state and persisted lookup")
		}
		if session.realtimeTurnInputs != nil {
			t.Fatal("completion left a pending input behind")
		}
	}
}

// BenchmarkSessionRealtimeTurnLifecycle measures allocations released at each turn boundary.
func BenchmarkSessionRealtimeTurnLifecycle(b *testing.B) {
	session := NewSession(nil)
	b.ReportAllocs()
	for b.Loop() {
		session.RecordRealtimeInput("item", "audio", "audio event")
		session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: "item", Role: "user", Summary: "words", Raw: "transcript", TranscriptComplete: true})
		session.ConsumeRealtimeTurnInputs()
	}
}

func TestSessionManagerCreateAndGet(t *testing.T) {
	manager := NewSessionManager(2)
	conn := newTestConn()

	session, err := manager.Create(conn)
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	if session == nil {
		t.Fatal("Create() returned nil session")
	}
	if got := manager.Get(conn); got != session {
		t.Fatal("Get() did not return the created session")
	}
	if got := manager.Count(); got != 1 {
		t.Fatalf("Count() = %d, want 1", got)
	}
}

func TestSessionManagerConnectionLimit(t *testing.T) {
	manager := NewSessionManager(1)

	if _, err := manager.Create(newTestConn()); err != nil {
		t.Fatalf("first Create() unexpected error: %v", err)
	}
	if _, err := manager.Create(newTestConn()); err != ErrConnectionLimitReached {
		t.Fatalf("second Create() error = %v, want %v", err, ErrConnectionLimitReached)
	}
}

func TestSessionManagerRemove(t *testing.T) {
	manager := NewSessionManager(2)
	conn := newTestConn()

	session, err := manager.Create(conn)
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	manager.Remove(conn)

	if got := manager.Get(conn); got != nil {
		t.Fatal("Get() should return nil after Remove()")
	}
	if got := manager.Count(); got != 0 {
		t.Fatalf("Count() = %d, want 0", got)
	}
	if !session.closed {
		t.Fatal("expected removed session to be closed")
	}
}

func TestSessionLastResponseID(t *testing.T) {
	session := NewSession(newTestConn())
	session.SetLastResponseID("resp-123")

	if got := session.LastResponseID(); got != "resp-123" {
		t.Fatalf("LastResponseID() = %q, want %q", got, "resp-123")
	}
}

func TestSessionManagerCloseAll(t *testing.T) {
	manager := NewSessionManager(4)
	connA := newTestConn()
	connB := newTestConn()

	sessionA, err := manager.Create(connA)
	if err != nil {
		t.Fatalf("Create(connA) unexpected error: %v", err)
	}
	sessionB, err := manager.Create(connB)
	if err != nil {
		t.Fatalf("Create(connB) unexpected error: %v", err)
	}

	manager.CloseAll()

	if got := manager.Count(); got != 0 {
		t.Fatalf("Count() = %d, want 0", got)
	}
	if !sessionA.closed || !sessionB.closed {
		t.Fatal("expected all sessions to be closed")
	}

	// An upgrade accepted just before shutdown must not register a session nobody will close.
	if _, err := manager.Create(newTestConn()); err != ErrSessionManagerClosed {
		t.Fatalf("Create after CloseAll: err = %v, want ErrSessionManagerClosed", err)
	}
	if got := manager.Count(); got != 0 {
		t.Fatalf("Count() after a refused Create = %d, want 0", got)
	}
}

// TestSessionRealtimeInterimUsage totals the generations of one turn and starts the next turn from zero.
func TestSessionRealtimeInterimUsage(t *testing.T) {
	session := NewSession(nil)
	session.AddRealtimeInterimUsage(nil)
	if session.ConsumeRealtimeInterimUsage() != nil {
		t.Fatal("expected no usage before any was added")
	}

	first := &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110}
	session.AddRealtimeInterimUsage(first)
	session.AddRealtimeInterimUsage(&schemas.BifrostLLMUsage{PromptTokens: 150, CompletionTokens: 60, TotalTokens: 210})
	got := session.ConsumeRealtimeInterimUsage()
	if got == nil || got.PromptTokens != 250 || got.CompletionTokens != 70 || got.TotalTokens != 320 {
		t.Fatalf("usage = %+v, want 250 in, 70 out, 320 total", got)
	}
	if first.PromptTokens != 100 {
		t.Fatalf("the caller's usage was changed to %d", first.PromptTokens)
	}
	if session.ConsumeRealtimeInterimUsage() != nil {
		t.Fatal("usage carried into the next turn")
	}

	session.AddRealtimeInterimUsage(first)
	session.Close()
	if session.ConsumeRealtimeInterimUsage() != nil {
		t.Fatal("a closed session kept its usage")
	}
	session.AddRealtimeInterimUsage(first)
	if session.ConsumeRealtimeInterimUsage() != nil {
		t.Fatal("a closed session took new usage")
	}
}

func TestSessionRealtimeState(t *testing.T) {
	session := NewSession(newTestConn())
	if session.ID() == "" {
		t.Fatal("expected session ID to be populated")
	}

	session.SetProviderSessionID("provider-session-1")
	if got := session.ProviderSessionID(); got != "provider-session-1" {
		t.Fatalf("ProviderSessionID() = %q, want %q", got, "provider-session-1")
	}

	session.AppendRealtimeOutputText("hello")
	session.AppendRealtimeOutputText(" world")
	if got := session.ConsumeRealtimeOutputText(); got != "hello world" {
		t.Fatalf("ConsumeRealtimeOutputText() = %q, want %q", got, "hello world")
	}
	if got := session.ConsumeRealtimeOutputText(); got != "" {
		t.Fatalf("ConsumeRealtimeOutputText() after clear = %q, want empty string", got)
	}

	session.AddRealtimeInput("hello", `{"type":"conversation.item.create","item":{"role":"user"}}`)
	session.AddRealtimeToolOutput("tool result", `{"type":"conversation.item.create","item":{"type":"function_call_output"}}`)
	turnInputs := session.ConsumeRealtimeTurnInputs()
	if len(turnInputs) != 2 {
		t.Fatalf("len(ConsumeRealtimeTurnInputs()) = %d, want 2", len(turnInputs))
	}
	if turnInputs[0].Role != "user" || turnInputs[0].Summary != "hello" {
		t.Fatalf("turnInputs[0] = %+v, want user hello", turnInputs[0])
	}
	if turnInputs[1].Role != "tool" || turnInputs[1].Summary != "tool result" {
		t.Fatalf("turnInputs[1] = %+v, want tool result", turnInputs[1])
	}
	if got := session.ConsumeRealtimeTurnInputs(); len(got) != 0 {
		t.Fatalf("len(ConsumeRealtimeTurnInputs()) after clear = %d, want 0", len(got))
	}
}

// TestSessionRecordRealtimeInputUpdatesPendingItemAndIgnoresConsumedLateUpdate needs no completed-item history.
func TestSessionRecordRealtimeInputUpdatesPendingItemAndIgnoresConsumedLateUpdate(t *testing.T) {
	session := NewSession(newTestConn())

	session.RecordRealtimeInput("item_1", "[Audio transcription unavailable]", `{"type":"conversation.item.done","item":{"id":"item_1"}}`)
	session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: "item_1", Role: "user", Summary: "Hello.", Raw: `{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_1","transcript":"Hello."}`, TranscriptComplete: true})

	turnInputs := session.ConsumeRealtimeTurnInputs()
	if len(turnInputs) != 1 {
		t.Fatalf("len(ConsumeRealtimeTurnInputs()) = %d, want 1", len(turnInputs))
	}
	if turnInputs[0].ItemID != "item_1" {
		t.Fatalf("turnInputs[0].ItemID = %q, want %q", turnInputs[0].ItemID, "item_1")
	}
	if turnInputs[0].Summary != "Hello." {
		t.Fatalf("turnInputs[0].Summary = %q, want %q", turnInputs[0].Summary, "Hello.")
	}

	updated, closed := session.UpdateRealtimeTurnInput(RealtimeTurnInput{ItemID: "item_1", Role: "user", Summary: "Hello.", Raw: `{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_1","transcript":"Hello."}`, TranscriptComplete: true})
	if updated || closed {
		t.Fatalf("late update = (%v, %v), want unmatched on an open session", updated, closed)
	}
	if got := session.ConsumeRealtimeTurnInputs(); len(got) != 0 {
		t.Fatalf("len(ConsumeRealtimeTurnInputs()) after late consumed update = %d, want 0", len(got))
	}
}

// TestSessionRecordRealtimeEchoedInput lets the provider's announcement of a user item take the place of a message
// the client sent without an id, and nothing else.
func TestSessionRecordRealtimeEchoedInput(t *testing.T) {
	ids := func(session *Session) []string {
		var got []string
		for _, input := range session.PeekRealtimeTurnInputs() {
			got = append(got, input.ItemID)
		}
		return got
	}
	same := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	t.Run("takes the oldest message with no id of the same text", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "a", "client 1")
		session.RecordRealtimeInput("", "a", "client 2")
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); !same(got, []string{"x", ""}) {
			t.Fatalf("ids = %q, want [x \"\"]", got)
		}
		if raw := session.PeekRealtimeTurnInputs()[0].Raw; raw != "echo" {
			t.Fatalf("raw = %q, want the echo's, as for an item matched by id", raw)
		}
	})

	t.Run("an entry that already holds the id is merged first", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("x", "a", "client with id")
		session.RecordRealtimeInput("", "a", "client without id")
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); !same(got, []string{"x", ""}) {
			t.Fatalf("ids = %q, want [x \"\"]", got)
		}
	})

	t.Run("a message of another role is not taken", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.AddRealtimeToolOutput("a", "tool result")
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); !same(got, []string{"", "x"}) {
			t.Fatalf("ids = %q, want [\"\" x]", got)
		}
	})

	t.Run("text that is empty is never a match", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "", "audio without a transcript")
		session.RecordRealtimeEchoedInput("x", "", "echo")
		if got := ids(session); !same(got, []string{"", "x"}) {
			t.Fatalf("ids = %q, want [\"\" x]", got)
		}
	})

	t.Run("whitespace around the text is ignored", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "  a  ", "client")
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); !same(got, []string{"x"}) {
			t.Fatalf("ids = %q, want [x]", got)
		}
	})

	t.Run("only an announcement takes a message's place, never another recording", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "a", "client 1")
		session.RecordRealtimeInput("x", "a", "client 2")
		session.RecordRealtimeInput("", "a", "transcript without an id")
		if got := ids(session); !same(got, []string{"", "x", ""}) {
			t.Fatalf("ids = %q, want [\"\" x \"\"]", got)
		}
	})

	t.Run("a closed session records nothing", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "a", "client")
		session.Close()
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); len(got) != 0 {
			t.Fatalf("ids = %q, want none", got)
		}
	})

	t.Run("an echo after the inputs were consumed is an input of its own", func(t *testing.T) {
		session := NewSession(newTestConn())
		session.RecordRealtimeInput("", "a", "client")
		session.ConsumeRealtimeTurnInputs()
		session.RecordRealtimeEchoedInput("x", "a", "echo")
		if got := ids(session); !same(got, []string{"x"}) {
			t.Fatalf("ids = %q, want [x]", got)
		}
	})
}

func TestRealtimeAvatarTime(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	at := func(seconds float64) time.Time { return t0.Add(time.Duration(seconds * float64(time.Second))) }
	newAvatar := func(idleLimit time.Duration) *RealtimeAvatar {
		a := &RealtimeAvatar{}
		a.Configure(false, idleLimit, t0)
		return a
	}

	t.Run("idle time past the limit is not billed", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(2))
		a.Speaking(at(5.9))
		a.Idle(at(9.7))
		a.Stop(at(405.9))
		assert.Equal(t, 307700*time.Millisecond, a.Active, "billing ends five minutes after the avatar went idle")
		assert.False(t, a.Running())
	})
	t.Run("a session shorter than the idle limit bills in full", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(2))
		a.Speaking(at(5.9))
		a.Idle(at(9.7))
		a.Stop(at(11.5))
		assert.Equal(t, 9500*time.Millisecond, a.Active)
	})
	t.Run("an avatar that never speaks bills up to the idle limit", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(0))
		a.Stop(at(600))
		assert.Equal(t, 5*time.Minute, a.Active)
	})
	t.Run("speech restarts the idle limit", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(0))
		a.Speaking(at(1))
		a.Idle(at(2))
		a.Speaking(at(250))
		a.Idle(at(260))
		a.Idle(at(270))
		a.Stop(at(700))
		assert.Equal(t, 560*time.Second, a.Active)
	})
	t.Run("speech after the limit starts a new run", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(0))
		a.Speaking(at(400))
		assert.True(t, a.Running())
		a.Idle(at(410))
		a.Stop(at(420))
		assert.Equal(t, 320*time.Second, a.Active, "300 s until the limit, then 20 s from the new speech")
	})
	t.Run("without an idle limit time runs until stop", func(t *testing.T) {
		a := newAvatar(0)
		a.Start(at(0))
		a.Stop(at(600))
		assert.Equal(t, 600*time.Second, a.Active)
	})
	t.Run("a restarted avatar adds to the time already billed", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Start(at(0))
		a.Start(at(5))
		a.Stop(at(10))
		a.Stop(at(20))
		a.Start(at(30))
		a.Stop(at(31.5))
		assert.Equal(t, 11500*time.Millisecond, a.Active)
	})
	t.Run("idle and speech before the avatar runs are ignored", func(t *testing.T) {
		a := newAvatar(5 * time.Minute)
		a.Idle(at(0))
		a.Speaking(at(1))
		assert.False(t, a.Running())
		assert.True(t, a.IdleSince.IsZero())
	})
}

func TestRealtimeAvatarConfigureSplitsOnKindChange(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	unit := &RealtimeTurnPluginState{RequestID: "avatar-standard"}

	a := &RealtimeAvatar{}
	_, split := a.Configure(true, 5*time.Minute, t0)
	assert.False(t, split, "a kind set before any time accrued has nothing to settle")
	_, split = a.Configure(false, 5*time.Minute, t0)
	assert.False(t, split)

	a.Start(t0)
	a.Unit = unit
	_, split = a.Configure(false, 5*time.Minute, t0.Add(5*time.Second))
	assert.False(t, split, "the same kind keeps its unit")

	ended, split := a.Configure(true, 5*time.Minute, t0.Add(10*time.Second))
	require.True(t, split)
	assert.Same(t, unit, ended.Unit)
	assert.False(t, ended.Custom)
	assert.Equal(t, 10*time.Second, ended.Active)
	assert.True(t, a.Running(), "the avatar goes on under the new kind")
	assert.True(t, a.Custom)
	assert.Nil(t, a.Unit, "the new kind needs its own unit")
	assert.Equal(t, 5*time.Minute, a.IdleLimit)

	a.Stop(t0.Add(15 * time.Second))
	assert.Equal(t, 5*time.Second, a.Active)
}

func TestRealtimeAvatarKindChangeKeepsIdleState(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	at := func(seconds float64) time.Time { return t0.Add(time.Duration(seconds * float64(time.Second))) }
	newAvatar := func() *RealtimeAvatar {
		a := &RealtimeAvatar{Unit: &RealtimeTurnPluginState{}}
		a.Configure(false, 5*time.Minute, t0)
		return a
	}

	t.Run("a speaking avatar keeps speaking under the new kind", func(t *testing.T) {
		a := newAvatar()
		a.Start(at(0))
		a.Speaking(at(1))
		ended, split := a.Configure(true, 5*time.Minute, at(10))
		require.True(t, split)
		assert.Equal(t, 10*time.Second, ended.Active)
		a.Stop(at(400))
		assert.Equal(t, 390*time.Second, a.Active, "no idle event, so the new kind bills until the end")
	})
	t.Run("an idle avatar keeps its idle cutoff", func(t *testing.T) {
		a := newAvatar()
		a.Start(at(0))
		a.Speaking(at(1))
		a.Idle(at(100))
		ended, split := a.Configure(true, 5*time.Minute, at(250))
		require.True(t, split)
		assert.Equal(t, 250*time.Second, ended.Active)
		a.Stop(at(700))
		assert.Equal(t, 150*time.Second, a.Active, "billing still ends 300 s after the avatar went idle at 100 s")
	})
	t.Run("an avatar past its idle cutoff bills nothing more until it speaks", func(t *testing.T) {
		a := newAvatar()
		a.Start(at(0))
		ended, split := a.Configure(true, 5*time.Minute, at(450))
		require.True(t, split)
		assert.Equal(t, 300*time.Second, ended.Active)
		a.Speaking(at(500))
		a.Stop(at(520))
		assert.Equal(t, 20*time.Second, a.Active)
	})
}

func TestSessionCloseLeavesRealtimeAvatarToItsOwner(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	s := NewSession(nil)
	cleanups := 0
	unit := &RealtimeTurnPluginState{Cleanup: func() { cleanups++ }}
	s.UpdateRealtimeAvatar(func(a *RealtimeAvatar) {
		a.Start(t0)
		a.Unit = unit
	})
	s.Close()
	assert.Zero(t, cleanups, "close does not release a unit its owner still has to settle")

	var avatar RealtimeAvatar
	s.UpdateRealtimeAvatar(func(a *RealtimeAvatar) {
		a.Stop(t0.Add(12 * time.Second))
		avatar = *a
	})
	assert.Same(t, unit, avatar.Unit)
	assert.Equal(t, 12*time.Second, avatar.Active, "the time up to the end still counts after close")
}

// TestSessionReleasesEachPinnedUpstreamOnce pins the session's ownership of its pinned upstream
// when a pool releaser is set: Close, replacing the pin and pinning after Close each give the
// dropped connection back through the releaser, TakeUpstream hands the release to the caller, and
// a TakeUpstream racing Close releases it exactly once. The pool's in-flight count returns to zero
// after every path, never below.
func TestSessionReleasesEachPinnedUpstreamOnce(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	newPool := func(t *testing.T) *Pool {
		pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 4, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
		t.Cleanup(pool.Close)
		return pool
	}
	checkout := func(t *testing.T, pool *Pool) *UpstreamConn {
		conn, err := pool.GetFresh(key, nil, nil)
		require.NoError(t, err)
		return conn
	}
	inFlight := func(pool *Pool) int {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.inFlight
	}
	// counting returns a releaser that discards through pool and records each connection released.
	counting := func(pool *Pool) (func(*UpstreamConn), func(*UpstreamConn) int) {
		var mu sync.Mutex
		released := map[*UpstreamConn]int{}
		return func(c *UpstreamConn) {
				mu.Lock()
				released[c]++
				mu.Unlock()
				pool.Discard(c)
			}, func(c *UpstreamConn) int {
				mu.Lock()
				defer mu.Unlock()
				return released[c]
			}
	}
	t.Run("close releases the pin once, a second close nothing", func(t *testing.T) {
		pool := newPool(t)
		release, times := counting(pool)
		session := NewSession(nil)
		session.SetUpstreamReleaser(release)
		conn := checkout(t, pool)
		session.SetUpstream(conn)
		session.Close()
		session.Close()
		assert.Equal(t, 1, times(conn))
		assert.True(t, conn.IsClosed())
		assert.Equal(t, 0, inFlight(pool))
		assert.Nil(t, session.TakeUpstream(), "nothing is left to take after Close")
	})
	t.Run("replacing the pin releases the old one once and keeps the new one", func(t *testing.T) {
		pool := newPool(t)
		release, times := counting(pool)
		session := NewSession(nil)
		session.SetUpstreamReleaser(release)
		first, second := checkout(t, pool), checkout(t, pool)
		session.SetUpstream(first)
		session.SetUpstream(second)
		assert.Equal(t, 1, times(first))
		assert.Zero(t, times(second))
		assert.Same(t, second, session.Upstream())
		assert.False(t, second.IsClosed())
		assert.Equal(t, 1, inFlight(pool))
		session.Close()
		assert.Equal(t, 1, times(second))
		assert.Equal(t, 0, inFlight(pool))
	})
	t.Run("a pin after close is released", func(t *testing.T) {
		pool := newPool(t)
		session := NewSession(nil)
		session.SetUpstreamReleaser(pool.Discard)
		session.Close()
		conn := checkout(t, pool)
		session.SetUpstream(conn)
		assert.True(t, conn.IsClosed())
		assert.Equal(t, 0, inFlight(pool))
		assert.Nil(t, session.Upstream())
	})
	t.Run("take hands the release to the caller", func(t *testing.T) {
		pool := newPool(t)
		session := NewSession(nil)
		session.SetUpstreamReleaser(pool.Discard)
		conn := checkout(t, pool)
		session.SetUpstream(conn)
		assert.Same(t, conn, session.TakeUpstream())
		session.Close()
		assert.False(t, conn.IsClosed(), "Close does not release a taken upstream")
		assert.Equal(t, 1, inFlight(pool))
		pool.Discard(conn)
		assert.Equal(t, 0, inFlight(pool))
	})
	t.Run("take racing close releases once", func(t *testing.T) {
		pool := newPool(t)
		for range 100 {
			release, times := counting(pool)
			var taken atomic.Int32
			session := NewSession(nil)
			session.SetUpstreamReleaser(release)
			conn := checkout(t, pool)
			session.SetUpstream(conn)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if owned := session.TakeUpstream(); owned != nil {
					taken.Add(1)
					pool.Discard(owned)
				}
			}()
			go func() {
				defer wg.Done()
				session.Close()
			}()
			wg.Wait()
			require.Equal(t, 1, times(conn)+int(taken.Load()), "exactly one owner releases the connection")
			require.True(t, conn.IsClosed())
			require.Equal(t, 0, inFlight(pool))
		}
	})
}

func newTestConn() *ws.Conn {
	return &ws.Conn{}
}
