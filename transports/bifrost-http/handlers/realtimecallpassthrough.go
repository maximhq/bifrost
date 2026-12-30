package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
	"golang.org/x/sync/singleflight"
)

// Realtime call passthrough: WebRTC calls for a custom provider that opts in with
// custom_provider_config.realtime_call_passthrough are signaled by that provider itself (for example
// another gateway that holds the upstream credential). Bifrost terminates neither the media nor the
// events: the caller's offer goes to the provider's `/v1/realtime/calls?model=` verbatim, whatever its
// content type, the status, answer and `Location` come back verbatim, and the call's sideband WebSocket
// (`/v1/realtime?model=…&call_id=<id>`) is relayed frame for frame. The caller's media flows directly
// between its peer and the far end. The model is read from `?model=<provider>/<model>`.
//
// The call ID the provider answers with is recorded against the caller that signaled it, with the
// provider key the call was opened on, so only that caller can attach the sideband, and it attaches on
// the same key. Usage is metered from each `response.done` the sideband relays; a call with no
// sideband attached is metered only for its signaling turn.

const (
	maxRealtimeCallBodyBytes = 1 << 20
	// realtimeCallOwnerTTL is how long a call's owner is kept: past the longest call the upstream
	// allows, so a sideband can attach, or reattach, for as long as the call can live.
	realtimeCallOwnerTTL = 2 * time.Hour
)

type realtimeCallPassthrough struct {
	client       *bifrost.Bifrost
	config       *lib.Config
	handlerStore lib.HandlerStore
	metering     singleflight.Group // responses being metered, by their key in SharedTables.RealtimeCallResponses
}

func newRealtimeCallPassthrough(client *bifrost.Bifrost, config *lib.Config) *realtimeCallPassthrough {
	return &realtimeCallPassthrough{client: client, config: config, handlerStore: config}
}

// realtimeCallTarget is the provider and model a passthrough call names.
type realtimeCallTarget struct {
	provider    schemas.RealtimeProvider
	signaler    schemas.RealtimeCallSignaler
	providerKey schemas.ModelProvider
	model       string
	queryModel  string
}

// target resolves `?model=<provider>/<model>` to a provider that opted in to call passthrough, or
// reports that the request is not a passthrough call. A provider that did not opt in costs one map
// lookup and no allocation.
func (p *realtimeCallPassthrough) target(ctx *fasthttp.RequestCtx) (realtimeCallTarget, bool) {
	if p == nil {
		return realtimeCallTarget{}, false
	}
	raw := bytes.TrimSpace(ctx.QueryArgs().Peek("model"))
	slash := bytes.IndexByte(raw, '/')
	if slash <= 0 || !p.config.IsRealtimeCallPassthrough(string(raw[:slash])) {
		return realtimeCallTarget{}, false
	}
	model := strings.TrimSpace(string(raw[slash+1:]))
	if model == "" {
		return realtimeCallTarget{}, false
	}
	providerKey := schemas.ModelProvider(raw[:slash])
	provider := p.client.GetProviderByKey(providerKey)
	rtProvider, realtime := provider.(schemas.RealtimeProvider)
	signaler, signals := provider.(schemas.RealtimeCallSignaler)
	if !realtime || !signals || !rtProvider.SupportsRealtimeAPI() {
		return realtimeCallTarget{}, false
	}
	return realtimeCallTarget{provider: rtProvider, signaler: signaler, providerKey: providerKey, model: model, queryModel: string(raw)}, true
}

// sidebandTarget is target for a realtime WebSocket upgrade, which attaches a passthrough call's
// sideband only when it names a call.
func (p *realtimeCallPassthrough) sidebandTarget(ctx *fasthttp.RequestCtx) (realtimeCallTarget, bool) {
	if p == nil || len(bytes.TrimSpace(ctx.QueryArgs().Peek("call_id"))) == 0 {
		return realtimeCallTarget{}, false
	}
	return p.target(ctx)
}

// admit runs realtime admission for a passthrough call (see admitRealtimeRequest). Unlike the WebRTC
// relay, ephemeral client secrets are refused: a passthrough call is opened by a virtual key.
func (p *realtimeCallPassthrough) admit(bifrostCtx *schemas.BifrostContext, authorization string, target realtimeCallTarget) *schemas.BifrostError {
	if isRealtimeEphemeralToken(extractRealtimeBearerTokenFromHeader(authorization)) {
		return newRealtimeWireBifrostError(fasthttp.StatusUnauthorized, "invalid_request_error", "a passthrough realtime call needs a virtual key, not a client secret")
	}
	_, _, _, admitErr := admitRealtimeRequest(
		p.client,
		p.config,
		p.handlerStore.GetSharedTables().RealtimeKeys,
		bifrostCtx,
		authorization,
		target.providerKey,
		target.model,
	)
	return admitErr
}

// selectKey selects the provider key the call goes out on and resolves the model's alias on it.
func (p *realtimeCallPassthrough) selectKey(bifrostCtx *schemas.BifrostContext, target realtimeCallTarget) (schemas.Key, string, *schemas.BifrostError) {
	key, err := p.client.SelectKeyForProviderRequestType(bifrostCtx, schemas.RealtimeRequest, target.providerKey, target.model)
	if err != nil {
		return schemas.Key{}, "", newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", err.Error())
	}
	model := target.model
	if aliasConfig := key.Aliases.ResolveConfig(model); aliasConfig != nil {
		bifrostCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: model, Config: aliasConfig})
		model = aliasConfig.ModelID
	}
	return key, model, nil
}

// realtimeCallCaller names who opens or attaches a passthrough call, from what admission recorded:
// the virtual key the presented key resolved to, else the user the request authenticated as, else a
// fingerprint of the caller's own provider key, else the peer address. A header value nothing
// resolved never names a caller, so a forged or dead key cannot claim another caller's call.
func realtimeCallCaller(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) string {
	if vk := governance.ResolvedVirtualKeyID(bifrostCtx); vk != "" {
		return "vk:" + vk
	}
	if g := bifrostCtx.Grant(); g != nil {
		if identity := g.Identity(); identity != nil {
			if user := identity.User(); user != nil && user.ID != "" {
				return "user:" + user.ID
			}
		}
	}
	if key, ok := bifrostCtx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
		sum := sha256.Sum256([]byte(key.Value.GetValue()))
		return "direct:" + hex.EncodeToString(sum[:16])
	}
	return "ip:" + ctx.RemoteIP().String()
}

// buildRealtimeCallOwnerKey is the key of a call's owner in SharedTables.RealtimeCallOwners.
func buildRealtimeCallOwnerKey(provider schemas.ModelProvider, callID string) string {
	return lib.RealtimeCallOwnerPrefix + string(provider) + "/" + callID
}

// realtimeCallIDFromLocation is the call ID a provider's Location names: its last path segment.
func realtimeCallIDFromLocation(location string) string {
	parsed, err := url.Parse(strings.TrimSpace(location))
	if err != nil {
		return ""
	}
	id := path.Base(parsed.Path)
	if id == "." || id == "/" || id == "calls" {
		return ""
	}
	return id
}

// checkRealtimeCallBodyModel refuses a signaling body that names another model than the one the
// provider is asked for: model, which the key's aliases resolved the query's model to. Admission
// authorizes the query's model, and the body goes to the provider as it is, so a body naming a model
// the caller was not granted would otherwise select it at the far end. The body is read with the
// receiving route's own decoder and rule (realtimeSessionModel).
func checkRealtimeCallBodyModel(ctx *fasthttp.RequestCtx, target realtimeCallTarget, model string) *schemas.BifrostError {
	contentType := strings.ToLower(string(ctx.Request.Header.ContentType()))
	switch {
	case strings.HasPrefix(contentType, "multipart/form-data"):
		form, err := ctx.MultipartForm()
		if err != nil {
			return newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", "failed to parse multipart form")
		}
		if len(form.Value["session"]) > 1 || len(form.File["session"]) > 0 {
			return newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", "session must be sent once, as a form field")
		}
		session := firstMultipartValue(form.Value, "session")
		if strings.TrimSpace(session) == "" {
			return nil
		}
		return checkRealtimeCallSessionModel([]byte(session), target, model)
	case strings.HasPrefix(contentType, "application/json"):
		body := ctx.Request.Body()
		root, bodyErr := schemas.ParseRealtimeClientSecretBody(body)
		if bodyErr != nil {
			return bodyErr
		}
		if !plainRealtimeRoutingKeys(gjson.ParseBytes(body)) {
			return errAmbiguousRealtimeModel()
		}
		if _, ok := root["model"]; ok {
			named, _, _, modelErr := realtimeSessionModel(root)
			if modelErr != nil {
				return modelErr
			}
			if mismatch := refuseOtherRealtimeCallModel(named, target, model); mismatch != nil {
				return mismatch
			}
		}
		if session, ok := root["session"]; ok {
			return checkRealtimeCallSessionModel(session, target, model)
		}
	}
	return nil
}

// checkRealtimeCallSessionModel is checkRealtimeCallBodyModel for the session a body carries. A session
// that names no model leaves the choice to the query.
func checkRealtimeCallSessionModel(session []byte, target realtimeCallTarget, model string) *schemas.BifrostError {
	root, sessionErr := schemas.ParseRealtimeClientSecretBody(session)
	if sessionErr != nil {
		return sessionErr
	}
	if !plainRealtimeRoutingKeys(gjson.ParseBytes(session)) {
		return errAmbiguousRealtimeModel()
	}
	named, ok, _, modelErr := realtimeSessionModel(root)
	if modelErr != nil || !ok {
		return modelErr
	}
	return refuseOtherRealtimeCallModel(named, target, model)
}

// refuseOtherRealtimeCallModel refuses named unless it is model, or the query's own provider/model when
// no alias changed it.
func refuseOtherRealtimeCallModel(named string, target realtimeCallTarget, model string) *schemas.BifrostError {
	if named == model || (model == target.model && named == target.queryModel) {
		return nil
	}
	message := fmt.Sprintf("session.model %q does not match the model query parameter %q", named, target.queryModel)
	if model != target.model {
		message += fmt.Sprintf(", which stands for %q", model)
	}
	return newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", message)
}

func errAmbiguousRealtimeModel() *schemas.BifrostError {
	return newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", "the keys that name the session's model must be lowercase and appear once")
}

// realtimeRoutingKeys are the keys on the way to a session's model.
var realtimeRoutingKeys = [...]string{"session", "model", "audio", "input", "transcription"}

// plainRealtimeRoutingKeys reports whether each routing key of object, and of the objects under them,
// is spelled as it is and appears once. Decoders disagree on the rest: some keep the first of a
// repeated key and some the last, and some match keys in any case.
func plainRealtimeRoutingKeys(object gjson.Result) bool {
	if !object.IsObject() {
		return true
	}
	plain := true
	var seen [len(realtimeRoutingKeys)]bool
	object.ForEach(func(key, value gjson.Result) bool {
		for i, name := range realtimeRoutingKeys {
			if strings.EqualFold(key.Str, name) {
				plain = key.Str == name && !seen[i] && plainRealtimeRoutingKeys(value)
				seen[i] = true
				break
			}
		}
		return plain
	})
	return plain
}

// realtimeCallAnswerHeader finds a header of the provider's answer whatever its case.
func realtimeCallAnswerHeader(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// handleSignaling forwards a passthrough call's signaling request to the provider's
// `/v1/realtime/calls` and answers with the provider's status, body, content type and Location.
// The call runs one realtime turn of the plugin pipeline, so governance admits (or refuses) the
// model for the caller's virtual key and the call is logged. The call ID is recorded against the
// caller, for its sideband.
func (p *realtimeCallPassthrough) handleSignaling(ctx *fasthttp.RequestCtx, target realtimeCallTarget) {
	body := ctx.Request.Body()
	if len(bytes.TrimSpace(body)) == 0 {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error", "realtime call body is empty"))
		return
	}
	if len(body) > maxRealtimeCallBodyBytes {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusRequestEntityTooLarge, "invalid_request_error", "realtime call body is too large"))
		return
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, p.handlerStore)
	defer cancel()
	applyRealtimeMiddlewareValues(bifrostCtx, snapshotRealtimeMiddlewareValues(ctx))
	bifrostCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	if admitErr := p.admit(bifrostCtx, string(ctx.Request.Header.Peek("Authorization")), target); admitErr != nil {
		SendBifrostError(ctx, admitErr)
		return
	}
	key, model, keyErr := p.selectKey(bifrostCtx, target)
	if keyErr != nil {
		SendBifrostError(ctx, keyErr)
		return
	}
	if bodyErr := checkRealtimeCallBodyModel(ctx, target, model); bodyErr != nil {
		SendBifrostError(ctx, bodyErr)
		return
	}

	hooks, hookErr := p.client.RunRealtimeTurnPreHooks(bifrostCtx, buildRealtimeTurnPreRequest(target.providerKey, model, nil, nil, nil))
	if hookErr != nil {
		SendBifrostError(ctx, hookErr)
		return
	}
	if hooks.Cleanup != nil {
		defer hooks.Cleanup()
	}
	startedAt := time.Now()
	answer, callErr := target.signaler.SignalRealtimeCall(bifrostCtx, key, model, string(ctx.Request.Header.ContentType()), body)
	if callErr == nil && len(answer.Body) > maxRealtimeCallBodyBytes {
		answer, callErr = nil, newRealtimeWireBifrostError(fasthttp.StatusBadGateway, "upstream_error", "the provider's realtime call answer is too large")
	}
	if callErr != nil {
		_, _ = hooks.PostHookRunner(bifrostCtx, nil, callErr)
		completeRealtimeTurnTrace(bifrostCtx)
		SendBifrostError(ctx, callErr)
		return
	}
	if answer.StatusCode >= fasthttp.StatusBadRequest {
		_, _ = hooks.PostHookRunner(bifrostCtx, nil, newRealtimeWireBifrostError(answer.StatusCode, "upstream_error", strings.TrimSpace(string(answer.Body))))
		completeRealtimeTurnTrace(bifrostCtx)
		writeRealtimeCallAnswer(ctx, answer)
		return
	}
	post := buildRealtimeTurnPostResponse(target.provider, target.providerKey, model, "", nil, "", time.Since(startedAt).Milliseconds(), false, nil)
	_, postErr := hooks.PostHookRunner(bifrostCtx, post, nil)
	completeRealtimeTurnTrace(bifrostCtx)
	if postErr != nil {
		SendBifrostError(ctx, postErr)
		return
	}
	if callID := realtimeCallIDFromLocation(realtimeCallAnswerHeader(answer.Headers, "Location")); callID != "" {
		p.handlerStore.GetSharedTables().RealtimeCallOwners.PutWithTTL(
			buildRealtimeCallOwnerKey(target.providerKey, callID),
			lib.RealtimeCallOwner{Caller: realtimeCallCaller(ctx, bifrostCtx), KeyID: key.ID, Model: target.model, UpstreamModel: model},
			realtimeCallOwnerTTL,
		)
	}
	writeRealtimeCallAnswer(ctx, answer)
}

// writeRealtimeCallAnswer answers with the provider's status, content type, Location and body.
func writeRealtimeCallAnswer(ctx *fasthttp.RequestCtx, answer *schemas.BifrostPassthroughResponse) {
	ctx.SetStatusCode(answer.StatusCode)
	if contentType := realtimeCallAnswerHeader(answer.Headers, "Content-Type"); contentType != "" {
		ctx.SetContentType(contentType)
	}
	if location := realtimeCallAnswerHeader(answer.Headers, "Location"); location != "" {
		ctx.Response.Header.Set("Location", location)
	}
	ctx.SetBody(answer.Body)
}

// upstreamURL is the provider's realtime WebSocket URL for model, with call_id appended.
func (p *realtimeCallPassthrough) upstreamURL(bifrostCtx *schemas.BifrostContext, rtProvider schemas.RealtimeProvider, key schemas.Key, model, callID string) (*url.URL, *schemas.BifrostError) {
	raw, urlErr := rtProvider.RealtimeWebSocketURL(bifrostCtx, key, model, "")
	if urlErr != nil {
		return nil, urlErr
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, newRealtimeWireBifrostError(fasthttp.StatusInternalServerError, "server_error", fmt.Sprintf("invalid provider realtime URL: %v", err))
	}
	query := parsed.Query()
	query.Set("call_id", callID)
	parsed.RawQuery = query.Encode()
	return parsed, nil
}

// handleSideband relays a passthrough call's sideband WebSocket to the provider's realtime socket
// for the same call, frame for frame. Only the caller that signaled the call may attach, on the key
// and model the call was opened with. A refused upstream handshake reaches the caller unchanged. The
// sideband is a session of sessions, so the connection limit and shutdown cover it, and each response.done
// it relays runs the realtime turn pipeline with that response's usage, once per call (see meterOnce).
func (p *realtimeCallPassthrough) handleSideband(ctx *fasthttp.RequestCtx, target realtimeCallTarget, upgrader ws.FastHTTPUpgrader, sessions *bfws.SessionManager) {
	callID := strings.TrimSpace(string(ctx.QueryArgs().Peek("call_id")))
	setupHeaders, headerErr := realtimeUpgradeHeaders(ctx, string(ctx.Path()))
	if headerErr != nil {
		SendBifrostError(ctx, headerErr)
		return
	}
	bifrostCtx, cancel := createBifrostContextFromHeaders(p.handlerStore, setupHeaders)
	defer cancel()
	applyRealtimeMiddlewareValues(bifrostCtx, snapshotRealtimeMiddlewareValues(ctx))
	bifrostCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	populateRealtimeRequestContext(ctx, bifrostCtx)
	if admitErr := p.admit(bifrostCtx, setupHeaders.authorization, target); admitErr != nil {
		SendBifrostError(ctx, admitErr)
		return
	}
	ownerKey := buildRealtimeCallOwnerKey(target.providerKey, callID)
	owner, known := p.handlerStore.GetSharedTables().RealtimeCallOwners.Get(ownerKey)
	if !known || owner.Caller != realtimeCallCaller(ctx, bifrostCtx) {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusForbidden, "invalid_request_error", "this realtime call was not opened by this caller"))
		return
	}
	// The provider serves a call's sideband on the model the call was opened with, whatever the query
	// names, so a turn metered under another model would be priced wrong.
	if owner.Model != target.model {
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("this realtime call was opened with model %q, not %q", owner.Model, target.model)))
		return
	}
	if owner.KeyID != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyAPIKeyID, owner.KeyID)
	}
	key, model, keyErr := p.selectKey(bifrostCtx, target)
	if keyErr != nil {
		SendBifrostError(ctx, keyErr)
		return
	}
	if model != owner.UpstreamModel {
		// The alias was changed since the call opened; the call still runs on what it stood for then.
		bifrostCtx.ClearValue(schemas.BifrostContextKeyResolvedAlias)
		model = owner.UpstreamModel
		if model != owner.Model {
			bifrostCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: owner.Model, Config: &schemas.AliasConfig{ModelID: model}})
		}
	}
	applyRealtimeRawStorageContext(bifrostCtx, p.client.ComputeRawStorageForProvider(bifrostCtx, target.providerKey))
	upstreamURL, urlErr := p.upstreamURL(bifrostCtx, target.provider, key, model, callID)
	if urlErr != nil {
		SendBifrostError(ctx, urlErr)
		return
	}
	headers, headersErr := target.provider.RealtimeHeaders(bifrostCtx, key)
	if headersErr != nil {
		SendBifrostError(ctx, headersErr)
		return
	}
	var proxyConfig *schemas.ProxyConfig
	if stored, ok := p.config.LiveStore.Collections.Providers.Get(string(target.providerKey)); ok {
		proxyConfig = stored.Config.ProxyConfig
	}
	upstream, resp, err := bfws.Dial(upstreamURL.String(), mapToHTTPHeader(headers), proxyConfig)
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			mirrorUpstreamRefusal(resp)(ctx)
			return
		}
		SendBifrostError(ctx, newRealtimeWireBifrostError(fasthttp.StatusBadGateway, "upstream_error", "the provider's realtime sideband is unreachable"))
		return
	}
	relayCtx, relayCancel := newRealtimeRelayContext(bifrostCtx)
	// The sideband was dialed from target.provider, and every turn derives from relayCtx.
	recordUpstreamProcessingRegion(relayCtx, target.provider)
	upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		defer relayCancel()
		defer recoverWebSocketSession(conn)
		client := newRealtimeClientConn(conn)
		session, sessionErr := sessions.Create(conn)
		if sessionErr != nil {
			client.writeRealtimeError(newRealtimeWireBifrostError(fasthttp.StatusTooManyRequests, "rate_limit_exceeded", sessionErr.Error()))
			_ = client.Close()
			_ = upstream.Close()
			return
		}
		defer sessions.Remove(conn)
		defer session.ClearRealtimeTurnHooks()
		meter := func(frame []byte) *schemas.BifrostError {
			// A type spelled with escapes does not hold the plain bytes, so only a frame without a
			// backslash is passed over unparsed.
			if !bytes.Contains(frame, []byte(schemas.RTEventResponseDone)) && bytes.IndexByte(frame, '\\') < 0 {
				return nil
			}
			if gjson.GetBytes(frame, "type").String() != string(schemas.RTEventResponseDone) {
				return nil
			}
			finalize := func() *schemas.BifrostError {
				return finalizeRealtimeTurnHooks(p.client, relayCtx, session, target.provider, target.providerKey, model, &key, frame, "", schemas.RTEventResponseDone, false)
			}
			id := gjson.GetBytes(frame, "response.id").String()
			if id == "" {
				return finalize()
			}
			return p.meterOnce(ownerKey+"/"+id, finalize)
		}
		pipeRealtimeCall(client, newRealtimeClientConn(upstream), meter)
	})
	if upgradeErr != nil {
		relayCancel()
		_ = upstream.Close()
		logger.Warn("realtime call sideband upgrade failed for %s: %v", target.providerKey, upgradeErr)
	}
}

// meterOnce runs finalize for the first sideband that brings the response named by key, and answers
// every sideband with the refusal it ended in, so a response over a limit is charged once and ends
// them all. A sideband that brings the response while it is being metered waits for the outcome.
func (p *realtimeCallPassthrough) meterOnce(key string, finalize func() *schemas.BifrostError) *schemas.BifrostError {
	metered := p.handlerStore.GetSharedTables().RealtimeCallResponses
	outcome, _, _ := p.metering.Do(key, func() (any, error) {
		if !metered.PutIfAbsent(key, nil, realtimeCallOwnerTTL) {
			refusal, _ := metered.Get(key)
			return refusal, nil
		}
		refusal := finalize()
		if refusal != nil {
			metered.PutWithTTL(key, refusal, realtimeCallOwnerTTL)
		}
		return refusal, nil
	})
	refusal, _ := outcome.(*schemas.BifrostError)
	return refusal
}

// pipeRealtimeCall copies frames both ways until either side ends, then closes both, forwarding the
// ending side's close code. Both sides are pinged and every write is bounded, so a peer that stops
// reading or goes silent ends the call instead of holding it. inspect sees each text frame from the
// upstream after it was written to the client, a failed write included, since the upstream already
// produced it; a refusal it returns is sent to the client as an error event
// and ends the call.
func pipeRealtimeCall(client, upstream *realtimeClientConn, inspect func([]byte) *schemas.BifrostError) {
	client.startHeartbeat()
	defer client.stopHeartbeat()
	upstream.startHeartbeat()
	defer upstream.stopHeartbeat()

	done := make(chan struct{}, 2)
	relay := func(dst, src *realtimeClientConn, inspect func([]byte) *schemas.BifrostError) {
		defer func() { done <- struct{}{} }()
		_ = runWebSocketRelay(src.conn, func() error {
			for {
				messageType, data, err := src.ReadMessage()
				if err != nil {
					_ = dst.conn.WriteControl(ws.CloseMessage, realtimeCallClose(err), time.Now().Add(realtimeWSPingWriteTimeout))
					return nil
				}
				writeErr := dst.WriteMessage(messageType, data)
				var refusal *schemas.BifrostError
				if inspect != nil && messageType == ws.TextMessage {
					refusal = inspect(data)
				}
				if writeErr != nil {
					return nil
				}
				if refusal != nil {
					dst.writeRealtimeError(refusal)
					reason := "realtime call refused"
					if refusal.Error != nil && refusal.Error.Message != "" {
						reason = refusal.Error.Message
					}
					_ = dst.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.ClosePolicyViolation, closeReason(reason)), time.Now().Add(realtimeWSPingWriteTimeout))
					return nil
				}
			}
		})
	}
	go relay(upstream, client, nil)
	go relay(client, upstream, inspect)
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// realtimeCallClose is the close frame one side of a call is sent when the other side's read ends:
// the peer's own close code and reason when it sent one that may be sent on, an empty close when it
// sent no status, and 1011 when the connection failed without a close.
func realtimeCallClose(err error) []byte {
	var closeErr *ws.CloseError
	if errors.As(err, &closeErr) {
		if closeErr.Code == ws.CloseNoStatusReceived {
			return ws.FormatCloseMessage(ws.CloseNoStatusReceived, "")
		}
		if sendableRealtimeCloseCode(closeErr.Code) {
			return ws.FormatCloseMessage(closeErr.Code, closeErr.Text)
		}
	}
	return ws.FormatCloseMessage(ws.CloseInternalServerErr, "realtime call connection failed")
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
