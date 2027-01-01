package live

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/tidwall/gjson"
)

// fakeOpenAI speaks the GPT Live protocol the way api.openai.com does, on the routes Bifrost
// dials: the primary WebSocket, the WebRTC create, attach, and the recording download. Tests
// drive what it emits; it only answers the client events that need an answer.
type fakeOpenAI struct {
	srv      *http.Server
	upgrader websocket.Upgrader

	refuseStatus atomic.Int32 // when set, every primary dial and WebRTC create is refused with it

	mu                 sync.Mutex
	run                string // per-process nonce: ids stay unique across runs against the same gateway
	nextID             int
	responsesCalls     int
	sessions           map[string]*fakeSession
	waiters            map[string]chan *fakeSession // marker → the session that carries it
	ticketAnswers      map[string]string
	beforeTicketAnswer func(*fakeSession, *webrtc.PeerConnection)
	voices             map[string]string
}

// fakeSession is one live session on the fake: its connections (primary and sidebands) and
// every frame Bifrost sent it.
type fakeSession struct {
	fake         *fakeOpenAI
	id           string
	transport    string
	upstream     string // "openai", or "azure" for a session created under /openai/v1/live
	marker       string
	model        string
	backend      string
	client       bool // client delegation: the app runs the backend itself
	store        bool
	clientConfig json.RawMessage
	startInput   json.RawMessage
	auth         string
	createdAt    time.Time

	mu      sync.Mutex
	conns   []fakeConn
	frames  []gjson.Result
	seconds float64
	// videoPackets observes at most one pending test packet without blocking the media reader.
	// 中文：测试只需观察少量数据包，缓冲满时丢弃观测数据，不阻塞实际的媒体读取。
	videoPackets chan *rtp.Packet

	recordingBytes int           // a recording of this size replaces the one-second default
	recordingPace  time.Duration // pause between 1 MiB chunks of a large recording
	recordingSent  int           // bytes of a large recording written so far
	closed         bool
}

// fakeConn is one connection of a session: a WebSocket, or a WebRTC data channel.
type fakeConn interface {
	send([]byte) error
	bufferedAmount() uint64
	close()
	hangUp() // end the connection the orderly way, still without session.closed
}

type wsFakeConn struct {
	mu   sync.Mutex
	conn *websocket.Conn
	auth string // the Authorization header the connection was opened with
}

func (c *wsFakeConn) send(frame []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteMessage(websocket.TextMessage, frame)
}

func (c *wsFakeConn) close() { _ = c.conn.Close() }

func (c *wsFakeConn) bufferedAmount() uint64 { return 0 }

func (c *wsFakeConn) hangUp() {
	c.mu.Lock()
	_ = c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	c.mu.Unlock()
	_ = c.conn.Close()
}

type dcFakeConn struct {
	dc           *webrtc.DataChannel
	pc           *webrtc.PeerConnection
	serverEvents gjson.Result
}

func (c *dcFakeConn) send(frame []byte) error {
	if c.serverEvents.Exists() && !(c.serverEvents.Type == gjson.String && c.serverEvents.Str == "all") {
		allowed := false
		kind := gjson.GetBytes(frame, "type").Str
		for _, selector := range c.serverEvents.Array() {
			if selector.Get("type").Str == kind && (kind != "response.event" || selector.Get("response_event").Str == gjson.GetBytes(frame, "event.type").Str) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil
		}
	}
	return c.dc.SendText(string(frame))
}
func (c *dcFakeConn) close()  { _ = c.pc.Close() }
func (c *dcFakeConn) hangUp() { _ = c.pc.Close() }

func (c *dcFakeConn) bufferedAmount() uint64 {
	if c.dc.ReadyState() == webrtc.DataChannelStateClosed {
		return 0
	}
	return c.dc.BufferedAmount()
}

// delayedFakeConn models a data channel whose final frames remain queued until the
// transport acknowledges them. Sending a frame is not a delivery acknowledgment.
type delayedFakeConn struct {
	buffered atomic.Uint64
	sent     chan struct{}
	closed   chan struct{}
}

func (c *delayedFakeConn) send(frame []byte) error {
	c.buffered.Add(uint64(len(frame)))
	close(c.sent)
	return nil
}

func (c *delayedFakeConn) bufferedAmount() uint64 { return c.buffered.Load() }
func (c *delayedFakeConn) close()                 { close(c.closed) }
func (c *delayedFakeConn) hangUp()                { c.close() }

func TestFakeSessionCloseDrainsFinalFrames(t *testing.T) {
	c := &delayedFakeConn{sent: make(chan struct{}), closed: make(chan struct{})}
	s := &fakeSession{conns: []fakeConn{c}}
	done := make(chan struct{})
	go func() {
		s.Close("close_requested", 97)
		close(done)
	}()
	t.Cleanup(func() {
		c.buffered.Store(0)
		await(t, done, "fake session close")
	})
	await(t, c.sent, "final usage queued")
	select {
	case <-c.closed:
		t.Fatal("fake upstream closed with final usage still buffered")
	case <-time.After(100 * time.Millisecond):
	}
	c.buffered.Store(0)
	await(t, c.closed, "close after final usage drained")
}

func TestFakeSessionDisconnectDiscardsBufferedFrames(t *testing.T) {
	for _, kind := range []string{"drop", "hangup"} {
		t.Run(kind, func(t *testing.T) {
			c := &delayedFakeConn{closed: make(chan struct{})}
			c.buffered.Store(100)
			s := &fakeSession{conns: []fakeConn{c}}
			go func() {
				if kind == "drop" {
					s.Drop()
				} else {
					s.HangUp()
				}
			}()
			awaitWithin(t, c.closed, time.Second, "disconnect without draining")
		})
	}
}

func startFakeOpenAI(addr string) (*fakeOpenAI, error) {
	f := &fakeOpenAI{
		run:           fmt.Sprintf("%x", time.Now().UnixNano()%0xffffff),
		upgrader:      websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
		sessions:      map[string]*fakeSession{},
		waiters:       map[string]chan *fakeSession{},
		ticketAnswers: map[string]string{},
		voices:        map[string]string{},
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	f.srv = &http.Server{Handler: http.HandlerFunc(f.route)}
	// Each test process starts its own fake on the same port; a connection the gateway kept
	// alive to the previous one would fail its first request with 502, so none are kept.
	f.srv.SetKeepAlivesEnabled(false)
	go func() { _ = f.srv.Serve(listener) }()
	return f, nil
}

func (f *fakeOpenAI) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.srv.Shutdown(ctx)
}

// route dispatches the four live paths. Azure serves the same routes under /openai on the resource.
func (f *fakeOpenAI) route(w http.ResponseWriter, r *http.Request) {
	upstream, livePath := "openai", r.URL.Path
	if rest, ok := strings.CutPrefix(livePath, "/openai"); ok && strings.HasPrefix(rest, "/v1/live/sessions") {
		upstream, livePath = "azure", rest
	}
	path := strings.TrimPrefix(livePath, "/v1/live/sessions")
	switch {
	case livePath == "/v1/audio/voices" && r.Method == http.MethodPost:
		var input struct {
			Name   string `json:"name"`
			Prompt string `json:"prompt"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid voice")
			return
		}
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("voice_stream_%s_%d", f.run, f.nextID)
		f.voices[id] = r.Header.Get("Authorization")
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "audio.voice", "id": id, "name": input.Name, "prompt": input.Prompt, "type": "prompt"})
	case strings.HasPrefix(livePath, "/v1/audio/voices/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(livePath, "/v1/audio/voices/")
		f.mu.Lock()
		auth, exists := f.voices[id]
		if exists && auth == r.Header.Get("Authorization") {
			delete(f.voices, id)
		}
		f.mu.Unlock()
		if !exists || auth != r.Header.Get("Authorization") {
			writeOpenAIError(w, http.StatusNotFound, "voice_not_found", "unknown voice")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "deleted": true})
	case livePath == "/v1/live/connections" && r.Method == http.MethodPost:
		f.serveWebRTCCreate(w, r, upstream)
	case strings.HasPrefix(livePath, "/v1/live/connections/") && r.Method == http.MethodPost:
		id := strings.TrimPrefix(livePath, "/v1/live/connections/")
		f.mu.Lock()
		answer := f.ticketAnswers[id]
		f.mu.Unlock()
		if answer == "" {
			writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown ticket")
			return
		}
		// A used ticket refresh returns a replacement and honors the new offer.
		if source := f.lookup(strings.TrimPrefix(id, "ticket_")); source != nil {
			source.mu.Lock()
			used := source.closed || len(source.conns) > 0
			source.mu.Unlock()
			if used {
				f.serveWebRTCCreate(w, r, upstream)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "expires_at": time.Now().Add(time.Minute).Unix(), "transport": map[string]any{"type": "webrtc", "sdp": answer}})
	case strings.HasSuffix(path, "/fork"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/fork")
		source := f.lookup(id)
		if source == nil || !source.store || source.upstream != upstream {
			writeOpenAIError(w, http.StatusNotFound, "session_not_found", "no stored session "+id)
			return
		}
		if r.Method == http.MethodGet {
			f.servePrimary(w, r, upstream, source)
		} else if r.Method == http.MethodPost {
			f.serveWebRTCCreate(w, r, upstream, source)
		} else {
			writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request", "invalid fork method")
		}
	case path == "" && r.Method == http.MethodGet:
		f.servePrimary(w, r, upstream)
	case path == "" && r.Method == http.MethodPost:
		f.serveWebRTCCreate(w, r, upstream)
	case strings.HasSuffix(path, "/attach") && r.Method == http.MethodGet:
		f.serveAttach(w, r, upstream, strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/attach"))
	case strings.HasSuffix(path, "/content") && r.Method == http.MethodGet:
		f.serveContent(w, r, strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/content"))
	case r.URL.Path == "/v1/responses" && r.Method == http.MethodPost:
		f.serveResponses(w, r)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown live route "+r.URL.Path)
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": code, "message": message}})
}

// upstreamAuth is the credential a connection presented: Azure's api-key header, else Authorization.
func upstreamAuth(r *http.Request) string {
	if key := r.Header.Get("api-key"); key != "" {
		return "api-key " + key
	}
	return r.Header.Get("Authorization")
}

// newSession registers a session from a session object and hands it to the test waiting on its marker.
func (f *fakeOpenAI) newSession(transport, upstream, auth string, session gjson.Result) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	s := &fakeSession{
		fake:         f,
		id:           fmt.Sprintf("live_fake_%s_%d", f.run, f.nextID),
		transport:    transport,
		upstream:     upstream,
		marker:       session.Get("instructions").Str,
		model:        session.Get("model").Str,
		backend:      session.Get("delegation.responses.model").Str,
		client:       session.Get("delegation.type").Str == "client",
		store:        session.Get("store").Bool(),
		clientConfig: json.RawMessage(session.Get("client").Raw),
		startInput:   json.RawMessage(session.Get("input").Raw),
		auth:         auth,
		createdAt:    time.Now(),
		videoPackets: make(chan *rtp.Packet, 1),
	}
	f.sessions[s.id] = s
	if ch, ok := f.waiters[s.marker]; ok {
		ch <- s
		delete(f.waiters, s.marker)
	}
	return s
}

// WaitSession returns the session whose session.start carried marker.
func (f *fakeOpenAI) WaitSession(t *testing.T, marker string) *fakeSession {
	t.Helper()
	f.mu.Lock()
	for _, s := range f.sessions {
		if s.marker == marker {
			f.mu.Unlock()
			return s
		}
	}
	ch := make(chan *fakeSession, 1)
	f.waiters[marker] = ch
	f.mu.Unlock()
	select {
	case s := <-ch:
		return s
	case <-time.After(frameTimeout):
		t.Fatalf("no session reached the fake upstream for %q", marker)
		return nil
	}
}

// SessionCount is how many sessions the fake has seen carrying marker.
func (f *fakeOpenAI) SessionCount(marker string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.sessions {
		if s.marker == marker {
			n++
		}
	}
	return n
}

func (f *fakeOpenAI) lookup(id string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[id]
}

// servePrimary is the WebSocket a session lives on: session.start first, then the conversation.
func (f *fakeOpenAI) servePrimary(w http.ResponseWriter, r *http.Request, upstream string, source ...*fakeSession) {
	if status := int(f.refuseStatus.Load()); status != 0 {
		writeOpenAIError(w, status, "server_error", "the provider refused the session")
		return
	}
	auth := upstreamAuth(r)
	conn, err := f.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(frameTimeout))
	_, first, err := conn.ReadMessage()
	if err != nil || gjson.GetBytes(first, "type").Str != "session.start" {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	if strings.HasSuffix(gjson.GetBytes(first, "session.instructions").Str, startupErrorMarker) {
		// A session the provider cannot start gets an error instead of session.started, then a hang-up.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"unsupported_feature","message":"`+startupErrorMessage+`","param":"session.store"}}`))
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		_ = conn.Close()
		return
	}
	session := gjson.GetBytes(first, "session")
	if len(source) > 0 {
		if session.Get("model").Exists() {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"code":"invalid_request","message":"fork model must be inherited"}}`))
			_ = conn.Close()
			return
		}
		session = fakeForkSession(source[0], session)
	}
	s := f.newSession("websocket", upstream, auth, session)
	s.recordFrame(first)
	c := &wsFakeConn{conn: conn}
	s.addConn(c)
	_ = c.send(s.startedFrame())
	s.readLoop(conn, c)
}

// SetRefuse makes the fake refuse every primary dial and WebRTC create with status until it is
// called with 0. It is process-wide, so only a test that does not run in parallel may use it.
func (f *fakeOpenAI) SetRefuse(status int) { f.refuseStatus.Store(int32(status)) }

// serveAttach is a sideband: only a WebRTC (or SIP) primary accepts one, as OpenAI does.
func (f *fakeOpenAI) serveAttach(w http.ResponseWriter, r *http.Request, upstream, id string) {
	s := f.lookup(id)
	// A session is only reachable on the upstream that created it.
	if s == nil || s.upstream != upstream || s.transport == "websocket" {
		writeOpenAIError(w, http.StatusNotFound, "session_not_found", "no attachable session "+id)
		return
	}
	conn, err := f.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsFakeConn{conn: conn, auth: upstreamAuth(r)}
	s.addConn(c)
	_ = c.send(s.startedFrame())
	s.readLoop(conn, c)
}

const invalidWebRTCAnswerMarker = " [invalid-webrtc-answer]"

// A session.start whose instructions end with startupErrorMarker is refused with startupErrorMessage.
const (
	startupErrorMarker  = " [startup-error]"
	startupErrorMessage = "Stored Live sessions are not available yet."
)

// Use deliberately unusual JSON formatting and an unknown field to detect normalization.
// 中文：刻意保留空白和未知字段，用于检测网关是否改写了错误。
const rawWebRTCRefusal = "{ \"error\": {\"type\": \"invalid_request_error\", \"code\": \"server_error\", \"message\": \"the provider refused the session\", \"future\": {\"retry\":true}} }\n"

// serveWebRTCCreate answers Bifrost's SDP offer with a pion peer and waits for its data channel.
func (f *fakeOpenAI) serveWebRTCCreate(w http.ResponseWriter, r *http.Request, upstream string, source ...*fakeSession) {
	if status := int(f.refuseStatus.Load()); status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req_live_refusal")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(rawWebRTCRefusal))
		return
	}
	var body struct {
		Session   json.RawMessage `json:"session"`
		Transport struct {
			Type string `json:"type"`
			SDP  string `json:"sdp"`
		} `json:"transport"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Transport.Type != "webrtc" || body.Transport.SDP == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "transport.sdp is required")
		return
	}
	// Azure's session config is strict and has no client field, whatever its value.
	if upstream == "azure" && gjson.GetBytes(body.Session, "client").Exists() {
		writeOpenAIError(w, http.StatusBadRequest, "unknown_parameter", "Unknown parameter: 'session.client'.")
		return
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	session := gjson.ParseBytes(body.Session)
	if len(source) > 0 {
		if session.Get("model").Exists() {
			_ = pc.Close()
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "fork model must be inherited")
			return
		}
		session = fakeForkSession(source[0], session)
	}
	s := f.newSession("webrtc", upstream, upstreamAuth(r), session)
	s.recordFrame([]byte(`{"type":"session.start","session":` + string(body.Session) + `}`))
	// A provider can create a billable session before its answer fails relay setup.
	if strings.HasSuffix(s.marker, invalidWebRTCAnswerMarker) {
		_ = pc.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"session":   map[string]any{"id": s.id, "model": s.model},
			"transport": map[string]any{"type": "webrtc", "sdp": "invalid SDP answer"},
		})
		return
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			if track.Kind() == webrtc.RTPCodecTypeVideo {
				select {
				case s.videoPackets <- packet:
				default:
				}
			}
		}
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		c := &dcFakeConn{dc: dc, pc: pc, serverEvents: gjson.GetBytes(body.Session, "client.data_channel.allowed_server_events")}
		dc.OnOpen(func() {
			s.addConn(c)
			_ = c.send(s.startedFrame())
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { s.handleInbound(msg.Data) })
		dc.OnClose(func() { s.removeConn(c) })
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: body.Transport.SDP}); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_sdp", err.Error())
		return
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	<-gathered
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if strings.HasPrefix(r.URL.Path, "/v1/live/connections") {
		id := "ticket_" + s.id
		f.mu.Lock()
		f.ticketAnswers[id] = pc.LocalDescription().SDP
		beforeAnswer := f.beforeTicketAnswer
		f.mu.Unlock()
		if beforeAnswer != nil {
			beforeAnswer(s, pc)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "expires_at": time.Now().Add(time.Minute).Unix(), "transport": map[string]any{"type": "webrtc", "sdp": pc.LocalDescription().SDP}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"session":   map[string]any{"id": s.id, "model": s.model},
		"transport": map[string]any{"type": "webrtc", "sdp": pc.LocalDescription().SDP},
	})
}

// serveResponses is the ordinary Responses API, for an app that runs the backend itself under
// client delegation: it answers any request with one message and fixed usage.
func (f *fakeOpenAI) serveResponses(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	f.mu.Lock()
	f.responsesCalls++
	n := f.responsesCalls
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": fmt.Sprintf("resp_client_%d", n), "object": "response", "model": body.Model, "status": "completed",
		"output": []any{map[string]any{"id": "msg_client", "type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": clientBackendAnswer, "annotations": []any{}}}}},
		"usage": map[string]any{"input_tokens": clientBackendInput, "output_tokens": clientBackendOutput, "total_tokens": clientBackendInput + clientBackendOutput},
	})
}

// What the fake backend says and bills when the app calls it.
const (
	clientBackendAnswer = "It is sunny in Paris."
	clientBackendInput  = 200
	clientBackendOutput = 20
)

// serveContent serves a stored session's recording: a one-second silent WAV.
func (f *fakeOpenAI) serveContent(w http.ResponseWriter, r *http.Request, id string) {
	s := f.lookup(id)
	if s == nil || !s.store {
		writeOpenAIError(w, http.StatusNotFound, "session_not_found", "no recording for session "+id)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	s.mu.Lock()
	size, pace := s.recordingBytes, s.recordingPace
	s.mu.Unlock()
	if size == 0 {
		_, _ = w.Write(fakeRecording())
		return
	}
	// A long call's recording: the header, then silence in paced chunks so a gateway that waits
	// for the whole body is told apart from one that relays it as it arrives.
	w.Header().Set("Content-Length", strconv.Itoa(size))
	flusher, _ := w.(http.Flusher)
	header := fakeRecording()[:44]
	binary.LittleEndian.PutUint32(header[4:], uint32(size-8))
	binary.LittleEndian.PutUint32(header[40:], uint32(size-44))
	if _, err := w.Write(header); err != nil {
		return
	}
	chunk := make([]byte, 1<<20)
	for written := len(header); written < size; {
		n := min(len(chunk), size-written)
		if _, err := w.Write(chunk[:n]); err != nil {
			return
		}
		written += n
		if flusher != nil {
			flusher.Flush()
		}
		s.mu.Lock()
		s.recordingSent = written
		s.mu.Unlock()
		time.Sleep(pace)
	}
}

// RecordingSent is how much of a large recording the provider has written so far.
func (s *fakeSession) RecordingSent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordingSent
}

// SetRecording makes the session's recording size bytes long, written in paced 1 MiB chunks.
func (s *fakeSession) SetRecording(size int, pace time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordingBytes, s.recordingPace = size, pace
}

// fakeRecording is one second of 24 kHz mono silence as a WAV file.
func fakeRecording() []byte {
	const samples = 24000
	buf := make([]byte, 44+samples*2)
	copy(buf[0:], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:], uint32(36+samples*2))
	copy(buf[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(buf[16:], 16)
	binary.LittleEndian.PutUint16(buf[20:], 1)
	binary.LittleEndian.PutUint16(buf[22:], 1)
	binary.LittleEndian.PutUint32(buf[24:], 24000)
	binary.LittleEndian.PutUint32(buf[28:], 24000*2)
	binary.LittleEndian.PutUint16(buf[32:], 2)
	binary.LittleEndian.PutUint16(buf[34:], 16)
	copy(buf[36:], "data")
	binary.LittleEndian.PutUint32(buf[40:], uint32(samples*2))
	return buf
}

// ---- session behaviour ----

func (s *fakeSession) ID() string         { return s.id }
func (s *fakeSession) Auth() string       { return s.auth }
func (s *fakeSession) Transport() string  { return s.transport }
func (s *fakeSession) Upstream() string   { return s.upstream }
func (s *fakeSession) StartModel() string { return s.model }
func (s *fakeSession) StartBackend() string {
	return s.backend
}

func (s *fakeSession) addConn(c fakeConn) {
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
}

func (s *fakeSession) removeConn(c fakeConn) {
	s.mu.Lock()
	for i, existing := range s.conns {
		if existing == c {
			s.conns = append(s.conns[:i], s.conns[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

func (s *fakeSession) startedFrame() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionFrameLocked("session.started")
}

func (s *fakeSession) sessionFrameLocked(typ string) []byte {
	frame, _ := json.Marshal(map[string]any{"type": typ, "event_id": fmt.Sprintf("evt_%d", time.Now().UnixNano()), "session": s.sessionObjectLocked()})
	return frame
}

// sessionObjectLocked is the resolved session as OpenAI echoes it on started, updated and closed.
func (s *fakeSession) sessionObjectLocked() map[string]any {
	session := map[string]any{"id": s.id, "model": s.model, "expires_at": s.createdAt.Add(time.Hour).Unix(), "instructions": s.marker, "store": s.store}
	if len(s.startInput) > 0 {
		session["input"] = s.startInput
	}
	if len(s.clientConfig) > 0 {
		session["client"] = s.clientConfig
	}
	if s.client {
		session["delegation"] = map[string]any{"type": "client"}
	} else if s.backend != "" {
		session["delegation"] = map[string]any{"type": "responses", "responses": map[string]any{"model": s.backend}}
	}
	return session
}

func (s *fakeSession) readLoop(conn *websocket.Conn, c fakeConn) {
	defer s.removeConn(c)
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return
		}
		s.handleInbound(frame)
	}
}

func (s *fakeSession) recordFrame(frame []byte) {
	s.mu.Lock()
	s.frames = append(s.frames, gjson.ParseBytes(append([]byte(nil), frame...)))
	s.mu.Unlock()
}

// handleInbound answers the client events that need an answer and records every one.
func (s *fakeSession) handleInbound(frame []byte) {
	s.recordFrame(frame)
	switch gjson.GetBytes(frame, "type").Str {
	case "session.update":
		s.mu.Lock()
		if model := gjson.GetBytes(frame, "session.delegation.responses.model").Str; model != "" {
			s.backend = model
		}
		if instructions := gjson.GetBytes(frame, "session.instructions").Str; instructions != "" {
			s.marker = instructions
		}
		updated := s.sessionFrameLocked("session.updated")
		s.mu.Unlock()
		s.broadcast(updated)
	case "session.commentary.append":
		s.broadcast([]byte(`{"type":"session.commentary.appended","event_id":"evt_commentary","client_event_id":"` + gjson.GetBytes(frame, "event_id").Str + `"}`))
	case "session.instructions.append":
		s.broadcast([]byte(`{"type":"session.instructions.appended","event_id":"evt_appended","client_event_id":"` + gjson.GetBytes(frame, "event_id").Str + `"}`))
	case "session.thinking.append":
		s.broadcast([]byte(`{"type":"session.thinking.appended","event_id":"evt_thinking","client_event_id":"` + gjson.GetBytes(frame, "event_id").Str + `"}`))
	case "session.close":
		s.mu.Lock()
		seconds := s.seconds
		s.mu.Unlock()
		s.Close("close_requested", seconds)
	}
}

func (s *fakeSession) broadcast(frame []byte) {
	s.mu.Lock()
	conns := append([]fakeConn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.send(frame)
	}
}

// Emit sends one server event on every connection of the session.
func (s *fakeSession) Emit(frame string) { s.broadcast([]byte(frame)) }

// EmitUsage reports the session's cumulative voice seconds, as session.usage.updated does.
func (s *fakeSession) EmitUsage(seconds float64) {
	s.mu.Lock()
	s.seconds = seconds
	s.mu.Unlock()
	s.Emit(fmt.Sprintf(`{"type":"session.usage.updated","usage":{"seconds":%g,"context_window":0.01}}`, seconds))
}

// Close ends the session the way OpenAI does: session.closed with the final usage, then the
// connections close.
func (s *fakeSession) Close(reason string, seconds float64) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.seconds = seconds
	conns := append([]fakeConn(nil), s.conns...)
	session := s.sessionObjectLocked()
	s.mu.Unlock()
	// session.closed carries the final session snapshot with the usage, as OpenAI's does.
	frame, _ := json.Marshal(map[string]any{"type": "session.closed", "event_id": fmt.Sprintf("evt_%d", time.Now().UnixNano()), "reason": reason, "session": session, "usage": map[string]any{"seconds": seconds}})
	for _, c := range conns {
		_ = c.send(frame)
	}
	// SendText only queues SCTP data. Closing the peer after a fixed sleep can
	// discard usage and session.closed on a slow runner, turning an orderly close
	// into an upstream outage. Wait for acknowledgments, bounded for a lost peer.
	deadline := time.Now().Add(frameTimeout)
	for _, c := range conns {
		for c.bufferedAmount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, c := range conns {
		c.close()
	}
}

// Drop cuts every connection without session.closed, as an upstream outage would.
func (s *fakeSession) Drop() {
	s.mu.Lock()
	s.closed = true
	conns := append([]fakeConn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// HangUp ends every connection with a normal close and no session.closed, as OpenAI's hangup
// endpoint does to a WebRTC session.
func (s *fakeSession) HangUp() {
	s.mu.Lock()
	s.closed = true
	conns := append([]fakeConn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		c.hangUp()
	}
}

// Inbound returns every frame of a type Bifrost sent the session so far.
func (s *fakeSession) Inbound(typ string) []gjson.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []gjson.Result
	for _, frame := range s.frames {
		if frame.Get("type").Str == typ {
			out = append(out, frame)
		}
	}
	return out
}

// WaitInbound waits until Bifrost has sent at least n frames of a type and returns the n-th.
func (s *fakeSession) WaitInbound(t *testing.T, typ string, n int) gjson.Result {
	t.Helper()
	deadline := time.Now().Add(frameTimeout)
	for {
		frames := s.Inbound(typ)
		if len(frames) >= n {
			return frames[n-1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake upstream: frame %d of type %s never arrived (saw %d)", n, typ, len(frames))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// SidebandAuths lists the Authorization header of every attached WebSocket sideband, in order.
func (s *fakeSession) SidebandAuths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var auths []string
	for _, c := range s.conns {
		if ws, ok := c.(*wsFakeConn); ok && ws.auth != "" {
			auths = append(auths, ws.auth)
		}
	}
	return auths
}

// Connections is how many connections the session has right now.
func (s *fakeSession) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// WaitConnections waits until the session has n connections.
func (s *fakeSession) WaitConnections(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(frameTimeout)
	for s.Connections() != n {
		if time.Now().After(deadline) {
			t.Fatalf("fake upstream: session %s has %d connections, want %d", s.id, s.Connections(), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- delegation scripts ----

// delegation is one backend Responses call the fake plays for the session.
type delegation struct {
	ID         string   // delegation id; reuse it for a function call's continuation
	ResponseID string   // response id; each response of a delegation has its own
	Model      string   // backend model the response names
	Items      []string // raw output items, in order (JSON objects)
	Input      int
	Output     int
	Reasoning  int
	Cached     int
	Created    bool // send session.delegation.created first
}

// item builders, in OpenAI's wire shapes.
func reasoningItem(id string) string {
	return fmt.Sprintf(`{"id":%q,"type":"reasoning","summary":[],"encrypted_content":"opaque"}`, id)
}

func webSearchItem(id, query string) string {
	return fmt.Sprintf(`{"id":%q,"type":"web_search_call","status":"completed","action":{"type":"search","query":%q}}`, id, query)
}

func functionCallItem(id, callID, name, arguments string) string {
	args, _ := json.Marshal(arguments)
	return fmt.Sprintf(`{"id":%q,"type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":%s}`, id, callID, name, args)
}

func messageItem(id, text string) string {
	quoted, _ := json.Marshal(text)
	return fmt.Sprintf(`{"id":%q,"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":%s,"annotations":[]}]}`, id, quoted)
}

// Play emits a delegation: created, each finished item, then the terminal event with usage and
// an empty output, exactly as the live socket delivers them.
func (s *fakeSession) Play(d delegation) {
	if d.Created {
		s.Emit(fmt.Sprintf(`{"type":"session.delegation.created","delegation":{"id":%q,"target":"responses","response_id":%q}}`, d.ID, d.ResponseID))
	}
	for i, item := range d.Items {
		s.Emit(fmt.Sprintf(`{"type":"response.event","delegation_id":%q,"event":{"type":"response.output_item.done","output_index":%d,"item":%s}}`, d.ID, i, item))
	}
	s.Emit(fmt.Sprintf(`{"type":"response.event","delegation_id":%q,"event":{"type":"response.completed","response":{"id":%q,"object":"response","model":%q,"status":"completed","output":[],"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d},"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":%d},"total_tokens":%d}}}}`,
		d.ID, d.ResponseID, d.Model, d.Input, d.Cached, d.Output, d.Reasoning, d.Input+d.Output))
}

// DelegateToClient hands the app a task, as OpenAI does under client delegation: metadata only.
func (s *fakeSession) DelegateToClient(id string) {
	s.Emit(fmt.Sprintf(`{"type":"session.delegation.created","delegation":{"id":%q,"target":"client"}}`, id))
}

// IsClientDelegation reports whether the session started under client delegation.
func (s *fakeSession) IsClientDelegation() bool { return s.client }

// Transcript emits one transcript fragment on the session timeline.
func (s *fakeSession) Transcript(role, delta string, startMs, endMs int) {
	typ := "session.input_transcript.delta"
	if role == "assistant" {
		typ = "session.output_transcript.delta"
	}
	quoted, _ := json.Marshal(delta)
	s.Emit(fmt.Sprintf(`{"type":%q,"delta":%s,"start_ms":%d,"end_ms":%d}`, typ, quoted, startMs, endMs))
}

// fakeForkSession inherits the source config while honoring the documented override fields.
func fakeForkSession(source *fakeSession, overrides gjson.Result) gjson.Result {
	source.mu.Lock()
	config := source.sessionObjectLocked()
	source.mu.Unlock()
	delete(config, "client")
	for _, name := range []string{"store", "delegation", "client", "audio"} {
		if field := overrides.Get(name); field.Exists() {
			config[name] = json.RawMessage(field.Raw)
		}
	}
	raw, _ := json.Marshal(config)
	return gjson.ParseBytes(raw)
}
