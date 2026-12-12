package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

// Realtime call passthrough: WebRTC calls for a custom provider that opts in with
// custom_provider_config.realtime_call_passthrough are signaled by that provider itself (for example
// another gateway that holds the upstream credential). Bifrost terminates neither the media nor the
// events: the caller's offer goes to the provider's `/v1/realtime/calls?model=` verbatim, whatever its
// content type, the status, answer and `Location` come back verbatim, and the call's sideband WebSocket
// (`/v1/realtime?model=…&call_id=<id>`) is relayed frame for frame. The caller's media flows directly
// between its peer and the far end. The model is read from `?model=<provider>/<model>`.

const (
	maxRealtimeCallBodyBytes  = 1 << 20
	realtimeCallUpstreamLimit = 30 * time.Second
)

type realtimeCallPassthrough struct {
	client       *bifrost.Bifrost
	config       *lib.Config
	handlerStore lib.HandlerStore
	httpClient   *http.Client
}

func newRealtimeCallPassthrough(client *bifrost.Bifrost, config *lib.Config) *realtimeCallPassthrough {
	return &realtimeCallPassthrough{
		client:       client,
		config:       config,
		handlerStore: config,
		httpClient: &http.Client{
			Timeout: realtimeCallUpstreamLimit,
			// The provider's Location names its own call resource; it is returned, never followed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// target resolves `?model=<provider>/<model>` to a custom OpenAI-compatible provider, or reports
// that the request is not a passthrough call.
func (p *realtimeCallPassthrough) target(ctx *fasthttp.RequestCtx) (schemas.RealtimeProvider, schemas.ModelProvider, string, bool) {
	rawModel := strings.TrimSpace(string(ctx.QueryArgs().Peek("model")))
	providerKey, model := schemas.ParseModelString(rawModel, "")
	if providerKey == "" || strings.TrimSpace(model) == "" {
		return nil, "", "", false
	}
	providerCfg, err := p.config.GetProviderConfigRaw(providerKey)
	if err != nil || providerCfg == nil || providerCfg.CustomProviderConfig == nil ||
		!providerCfg.CustomProviderConfig.RealtimeCallPassthrough ||
		providerCfg.CustomProviderConfig.BaseProviderType != schemas.OpenAI {
		return nil, "", "", false
	}
	provider := p.client.GetProviderByKey(providerKey)
	rtProvider, ok := provider.(schemas.RealtimeProvider)
	if !ok || !rtProvider.SupportsRealtimeAPI() {
		return nil, "", "", false
	}
	return rtProvider, providerKey, model, true
}

// isCallSignaling reports whether a `/v1/realtime/calls` request is a passthrough call.
func (p *realtimeCallPassthrough) isCallSignaling(ctx *fasthttp.RequestCtx) bool {
	if p == nil {
		return false
	}
	_, _, _, ok := p.target(ctx)
	return ok
}

// isCallSideband reports whether a realtime WebSocket upgrade attaches a passthrough call's sideband.
func (p *realtimeCallPassthrough) isCallSideband(ctx *fasthttp.RequestCtx) bool {
	if p == nil || strings.TrimSpace(string(ctx.QueryArgs().Peek("call_id"))) == "" {
		return false
	}
	_, _, _, ok := p.target(ctx)
	return ok
}

// admit runs realtime admission for a passthrough call: a presented, resolving credential, the
// per-request pipeline, and the operator key the provider receives. Unlike the
// WebRTC relay, ephemeral client secrets are refused: a passthrough call is opened by a virtual key.
func (p *realtimeCallPassthrough) admit(
	ctx *fasthttp.RequestCtx,
	rtProvider schemas.RealtimeProvider,
	providerKey schemas.ModelProvider,
	model string,
) (*schemas.BifrostContext, func(), schemas.Key, string, *schemas.BifrostError) {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, p.handlerStore)
	applyRealtimeMiddlewareValues(bifrostCtx, snapshotRealtimeMiddlewareValues(ctx))
	bifrostCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	fail := func(err *schemas.BifrostError) (*schemas.BifrostContext, func(), schemas.Key, string, *schemas.BifrostError) {
		cancel()
		return nil, nil, schemas.Key{}, "", err
	}

	enforce := p.config.ClientConfig.EnforceAuthOnInference
	if authErr := refuseUnauthenticatedRealtime(enforce, bifrostCtx, string(ctx.Request.Header.Peek("Authorization"))); authErr != nil {
		return fail(authErr)
	}
	inboundToken := extractRealtimeBearerToken(ctx)
	if isRealtimeEphemeralToken(inboundToken) {
		return fail(newRealtimeWireBifrostError(fasthttp.StatusUnauthorized, "invalid_request_error", "a passthrough realtime call needs a virtual key, not a client secret"))
	}
	p.client.RunPreRequestHooks(bifrostCtx, &schemas.BifrostRequest{
		RequestType:      schemas.RealtimeRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: providerKey, Model: model},
	})
	if authErr := refuseUnresolvedRealtimeCredential(enforce, bifrostCtx, inboundToken, false); authErr != nil {
		return fail(authErr)
	}
	key, err := p.client.SelectKeyForProviderRequestType(bifrostCtx, schemas.RealtimeRequest, providerKey, model)
	if err != nil {
		return fail(newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", err.Error()))
	}
	if aliasConfig := key.Aliases.ResolveConfig(model); aliasConfig != nil {
		bifrostCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: model, Config: aliasConfig})
		model = aliasConfig.ModelID
	}
	return bifrostCtx, cancel, key, model, nil
}

// upstreamURL is the provider's realtime WebSocket URL for model, with call_id appended when set.
func (p *realtimeCallPassthrough) upstreamURL(bifrostCtx *schemas.BifrostContext, rtProvider schemas.RealtimeProvider, key schemas.Key, model, callID string) (*url.URL, *schemas.BifrostError) {
	raw, urlErr := rtProvider.RealtimeWebSocketURL(bifrostCtx, key, model, "")
	if urlErr != nil {
		return nil, urlErr
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, newRealtimeWireBifrostError(fasthttp.StatusInternalServerError, "server_error", fmt.Sprintf("invalid provider realtime URL: %v", err))
	}
	if callID != "" {
		query := parsed.Query()
		query.Set("call_id", callID)
		parsed.RawQuery = query.Encode()
	}
	return parsed, nil
}

// handleSignaling forwards a passthrough call's signaling request to the provider's
// `/v1/realtime/calls` and answers with the provider's status, body, content type and Location.
// The call runs one realtime turn of the plugin pipeline, so governance admits (or refuses) the
// model for the caller's virtual key and the call is logged.
func (p *realtimeCallPassthrough) handleSignaling(ctx *fasthttp.RequestCtx) {
	rtProvider, providerKey, model, _ := p.target(ctx)
	body := ctx.Request.Body()
	if len(bytes.TrimSpace(body)) == 0 {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", "realtime call body is empty"))
		return
	}
	if len(body) > maxRealtimeCallBodyBytes {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusRequestEntityTooLarge, "invalid_request_error", "realtime call body is too large"))
		return
	}
	bifrostCtx, cancel, key, model, admitErr := p.admit(ctx, rtProvider, providerKey, model)
	if admitErr != nil {
		SendBifrostError(ctx, admitErr)
		return
	}
	defer cancel()

	hooks, hookErr := p.client.RunRealtimeTurnPreHooks(bifrostCtx, buildRealtimeTurnPreRequest(providerKey, model, nil, nil, nil))
	if hookErr != nil {
		SendBifrostError(ctx, hookErr)
		return
	}
	if hooks.Cleanup != nil {
		defer hooks.Cleanup()
	}
	startedAt := time.Now()
	status, header, answer, callErr := p.signal(bifrostCtx, rtProvider, key, model, body, ctx.Request.Header.ContentType())
	if callErr == nil && status >= 400 {
		callErr = newRealtimeWireBifrostError(status, "upstream_error", strings.TrimSpace(string(answer)))
	}
	if callErr != nil {
		_, _ = hooks.PostHookRunner(bifrostCtx, nil, callErr)
	} else {
		post := buildRealtimeTurnPostResponse(rtProvider, providerKey, model, "", nil, "", time.Since(startedAt).Milliseconds(), false, nil)
		_, _ = hooks.PostHookRunner(bifrostCtx, post, nil)
	}
	completeRealtimeTurnTrace(bifrostCtx)
	if status == 0 {
		SendBifrostError(ctx, callErr)
		return
	}
	ctx.SetStatusCode(status)
	if contentType := header.Get("Content-Type"); contentType != "" {
		ctx.SetContentType(contentType)
	}
	if location := header.Get("Location"); location != "" {
		ctx.Response.Header.Set("Location", location)
	}
	ctx.SetBody(answer)
}

// signal posts the offer to the provider. A zero status means the provider was not reached.
func (p *realtimeCallPassthrough) signal(
	bifrostCtx *schemas.BifrostContext,
	rtProvider schemas.RealtimeProvider,
	key schemas.Key,
	model string,
	body, contentType []byte,
) (int, http.Header, []byte, *schemas.BifrostError) {
	target, urlErr := p.upstreamURL(bifrostCtx, rtProvider, key, model, "")
	if urlErr != nil {
		return 0, nil, nil, urlErr
	}
	switch target.Scheme {
	case "wss":
		target.Scheme = "https"
	case "ws":
		target.Scheme = "http"
	}
	target.Path = strings.TrimSuffix(target.Path, "/") + "/calls"
	headers, headerErr := rtProvider.RealtimeHeaders(bifrostCtx, key)
	if headerErr != nil {
		return 0, nil, nil, headerErr
	}
	req, err := http.NewRequestWithContext(bifrostCtx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, newRealtimeWireBifrostError(fasthttp.StatusInternalServerError, "server_error", err.Error())
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", string(contentType))
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, newRealtimeWireBifrostError(fasthttp.StatusBadGateway, "upstream_error", "the provider's realtime call endpoint is unreachable")
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxRealtimeCallBodyBytes))
	if err != nil {
		return 0, nil, nil, newRealtimeWireBifrostError(fasthttp.StatusBadGateway, "upstream_error", "the provider's realtime call answer was cut off")
	}
	return resp.StatusCode, resp.Header, answer, nil
}

// handleSideband relays a passthrough call's sideband WebSocket to the provider's realtime socket
// for the same call, frame for frame. A refused upstream handshake reaches the caller unchanged.
func (p *realtimeCallPassthrough) handleSideband(ctx *fasthttp.RequestCtx, upgrader ws.FastHTTPUpgrader) {
	rtProvider, providerKey, model, _ := p.target(ctx)
	callID := strings.TrimSpace(string(ctx.QueryArgs().Peek("call_id")))
	bifrostCtx, cancel, key, model, admitErr := p.admit(ctx, rtProvider, providerKey, model)
	if admitErr != nil {
		SendBifrostError(ctx, admitErr)
		return
	}
	defer cancel()
	target, urlErr := p.upstreamURL(bifrostCtx, rtProvider, key, model, callID)
	if urlErr != nil {
		SendBifrostError(ctx, urlErr)
		return
	}
	headers, headerErr := rtProvider.RealtimeHeaders(bifrostCtx, key)
	if headerErr != nil {
		SendBifrostError(ctx, headerErr)
		return
	}
	var proxyConfig *schemas.ProxyConfig
	if providerCfg, cfgErr := p.config.GetProviderConfigRaw(providerKey); cfgErr == nil && providerCfg != nil {
		proxyConfig = providerCfg.ProxyConfig
	}
	upstream, resp, err := bfws.Dial(target.String(), mapToHTTPHeader(headers), proxyConfig)
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			mirrorUpstreamRefusal(resp)(ctx)
			return
		}
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusBadGateway, "upstream_error", "the provider's realtime sideband is unreachable"))
		return
	}
	upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		pipeRealtimeCall(conn, upstream)
	})
	if upgradeErr != nil {
		_ = upstream.Close()
		logger.Warn("realtime call sideband upgrade failed for %s: %v", providerKey, upgradeErr)
	}
}

// pipeRealtimeCall copies frames both ways until either side ends, then closes both, forwarding
// the ending side's close code.
func pipeRealtimeCall(client, upstream *ws.Conn) {
	done := make(chan struct{}, 2)
	relay := func(dst, src *ws.Conn) {
		defer func() { done <- struct{}{} }()
		for {
			messageType, data, err := src.ReadMessage()
			if err != nil {
				code, text := ws.CloseNormalClosure, ""
				var closeErr *ws.CloseError
				if errors.As(err, &closeErr) && sendableRealtimeCloseCode(closeErr.Code) {
					code, text = closeErr.Code, closeErr.Text
				}
				_ = dst.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(code, text), time.Now().Add(time.Second))
				return
			}
			if err := dst.WriteMessage(messageType, data); err != nil {
				return
			}
		}
	}
	go relay(upstream, client)
	go relay(client, upstream)
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// sendableRealtimeCloseCode reports whether a received close code may be sent on: 1005, 1006 and
// 1015 are reserved for local reporting and never appear in a close frame.
func sendableRealtimeCloseCode(code int) bool {
	switch code {
	case ws.CloseNoStatusReceived, ws.CloseAbnormalClosure, ws.CloseTLSHandshake:
		return false
	}
	return code >= 1000 && code < 5000
}
