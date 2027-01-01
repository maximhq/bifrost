package openai

import (
	"fmt"
	"net/http"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// LiveWebSocketURL returns the WSS URL for a GPT Live primary, sideband or fork connection.
// The model travels in session.start, never in the URL.
func (provider *OpenAIProvider) LiveWebSocketURL(_ schemas.Key, kind schemas.LiveConnectionKind, sessionID string) (string, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.LiveRequest); err != nil {
		return "", err
	}
	base := provider.networkConfig.BaseURL
	base = strings.Replace(base, "https://", "wss://", 1)
	base = strings.Replace(base, "http://", "ws://", 1)
	base += "/v1/live/sessions"

	if kind == schemas.LiveConnectionPrimary {
		return base, nil
	}
	if kind != schemas.LiveConnectionSideband && kind != schemas.LiveConnectionFork {
		return "", providerUtils.NewBifrostBadRequestError(fmt.Sprintf("unknown live connection kind %q", kind))
	}
	escapedID, err := providerUtils.EscapeResourceID(sessionID, "session_id")
	if err != nil {
		return "", err
	}
	if kind == schemas.LiveConnectionFork {
		return base + "/" + escapedID + "/fork", nil
	}
	return base + "/" + escapedID + "/attach", nil
}

// LiveHeaders returns the headers for a GPT Live WebSocket connection.
func (provider *OpenAIProvider) LiveHeaders(ctx *schemas.BifrostContext, key schemas.Key) (map[string]string, *schemas.BifrostError) {
	return provider.RealtimeHeaders(ctx, key)
}

// CreateLiveWebRTCSession posts a WebRTC session create to /v1/live/sessions and returns the
// session id and SDP answer. The body is sent as given.
func (provider *OpenAIProvider) CreateLiveWebRTCSession(ctx *schemas.BifrostContext, key schemas.Key, body []byte) (*schemas.LiveCreateResponse, *schemas.BifrostError) {
	return provider.liveWebRTCPost(ctx, key, "/v1/live/sessions", body, false)
}

// PrepareLiveWebRTCConnection creates or refreshes a ticket without starting a billable session.
// 中文：准备连接凭证，是否开始会话由真正的 ICE 连接决定。
func (provider *OpenAIProvider) PrepareLiveWebRTCConnection(ctx *schemas.BifrostContext, key schemas.Key, connectionID string, body []byte) (*schemas.LiveCreateResponse, *schemas.BifrostError) {
	path := "/v1/live/connections"
	if connectionID != "" {
		id, err := providerUtils.EscapeResourceID(connectionID, "connection_id")
		if err != nil {
			return nil, err
		}
		path += "/" + id
	}
	return provider.liveWebRTCPost(ctx, key, path, body, true)
}

// ForkLiveWebRTCSession inherits the stored model and context, using a fresh SDP offer.
func (provider *OpenAIProvider) ForkLiveWebRTCSession(ctx *schemas.BifrostContext, key schemas.Key, sourceID string, body []byte) (*schemas.LiveCreateResponse, *schemas.BifrostError) {
	id, err := providerUtils.EscapeResourceID(sourceID, "session_id")
	if err != nil {
		return nil, err
	}
	return provider.liveWebRTCPost(ctx, key, "/v1/live/sessions/"+id+"/fork", body, false)
}

// liveWebRTCPost shares credentials, HTTP transport and exact upstream error handling for all
// Live signaling requests. Only the success envelope differs between sessions and tickets.
func (provider *OpenAIProvider) liveWebRTCPost(ctx *schemas.BifrostContext, key schemas.Key, path string, body []byte, ticket bool) (*schemas.LiveCreateResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.LiveRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	headers, bifrostErr := provider.LiveHeaders(ctx, key)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(provider.buildRequestURL(ctx, path, schemas.LiveRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.SetBody(body)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if resp.StatusCode() < fasthttp.StatusOK || resp.StatusCode() >= fasthttp.StatusMultipleChoices {
		upstreamErr := ParseOpenAIError(resp)
		// Keep the exact wire response for Live WebRTC while retaining the parsed error
		// for accounting and hooks. Copy before releasing fasthttp's pooled response.
		// 中文：计费/日志仍使用解析后的错误，客户端使用响应池释放前复制的原始响应。
		upstreamErr.LiveHTTPResponse = &schemas.LiveHTTPErrorResponse{
			StatusCode: resp.StatusCode(),
			Headers:    liveWebRTCErrorHeaders(&resp.Header),
			Body:       append([]byte(nil), resp.Body()...),
		}
		upstreamErr.ExtraFields.RequestType = schemas.LiveRequest
		upstreamErr.ExtraFields.RoutingInfo.Provider = provider.GetProviderKey()
		upstreamErr.ExtraFields.Provider = provider.GetProviderKey()
		if !providerUtils.ShouldCaptureRawResponseOnError(ctx, provider.sendBackRawResponse) {
			upstreamErr.ExtraFields.RawResponse = nil
		}
		return nil, providerUtils.SetErrorLatency(upstreamErr, latency)
	}

	var created schemas.LiveCreateResponse
	if err := schemas.Unmarshal(resp.Body(), &created); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to parse live session create response", err)
	}
	// A 2xx with a session id is a created, billable session even without a usable answer; the
	// caller settles it, so only the id is required here.
	if ticket {
		if created.ID == "" || created.ExpiresAt == 0 {
			return nil, providerUtils.NewBifrostOperationError("live connection response has no ticket id or expiry", nil)
		}
	} else if created.Session == nil || created.Session.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("live session create response has no session id", nil)
	}
	created.RawResponse = append([]byte(nil), resp.Body()...)
	created.StatusCode = resp.StatusCode()
	return &created, nil
}

// liveWebRTCErrorHeaders copies only representation and diagnostic headers. The relay
// owns connection framing and must not pass cookies, credentials or hop-by-hop headers.
// 中文：仅传递解释响应内容和诊断请求所需的头；不转发 Cookie、认证凭据或逐跳头。
func liveWebRTCErrorHeaders(header *fasthttp.ResponseHeader) map[string]string {
	headers := make(map[string]string)
	header.VisitAll(func(k, v []byte) {
		name := strings.ToLower(string(k))
		switch name {
		case "content-type", "content-encoding", "retry-after", "x-request-id", "openai-request-id":
			headers[string(k)] = string(v)
		default:
			if strings.HasPrefix(name, "x-ratelimit-") {
				headers[string(k)] = string(v)
			}
		}
	})
	return headers
}

// LiveSessionContent downloads a stored session's recording from
// /v1/live/sessions/{id}/content. Recordings can run to hundreds of megabytes, so the streaming
// client, which has no whole-response deadline, fetches them.
func (provider *OpenAIProvider) LiveSessionContent(ctx *schemas.BifrostContext, key schemas.Key, sessionID string) (*schemas.LiveContentResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.LiveRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	escapedID, bifrostErr := providerUtils.EscapeResourceID(sessionID, "session_id")
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	headers, bifrostErr := provider.LiveHeaders(ctx, key)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// The body is streamed to the caller; resp is released by the reader's Close, or here on an error.
	resp.StreamBody = true
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)

	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/live/sessions/"+escapedID+"/content", schemas.LiveRequest))
	req.Header.SetMethod(http.MethodGet)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.streamingClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		return nil, bifrostErr
	}
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// The shared streamed-error reader is capped at 512 KiB. Never present its
		// bounded prefix as a complete provider response.
		// 中文：大响应的错误正文读取有 512 KiB 上限，达到上限时明确标识可能截断。
		threshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)
		bounded := threshold > 0 && resp.BodyStream() != nil
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		upstreamErr := ParseOpenAIError(resp)
		raw := append([]byte(nil), resp.Body()...)
		upstreamErr.LiveHTTPResponse = &schemas.LiveHTTPErrorResponse{
			StatusCode: resp.StatusCode(), Headers: liveWebRTCErrorHeaders(&resp.Header),
			Body: raw, Truncated: bounded && len(raw) >= 512*1024,
		}
		upstreamErr.ExtraFields.RequestType = schemas.LiveRequest
		upstreamErr.ExtraFields.RoutingInfo.Provider = provider.GetProviderKey()
		upstreamErr.ExtraFields.Provider = provider.GetProviderKey()
		if !providerUtils.ShouldCaptureRawResponseOnError(ctx, provider.sendBackRawResponse) {
			upstreamErr.ExtraFields.RawResponse = nil
		}
		return nil, providerUtils.SetErrorLatency(upstreamErr, latency)
	}

	contentType := string(resp.Header.ContentType())
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	identity := len(resp.Header.Peek("Content-Encoding")) == 0
	content := &schemas.LiveContentResponse{
		SessionID:   sessionID,
		Body:        providerUtils.WrapStreamingResponseBody(ctx, resp),
		ContentType: contentType,
		ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds()},
	}
	if length := resp.Header.ContentLength(); identity && length > 0 {
		content.ContentLength = int64(length)
	}
	return content, nil
}
