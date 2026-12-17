package logging

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
)

// Trace ids and span ids are client-supplied header values; clamp them to their column widths.
const (
	maxPersistedTraceIDLen            = 128
	maxPersistedProviderResponseIDLen = 255
)

// traceLinkData is what a gateway row records so a trace pushed by an observability SDK can be
// matched to it: the trace position the request named, and a fingerprint of its last user message.
type traceLinkData struct {
	TraceID          string
	ParentSpanID     string
	InputFingerprint string
}

// traceLinkFromContext reads the trace link of the request on ctx, and the fingerprint of the
// request's input when req is given. The fingerprint is an unkeyed hash of the last user message,
// so it is treated as content: dropCapturedInput and dropHiddenFingerprint take it back out of a
// row whose content is not stored or not served.
//
// The input fingerprint is read from the request itself. The input histories on the log data are
// filled later, and only when content is stored, so a fingerprint taken from them would be empty for
// every request and fingerprint matching would never link anything.
func traceLinkFromContext(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) traceLinkData {
	var link traceLinkData
	if ctx == nil {
		return link
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	exportTraceID, _ := ctx.Value(schemas.BifrostContextKeyExportTraceID).(string)
	parentSpanID, _ := ctx.Value(schemas.BifrostContextKeyParentSpanID).(string)
	if named := traceingest.LinkFromRequest(headers, exportTraceID, parentSpanID); named != nil {
		link.TraceID = clampString(named.TraceID, maxPersistedTraceIDLen)
		link.ParentSpanID = clampString(named.ParentSpanID, maxPersistedTraceIDLen)
	}
	if req != nil {
		if req.ChatRequest != nil {
			link.InputFingerprint = traceingest.ChatFingerprint(req.ChatRequest.Input)
		}
		if link.InputFingerprint == "" && req.ResponsesRequest != nil {
			link.InputFingerprint = traceingest.ResponsesFingerprint(req.ResponsesRequest.Input)
		}
	}
	return link
}

// applyTraceLink writes the link onto an LLM row. Empty values stay NULL.
func applyTraceLink(entry *logstore.Log, link traceLinkData) {
	if link.TraceID != "" {
		entry.TraceID = &link.TraceID
	}
	if link.ParentSpanID != "" {
		entry.ParentSpanID = &link.ParentSpanID
	}
	if link.InputFingerprint != "" {
		entry.InputFingerprint = &link.InputFingerprint
	}
}

// dropHiddenFingerprint removes the input fingerprint from a row whose content is hidden. An unkeyed
// hash of a short message can be tested against guesses by anyone who reads the row or its mirror,
// so a row stores one only while its content is stored and served; such a call is then linked to a
// trace only by its trace id or provider response id.
func dropHiddenFingerprint(entry *logstore.Log) {
	if entry != nil && entry.ContentHidden {
		entry.InputFingerprint = nil
	}
}

// applyProviderResponseID records the id the provider gave its response (chatcmpl-..., resp_...,
// msg_...). SDKs log the same id on their span, which makes it a join key that needs no header.
func applyProviderResponseID(entry *logstore.Log, result *schemas.BifrostResponse) {
	if entry == nil || result == nil {
		return
	}
	id := ""
	switch {
	case result.ChatResponse != nil:
		id = result.ChatResponse.ID
	case result.TextCompletionResponse != nil:
		id = result.TextCompletionResponse.ID
	case result.ResponsesResponse != nil && result.ResponsesResponse.ID != nil:
		id = *result.ResponsesResponse.ID
	case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.ID != nil:
		id = *result.ResponsesStreamResponse.Response.ID
	}
	if id != "" {
		entry.ProviderResponseID = new(clampString(id, maxPersistedProviderResponseIDLen))
	}
}
