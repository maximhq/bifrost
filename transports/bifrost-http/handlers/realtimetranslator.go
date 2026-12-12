package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	ws "github.com/fasthttp/websocket"
	openaiProvider "github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
)

// openAIRealtimeWire supplies the OpenAI Realtime rules for the client side of a translated connection.
var openAIRealtimeWire = &openaiProvider.OpenAIProvider{}

// translatesRealtime reports whether a session of the provider is translated: the provider asks for a
// translator, and its selector, when it has one, picks this model and intent.
func translatesRealtime(provider schemas.RealtimeProvider, model, intent string) bool {
	if _, ok := provider.(schemas.RealtimeTranslatorProvider); !ok {
		return false
	}
	if selector, ok := provider.(schemas.RealtimeTranslationSelector); ok {
		return selector.TranslatesRealtime(model, intent)
	}
	return true
}

// realtimeClientProtocol returns the provider whose realtime rules govern the stream the client sees: the
// provider itself when its frames are relayed as they are, OpenAI's when a translator turns them into
// OpenAI Realtime events.
func realtimeClientProtocol(provider schemas.RealtimeProvider, model, intent string) schemas.RealtimeProvider {
	if translatesRealtime(provider, model, intent) {
		return openAIRealtimeWire
	}
	return provider
}

// newRealtimeTranslator builds the connection's translator, or returns nil when the provider's frames are
// relayed as they are. The provider is given the connection's context, which carries what the model alias
// resolved to, such as its project and region.
func newRealtimeTranslator(ctx *schemas.BifrostContext, provider schemas.RealtimeProvider, key schemas.Key, model, intent string) (schemas.RealtimeTranslator, *schemas.BifrostError) {
	if !translatesRealtime(provider, model, intent) {
		return nil, nil
	}
	translator, bifrostErr := provider.(schemas.RealtimeTranslatorProvider).NewRealtimeTranslator(ctx, key, model)
	if bifrostErr == nil && translator == nil {
		return nil, newRealtimeWireBifrostError(500, "server_error", "provider returned no realtime translator")
	}
	return translator, bifrostErr
}

// Keep short appends in memory. If playback falls behind, the reader spools
// larger frames so it can continue handling WebSocket pings, pongs and closes.
const (
	pacedInlineFrameBytes = 32 << 10
	pacedInlineBytes      = 1 << 20
	pacedSpoolBytes       = 64 << 20
	pacedPendingFrames    = 4096
)

var errPacedInputLimit = errors.New("realtime input backlog exceeds the session limit")

type pacedRealtimeFrame struct {
	realtimeWebSocketFrame
	path string // nonempty when the frame was spooled
	size int64
}

type pacedRealtimeInput struct {
	frames chan *pacedRealtimeFrame
	// The socket reader creates the directory lazily. Only it writes new
	// frames; the processor releases their budgets in FIFO order.
	dir         string
	inlineBytes atomic.Int64
	spoolBytes  atomic.Int64
}

func (c *realtimeClientConn) runRelays(translator schemas.RealtimeTranslator, toProvider, toClient func() error, closeBoth func()) error {
	paced, ok := translator.(schemas.RealtimePacedInputTranslator)
	if !ok || !paced.PacesRealtimeInput() {
		return runRealtimeRelays(c.conn, toProvider, toClient, closeBoth)
	}
	input := &pacedRealtimeInput{frames: make(chan *pacedRealtimeFrame, pacedPendingFrames)}
	c.pacedInput = input
	// All workers have exited when runRealtimeRelayWorkers returns. This also
	// removes an unfinished frame or pending frames on disconnect or I/O error.
	defer func() {
		if input.dir != "" {
			_ = os.RemoveAll(input.dir)
		}
	}()
	return runRealtimeRelayWorkers(c.conn, c.readPacedInput, toClient, toProvider, closeBoth)
}

func (input *pacedRealtimeInput) store(kind int, reader io.Reader) (*pacedRealtimeFrame, error) {
	if len(input.frames) == cap(input.frames) {
		return nil, errPacedInputLimit
	}
	available := min(int64(pacedInlineFrameBytes), pacedInlineBytes-input.inlineBytes.Load())
	prefix, err := io.ReadAll(io.LimitReader(reader, available+1))
	if err != nil {
		return nil, err
	}
	frame := &pacedRealtimeFrame{realtimeWebSocketFrame: realtimeWebSocketFrame{messageType: kind}}
	if int64(len(prefix)) <= available {
		frame.data = prefix
		input.inlineBytes.Add(int64(len(prefix)))
		return frame, nil
	}

	if input.dir == "" {
		input.dir, err = os.MkdirTemp("", "bifrost-realtime-*")
		if err != nil {
			return nil, err
		}
	}
	file, err := os.CreateTemp(input.dir, "frame-*")
	if err != nil {
		return nil, err
	}
	frame.path = file.Name()
	available = pacedSpoolBytes - input.spoolBytes.Load()
	frame.size, err = io.Copy(file, io.LimitReader(io.MultiReader(bytes.NewReader(prefix), reader), available+1))
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if frame.size > available {
		return nil, errPacedInputLimit
	}
	input.spoolBytes.Add(frame.size)
	return frame, nil
}

func (c *realtimeClientConn) readPacedInput() error {
	input := c.pacedInput
	for {
		if c.closing() {
			return net.ErrClosed
		}
		kind, reader, err := c.conn.NextReader()
		if err != nil {
			return err
		}
		frame, err := input.store(kind, reader)
		if err != nil {
			if errors.Is(err, errPacedInputLimit) {
				_ = c.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.CloseMessageTooBig, err.Error()), time.Now().Add(realtimeWSWriteTimeout))
			}
			return err
		}
		if err := c.refreshReadDeadline(); err != nil {
			return err
		}
		// store checked the slot before consuming the message. This is the
		// sole producer, so the send cannot wait for the paced processor.
		input.frames <- frame
	}
}

func (c *realtimeClientConn) readRelayMessage() (int, []byte, error) {
	input := c.pacedInput
	if input == nil {
		return c.ReadMessage()
	}
	select {
	case <-c.done:
		return 0, nil, net.ErrClosed
	case frame := <-input.frames:
		if frame.path == "" {
			input.inlineBytes.Add(-int64(len(frame.data)))
			return frame.messageType, frame.data, nil
		}
		data, err := os.ReadFile(frame.path)
		if err != nil {
			return 0, nil, err
		}
		if err := os.Remove(frame.path); err != nil {
			return 0, nil, err
		}
		input.spoolBytes.Add(-frame.size)
		return frame.messageType, data, nil
	}
}

// writeRealtimeProviderFrames sends a translation's provider frames, in order, as text unless the
// translation marks one as binary.
func writeRealtimeProviderFrames(upstream schemas.RealtimeUpstream, translation schemas.RealtimeTranslation) error {
	for i, frame := range translation.Provider {
		messageType := ws.TextMessage
		if translation.IsProviderBinary(i) {
			messageType = ws.BinaryMessage
		}
		if err := upstream.WriteMessage(messageType, frame); err != nil {
			return err
		}
	}
	return nil
}

// forwardTranslatedRealtimeFrames runs a translation's client events through the turn pipeline and writes
// them, exactly as if the provider had sent them. stop reports that the relay must end with err.
func (h *WSRealtimeHandler) forwardTranslatedRealtimeFrames(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	frames []json.RawMessage,
	lastEventWasError *bool,
) (bool, error) {
	for _, frame := range frames {
		if stop, err := h.forwardRealtimeProviderFrame(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, ws.TextMessage, frame, lastEventWasError); stop {
			return true, err
		}
	}
	return false, nil
}

// relayTranslatedProviderFrame translates one provider frame and relays the result. The provider frames
// the translation asks for are written while the translation lock is held, so they keep the translator's
// order across both relay directions; the client events then run through the turn pipeline.
func (h *WSRealtimeHandler) relayTranslatedProviderFrame(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	upstream schemas.RealtimeUpstream,
	translator schemas.RealtimeTranslator,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	message []byte,
	lastEventWasError *bool,
) (bool, error) {
	var translation schemas.RealtimeTranslation
	var translateErr, writeErr error
	func() {
		session.LockRealtimeTranslator()
		defer session.UnlockRealtimeTranslator()
		if translation, translateErr = translator.ToClient(message); translateErr == nil {
			writeErr = writeRealtimeProviderFrames(upstream, translation)
		}
	}()
	if translateErr != nil {
		finalizeRealtimeTurnHooksWithError(
			h.client,
			bifrostCtx,
			session,
			providerKey,
			model,
			&key,
			schemas.RTEventError,
			message,
			newRealtimeWireBifrostError(502, "server_error", "failed to translate upstream realtime event"),
		)
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to translate upstream realtime event"))
		return true, translateErr
	}
	if writeErr != nil {
		finalizeRealtimeTurnHooksWithError(
			h.client,
			bifrostCtx,
			session,
			providerKey,
			model,
			&key,
			schemas.RTEventError,
			nil,
			newRealtimeWireBifrostError(502, "server_error", "failed to write realtime event upstream"),
		)
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to write realtime event upstream"))
		return true, writeErr
	}
	return h.forwardTranslatedRealtimeFrames(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, translation.Client, lastEventWasError)
}

// relayTranslatedProviderClose gives the translator the provider's close reason, so a protocol that reports
// errors only through it can hand the client an error event before the close itself is relayed. The turn
// pipeline sees that event first, so the turn log records the provider's error rather than a generic one.
func (h *WSRealtimeHandler) relayTranslatedProviderClose(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	translator schemas.RealtimeTranslator,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	closeErr *ws.CloseError,
) {
	var translation schemas.RealtimeTranslation
	func() {
		session.LockRealtimeTranslator()
		defer session.UnlockRealtimeTranslator()
		translation = translator.Close(closeErr.Code, closeErr.Text)
	}()
	_, _ = h.forwardTranslatedRealtimeFrames(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, translation.Client, nil)
}

// openRealtimeTranslator runs the translator's Open step before either relay starts, so the client sees
// the events it expects first, such as session.created.
func (h *WSRealtimeHandler) openRealtimeTranslator(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	upstream schemas.RealtimeUpstream,
	translator schemas.RealtimeTranslator,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
) error {
	opening := translator.Open()
	if err := writeRealtimeProviderFrames(upstream, opening); err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to write realtime event upstream"))
		return err
	}
	_, err := h.forwardTranslatedRealtimeFrames(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, opening.Client, nil)
	return err
}
