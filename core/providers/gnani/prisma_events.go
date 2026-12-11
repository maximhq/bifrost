package gnani

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

var prismaCommit = json.RawMessage(`{"type":"commit"}`)

type prismaUtterance struct {
	id         string
	upstreamID string
	committed  bool
}

type prismaTranslator struct {
	ctx               *schemas.BifrostContext
	model             string
	settings          prismaSettings
	requestedLanguage string // latest update written upstream, including unacknowledged updates
	pendingUpdates    int
	sessionID         string
	sequence          int
	pending           []prismaUtterance
	recent            [64]string // segment identifiers for providers that omit segment_index
	recentPos         int
	highestIndex      int
	seen              uint64
	reportedError     bool
	connected         bool
	ackOnConnect      bool
}

type prismaFrame struct {
	Type       string  `json:"type"`
	Message    string  `json:"message"`
	Text       string  `json:"text"`
	Final      *bool   `json:"is_final"`
	Utterance  string  `json:"utterance_id"`
	Segment    string  `json:"segment_id"`
	Index      int     `json:"segment_index"`
	Language   string  `json:"detected_language_code"`
	DurationMS float64 `json:"audio_duration_ms"`
	Config     struct {
		Language string `json:"language_code"`
	} `json:"config"`
}

// All values passed here are JSON primitives from a decoded frame or locally built objects.
func (t *prismaTranslator) event(kind schemas.RealtimeEventType, fields map[string]any) json.RawMessage {
	t.sequence++
	fields["type"], fields["event_id"] = kind, fmt.Sprintf("event_%d", t.sequence)
	data, _ := json.Marshal(fields)
	return data
}

func (t *prismaTranslator) sessionEvent(kind schemas.RealtimeEventType) json.RawMessage {
	input := map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": t.settings.rate}, "transcription": map[string]string{"model": t.model, "language": t.settings.language}}
	return t.event(kind, map[string]any{"session": map[string]any{"id": t.sessionID, "object": "realtime.session", "type": "transcription", "audio": map[string]any{"input": input}}})
}

func (t *prismaTranslator) Open() schemas.RealtimeTranslation {
	t.settings, _ = t.ctx.Value(prismaHandshakeKey{}).(prismaSettings)
	t.requestedLanguage = t.settings.language
	t.sessionID = "sess_" + uuid.NewString()
	return schemas.RealtimeTranslation{}
}

func (t *prismaTranslator) ToProvider(e *schemas.BifrostRealtimeEvent) (out schemas.RealtimeTranslation, err error) {
	switch e.Type {
	case schemas.RTEventInputAudioAppend:
		if len(e.Audio) == 0 {
			return out, errors.New("cannot append empty PCM audio to Prisma")
		}
		out.AddProviderBinary(e.Audio)
	case schemas.RTEventInputAudioCommit:
		out.Provider = []json.RawMessage{prismaCommit}
	case schemas.RTEventSessionUpdate, "transcription_session.update":
		// The handshake already applied the buffered updates. Replay audio and
		// control events in order and acknowledge the final negotiated settings.
		if t.settings.bootstrapUpdates > 0 {
			t.settings.bootstrapUpdates--
			if t.settings.bootstrapUpdates == 0 {
				if t.connected {
					out.Client = []json.RawMessage{t.sessionEvent(schemas.RTEventSessionUpdated)}
				} else {
					t.ackOnConnect = true
				}
			}
			return out, nil
		}
		next := t.settings
		next.language = t.requestedLanguage
		if _, err := next.apply(e.RawData); err != nil {
			return out, err
		}
		lang, err := prismaLanguage(t.model, next.language)
		next.language = lang
		if err != nil {
			return out, err
		}
		if next.rate != t.settings.rate {
			return out, errors.New("open a new Prisma connection to change the sample rate")
		}
		if t.pendingUpdates == 0 && next.language == t.settings.language {
			if t.connected {
				out.Client = []json.RawMessage{t.sessionEvent(schemas.RTEventSessionUpdated)}
			} else {
				t.ackOnConnect = true
			}
		} else {
			if t.pendingUpdates >= 64 {
				return out, errors.New("too many unacknowledged Prisma settings updates")
			}
			t.requestedLanguage = next.language
			t.pendingUpdates++
			update, _ := json.Marshal(map[string]string{"type": "update_settings", "language_code": next.language})
			out.Provider = []json.RawMessage{prismaCommit, update}
		}
	default:
		return out, fmt.Errorf("unsupported event for Prisma transcription: %s", e.Type)
	}
	return out, nil
}

// A short sliding window allows out-of-order final segments and ignores replayed finals.
func (t *prismaTranslator) duplicate(f prismaFrame) bool {
	if f.Index > 0 {
		if f.Index > t.highestIndex {
			t.seen <<= uint(f.Index - t.highestIndex)
			t.highestIndex = f.Index
		}
		distance := t.highestIndex - f.Index
		if distance >= 64 {
			return true
		}
		bit := uint64(1) << uint(distance)
		if t.seen&bit != 0 {
			return true
		}
		t.seen |= bit
		return false
	}
	id := f.Segment
	if id == "" {
		id = f.Utterance
	}
	if id == "" {
		return false
	}
	if slices.Contains(t.recent[:], id) {
		return true
	}
	t.recent[t.recentPos%len(t.recent)] = id
	t.recentPos++
	return false
}

func (t *prismaTranslator) utterance(id string, start bool) (int, error) {
	for i, u := range t.pending {
		if id != "" && u.upstreamID == id {
			return i, nil
		}
	}
	for i, u := range t.pending {
		if (id == "" || u.upstreamID == "") && (!start || !u.committed) {
			if id != "" {
				t.pending[i].upstreamID = id
			}
			return i, nil
		}
	}
	if len(t.pending) >= 64 {
		return 0, errors.New("too many incomplete Prisma utterances")
	}
	t.pending = append(t.pending, prismaUtterance{id: "item_" + uuid.NewString(), upstreamID: id})
	return len(t.pending) - 1, nil
}

func (t *prismaTranslator) ToClient(data json.RawMessage) (out schemas.RealtimeTranslation, err error) {
	var f prismaFrame
	if err := schemas.Unmarshal(data, &f); err != nil {
		return out, err
	}
	switch f.Type {
	case "connected":
		t.connected = true
		out.Client = []json.RawMessage{t.sessionEvent(schemas.RTEventSessionCreated)}
		if t.ackOnConnect {
			out.Client = append(out.Client, t.sessionEvent(schemas.RTEventSessionUpdated))
			t.ackOnConnect = false
		}
	case "settings_updated":
		if t.pendingUpdates > 0 {
			t.pendingUpdates--
		}
		if f.Config.Language != "" {
			t.settings.language = f.Config.Language
			if t.pendingUpdates == 0 {
				t.requestedLanguage = t.settings.language
			}
		}
		out.Client = []json.RawMessage{t.sessionEvent(schemas.RTEventSessionUpdated)}
	case "speech_start", "processing", "transcript":
		if f.Type == "transcript" && ((f.Final != nil && !*f.Final) || t.duplicate(f)) {
			return out, nil
		}
		i, err := t.utterance(f.Utterance, f.Type != "transcript")
		if err != nil {
			return out, err
		}
		u := &t.pending[i]
		if f.Type == "speech_start" {
			out.Client = []json.RawMessage{t.event(schemas.RTEventInputAudioSpeechStarted, map[string]any{"item_id": u.id})}
			return out, nil
		}
		if !u.committed {
			out.Client = append(out.Client, t.event(schemas.RTEventInputAudioSpeechStopped, map[string]any{"item_id": u.id}), t.event(schemas.RTEventInputAudioBufferCommitted, map[string]any{"item_id": u.id}))
			u.committed = true
		}
		if f.Type == "transcript" {
			fields := map[string]any{"item_id": u.id, "content_index": 0, "transcript": f.Text, "usage": map[string]any{"type": "duration", "seconds": f.DurationMS / 1000}}
			if f.Language != "" {
				fields["language"] = f.Language
			}
			out.Client = append(out.Client, t.event(schemas.RTEventInputAudioTransCompleted, fields))
			t.pending = slices.Delete(t.pending, i, i+1)
		}
	case "error":
		t.reportedError = true
		out.Client = []json.RawMessage{t.event(schemas.RTEventError, map[string]any{"error": map[string]string{"type": "server_error", "message": f.Message}})}
	}
	return out, nil
}

func (t *prismaTranslator) Close(code int, reason string) (out schemas.RealtimeTranslation) {
	if code != 1000 && !t.reportedError {
		out.Client = []json.RawMessage{t.event(schemas.RTEventError, map[string]any{"error": map[string]string{"type": "server_error", "message": fmt.Sprintf("Prisma session closed (%d): %s", code, reason)}})}
	}
	return out
}
