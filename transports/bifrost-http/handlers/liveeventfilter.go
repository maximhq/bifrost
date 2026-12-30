package handlers

import (
	"fmt"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

const (
	liveServerEventsPath = "session.client.data_channel.allowed_server_events"
	liveClientEventsPath = "session.client.data_channel.allowed_client_events"
)

type liveServerEventSelector struct {
	Type          schemas.LiveEventType               `json:"type"`
	ResponseEvent schemas.ResponsesStreamResponseType `json:"response_event,omitempty"`
}

// liveWebRTCEventFilter preserves the frontend's startup permissions while the gateway's
// upstream peer receives the events consumed by liveSessionController. A nil filter allows all.
type liveWebRTCEventFilter struct {
	allowed  map[liveServerEventSelector]struct{}
	original []byte
}

// prepareLiveWebRTCEvents widens only a restricted server-event list. Omission and "all"
// already deliver every event. Client command permissions and the rest of the body stay intact.
func prepareLiveWebRTCEvents(body []byte) ([]byte, *liveWebRTCEventFilter, *schemas.BifrostError) {
	value := providerUtils.GetJSONField(body, liveServerEventsPath)
	if !value.Exists() || value.Type == gjson.String && value.Str == "all" {
		return body, nil, nil
	}
	invalid := func(detail string) ([]byte, *liveWebRTCEventFilter, *schemas.BifrostError) {
		return nil, nil, newRealtimeWireBifrostError(400, "invalid_request_error", liveServerEventsPath+" "+detail)
	}
	if !value.IsArray() {
		return invalid(`must be "all" or an array of server event selectors`)
	}
	filter := &liveWebRTCEventFilter{
		allowed:  make(map[liveServerEventSelector]struct{}),
		original: []byte(value.Raw),
	}
	var selectors []liveServerEventSelector
	for i, entry := range value.Array() {
		if !entry.IsObject() {
			return invalid(fmt.Sprintf("selector %d must be an object", i))
		}
		kind, nested := entry.Get("type"), entry.Get("response_event")
		if kind.Type != gjson.String || utf8.RuneCountInString(kind.Str) < 1 || utf8.RuneCountInString(kind.Str) > 256 {
			return invalid(fmt.Sprintf("selector %d type must be a string of 1 to 256 characters", i))
		}
		selector := liveServerEventSelector{Type: schemas.LiveEventType(kind.Str)}
		if selector.Type == schemas.LiveEventResponseEvent {
			if nested.Type != gjson.String || utf8.RuneCountInString(nested.Str) < 1 || utf8.RuneCountInString(nested.Str) > 256 {
				return invalid(fmt.Sprintf("selector %d response_event must be a string of 1 to 256 characters for response.event", i))
			}
			selector.ResponseEvent = schemas.ResponsesStreamResponseType(nested.Str)
		} else if nested.Exists() {
			return invalid(fmt.Sprintf("selector %d response_event is only allowed for response.event", i))
		}
		// Unknown selector fields cannot safely be enforced at the browser boundary.
		unknown := false
		entry.ForEach(func(key, _ gjson.Result) bool {
			unknown = key.Str != "type" && key.Str != "response_event"
			return !unknown
		})
		if unknown {
			return invalid(fmt.Sprintf("selector %d only supports type and response_event", i))
		}
		filter.allowed[selector] = struct{}{}
		selectors = append(selectors, selector)
	}

	// Keep this list aligned with the events consumed by liveSessionController.fromUpstream:
	// lifecycle and policy, cumulative voice usage, transcripts and delegated response outcomes.
	required := [...]liveServerEventSelector{
		{Type: schemas.LiveEventSessionStarted},
		{Type: schemas.LiveEventSessionUpdated},
		{Type: schemas.LiveEventSessionClosed},
		{Type: schemas.LiveEventUsageUpdated},
		{Type: schemas.LiveEventDelegationCreated},
		{Type: schemas.LiveEventInputTranscriptDelta},
		{Type: schemas.LiveEventOutputTranscriptDelta},
		{Type: schemas.LiveEventError},
		{Type: schemas.LiveEventResponseEvent, ResponseEvent: schemas.ResponsesStreamResponseTypeOutputItemDone},
		{Type: schemas.LiveEventResponseEvent, ResponseEvent: schemas.ResponsesStreamResponseTypeCompleted},
		{Type: schemas.LiveEventResponseEvent, ResponseEvent: schemas.ResponsesStreamResponseTypeIncomplete},
		{Type: schemas.LiveEventResponseEvent, ResponseEvent: schemas.ResponsesStreamResponseTypeFailed},
	}
	for _, selector := range required {
		if _, allowed := filter.allowed[selector]; !allowed {
			selectors = append(selectors, selector)
		}
	}
	expanded, err := providerUtils.MarshalSorted(selectors)
	if err != nil {
		return nil, nil, newRealtimeWireBifrostError(500, "server_error", "failed to encode live server event permissions")
	}
	upstream, err := providerUtils.SetRawJSONField(body, liveServerEventsPath, expanded)
	if err != nil {
		return nil, nil, newRealtimeWireBifrostError(500, "server_error", "failed to prepare live server event permissions")
	}
	return upstream, filter, nil
}

func (f *liveWebRTCEventFilter) allows(message []byte) bool {
	if f == nil {
		return true
	}
	selector := liveServerEventSelector{Type: schemas.LiveEventTypeOf(message)}
	if selector.Type == schemas.LiveEventResponseEvent {
		selector.ResponseEvent = schemas.ResponsesStreamResponseType(providerUtils.GetJSONField(message, "event.type").Str)
	}
	_, allowed := f.allowed[selector]
	return allowed
}

// clientMessage drops events the frontend did not request and restores its original permissions
// wherever the provider echoes them. A filtered event returns nil without a transport error.
func (f *liveWebRTCEventFilter) clientMessage(message []byte) ([]byte, error) {
	if !f.allows(message) {
		return nil, nil
	}
	// Errors are opaque provider events, even if a future error includes a session snapshot.
	// 中文：错误事件视为上游原始数据；只执行客户端的事件权限，不改写错误内容。
	if kind := schemas.LiveEventTypeOf(message); kind == schemas.LiveEventError || kind == schemas.LiveEventTransportFailed {
		return message, nil
	}
	if f == nil || !providerUtils.JSONFieldExists(message, liveServerEventsPath) {
		return message, nil
	}
	return providerUtils.SetRawJSONField(message, liveServerEventsPath, f.original)
}

// liveClientEventFilter is the frontend's allowed_client_events. Bifrost enforces it at the browser
// boundary as OpenAI does, so it still holds for a provider that rejects session.client. A nil
// filter allows all.
type liveClientEventFilter struct {
	allowed map[schemas.LiveEventType]struct{}
}

// liveWebRTCClientEvents reads the frontend's client event permissions. Omission and "all" allow
// every event.
func liveWebRTCClientEvents(body []byte) (*liveClientEventFilter, *schemas.BifrostError) {
	value := providerUtils.GetJSONField(body, liveClientEventsPath)
	if !value.Exists() || value.Type == gjson.String && value.Str == "all" {
		return nil, nil
	}
	if !value.IsArray() {
		return nil, newRealtimeWireBifrostError(400, "invalid_request_error", liveClientEventsPath+` must be "all" or an array of client event types`)
	}
	filter := &liveClientEventFilter{allowed: make(map[schemas.LiveEventType]struct{})}
	for i, entry := range value.Array() {
		if entry.Type != gjson.String || utf8.RuneCountInString(entry.Str) < 1 || utf8.RuneCountInString(entry.Str) > 256 {
			return nil, newRealtimeWireBifrostError(400, "invalid_request_error", fmt.Sprintf("%s entry %d must be a string of 1 to 256 characters", liveClientEventsPath, i))
		}
		filter.allowed[schemas.LiveEventType(entry.Str)] = struct{}{}
	}
	return filter, nil
}

// refusal is OpenAI's answer to a frontend event outside the list, or nil when the event is allowed.
func (f *liveClientEventFilter) refusal(message []byte) []byte {
	if f == nil {
		return nil
	}
	if _, allowed := f.allowed[schemas.LiveEventTypeOf(message)]; allowed {
		return nil
	}
	refusal := schemas.BifrostLiveEvent{
		Type: schemas.LiveEventError,
		Error: &schemas.LiveError{
			Type:    "invalid_request_error",
			Code:    new("event_not_allowed"),
			Message: "This event is not allowed on the frontend data channel.",
		},
	}
	if eventID := providerUtils.GetJSONField(message, "event_id"); eventID.Type == gjson.String && eventID.Str != "" {
		refusal.Error.ClientEventID = new(eventID.Str)
	}
	encoded, err := schemas.Marshal(refusal)
	if err != nil {
		return []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"event_not_allowed","message":"This event is not allowed on the frontend data channel."}}`)
	}
	return encoded
}
