# GPT Live E2E Tests

End-to-end tests for GPT Live sessions (`/v1/live/sessions` and `/openai/v1/live/sessions`) through a running Bifrost gateway: WebSocket and WebRTC sessions, sidebands (attach), recordings (content), billing windows, delegations, governance limits and the log row a session leaves.

The suite is a Go module of its own, run with `GOWORK=off`, and talks to the gateway over HTTP like a customer's app would.

Every scenario that is not about one transport runs on both: `forEachTransport` turns it into a `websocket` and a `webrtc` subtest, so `TestBilling_VoiceWindowsAndFinalUsage/webrtc` is the same scenario driven through a browser-style peer connection and the `oai-events` data channel. The gateway shares admission, billing and logging between the transports, but each has its own relay, pump and close path, which is where a regression hides.

## Two upstream modes

| Mode | Upstream | What it is for |
|---|---|---|
| `fake` (default) | a fake OpenAI live server the suite starts on `127.0.0.1:9411` | the full matrix: deterministic, free, no key, seconds to run |
| `real` | `api.openai.com` through the gateway's own key | a paid smoke set that catches protocol drift |

### Fake mode

Start the gateway from this folder's config, which points the `openai` and `azure` providers at the fake and enforces auth, then run the suite:

```bash
# from the repo root; the databases land in tests/live/data/ (gitignored)
make dev PORT=8080 APP_DIR=$(pwd)/tests/live

make test-live
make test-live TESTCASE=TestBilling_VoiceWindowsAndFinalUsage
make test-live PATTERN=Attach
make test-live PATTERN=/webrtc          # the WebRTC half of every scenario
```

The suite creates its own virtual keys and pricing overrides through the API and removes the keys when each test ends. Prices are pinned so assertions are exact: a voice second costs $0.001, backend tokens $1 and $2 per million.

`TestBilling_WebRTCFilteredEvents` checks restricted `session.client.data_channel.allowed_server_events` on both create routes, including an empty list and nested Responses selectors. The fake enforces the upstream filter, while sidebands receive all events. Bifrost requests the events its session controller needs upstream, accounts for them, then applies the browser's original filter before sending or queueing events downstream. The tests verify voice and backend costs, budget debits, transcripts and delegations with zero or two sidebands, and assert that no unrequested event or expanded permission list reaches the browser. Browser command permissions stay unchanged. Omission and `"all"` retain the default behavior documented in [OpenAI's Live create reference](https://developers.openai.com/api/reference/resources/live/methods/create).

### Video input relay (fake provider)

`TestAdmission_LiveWebRTCVideoRTP` covers both Live WebRTC create routes with a synthetic H.264 RTP packet on `gpt-live-1.2`. It checks that the packet reaches the fake provider without changing the encoded payload, sequence number or timestamp. It does not validate camera image recognition or codec performance. The relay preserves encoded RTP payloads, uses compatible H.264 parameters on both legs, and never transcodes. Provider-reported duration breakdowns are accounted separately when supplied; provider charges remain independent.

```bash
make test-live TESTCASE=TestAdmission_LiveWebRTCVideoRTP
(cd transports && go test ./bifrost-http/handlers -run 'TestLive(WebRTCVideoRTPRelay|VideoCodecSelection|VideoAnswerReceives)' -count=1)
(cd transports && go test ./bifrost-http/handlers -run '^$' -bench '^BenchmarkSelectLiveVideoCodec$' -benchmem)
```

中文：第一条命令通过真实的网关 HTTP 路由、模拟上游和 H.264 RTP 数据包验证视频转发，无需真实 API Key 或摄像头。后两条命令验证中继、编码和上游 SDP，并测量视频协商开销。一路 H.264 输入优先选择 Constrained Baseline，但上下游实际协商的封包模式和 profile/level 必须一致；音频仍使用 Opus 直转。当前未验证真实摄像头理解和网络部署；新版统计记录上游报告的活跃、视频、待机时长。OpenAI 实际账单独立计算。

### Playground client delegation

The browser calls the ordinary Bifrost Responses API for client delegation; the media relay is unchanged. `TestClientDelegation_RoutesDifferentConfiguredProvider` exercises a separate configured provider, a shared virtual key, a delegation result on the existing event channel, and the correlated backend log. The playground controller tests simulate the browser transcript/event flow without paid keys.

```bash
make test-live TESTCASE=TestClientDelegation_RoutesDifferentConfiguredProvider
(cd ui && npx vitest run lib/live/session.test.ts viteDevProxy.test.ts)
```

### Real mode

Start the gateway with a real OpenAI key in scope (the Python integration profile works), then:

```bash
make dev PORT=8080 APP_DIR=$(pwd)/tests/integrations/python

LIVE_UPSTREAM=real make test-live
LIVE_UPSTREAM=real BIFROST_VK=sk-bf-... make test-live   # when the gateway enforces auth
```

Spoken scenarios synthesise speech with macOS `say` and `afconvert` and skip where those are missing; WebRTC speech also needs an `afconvert` that writes Opus. The real set runs each spoken scenario on both transports, one after the other. Each real session costs a few cents.

Real sessions must be started on the `/openai/v1/live/sessions` route: on the generic route a bare `gpt-live-1` may resolve to another configured provider that serves `gpt-*` names, such as Azure. The client also keeps the microphone streaming silence after it speaks; OpenAI stalls a session whose audio stops, leaving the assistant mid-sentence and the voice time short.

### Long sessions

Two scenarios hold a call past the logging plugin's 15-minute idle eviction of pending entries, which is what would lose a long call's row. They are gated behind `LIVE_LONG=1` because each takes longer than the rest of the suite together:

```bash
make test-live-long                      # fake: a 17-minute busy call and a 17-minute silent one, both transports in parallel
LIVE_UPSTREAM=real make test-live-long   # real: a 15-minute conversation per transport, about a dollar each
```

The fake busy call reports usage twice a minute, delegates a lookup every two minutes, switches backend model at eight minutes and checks the budget at ten; the silent one leaves OpenAI mute for the whole call so the gateway's stale check carries the row. The real conversation speaks a prompt every eighty seconds: web lookups, three app functions the test answers, a backend switch half way (from a sideband on WebRTC) and a stored recording at the end.

### OpenAI Python SDK

`python/` is a uv project on `openai>=3.24`, the first SDK with a live client, kept apart from `tests/integrations/python`, which pins an older SDK. `TestSDK_OpenAIPython` runs it with pytest in both upstream modes, against `/openai/v1`, with a key the Go suite mints; it skips when `uv` is not installed. The tests cover the SDK's WebSocket session resource end to end (sync and async), client-delegation commentary, recording download, the refusals the SDK raises, and a WebRTC session created with `client.live.create` from an `aiortc` offer and steered through `client.live.sideband.connect`.

```bash
make test-live TESTCASE=TestSDK_OpenAIPython
cd tests/live/python && uv run pytest -q          # by hand, with BIFROST_BASE_URL and BIFROST_VK set
```

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `BIFROST_BASE_URL` | `http://localhost:8080` | the gateway |
| `LIVE_UPSTREAM` | `fake` | `fake` or `real` |
| `LIVE_FAKE_ADDR` | `127.0.0.1:9411` | where the fake listens; must match `config.json` |
| `BIFROST_VK` | | credential for real mode when the gateway enforces auth |
| `BIFROST_SETUP_TOKEN` | `bifrost-live-setup-token` | the `setup_token` in `config.json`, sent on `/api` calls while dashboard auth is off |
| `BIFROST_ADMIN_AUTH` | | the `Authorization` header value for `/api` calls on a gateway with dashboard auth: `Basic <base64 user:password>` with the admin login, or `Bearer <session token>` |

Every test skips when the gateway does not answer `/health`.

## Files

| File | Covers |
|---|---|
| `admission_test.go` | refusals before and after the upgrade or create, model allowlists, wire rewriting, WebRTC create validation (both transports) |
| `billing_test.go` | voice windows, the per-transport minimum, once-per-response, backend switches, budget exhaustion, upstream drop, client leaving (both transports); restricted WebRTC event permissions and sideband fan-out |
| `delegation_test.go` | web search assembly, function-call round trip grouped into one delegation, transcript turns, client delegation (the app runs the backend and speaks the result back) (both transports) |
| `attach_test.go` | sideband refusals, steering a WebRTC session, sideband policy checks, a sideband ending with its session |
| `content_test.go` | recording relay and refusals, and the `live_content` row each download logs (both transports) |
| `logging_test.go` | one row per session with totals, error and dropped sessions (both transports) |
| `governance_test.go` | one request per session, token limits on backend usage, budgets debited mid-call (both transports) |
| `load_test.go` | fifty WebSocket and ten WebRTC sessions at once, each logged once |
| `long_test.go` | 17-minute busy and silent calls that outlive the pending-entry eviction (`LIVE_LONG=1`) |
| `real_test.go` | the paid smoke set: delegation, client delegation and the voice-model guard on both transports, WebRTC recording and sideband; the 15-minute conversation (`LIVE_LONG=1`) |
| `sdk_test.go`, `python/` | the OpenAI Python SDK's live client through the drop-in route |
| `fakeopenai_test.go`, `client_test.go`, `gateway_test.go`, `speech_test.go` | the fake upstream, the test client, the gateway API helpers, speech synthesis |

### WebRTC error relay (fake provider)

`TestAdmission_LiveWebRTCErrors` verifies that an upstream HTTP create failure retains
its original status and body and that an established session forwards provider error
events without re-serializing them. The gateway uses its own normal error response
when no upstream HTTP response exists; `X-Bifrost-Error-Source` distinguishes
`upstream` from `gateway` on session creation. Diagnostic headers such as request ID
and Retry-After are preserved; hop-by-hop headers, cookies and auth headers are not.
A terminal transport failure (including a failed RTP output write during an active session)
is sent before teardown when the downstream channel is still usable. Normal peer teardown
continues to drain final usage. An explicit `allowed_server_events` list is still respected.

中文：握手阶段保留上游原始状态码与响应内容，并用响应头区分上游和网关错误；
会话期间按原始字节转发上游错误事件，只遵循客户端明确要求的事件筛选规则。
连接已经完全断开时无法保证送达。以下测试不消耗 OpenAI 额度。

```bash
make test-live TESTCASE=TestAdmission_LiveWebRTCErrors
(cd transports && go test ./bifrost-http/handlers -run 'TestLiveWebRTC(RawHTTPError|RelayEndToEnd|MediaWriteFailure|AudioRTPRelay)|TestWebRTCRelayQueues' -count=1)
```


### Live protocol compatibility

The gateway relays unknown session fields, JSON events and provider create-response fields; only
model routing, SDP, frontend event permissions and internal accounting require inspection or
rewriting. Known audio-only GPT-Live 1/1.1 reject video; unknown model IDs go through normal
negotiation/upstream validation. `transport.dcid` opts into a pre-negotiated channel on both
WebRTC legs (not a claim of full DTLS 1.3/SPED/SNAP support). The dynamic peer test uses a
Pion placeholder track with no RTP until sharing starts, then replaces the source without SDP
renegotiation. The live meter uses normal catalog pricing and known documented OpenAI 1, 1.1 and 1.2
standby and 1.2 video defaults until separate pricing fields are available. An upstream WS HTTP
rejection after the downstream upgrade becomes an error event with `http_status`; non-JSON
bytes are base64 encoded and the WebSocket library's 1024-byte capture limit is marked.

中文：默认透传未知会话参数、事件及建连响应；只改写必须重建的 SDP、模型路由和权限。
已知旧模型不接受视频，未知模型不被硬编码名单拦截。dcid 是预协商通道支持而非完整 WARP。
处理 WS 握手错误时保留状态和能够获取的上游原始字节，截断明确标识。

```bash
make test-live TESTCASE=TestAdmission_LiveVersionMatrix
make test-live TESTCASE=TestAdmission_LiveWebSocketHandshakeError
(cd transports && go test ./bifrost-http/handlers -run 'TestLive(WebRTC|WebSocket|Video|Meter)' -count=1)
```


### Instant Connect and stored session continuation

Run the targeted fake-provider scenarios against the gateway built from this checkout:

```sh
make test-live TESTCASE=TestAdmission_LiveWebRTCInstantConnect
make test-live TESTCASE=TestContent_ForkStoredConversation
```

The ticket scenario checks no upstream data channel before activation, 200 refresh with the
original downstream SDP, owner isolation and 201 replacement after the original ticket was
used. The stored-session scenario exercises the official WebRTC and WebSocket fork paths,
inherited model and instructions, fresh session IDs, and cross-key denial. There are also
provider HTTP envelope, database ownership and delayed-ICE unit tests. These fake scenarios
do not prove real OpenAI storage policy, browser/NAT behavior or production billing.


Text-history regression: `TestAdmission_LiveHistoryInput` exercises the official typed developer/user/assistant messages on both transports, including Unicode. `TestAdmission_LiveWebRTCInstantConnect` covers the same startup input through ticket creation and replacement; `TestContent_ForkStoredConversation` checks that a fresh fork inherits that input without resending it. These use the fake provider only.
