package gnani

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	timbreSegmentChars    = 2048
	timbreMaxSegments     = 32
	timbreMaxAudioBytes   = 2 << 20                          // maximum base64 characters in one audio event
	timbreMaxMessageBytes = timbreMaxAudioBytes + (16 << 10) // includes the JSON envelope
)

var _ schemas.SpeechSessionProvider = (*GnaniProvider)(nil)

type timbreCommand struct {
	kind  schemas.SpeechSessionEventType
	text  string
	reply chan error
}

type timbreIncoming struct {
	generation uint64
	frame      []byte
	err        error
}

type timbreSegment struct {
	id   int
	text string
}

// The worker owns segment state and client events. One upstream write can run at a time.
// Cancelling a segment retires its connection because Timbre has no cancel frame.
type timbreSession struct {
	ctx        context.Context
	cancel     context.CancelFunc
	commands   chan timbreCommand
	events     chan *schemas.BifrostSpeechSessionEvent
	done       chan struct{}
	failure    atomic.Pointer[schemas.BifrostError]
	submitted  atomic.Int64
	format     string
	sampleRate int
}

func (provider *GnaniProvider) OpenSpeechSession(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostSpeechRequest, dial schemas.SpeechSessionDialer) (schemas.SpeechSession, *schemas.BifrostError) {
	options, err := timbreOptions(req)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	url := "ws" + strings.TrimPrefix(provider.networkConfig.BaseURL, "http") + "/api/v1/tts"
	headers := make(map[string]string, len(provider.networkConfig.ExtraHeaders)+1)
	for name, v := range provider.networkConfig.ExtraHeaders {
		headers[strings.ToLower(name)] = v.GetValue()
	}
	headers["x-api-key-id"] = key.Value.GetValue()
	sessionCtx, cancel := schemas.NewBifrostContextWithCancel(ctx)
	connect := func(ctx *schemas.BifrostContext) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		return dial(ctx, url, headers)
	}
	conn, bErr := connect(sessionCtx)
	if bErr != nil {
		cancel()
		return nil, bErr
	}
	format, rate := options.AudioConfig.Container, 0
	switch format {
	case "raw":
		format, rate = "pcm", options.AudioConfig.SampleRate
		if rate == 0 {
			rate = 48000
		}
	case "mulaw", "alaw":
		rate = 8000
	case "ogg":
		format = "opus"
	}
	s := &timbreSession{ctx: sessionCtx, cancel: cancel, commands: make(chan timbreCommand), events: make(chan *schemas.BifrostSpeechSessionEvent), done: make(chan struct{}), format: format, sampleRate: rate}
	providerUtils.SetStreamIdleTimeoutIfEmpty(sessionCtx, provider.networkConfig.StreamIdleTimeoutInSeconds)
	go s.run(*options, conn, connect, providerUtils.GetStreamIdleTimeout(sessionCtx))
	return s, nil
}

func (s *timbreSession) SubmittedCharacters() int                          { return int(s.submitted.Load()) }
func (s *timbreSession) AudioFormat() (string, int)                        { return s.format, s.sampleRate }
func (s *timbreSession) Events() <-chan *schemas.BifrostSpeechSessionEvent { return s.events }
func (s *timbreSession) Err() *schemas.BifrostError                        { return s.failure.Load() }
func (s *timbreSession) Close() error                                      { s.cancel(); <-s.done; return nil }
func (s *timbreSession) SendText(text string) error {
	return s.command(schemas.SpeechSessionEventText, text)
}
func (s *timbreSession) Flush() error  { return s.command(schemas.SpeechSessionEventFlush, "") }
func (s *timbreSession) End() error    { return s.command(schemas.SpeechSessionEventEnd, "") }
func (s *timbreSession) Cancel() error { return s.command(schemas.SpeechSessionEventCancel, "") }

func (s *timbreSession) command(kind schemas.SpeechSessionEventType, text string) error {
	cmd := timbreCommand{kind: kind, text: text, reply: make(chan error, 1)}
	select {
	case s.commands <- cmd:
		return <-cmd.reply
	case <-s.done:
		return errors.New("speech session has ended")
	}
}

type timbrePlayback struct {
	options     timbreRequest
	conn        schemas.RealtimeUpstream
	generation  uint64
	nextID      int
	text        []rune
	queue       []timbreSegment
	active      int
	started     bool
	firstChunk  bool
	awaitingAck bool
	lastChunk   int
	ending      bool
	event       *schemas.BifrostSpeechSessionEvent // stop reading from upstream until the client takes this event
}

// addText seals a full segment at the upstream Unicode character limit. One segment maps to one
// request and one independent encoded audio stream, including its container header.
func (p *timbrePlayback) addText(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("speech text must be valid UTF-8")
	}
	count := utf8.RuneCountInString(text)
	if count > timbreSegmentChars*(timbreMaxSegments-len(p.queue))-len(p.text) {
		return errors.New("too much pending speech text")
	}
	for _, r := range text {
		p.text = append(p.text, r)
		if len(p.text) == timbreSegmentChars {
			p.flush()
		}
	}
	return nil
}
func (p *timbrePlayback) flush() {
	if len(p.text) == 0 {
		return
	}
	text := string(p.text)
	p.text = p.text[:0]
	if strings.TrimSpace(text) == "" {
		return
	}
	p.queue = append(p.queue, timbreSegment{p.nextID, text})
	p.nextID++
}
func (p *timbrePlayback) start(submitted *atomic.Int64) (<-chan error, error) {
	segment := p.queue[0]
	request := p.options
	request.Text = segment.text
	data, err := providerUtils.MarshalProviderRequest(request)
	if err != nil {
		return nil, err
	}
	p.queue[0] = timbreSegment{}
	p.queue = p.queue[1:]
	p.active, p.started = segment.id, false
	conn := p.conn
	done := make(chan error, 1)
	go func() {
		err := conn.WriteMessage(1, data)
		if err == nil {
			submitted.Add(int64(utf8.RuneCountInString(segment.text)))
		}
		done <- err
	}()
	return done, nil
}

// Timbre supplies standard padded base64. Like encoding/base64, ignore CR and LF.
// The client receives the encoded payload, so validating its alphabet, padding
// and four-character groups avoids allocating a decoded copy of every audio frame.
func validTimbreBase64(audio string) bool {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/\r\n"
	payload := strings.TrimRight(audio, "=\r\n")
	if strings.TrimLeft(payload, alphabet) != "" {
		return false
	}
	padding := strings.Count(audio[len(payload):], "=")
	length := len(audio) - strings.Count(audio, "\r") - strings.Count(audio, "\n")
	return length > 0 && padding <= 2 && length%4 == 0
}

func (p *timbrePlayback) receive(frame []byte) error {
	if len(frame) > timbreMaxMessageBytes {
		return errors.New("audio frame exceeds the Timbre session size limit")
	}
	var msg struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Data    struct {
			Index *int   `json:"chunk_index"`
			Audio string `json:"audio"`
			Final bool   `json:"is_final"`
		} `json:"data"`
	}
	if err := schemas.Unmarshal(frame, &msg); err != nil {
		return fmt.Errorf("invalid Timbre WebSocket frame: %w", err)
	}
	if msg.Type == "error" {
		return fmt.Errorf("speech synthesis failed: %s", msg.Message)
	}
	// The service can follow a numbered final audio frame with an unnumbered
	// completion acknowledgement. It still belongs to the preceding segment.
	if msg.Type == "complete" && p.awaitingAck && msg.Data.Index == nil && msg.Data.Audio == "" && !msg.Data.Final {
		p.awaitingAck = false
		return nil
	}
	if p.active == 0 {
		return errors.New("unexpected Timbre frame without an active synthesis request")
	}
	switch msg.Type {
	case "start":
		if p.started {
			return errors.New("duplicate Timbre start frame")
		}
		p.started = true
		p.awaitingAck = false
		p.firstChunk = true
	case "audio", "complete":
		idx := msg.Data.Index
		if !p.started {
			return fmt.Errorf("received Timbre %s before its start frame", msg.Type)
		}
		if idx == nil || *idx < 0 {
			return fmt.Errorf("missing or invalid index on Timbre %s", msg.Type)
		}
		// Timbre can continue the connection's chunk numbering into the next request.
		// A new request may also restart at zero or one.
		fresh := p.firstChunk && (*idx == 0 || *idx == 1 || (p.lastChunk >= 0 && *idx == p.lastChunk))
		if !fresh && *idx != p.lastChunk+1 {
			return fmt.Errorf("unexpected Timbre %s index %d after %d", msg.Type, *idx, p.lastChunk)
		}
		p.lastChunk = *idx
		if msg.Type == "complete" {
			if p.firstChunk || !msg.Data.Final || msg.Data.Audio != "" {
				return errors.New("invalid Timbre completion frame")
			}
			p.event = &schemas.BifrostSpeechSessionEvent{Type: schemas.SpeechSessionEventSegmentDone, Segment: p.active}
			p.active = 0
			p.awaitingAck = true
			return nil
		}
		if msg.Data.Final || msg.Data.Audio == "" || len(msg.Data.Audio) > timbreMaxAudioBytes {
			return errors.New("invalid Timbre audio chunk")
		}
		if !validTimbreBase64(msg.Data.Audio) {
			return errors.New("invalid Timbre base64 audio")
		}
		p.firstChunk = false
		p.event = &schemas.BifrostSpeechSessionEvent{Type: schemas.SpeechSessionEventAudioDelta, Segment: p.active, Audio: msg.Data.Audio}
	default:
		return fmt.Errorf("unknown Timbre frame type %q", msg.Type)
	}
	return nil
}

type timbreDialResult struct {
	conn schemas.RealtimeUpstream
	err  *schemas.BifrostError
}

func (s *timbreSession) run(options timbreRequest, first schemas.RealtimeUpstream, connect func(*schemas.BifrostContext) (schemas.RealtimeUpstream, *schemas.BifrostError), idleTimeout time.Duration) {
	p := timbrePlayback{options: options, nextID: 1}
	incoming := make(chan timbreIncoming)
	var readers sync.WaitGroup
	var stopReader context.CancelFunc
	// Keep one dial in flight until it returns, even if a cancel retires it.
	var connecting <-chan timbreDialResult
	var stopDial context.CancelFunc
	var writing <-chan error
	var pendingCancels []*schemas.BifrostSpeechSessionEvent
	attach := func(c schemas.RealtimeUpstream) {
		if socket, ok := c.(interface{ SetReadLimit(int64) }); ok {
			socket.SetReadLimit(timbreMaxMessageBytes)
		}
		p.conn = c
		p.lastChunk = -1
		p.awaitingAck = false
		p.generation++
		gen := p.generation
		readCtx, cancel := context.WithCancel(s.ctx)
		stopReader = cancel
		readers.Go(func() {
			for {
				_, data, err := c.ReadMessage()
				select {
				case incoming <- timbreIncoming{gen, data, err}:
				case <-readCtx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		})
	}
	detach := func() {
		if stopDial != nil {
			stopDial()
			stopDial = nil
		}
		if p.conn != nil {
			stopReader()
			_ = p.conn.Close()
			if writing != nil {
				<-writing //nolint:errcheck // Wait for the meter update and discard the retired connection's write error.
				writing = nil
			}
			p.conn = nil
			p.generation++
		}
	}
	// Only count time spent waiting for an active synthesis. Commands do not reset the
	// timer, and a queued client event pauses it until the consumer accepts the event.
	timer := time.NewTimer(idleTimeout)
	var idle <-chan time.Time
	stopIdle := func() {
		timer.Stop()
		idle = nil
	}
	stopIdle()
	defer timer.Stop()
	attach(first)
	defer func() { s.cancel(); detach(); readers.Wait(); close(s.events); close(s.done) }()
	for {
		if len(p.queue) > 0 && p.conn == nil && connecting == nil && p.event == nil {
			dialCtx, cancel := schemas.NewBifrostContextWithCancel(s.ctx)
			stopDial = cancel
			result := make(chan timbreDialResult)
			connecting = result
			go func() {
				conn, err := connect(dialCtx)
				select {
				case result <- timbreDialResult{conn, err}:
				case <-s.ctx.Done():
					if conn != nil {
						_ = conn.Close()
					}
				}
			}()
		}
		if p.conn != nil && p.active == 0 && p.event == nil && len(p.queue) > 0 {
			var err error
			writing, err = p.start(&s.submitted)
			if err != nil {
				s.failure.Store(providerUtils.NewBifrostOperationError("encode Timbre synthesis request", err))
				return
			}
		}
		if p.ending && p.active == 0 && len(p.queue) == 0 && p.event == nil {
			p.event = &schemas.BifrostSpeechSessionEvent{Type: schemas.SpeechSessionEventAudioDone, Usage: &schemas.SpeechUsage{InputChars: s.SubmittedCharacters()}}
		}
		if p.active != 0 && p.event == nil && idle == nil {
			timer.Reset(idleTimeout)
			idle = timer.C
		}
		var output chan *schemas.BifrostSpeechSessionEvent
		reads := incoming
		if p.event != nil {
			output = s.events
		}
		if p.event != nil || writing != nil {
			reads = nil
		}
		select {
		case <-s.ctx.Done():
			return
		case <-idle:
			if s.ctx.Err() == nil {
				s.failure.Store(providerUtils.NewBifrostTimeoutError("Timbre speech synthesis timed out", providerUtils.ErrStreamIdleTimeout))
			}
			return
		case dial := <-connecting:
			connecting = nil
			if stopDial == nil {
				// Dispose of a late connection from the cancelled attempt before redialing.
				if dial.conn != nil {
					_ = dial.conn.Close()
				}
				continue
			}
			if dial.err != nil {
				if s.ctx.Err() == nil {
					s.failure.Store(dial.err)
				}
				return
			}
			attach(dial.conn)
		case err := <-writing:
			stopIdle()
			writing = nil
			if err != nil {
				if s.ctx.Err() == nil {
					s.failure.Store(providerUtils.NewBifrostUpstreamConnectionError("could not send the Timbre synthesis request", err))
				}
				return
			}
		case output <- p.event:
			if p.event.Type == schemas.SpeechSessionEventAudioDone {
				return
			}
			p.event = nil
			if len(pendingCancels) > 0 {
				p.event, pendingCancels = pendingCancels[0], pendingCancels[1:]
			}
		case msg := <-reads:
			if msg.generation != p.generation {
				continue
			}
			stopIdle()
			if msg.err != nil {
				if s.ctx.Err() == nil {
					s.failure.Store(providerUtils.NewBifrostUpstreamConnectionError("Timbre speech WebSocket closed", msg.err))
				}
				return
			}
			if err := p.receive(msg.frame); err != nil {
				s.failure.Store(providerUtils.NewBifrostOperationError(err.Error(), err))
				return
			}
		case cmd := <-s.commands:
			var err error
			switch {
			case cmd.kind == schemas.SpeechSessionEventCancel && len(pendingCancels) >= timbreMaxSegments-1:
				// Count the event already waiting for the reader. Reject before changing segment state.
				err = errors.New("too many pending speech cancellations")
			case cmd.kind == schemas.SpeechSessionEventCancel:
				stopIdle()
				detach()
				last := p.nextID - 1
				if len(p.text) > 0 || (p.active == 0 && len(p.queue) == 0) {
					last = p.nextID
					p.nextID++
				}
				p.active = 0
				p.queue, p.text = nil, nil
				cancelled := &schemas.BifrostSpeechSessionEvent{Type: schemas.SpeechSessionEventCancelled, Segment: last}
				if p.event != nil && (p.event.Type == schemas.SpeechSessionEventSegmentDone || p.event.Type == schemas.SpeechSessionEventCancelled) {
					pendingCancels = append(pendingCancels, cancelled)
				} else {
					p.event = cancelled
				}
			case p.ending:
				err = errors.New("speech session is ending")
			case cmd.kind == schemas.SpeechSessionEventText:
				err = p.addText(cmd.text)
			case cmd.kind == schemas.SpeechSessionEventFlush:
				p.flush()
			case cmd.kind == schemas.SpeechSessionEventEnd:
				p.flush()
				p.ending = true
			}
			cmd.reply <- err
		}
	}
}
