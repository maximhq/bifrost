package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const maxReviewInputBytes = 1 << 20

type reviewBlock struct {
	call      reviewCall
	fragments strings.Builder
	closed    bool
}
type safeguardStream struct {
	// ctx is the request's context: its deadline (x-bf-request-timeout) decides whether a held
	// terminal frame may still be released.
	ctx         *schemas.BifrostContext
	turn        reviewTurn
	send        func(string, []byte) bool
	blocks      map[int64]*reviewBlock
	ordered     []*reviewBlock
	seen        reviewResults
	invalid     map[string]bool
	complete    chan reviewResults
	delta, stop []byte
	lastID      string
	terminal    bool
	stopped     bool
	// stopSent is set once message_stop has reached the client: the stream is complete, so a
	// deadline that passes after it ends nothing.
	stopSent bool
}

func newSafeguardStream(r *safeguardReview, ctx *schemas.BifrostContext, send func(string, []byte) bool) *safeguardStream {
	return &safeguardStream{ctx: ctx, turn: newReviewTurn(r, ctx), send: send, blocks: map[int64]*reviewBlock{}, seen: reviewResults{}, invalid: map[string]bool{}}
}
func (s *safeguardStream) close(cancel context.CancelFunc, upstream <-chan *schemas.BifrostStreamChunk) {
	cancel()
	// Provider cancellation hooks must finish before the router finalizes the trace.
	for range upstream {
	}
	s.wait()
}

func (s *safeguardStream) completeAtEOF() bool { return s.terminal && s.stopped }

// finished reports whether the client already has the stream's message_stop.
func (s *safeguardStream) finished() bool { return s.stopSent }

// errSafeguardStreamDeadline is returned instead of releasing a terminal frame once the request's
// deadline has passed: the stream was incomplete at expiry, so it ends with the timeout frame.
var errSafeguardStreamDeadline = errors.New("request deadline passed before the reviewed stream completed")

// pastDeadline reads the request deadline itself, as expired does: Err lags it while the
// context's timer goroutine catches up, and a verdict ready at the same moment must not win.
func (s *safeguardStream) pastDeadline() bool {
	if s.ctx == nil {
		return false
	}
	deadline, ok := s.ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

func (s *safeguardStream) wait() {
	if s.complete != nil {
		<-s.complete
	}
	s.turn.wg.Wait()
}
func (s *safeguardStream) settled(results reviewResults) error {
	s.complete = nil
	if s.pastDeadline() {
		return errSafeguardStreamDeadline
	}
	maps.Copy(s.seen, results)
	for id := range s.invalid {
		s.seen[id] = unavailable()
	}
	s.turn.review.log.finish(s.seen)
	raw, err := s.seen.envelope()
	if err != nil {
		return err
	}
	delta, err := sjson.SetRawBytes(s.delta, "delta.safeguard_results", raw)
	if err != nil {
		return err
	}
	if !s.send("message_delta", delta) {
		return context.Canceled
	}
	if s.stop != nil {
		if !s.send("message_stop", s.stop) {
			return context.Canceled
		}
		s.stopSent = true
	}
	return nil
}

// Interleaved tool blocks can finish out of order. Launch their reviews in
// transcript order while forwarding the original events immediately.
func (s *safeguardStream) launchClosed() {
	for len(s.ordered) > 0 && s.ordered[0].closed {
		block := s.ordered[0]
		s.ordered[0] = nil
		s.ordered = s.ordered[1:]
		if !s.invalid[block.call.ID] {
			s.turn.add(block.call)
		}
	}
}
func (s *safeguardStream) frame(event string, data []byte) error {
	var block *reviewBlock
	var index int64
	if strings.HasPrefix(event, "content_block_") {
		if s.terminal {
			return errors.New("content block after terminal message_delta")
		}
		// gjson rounds 0.5 to 0, so the raw digits are parsed instead.
		idx := gjson.GetBytes(data, "index")
		parsed, err := strconv.ParseInt(idx.Raw, 10, 64)
		if idx.Type != gjson.Number || err != nil || parsed < 0 {
			return errors.New("Anthropic content block event without a valid index")
		}
		index = parsed
		block = s.blocks[index]
	}

	switch event {
	case "content_block_start":
		if block != nil {
			return errors.New("overlapping Anthropic content block")
		}
		s.lastID = ""
		b := gjson.GetBytes(data, "content_block")
		if b.Get("type").Str == "tool_use" {
			// The ID and name outlive this frame and may share storage with its input.
			id := strings.Clone(b.Get("id").Str)
			if id == "" || s.seen[id].Type != "" {
				return errors.New("missing or duplicate safeguard tool ID")
			}
			s.seen[id] = unavailable()
			s.lastID = id
			block = &reviewBlock{call: reviewCall{ID: id, Name: strings.Clone(b.Get("name").Str)}}
			input := b.Get("input").Raw
			if len(input) > maxReviewInputBytes {
				s.invalid[id] = true
			} else {
				block.call.Input = json.RawMessage(input)
			}
			s.blocks[index] = block
			s.ordered = append(s.ordered, block)
		}
	case "content_block_delta":
		if block != nil && !s.invalid[block.call.ID] {
			if part := gjson.GetBytes(data, "delta.partial_json").Str; part != "" {
				block.call.Input = nil // Streamed fragments replace the initial input.
				if len(part) > maxReviewInputBytes-block.fragments.Len() {
					s.invalid[block.call.ID] = true
					block.fragments.Reset()
				} else {
					block.fragments.WriteString(part)
				}
			}
		}
	case "content_block_stop":
		if block != nil {
			delete(s.blocks, index)
			if block.fragments.Len() > 0 {
				block.call.Input = json.RawMessage(block.fragments.String())
			}
			block.closed = true
			s.launchClosed()
		}
	case "message_delta":
		stop := gjson.GetBytes(data, "delta.stop_reason").Str
		if stop != "" {
			// Checked first: the first final delta's settlement goroutine reads s.turn.calls.
			if s.terminal {
				return errors.New("duplicate final message_delta")
			}
			if len(s.blocks) > 0 {
				return errors.New("final message_delta while a tool block is open")
			}
			if stop == "max_tokens" && s.lastID != "" {
				s.invalid[s.lastID] = true
			}
			// Truncated calls stay unavailable and never reach the Decision batch.
			s.turn.calls = slices.DeleteFunc(s.turn.calls, func(c reviewCall) bool { return s.invalid[c.ID] })
			s.terminal = true
			s.delta = bytes.Clone(data)
			done := make(chan reviewResults, 1)
			s.complete = done
			go func() {
				var results reviewResults
				lib.RunRecovered("safeguard decisions", func() { results = s.turn.finish() })
				done <- results
			}()
			return nil
		}
	case "message_stop":
		if !s.terminal {
			return errors.New("safeguard stream ended without a final message_delta")
		}
		if s.stopped && s.complete == nil {
			return nil // A repeat after the reviewed stop was already sent.
		}
		s.stopped = true
		if s.complete != nil {
			s.stop = bytes.Clone(data)
			return nil
		}
		if s.pastDeadline() {
			return errSafeguardStreamDeadline
		}
	}
	if !s.send(event, data) {
		return context.Canceled
	}
	if event == "message_stop" {
		s.stopSent = true
	}
	return nil
}

func (s *safeguardStream) converted(event string, value any, strip bool) error {
	data, err := reviewJSON(value)
	if err != nil {
		return err
	}
	if event != "" {
		if strip {
			data = lib.StripExtraFields(data)
		}
		return s.frame(event, data)
	}
	// The Anthropic converter can return multiple preformatted SSE frames per chunk.
	for frame := range bytes.SplitSeq(data, []byte("\n\n")) {
		if len(bytes.TrimSpace(frame)) == 0 {
			continue
		}
		var name string
		var payload []byte
		for line := range bytes.SplitSeq(frame, []byte("\n")) {
			if v, ok := bytes.CutPrefix(line, []byte("event: ")); ok {
				name = string(v)
			}
			if v, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				payload = v
			}
		}
		if name == "" || !json.Valid(payload) {
			return errors.New("invalid Anthropic safeguard stream frame")
		}
		if strip {
			payload = lib.StripExtraFields(payload)
		}
		if err := s.frame(name, payload); err != nil {
			return err
		}
	}
	return nil
}
